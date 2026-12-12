package usage

import (
	"context"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/white07S/coordinator-core/internal/store"
	"github.com/white07S/coordinator-core/internal/store/storetest"
)

func exec(t *testing.T, s *store.Store, sql string) {
	t.Helper()
	if err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, sql)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func count(t *testing.T, s *store.Store) (n int) {
	t.Helper()
	if err := s.InTx(context.Background(), pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) error {
		return tx.QueryRow(ctx, `select count(*) from usage_readings`).Scan(&n)
	}); err != nil {
		t.Fatal(err)
	}
	return n
}

var now = time.Unix(1900000000, 0)

func dir(t *testing.T, files map[string]string) Dir {
	t.Helper()
	d := t.TempDir()
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(d, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return Dir{Path: d, Now: func() time.Time { return now }}
}

func read(t *testing.T, d Dir) []Reading {
	t.Helper()
	batch, err := d.Readings(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	rs := batch.Readings
	sort.Slice(rs, func(i, j int) bool { return rs[i].Provider+rs[i].Window < rs[j].Provider+rs[j].Window })
	return rs
}

// Contract version 1, as its writers write it: both providers, measured windows only.
func TestReadsContractV1(t *testing.T) {
	rs := read(t, dir(t, map[string]string{
		"claude.json": `{"schema_version":1,"tool":"claude","source":"claude.statusline","updated_at":1899999700,
			"windows":{"5h":{"used_percent":12.5,"resets_at":1900007200,"window_minutes":300},
			           "weekly":{"used_percent":40,"resets_at":1900400000,"window_minutes":10080}},"unavailable_windows":{}}`,
		"codex.json": `{"schema_version":1,"tool":"codex","plan":"pro","updated_at":1899999400,
			"windows":{"weekly":{"used_percent":62,"resets_at":1900050000,"window_minutes":10080}},
			"unavailable_windows":{"5h":"not_reported"}}`,
	}))
	want := []Reading{
		{Provider: "claude", Window: "5h", Minutes: 300, UsedPercent: 12.5, ResetsAt: time.Unix(1900007200, 0), MeasuredAt: time.Unix(1899999700, 0)},
		{Provider: "claude", Window: "weekly", Minutes: 10080, UsedPercent: 40, ResetsAt: time.Unix(1900400000, 0), MeasuredAt: time.Unix(1899999700, 0)},
		{Provider: "codex", Window: "weekly", Minutes: 10080, UsedPercent: 62, ResetsAt: time.Unix(1900050000, 0), MeasuredAt: time.Unix(1899999400, 0)},
	}
	if len(rs) != len(want) {
		t.Fatalf("got %+v", rs)
	}
	for i := range want {
		if rs[i] != want[i] {
			t.Errorf("reading %d: got %+v, want %+v", i, rs[i], want[i])
		}
	}
}

// Before contract version 1 a writer could file a window under another window's key: the length
// wins. Without a length only Claude's keys are names; a Codex key alone is left out.
func TestOldFilesAreNamedByLength(t *testing.T) {
	rs := read(t, dir(t, map[string]string{
		"codex.json":  `{"tool":"codex","updated_at":1899999400,"windows":{"5h":{"used_percent":12,"resets_at":1900050000,"window_minutes":10080}}}`,
		"claude.json": `{"tool":"claude","updated_at":1899999700,"windows":{"weekly":{"used_percent":40,"resets_at":1900007200}}}`,
	}))
	if len(rs) != 2 || rs[0].Window != "weekly" || rs[0].Minutes != 10080 || rs[1].Provider != "codex" || rs[1].Window != "weekly" || rs[1].UsedPercent != 12 {
		t.Fatalf("got %+v", rs)
	}
	for _, body := range []string{
		`{"tool":"codex","updated_at":1899999400,"windows":{"5h":{"used_percent":9,"window_minutes":null}}}`,
		`{"tool":"codex","updated_at":1899999400,"windows":{"5h":{"used_percent":9}}}`,
	} {
		if rs := read(t, dir(t, map[string]string{"codex.json": body})); len(rs) != 0 {
			t.Fatalf("a Codex key without a length was read: %+v", rs)
		}
	}
}

// In version 1 the key must name the length, and a window cannot be both measured and
// unavailable.
func TestV1KeyAndLengthMustAgree(t *testing.T) {
	for name, body := range map[string]string{
		"5h of a week": `{"schema_version":1,"tool":"codex","updated_at":1899999400,"windows":{"5h":{"used_percent":9,"window_minutes":10080}}}`,
		"no length":    `{"schema_version":1,"tool":"claude","updated_at":1899999400,"windows":{"weekly":{"used_percent":9}}}`,
		"both maps":    `{"schema_version":1,"tool":"codex","updated_at":1899999400,"windows":{"weekly":{"used_percent":9,"window_minutes":10080}},"unavailable_windows":{"weekly":"stale"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			if rs := read(t, dir(t, map[string]string{"codex.json": body, "claude.json": body})); len(rs) != 0 {
				t.Fatalf("got %+v", rs)
			}
		})
	}
}

// Anything doubtful is left out: unknown, never spare.
func TestDoubtfulReadingsAreLeftOut(t *testing.T) {
	for name, body := range map[string]string{
		"future":         `{"schema_version":1,"tool":"codex","updated_at":1900007199,"windows":{"weekly":{"used_percent":1,"window_minutes":10080}}}`,
		"wrong tool":     `{"schema_version":1,"tool":"claude","updated_at":1899999400,"windows":{"weekly":{"used_percent":1,"window_minutes":10080}}}`,
		"version 2":      `{"schema_version":2,"tool":"codex","updated_at":1899999400,"windows":{"weekly":{"used_percent":1,"window_minutes":10080}}}`,
		"no time":        `{"schema_version":1,"tool":"codex","windows":{"weekly":{"used_percent":1,"window_minutes":10080}}}`,
		"over 100":       `{"schema_version":1,"tool":"codex","updated_at":1899999400,"windows":{"weekly":{"used_percent":101,"window_minutes":10080}}}`,
		"negative":       `{"schema_version":1,"tool":"codex","updated_at":1899999400,"windows":{"weekly":{"used_percent":-1,"window_minutes":10080}}}`,
		"no percent":     `{"schema_version":1,"tool":"codex","updated_at":1899999400,"windows":{"weekly":{"window_minutes":10080}}}`,
		"null percent":   `{"schema_version":1,"tool":"codex","updated_at":1899999400,"windows":{"weekly":{"used_percent":null,"window_minutes":10080}}}`,
		"unknown length": `{"schema_version":1,"tool":"codex","updated_at":1899999400,"windows":{"1440m":{"used_percent":1,"window_minutes":1440}}}`,
		"reset passed":   `{"schema_version":1,"tool":"codex","updated_at":1899999400,"windows":{"weekly":{"used_percent":1,"resets_at":1899999999,"window_minutes":10080}}}`,
		"not json":       `{"tool":`,
	} {
		t.Run(name, func(t *testing.T) {
			if rs := read(t, dir(t, map[string]string{"codex.json": body})); len(rs) != 0 {
				t.Fatalf("got %+v", rs)
			}
		})
	}
}

// Two keys naming one window (an old file): the higher figure, never the lower, whichever key
// holds it and in whatever order the map is read.
func TestDuplicateWindowTakesTheHigher(t *testing.T) {
	for _, keys := range [][2]string{{"5h", "weekly"}, {"weekly", "5h"}} {
		d := dir(t, map[string]string{"codex.json": `{"tool":"codex","updated_at":1899999400,"windows":{
			"` + keys[0] + `":{"used_percent":70,"window_minutes":10080},"` + keys[1] + `":{"used_percent":20,"window_minutes":10080}}}`})
		for range 50 {
			if rs := read(t, d); len(rs) != 1 || rs[0].UsedPercent != 70 {
				t.Fatalf("got %+v", rs)
			}
		}
	}
}

// No file is no reading; a folder that cannot be read is an error (the gate then has nothing).
func TestMissingFilesAndFolder(t *testing.T) {
	d := dir(t, map[string]string{"claude.json": "{"})
	batch, err := d.Readings(t.Context())
	if err != nil || len(batch.Readings) != 0 || len(batch.Missing) != 1 || batch.Missing[0] != "codex" {
		t.Fatalf("only an absent file should clear readings: %+v, %v", batch, err)
	}
	if _, err := (Dir{Path: filepath.Join(t.TempDir(), "absent")}).Readings(context.Background()); err == nil {
		t.Fatal("a missing folder must be an error")
	}
}

type fixed []Reading

func (f fixed) Readings(context.Context) (Batch, error) { return Batch{Readings: f}, nil }

// The recorder keeps one row per measurement, with its time, and Latest gives each window's
// last one with its age.
func TestRecorderStoresNewMeasurementsOnce(t *testing.T) {
	s := storetest.OpenSchema(t, "test_usage")
	ctx := context.Background()
	exec(t, s, `delete from usage_readings`)
	t0 := time.Now().Add(-10 * time.Minute).Truncate(time.Second)
	first := fixed{
		{Provider: "codex", Window: "weekly", Minutes: 10080, UsedPercent: 40, ResetsAt: t0.Add(48 * time.Hour), MeasuredAt: t0},
		{Provider: "claude", Window: "5h", Minutes: 300, UsedPercent: 10, MeasuredAt: t0},
	}
	r := &Recorder{Store: s, Source: first}
	for range 3 { // the same file read again adds nothing
		if err := r.Record(ctx); err != nil {
			t.Fatal(err)
		}
	}
	later := t0.Add(5 * time.Minute)
	r.Source = fixed{
		{Provider: "codex", Window: "weekly", Minutes: 10080, UsedPercent: 45, MeasuredAt: later},
		{Provider: "claude", Window: "5h", Minutes: 300, UsedPercent: 99, MeasuredAt: t0.Add(-time.Minute)}, // older: ignored
	}
	if err := r.Record(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s); n != 3 {
		t.Fatalf("rows: %d", n)
	}
	var codex, claude map[string]Stored
	if err := s.InTx(ctx, pgx.ReadCommitted, func(ctx context.Context, tx pgx.Tx) (err error) {
		if codex, err = Latest(ctx, tx, "codex"); err != nil {
			return err
		}
		claude, err = Latest(ctx, tx, "claude")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	w := codex["weekly"]
	if w.UsedPercent != 45 || !w.MeasuredAt.Equal(later) || w.Age < 4*time.Minute || w.Age > 6*time.Minute || !w.ResetsAt.IsZero() {
		t.Fatalf("codex latest %+v", w)
	}
	if len(claude) != 1 || claude["5h"].UsedPercent != 10 || claude["5h"].Minutes != 300 {
		t.Fatalf("claude latest %+v", claude)
	}
}

// Readings older than Keep go.
func TestRecorderDropsOldReadings(t *testing.T) {
	s := storetest.OpenSchema(t, "test_usage")
	ctx := context.Background()
	exec(t, s, `delete from usage_readings`)
	exec(t, s, `insert into usage_readings (provider, window_name, window_minutes, used_percent, measured_at)
		values ('claude', 'weekly', 10080, 1, now() - interval '31 days'), ('claude', '5h', 300, 2, now() - interval '29 days')`)
	if err := (&Recorder{Store: s, Source: fixed{}}).Record(ctx); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s); n != 1 {
		t.Fatalf("rows: %d", n)
	}
}
