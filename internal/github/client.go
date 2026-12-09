// Package github is every call the coordinator makes to GitHub (REST and GraphQL), with the rate
// limits respected and each write's outcome classified. It decides nothing: writes reach it only
// through the outbox (docs/DESIGN.md §3).
package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// APIVersion is pinned: unversioned calls get the oldest version and deprecation headers.
const APIVersion = "2026-03-10"

// Client talks to one GitHub API with one token.
type Client struct {
	http    *http.Client
	token   string
	restURL string // https://api.github.com
	gqlURL  string // https://api.github.com/graphql
	limits  *limits
	etags   *etagCache
	// worker is the workers' account: label edits it made are not read as anyone's edit.
	worker string
}

// Options are the knobs tests turn; zero values give production behaviour.
type Options struct {
	BaseURL      string        // default https://api.github.com
	WriteSpacing time.Duration // default 1 s between writes (serialise writes)
	MinPause     time.Duration // default 60 s: the least pause after a secondary limit
	Timeout      time.Duration // default 30 s per call; below the outbox row's lease
	Worker       string        // the workers' account: its label edits are left out of LastLabelEdit and LastLabelChange
}

// New returns a client. The token is used only in the Authorization header.
func New(token string, o Options) *Client {
	if o.BaseURL == "" {
		o.BaseURL = "https://api.github.com"
	}
	if o.WriteSpacing == 0 {
		o.WriteSpacing = time.Second
	}
	if o.MinPause == 0 {
		o.MinPause = time.Minute
	}
	if o.Timeout == 0 {
		o.Timeout = 30 * time.Second
	}
	base := strings.TrimRight(o.BaseURL, "/")
	return &Client{
		http:    &http.Client{Timeout: o.Timeout},
		token:   token,
		restURL: base,
		gqlURL:  base + "/graphql",
		limits:  newLimits(o.WriteSpacing, o.MinPause),
		etags:   newETagCache(),
		worker:  o.Worker,
	}
}

// PausedUntil is the time before which no write should be attempted (a secondary limit, or the
// primary limit spent). The outbox waits for it before it takes a row, not while holding one.
func (c *Client) PausedUntil() time.Time { return c.limits.pausedUntil() }

// Outcome classifies a failed call.
type Outcome int

const (
	// Refused: GitHub answered and did not apply it (a 4xx that is not a rate limit). Definite.
	Refused Outcome = iota + 1
	// RateLimited: GitHub refused it for a rate limit before applying it. Try again later.
	RateLimited
	// Unknown: it may or may not have been applied (timeout, connection lost after sending, 5xx).
	Unknown
)

// Error is a failed call.
type Error struct {
	Outcome     Outcome
	GraphQLType string // set only when every GraphQL error has this type
	Status      int    // HTTP status, 0 when no answer came
	Message     string // GitHub's message, or the transport error
}

func (e *Error) Error() string {
	return fmt.Sprintf("github: %s (status %d): %s", e.Outcome, e.Status, e.Message)
}

func (o Outcome) String() string {
	switch o {
	case Refused:
		return "refused"
	case RateLimited:
		return "rate limited"
	case Unknown:
		return "outcome unknown"
	}
	return "outcome?"
}

// NotSentError is returned when the before-write hook refused: nothing was sent.
type NotSentError struct{ Err error }

func (e *NotSentError) Error() string { return "github: not sent: " + e.Err.Error() }
func (e *NotSentError) Unwrap() error { return e.Err }

type beforeWriteKey struct{}

// WithBeforeWrite returns a context whose writes call hook immediately before each one is sent
// (after any rate-limit wait); if hook fails, that write and the calls after it are not sent.
func WithBeforeWrite(ctx context.Context, hook func(context.Context) error) context.Context {
	return context.WithValue(ctx, beforeWriteKey{}, hook)
}

// IsOutcome says whether err is a github *Error with that outcome.
func IsOutcome(err error, o Outcome) bool {
	var e *Error
	return errors.As(err, &e) && e.Outcome == o
}

// response is what a call returns: the body, and GitHub's clock at the reply (the Date header),
// which is what field writes record as written_at (DESIGN §1).
type response struct {
	status int
	body   []byte
	date   time.Time
	header http.Header
}

