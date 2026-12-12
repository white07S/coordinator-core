package usage

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

type figure struct {
	Percent float64 `json:"percent"`
	Reset   int64   `json:"reset"`
}

type sessionHistory struct {
	Sessions map[string]map[string]figure `json:"sessions"`
	LastUS   int64                        `json:"last_us"`
}

func loadHistory(path string, now time.Time) (sessionHistory, error) {
	var h sessionHistory
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		h.Sessions = make(map[string]map[string]figure)
		return h, nil
	}
	if err != nil {
		return h, err
	}
	if err := json.Unmarshal(b, &h); err != nil {
		return h, fmt.Errorf("status line history: %w", err)
	}
	if h.Sessions == nil || h.LastUS <= 0 || time.UnixMicro(h.LastUS).After(now.Add(future)) {
		return h, fmt.Errorf("invalid session history in %s", path)
	}
	for id, windows := range h.Sessions {
		for name, last := range windows {
			if last.Reset <= now.Unix() {
				delete(windows, name)
			}
		}
		if len(windows) == 0 {
			delete(h.Sessions, id)
		}
	}
	return h, nil
}

// WriteStatusLine records changed windows from one Claude Code status line redraw.
// A session can repeat the figures of its last response indefinitely. Compare each
// window with that session's own last figure, never with the provider's maximum.
func (d Dir) WriteStatusLine(input []byte) error {
	var redraw struct {
		Session string `json:"session_id"`
		Limits  map[string]struct {
			Percent *float64 `json:"used_percentage"`
			Reset   int64    `json:"resets_at"`
		} `json:"rate_limits"`
	}
	if err := json.Unmarshal(input, &redraw); err != nil {
		return err
	}
	if len(redraw.Limits) == 0 {
		return nil
	}
	if redraw.Session == "" {
		return errors.New("status line: missing session_id")
	}

	// Serialize read-modify-rename across processes. The directory stays in place
	// when either file is replaced or the operator removes the published reading.
	lock, err := os.Open(d.Path)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	now := d.now()
	state := filepath.Join(d.Path, ".claude-seen.json")
	history, err := loadHistory(state, now)
	if err != nil {
		return err
	}
	seen := history.Sessions[redraw.Session]
	if seen == nil {
		seen = make(map[string]figure)
		history.Sessions[redraw.Session] = seen
	}

	changes := make(map[string]window)
	for minutes, field := range map[int]string{300: "five_hour", 10080: "seven_day"} {
		name := Windows[minutes]
		limit, ok := redraw.Limits[field]
		if !ok || limit.Reset <= now.Unix() {
			continue
		}
		if !validPercent(limit.Percent) {
			return fmt.Errorf("invalid %s used_percentage", field)
		}
		next := figure{*limit.Percent, limit.Reset}
		if seen[name] == next {
			continue
		}
		seen[name] = next
		changes[name] = window{UsedPercent: limit.Percent, ResetsAt: &limit.Reset, WindowMinutes: &minutes}
	}
	if len(changes) == 0 {
		return nil
	}
	// Keep measurements distinct at database precision even across a clear.
	history.LastUS = max(now.UnixMicro(), history.LastUS+1)
	out, err := d.mergeChanges(now, history.LastUS, changes)
	if err != nil {
		return err
	}
	if err := publish(filepath.Join(d.Path, "claude.json"), out, 0o640); err != nil {
		return err
	}
	return publish(state, history, 0o600)
}

// Keep the measurement time of each unchanged window. After a clear there
// is no previous file, so only the windows that changed come back.
func (d Dir) mergeChanges(now time.Time, at int64, changes map[string]window) (file, error) {
	previous, err := d.read("claude", now)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return file{}, err
	}
	version := 1
	out := file{SchemaVersion: &version, Tool: "claude", UpdatedAt: time.UnixMicro(at).Unix(),
		Windows: map[string]window{}, Unavailable: map[string]string{}}
	for _, r := range previous {
		w := window{UsedPercent: &r.UsedPercent, WindowMinutes: &r.Minutes, MeasuredAtUS: r.MeasuredAt.UnixMicro()}
		if !r.ResetsAt.IsZero() {
			reset := r.ResetsAt.Unix()
			w.ResetsAt = &reset
		}
		out.Windows[r.Window] = w
	}
	for name, w := range changes {
		w.MeasuredAtUS = at
		out.Windows[name] = w
	}
	for _, name := range Windows {
		if _, ok := out.Windows[name]; !ok {
			out.Unavailable[name] = "not reported"
		}
	}
	return out, nil
}

func publish(path string, data any, mode os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".usage-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := json.NewEncoder(f).Encode(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Chmod(f.Name(), mode); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
