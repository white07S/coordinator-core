package notify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// One POST of a JSON list, in Alertmanager's API: labels service, route, severity,
// incident; annotations title and body; endsAt.
func TestAlertmanagerPostsTheContract(t *testing.T) {
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/v2/alerts" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("%s %s %s", r.Method, r.URL.Path, r.Header.Get("Content-Type"))
		}
		b, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(b, &got); err != nil {
			t.Error(err)
		}
	}))
	defer srv.Close()
	until := time.Date(2026, 11, 26, 13, 0, 0, 0, time.FixedZone("EST", -5*3600))
	a := Alertmanager{URL: srv.URL + "/api/v2/alerts", Service: "coordinator"}
	if err := a.Notify(context.Background(), Notice{Incident: "budget-codex", Route: "daily", Severity: "warning",
		Title: "t", Body: "b", Until: until}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("%+v", got)
	}
	want := `{"annotations":{"body":"b","title":"t"},"endsAt":"2026-11-26T18:00:00Z","labels":{"incident":"budget-codex","route":"daily","service":"coordinator","severity":"warning"}}`
	if b, _ := json.Marshal(got[0]); string(b) != want {
		t.Fatalf("got  %s\nwant %s", b, want)
	}
}

func TestAlertmanagerRefusalIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "no", http.StatusBadRequest)
	}))
	defer srv.Close()
	if err := (Alertmanager{URL: srv.URL}).Notify(context.Background(), Notice{Incident: "x"}); err == nil {
		t.Fatal("a 400 was taken as delivered")
	}
}

type fake struct {
	sent []Notice
	fail bool
}

func (f *fake) Notify(_ context.Context, n Notice) error {
	if f.fail {
		return errors.New("down")
	}
	f.sent = append(f.sent, n)
	return nil
}

// Firing incidents are posted every round with Until ahead; one that stops is ended once, and
// again next round if the notifier was down.
func TestIncidentsRound(t *testing.T) {
	f := &fake{}
	s := &Incidents{Notifier: f, Hold: 10 * time.Minute}
	ctx, now := context.Background(), time.Now()
	a, b := Notice{Incident: "a"}, Notice{Incident: "b"}
	if err := s.Round(ctx, now, []Notice{a, b}); err != nil || len(f.sent) != 2 || !f.sent[0].Until.Equal(now.Add(10*time.Minute)) {
		t.Fatalf("%v %+v", err, f.sent)
	}
	f.sent = nil
	if err := s.Round(ctx, now, []Notice{a}); err != nil || len(f.sent) != 2 {
		t.Fatalf("%v %+v", err, f.sent)
	}
	for _, n := range f.sent {
		if n.Incident == "b" && !n.Until.Equal(now) {
			t.Fatalf("b not ended: %+v", n)
		}
	}
	f.sent, f.fail = nil, true
	if err := s.Round(ctx, now, nil); err == nil {
		t.Fatal("a failed post must be reported")
	}
	f.fail = false
	if err := s.Round(ctx, now, nil); err != nil || len(f.sent) != 1 || f.sent[0].Incident != "a" || !f.sent[0].Until.Equal(now) {
		t.Fatalf("a not ended on the retry: %v %+v", err, f.sent)
	}
	f.sent = nil
	if err := s.Round(ctx, now, nil); err != nil || len(f.sent) != 0 {
		t.Fatalf("ended twice: %+v", f.sent)
	}
}

// A new severity is a new alert: the old label set is ended (and retried if that fails).
func TestIncidentsSeverityChange(t *testing.T) {
	f := &fake{}
	s := &Incidents{Notifier: f}
	ctx, now := context.Background(), time.Now()
	if err := s.Round(ctx, now, []Notice{{Incident: "a", Severity: "warning"}}); err != nil {
		t.Fatal(err)
	}
	f.sent = nil
	if err := s.Round(ctx, now, []Notice{{Incident: "a", Severity: "critical"}}); err != nil || len(f.sent) != 2 ||
		f.sent[0].Severity != "warning" || !f.sent[0].Until.Equal(now) || f.sent[1].Severity != "critical" {
		t.Fatalf("%v %+v", err, f.sent)
	}
	f.sent, f.fail = nil, true
	if err := s.Round(ctx, now, []Notice{{Incident: "a", Severity: "warning"}}); err == nil {
		t.Fatal("a failed end must be reported")
	}
	f.fail = false
	if err := s.Round(ctx, now, []Notice{{Incident: "a", Severity: "warning"}}); err != nil || len(f.sent) != 2 ||
		f.sent[0].Severity != "critical" || !f.sent[0].Until.Equal(now) {
		t.Fatalf("the critical's end was not retried: %v %+v", err, f.sent)
	}
}

// A replaced alert's end that keeps failing is given up after three tries (it ends by its Until).
func TestIncidentsGiveUpAfterThreeTries(t *testing.T) {
	f := &fake{}
	s := &Incidents{Notifier: f}
	ctx, now := context.Background(), time.Now()
	_ = s.Round(ctx, now, []Notice{{Incident: "a", Severity: "warning"}})
	f.fail = true
	for range 5 {
		_ = s.Round(ctx, now, []Notice{{Incident: "a", Severity: "critical"}})
	}
	if len(s.stale) != 0 {
		t.Fatalf("still retrying: %+v", s.stale)
	}
}