// do performs one REST or GraphQL call. Reads are conditional on a cached ETag; a 304 returns the
// cached body. Writes wait for the spacing and for any pause.
func (c *Client) do(ctx context.Context, method, url string, payload any, write bool) (*response, error) {
	if err := c.limits.wait(ctx, write); err != nil {
		return nil, err
	}
	if write {
		// The caller's last word before a write leaves: the outbox renews its row lease and
		// checks leadership here, after every wait (DESIGN §3).
		if hook, ok := ctx.Value(beforeWriteKey{}).(func(context.Context) error); ok {
			if err := hook(ctx); err != nil {
				return nil, &NotSentError{Err: err}
			}
		}
	}
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", APIVersion)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	cacheable := method == http.MethodGet
	if cacheable {
		if etag, ok := c.etags.etag(url); ok {
			req.Header.Set("If-None-Match", etag)
		}
	}
	client := c.http
	if method == http.MethodGet && issueReadPath.MatchString(req.URL.Path) {
		// A transferred issue redirects to a different identity. Do not cache or mirror
		// that destination under the requested repository; leave other calls unchanged.
		local := *c.http
		local.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
		client = &local
	}
	resp, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil && !write {
			return nil, ctx.Err()
		}
		// No answer. A write may have arrived: unknown. A read is simply retried.
		return nil, &Error{Outcome: Unknown, Message: err.Error()}
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, &Error{Outcome: Unknown, Status: resp.StatusCode, Message: "reading the reply: " + err.Error()}
	}
	r := &response{status: resp.StatusCode, body: b, header: resp.Header}
	if d, err := http.ParseTime(resp.Header.Get("Date")); err == nil {
		r.date = d
	}
	msg := ""
	if resp.StatusCode >= 300 {
		msg = githubMessage(b)
	}
	c.limits.observe(resp, msg)
	if cacheable && resp.StatusCode == http.StatusNotModified {
		if cached, ok := c.etags.body(url); ok {
			r.status, r.body = http.StatusOK, cached.body
			// A 304 need not repeat representation headers, including pagination links.
			if _, supplied := r.header["Link"]; !supplied {
				r.header.Set("Link", cached.link)
			}
			return r, nil
		}
	}
	if err := classify(resp, msg); err != nil {
		return r, err
	}
	if cacheable && resp.Header.Get("ETag") != "" {
		c.etags.put(url, resp.Header.Get("ETag"), b, resp.Header.Get("Link"))
	}
	return r, nil
}

// classify turns a non-2xx reply into an *Error (and records a rate-limit pause).
func classify(resp *http.Response, msg string) error {
	if resp.StatusCode < 300 {
		return nil
	}
	switch {
	case isRateLimit(resp, msg):
		return &Error{Outcome: RateLimited, Status: resp.StatusCode, Message: msg}
	case resp.StatusCode >= 500:
		return &Error{Outcome: Unknown, Status: resp.StatusCode, Message: msg}
	default:
		return &Error{Outcome: Refused, Status: resp.StatusCode, Message: msg}
	}
}

func githubMessage(body []byte) string {
	var m struct {
		Message string `json:"message"`
		Errors  []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(body, &m) == nil {
		parts := []string{m.Message}
		for _, e := range m.Errors {
			parts = append(parts, e.Message)
		}
		return strings.TrimSpace(strings.Join(parts, " "))
	}
	return strings.TrimSpace(string(body))
}

// definiteGraphQLError says whether a GraphQL error is a refusal: the request was rejected before
// anything was applied (not found, forbidden, invalid, or a schema validation error, which GitHub
// reports with an extensions code and no type).
func definiteGraphQLError(typ string, ext map[string]any) bool {
	switch typ {
	case "NOT_FOUND", "FORBIDDEN", "INSUFFICIENT_SCOPES", "UNPROCESSABLE", "BAD_REQUEST":
		return true
	}
	return typ == "" && ext["code"] != nil
}

// rest calls the REST API and decodes the reply into out (when out is not nil).
func (c *Client) rest(ctx context.Context, method, path string, payload, out any) (*response, error) {
	write := method != http.MethodGet
	r, err := c.do(ctx, method, c.restURL+path, payload, write)
	if err != nil {
		return r, err
	}
	if out != nil && len(r.body) > 0 {
		if err := json.Unmarshal(r.body, out); err != nil {
			return r, fmt.Errorf("github: decode %s %s: %w", method, path, err)
		}
	}
	return r, nil
}

// graphql calls the GraphQL API. GraphQL reports most failures with HTTP 200 and an errors list,
// so those are classified here too.
func (c *Client) graphql(ctx context.Context, name, query string, vars map[string]any, write bool, out any) (*response, error) {
	payload := map[string]any{"query": query, "variables": vars, "operationName": name}
	r, err := c.do(ctx, http.MethodPost, c.gqlURL, payload, write)
	if err != nil {
		return r, err
	}
	var env struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Type       string         `json:"type"`
			Message    string         `json:"message"`
			Extensions map[string]any `json:"extensions"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(r.body, &env); err != nil {
		return r, fmt.Errorf("github: decode graphql %s: %w", name, err)
	}
	if len(env.Errors) > 0 {
		msgs := make([]string, 0, len(env.Errors))
		outcome := Refused
		errorType := env.Errors[0].Type
		for _, e := range env.Errors {
			if e.Type != errorType {
				errorType = ""
			}
			msgs = append(msgs, e.Message)
			switch {
			case e.Type == "RATE_LIMITED" || e.Type == "RATE_LIMIT":
				outcome = max(outcome, RateLimited)
			case definiteGraphQLError(e.Type, e.Extensions):
			default:
				// An error GitHub does not say is a refusal (an internal or execution error):
				// a mutation may have been applied.
				outcome = Unknown
			}
		}
		if outcome == RateLimited {
			c.limits.pause(time.Time{})
		}
		return r, &Error{Outcome: outcome, GraphQLType: errorType, Status: r.status, Message: strings.Join(msgs, "; ")}
	}
	if out != nil {
		if err := json.Unmarshal(env.Data, out); err != nil {
			return r, fmt.Errorf("github: decode graphql %s data: %w", name, err)
		}
	}
	return r, nil
}

// IsGone identifies an object that cannot be read because it was removed or transferred.
func IsGone(err error) bool {
	var api *Error
	return errors.As(err, &api) && (api.Status == http.StatusMovedPermanently || api.Status == http.StatusNotFound || api.Status == http.StatusGone || api.GraphQLType == "NOT_FOUND")
}
