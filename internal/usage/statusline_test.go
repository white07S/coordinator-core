package usage

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestStatusLineRefreshesPublishedFigures(t *testing.T) {
	d := dir(t, nil)
	at := now
	d.Now = func() time.Time { return at }
	input := []byte(`{"session_id":"a","rate_limits":{
		"five_hour":{"used_percentage":40,"resets_at":1900007200},
		"seven_day":{"used_percentage":20,"resets_at":1900400000}}}`)
	for minute := 0; minute <= 30; minute++ {
		at = now.Add(time.Duration(minute) * time.Minute)
		if err := d.WriteStatusLine(input); err != nil {
			t.Fatal(err)
		}
	}
	rs := read(t, d)
	if len(rs) != 2 || !rs[0].MeasuredAt.Equal(at) || !rs[1].MeasuredAt.Equal(at) {
		t.Fatalf("want both windows measured at %v, got %+v", at, rs)
	}

	if err := os.Remove(filepath.Join(d.Path, "claude.json")); err != nil {
		t.Fatal(err)
	}
	if err := d.WriteStatusLine(input); err != nil {
		t.Fatal(err)
	}
	if rs := read(t, d); len(rs) != 0 {
		t.Fatalf("redraw restored cleared windows: %+v", rs)
	}
}

func TestStatusLineLatestChangePerWindow(t *testing.T) {
	d := dir(t, nil)
	at := now
	d.Now = func() time.Time { return at }
	redraw := func(session string, short, week int, reset int64) {
		t.Helper()
		input := fmt.Sprintf(`{"session_id":%q,"rate_limits":{
			"five_hour":{"used_percentage":%d,"resets_at":%d},
			"seven_day":{"used_percentage":%d,"resets_at":1900400000}}}`, session, short, reset, week)
		if err := d.WriteStatusLine([]byte(input)); err != nil {
			t.Fatal(err)
		}
	}
	check := func(short, week float64, measuredShort, measuredWeek time.Time) {
		t.Helper()
		rs := read(t, d)
		if len(rs) != 2 || rs[0].Window != "5h" || rs[0].UsedPercent != short || !rs[0].MeasuredAt.Equal(measuredShort) ||
			rs[1].Window != "weekly" || rs[1].UsedPercent != week || !rs[1].MeasuredAt.Equal(measuredWeek) {
			t.Fatalf("unexpected windows: %+v", rs)
		}
	}

	reset := now.Add(time.Hour).Unix()
	redraw("a", 30, 50, reset)
	at = now.Add(time.Minute)
	redraw("b", 90, 60, reset)
	high := at
	at = at.Add(time.Minute)
	redraw("a", 30, 50, reset)
	check(90, 60, high, high)

	redraw("a", 0, 50, reset) // only the short window changed
	drop := at
	at = at.Add(time.Minute)
	redraw("b", 90, 60, reset)
	check(0, 60, drop, at) // only the weekly figure still matches

	at = at.Add(time.Minute)
	redraw("b", 0, 60, now.Add(2*time.Hour).Unix())
	revised := at
	at = at.Add(time.Minute)
	redraw("a", 0, 50, reset) // same short percentage, older reset time
	check(0, 60, revised, revised)

	at = now.Add(2 * time.Hour)
	redraw("a", 0, 50, at.Add(time.Hour).Unix()) // same percentage, new window
	newWindow := at
	at = at.Add(time.Minute)
	redraw("b", 0, 60, now.Add(2*time.Hour).Unix()) // expired short window
	check(0, 60, newWindow, at)
}

func TestStatusLineConcurrentSessions(t *testing.T) {
	d := dir(t, nil)
	redraw := func(i int) {
		input := fmt.Sprintf(`{"session_id":"s%d","rate_limits":{"five_hour":{"used_percentage":%d,"resets_at":1900007200}}}`, i, i)
		if err := d.WriteStatusLine([]byte(input)); err != nil {
			t.Error(err)
		}
	}
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Go(func() { redraw(i) })
	}
	wg.Wait()
	// All baselines must survive concurrent writes. Only the winning
	// session can refresh its measurement.
	first := read(t, d)
	if len(first) != 1 {
		t.Fatalf("expected one winning figure, got %+v", first)
	}
	for i := range 12 {
		if float64(i) != first[0].UsedPercent {
			redraw(i)
		}
	}
	if rs := read(t, d); len(rs) != 1 || first[0] != rs[0] {
		t.Fatalf("idle redraw changed %+v to %+v", first, rs)
	}
}
