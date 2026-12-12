// Package usage reads the providers' plan usage and keeps it with its time (DESIGN §8).
//
// The readings come from outside the coordinator: the owner's user writes them on the runner's machine
// (the deployment's status line and timers) into one folder, in the file contract of
// docs/DESIGN.md §8. Source is the boundary (DESIGN "Extension points"); Dir is the one
// implementation. A window that is not reported, malformed, measured in the future or past its
// reset is left out: unknown, never spare.
package usage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"time"
)

// Providers are the tools whose plan usage counts (the store's providers table).
var Providers = []string{"claude", "codex"}

// Windows names the standard windows by their length in minutes.
var Windows = map[int]string{300: "5h", 10080: "weekly"}

// Reading is one window's used share, as the provider reported it at MeasuredAt.
type Reading struct {
	Provider    string
	Window      string // "5h" or "weekly"
	Minutes     int
	UsedPercent float64
	ResetsAt    time.Time // zero when not reported
	MeasuredAt  time.Time
}

// Batch distinguishes a missing provider file from a failed read or a partial report.
type Batch struct {
	Readings []Reading
	Missing  []string
}

// Source gives the latest readings of every provider it has, each with its measurement time.
type Source interface {
	Readings(ctx context.Context) (Batch, error)
}

// Dir reads <Path>/<provider>.json.
type Dir struct {
	Path string
	Log  *slog.Logger
	Now  func() time.Time // tests
}

func (d Dir) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

// future is how far ahead of this machine's clock a measurement may claim to be.
const future = 5 * time.Minute

type file struct {
	SchemaVersion *int              `json:"schema_version"`
	Tool          string            `json:"tool"`
	UpdatedAt     int64             `json:"updated_at"`
	Windows       map[string]window `json:"windows"`
	Unavailable   map[string]string `json:"unavailable_windows"`
}

type window struct {
	UsedPercent   *float64 `json:"used_percent"`
	ResetsAt      *int64   `json:"resets_at"`
	WindowMinutes *int     `json:"window_minutes"`
	MeasuredAtUS  int64    `json:"measured_at_us,omitempty"`
}

// Readings reads each provider's file; a missing file is no reading, a bad one is logged and
// gives no reading. Only a folder that cannot be read at all is an error.
func (d Dir) Readings(ctx context.Context) (Batch, error) {
	if _, err := os.Stat(d.Path); err != nil {
		return Batch{}, fmt.Errorf("usage: %w", err)
	}
	now := d.now()
	var out Batch
	for _, p := range Providers {
		rs, err := d.read(p, now)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				out.Missing = append(out.Missing, p)
			} else {
				d.log().Warn("usage: reading ignored", "provider", p, "err", err)
			}
			continue
		}
		out.Readings = append(out.Readings, rs...)
	}
	return out, nil
}

func (d Dir) read(provider string, now time.Time) ([]Reading, error) {
	b, err := os.ReadFile(filepath.Join(d.Path, provider+".json"))
	if err != nil {
		return nil, err
	}
	var f file
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, err
	}
	switch {
	case f.SchemaVersion != nil && *f.SchemaVersion != 1:
		return nil, fmt.Errorf("schema_version %d is not 1", *f.SchemaVersion)
	case f.Tool != provider:
		return nil, fmt.Errorf("tool %q in %s.json", f.Tool, provider)
	case f.UpdatedAt <= 0:
		return nil, errors.New("no updated_at")
	}
	measured := time.Unix(f.UpdatedAt, 0)
	if measured.After(now.Add(future)) {
		return nil, fmt.Errorf("updated_at %s is in the future", measured.UTC())
	}
	byName := map[string]Reading{}
	for key, w := range f.Windows {
		name, minutes, ok := windowName(f.SchemaVersion != nil, provider, key, w.WindowMinutes)
		if _, unavailable := f.Unavailable[key]; !ok || unavailable {
			d.log().Warn("usage: window ignored: its name and length do not agree", "provider", provider, "key", key)
			continue
		}
		if !validPercent(w.UsedPercent) {
			d.log().Warn("usage: window without a valid percentage ignored", "provider", provider, "window", name)
			continue
		}
		r := Reading{Provider: provider, Window: name, Minutes: minutes, UsedPercent: *w.UsedPercent, MeasuredAt: measured}
		if w.MeasuredAtUS != 0 {
			r.MeasuredAt = time.UnixMicro(w.MeasuredAtUS)
			if w.MeasuredAtUS < 0 || r.MeasuredAt.Unix() > f.UpdatedAt || r.MeasuredAt.After(now.Add(future)) {
				d.log().Warn("usage: invalid measurement time", "provider", provider, "window", name)
				continue
			}
		}
		if w.ResetsAt != nil && *w.ResetsAt > 0 {
			r.ResetsAt = time.Unix(*w.ResetsAt, 0)
			if !r.ResetsAt.After(now) {
				continue // the window has reset since: the figure no longer holds
			}
		}
		if prev, dup := byName[name]; dup && prev.UsedPercent >= r.UsedPercent {
			continue // two keys for one window: the higher figure, never the lower
		}
		byName[name] = r
	}
	out := make([]Reading, 0, len(byName))
	for _, r := range byName {
		out = append(out, r)
	}
	return out, nil
}

func validPercent(p *float64) bool {
	return p != nil && !math.IsNaN(*p) && *p >= 0 && *p <= 100
}

// windowName names a window by its length (the contract, docs/DESIGN.md §8):
//   - version 1: the length is required, and the key must be its name;
//   - before version 1, the length decides when given: a writer may have chosen its keys by
//     position rather than by name. Without a length, only Claude's keys are names (Claude
//     Code reports five_hour and seven_day by name); a Codex key alone says nothing, so that
//     window is left out.
func windowName(v1 bool, provider, key string, length *int) (string, int, bool) {
	if length != nil {
		name, ok := Windows[*length]
		return name, *length, ok && (!v1 || key == name)
	}
	if v1 || provider != "claude" {
		return "", 0, false
	}
	for m, n := range Windows {
		if n == key {
			return n, m, true
		}
	}
	return "", 0, false
}

func (d Dir) log() *slog.Logger {
	if d.Log != nil {
		return d.Log
	}
	return slog.Default()
}
