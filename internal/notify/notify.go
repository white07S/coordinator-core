// Package notify sends the coordinator's notices through a notifier (DESIGN §8).
// Notifier is the boundary (DESIGN "Extension points"); Alertmanager the one implementation: one
// POST of a JSON list to Alertmanager's API on this machine, naming a route; the same service and
// incident is one incident.
package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Notice is one incident's state. Until is when it is over: ahead while it lasts (it is posted
// again before then), the present time to end it now.
type Notice struct {
	Incident string // e.g. budget-claude; with the service, what makes it one incident
	Route    string // a route of the notifier, e.g. ops
	Severity string // info, warning or critical
	Title    string
	Body     string
	Until    time.Time
}

// Notifier delivers notices.
type Notifier interface {
	Notify(ctx context.Context, n Notice) error
}

// Alertmanager posts to the notifier's /api/v2/alerts.
type Alertmanager struct {
	URL     string // e.g. http://127.0.0.1:9093/api/v2/alerts
	Service string // the label `service`
	Client  *http.Client
}

type alert struct {
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	EndsAt      time.Time         `json:"endsAt"`
}

// Notify posts the notice. A notifier that is down loses it: the caller posts again
// on its next round while the incident lasts.
func (a Alertmanager) Notify(ctx context.Context, n Notice) error {
	body, err := json.Marshal([]alert{{
		Labels:      map[string]string{"service": a.Service, "route": n.Route, "severity": n.Severity, "incident": n.Incident},
		Annotations: map[string]string{"title": n.Title, "body": n.Body},
		EndsAt:      n.Until.UTC(),
	}})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := a.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("notice %s: %w", n.Incident, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("notice %s: %s", n.Incident, resp.Status)
	}
	return nil
}

// Incidents keeps a part's incidents current, round by round: each firing one is posted again
// with Until = now + Hold (the notifier announces it once, and again only on its own rhythm), and
// one that stops firing is ended. Kept in memory: after a restart an incident no longer posted
// ends by itself at its Until.
type Incidents struct {
	Notifier Notifier
	Hold     time.Duration // default 15 minutes; longer than the part's round
	firing   map[string]Notice
	stale    []retry // replaced label sets whose end could not be posted yet
}

// retry is an end to post again; given up after three tries (the alert ends by its Until).
type retry struct {
	n     Notice
	tries int
}

// Round posts the incidents firing now and ends those that were and are not. A notice that could
// not be ended is tried again next round.
func (s *Incidents) Round(ctx context.Context, now time.Time, firing []Notice) error {
	hold := s.Hold
	if hold <= 0 {
		hold = 15 * time.Minute
	}
	if s.firing == nil {
		s.firing = map[string]Notice{}
	}
	var errs []error
	var again []retry // ends of replaced alerts that failed before
	for _, r := range s.stale {
		if err := s.Notifier.Notify(ctx, r.n); err != nil {
			errs = append(errs, err)
			if r.tries+1 < 3 {
				again = append(again, retry{r.n, r.tries + 1})
			}
		}
	}
	s.stale = again
	current := map[string]bool{}
	for _, n := range firing {
		current[n.Incident] = true
		// The notifier knows an alert by all its labels: a new severity or route is another
		// alert, so the one before is ended first (and kept to retry if that fails).
		if old, ok := s.firing[n.Incident]; ok && (old.Severity != n.Severity || old.Route != n.Route) {
			old.Until = now
			if err := s.Notifier.Notify(ctx, old); err != nil {
				errs = append(errs, err)
				s.stale = append(s.stale, retry{n: old})
			}
		}
		n.Until = now.Add(hold)
		if err := s.Notifier.Notify(ctx, n); err != nil {
			errs = append(errs, err)
		}
		s.firing[n.Incident] = n
	}
	for id, n := range s.firing {
		if current[id] {
			continue
		}
		n.Until = now
		if err := s.Notifier.Notify(ctx, n); err != nil {
			errs = append(errs, err)
			continue
		}
		delete(s.firing, id)
	}
	return errors.Join(errs...)
}
