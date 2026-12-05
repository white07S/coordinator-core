package github

import (
	"container/list"
	"context"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// limits keeps the client inside GitHub's rate limits (docs/DESIGN.md §4):
//   - writes at least `spacing` apart (content-creation limits; "serialise writes");
//   - after a secondary limit (403/429 naming it, or Retry-After), every write pauses until the
//     time given, at least `minPause`;
//   - when the primary limit is spent (x-ratelimit-remaining: 0), calls wait for its reset.
//
// Durations are measured on this process's clock; nothing here is stored.
type limits struct {
	mu        sync.Mutex
	spacing   time.Duration
	minPause  time.Duration
	nextWrite time.Time
	paused    time.Time // writes wait until then
	spentTill time.Time // all calls wait until then
}

func newLimits(spacing, minPause time.Duration) *limits {
	return &limits{spacing: spacing, minPause: minPause}
}

func (l *limits) pausedUntil() time.Time {
	l.mu.Lock()
	defer l.mu.Unlock()
	return later(l.paused, l.spentTill)
}

// wait blocks until a call may go out. The deadlines are checked again after every sleep, since a
// pause may have been observed meanwhile by another call, and a write's slot is reserved only at
// the moment it is admitted.
func (l *limits) wait(ctx context.Context, write bool) error {
	for {
		l.mu.Lock()
		now := time.Now()
		until := l.spentTill
		if write {
			until = later(until, l.paused, l.nextWrite)
		}
		if !until.After(now) {
			if write {
				l.nextWrite = now.Add(l.spacing)
			}
			l.mu.Unlock()
			return nil
		}
		l.mu.Unlock()
		t := time.NewTimer(until.Sub(now))
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
	}
}

// observe reads the rate-limit headers of a reply (msg is GitHub's message on an error).
func (l *limits) observe(resp *http.Response, msg string) {
	h := resp.Header
	spent := h.Get("X-RateLimit-Remaining") == "0"
	if spent {
		if reset, err := strconv.ParseInt(h.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			l.mu.Lock()
			l.spentTill = later(l.spentTill, time.Unix(reset, 0))
			l.mu.Unlock()
		}
	}
	if isRateLimit(resp, msg) && (!spent || h.Get("Retry-After") != "") {
		l.pause(retryAfter(h)) // a secondary limit (or a Retry-After): pause every write
	}
}

// pause stops writes until `until`, or for minPause if that is later or unknown.
func (l *limits) pause(until time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.paused = later(l.paused, until, time.Now().Add(l.minPause))
}

func retryAfter(h http.Header) time.Time {
	if s, err := strconv.Atoi(h.Get("Retry-After")); err == nil {
		return time.Now().Add(time.Duration(s) * time.Second)
	}
	return time.Time{}
}

// isRateLimit says whether a 403/429 is a rate limit (primary or secondary) rather than a refusal.
func isRateLimit(resp *http.Response, msg string) bool {
	if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusTooManyRequests {
		return false
	}
	return resp.StatusCode == http.StatusTooManyRequests || resp.Header.Get("X-RateLimit-Remaining") == "0" ||
		resp.Header.Get("Retry-After") != "" || strings.Contains(strings.ToLower(msg), "rate limit")
}

func later(ts ...time.Time) time.Time {
	var m time.Time
	for _, t := range ts {
		if t.After(m) {
			m = t
		}
	}
	return m
}

// etagCache bounds cached representations by least recent use. Moving since URLs must not
// evict frequently reused pages merely because those pages were inserted first.
type etagCache struct {
	mu      sync.Mutex
	entries map[string]*list.Element
	order   *list.List
}

const etagCacheSize = 1000

type etagEntry struct {
	etag string
	body []byte
	link string
}
type cachedURL struct {
	url   string
	entry etagEntry
}

func newETagCache() *etagCache {
	return &etagCache{entries: map[string]*list.Element{}, order: list.New()}
}
func (c *etagCache) etag(url string) (string, bool) { e, ok := c.body(url); return e.etag, ok }
func (c *etagCache) body(url string) (etagEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[url]
	if !ok {
		return etagEntry{}, false
	}
	c.order.MoveToBack(e)
	return e.Value.(cachedURL).entry, true
}
func (c *etagCache) put(url, etag string, body []byte, link string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	value := cachedURL{url, etagEntry{etag, body, link}}
	if e, ok := c.entries[url]; ok {
		e.Value = value
		c.order.MoveToBack(e)
		return
	}
	c.entries[url] = c.order.PushBack(value)
	if c.order.Len() > etagCacheSize {
		oldest := c.order.Front()
		delete(c.entries, oldest.Value.(cachedURL).url)
		c.order.Remove(oldest)
	}
}
