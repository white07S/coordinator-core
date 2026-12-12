package usage

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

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
	check(0, 60, drop, high)

	at = now.Add(2 * time.Hour)
	redraw("a", 0, 50, at.Add(time.Hour).Unix()) // same percentage, new window
	redraw("b", 90, 60, reset)                   // expired
	check(0, 60, at, high)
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
	// All baselines must survive concurrent writes. Replaying every session
	// must leave the winning measurement untouched.
	first := read(t, d)
	for i := range 12 {
		redraw(i)
	}
	if rs := read(t, d); len(first) != 1 || len(rs) != 1 || first[0] != rs[0] {
		t.Fatalf("idle redraw changed %+v to %+v", first, rs)
	}
}
