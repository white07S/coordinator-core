package runner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// GitHub's header is read; no header is no expiry; the token goes only in Authorization.
func TestTokenExpiry(t *testing.T) {
	header := "2031-03-15 08:00:00 UTC"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" || r.Header.Get("Authorization") != "Bearer gh-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if header != "" {
			w.Header().Set("github-authentication-token-expiration", header)
		}
		w.Write([]byte(`{"login":"w"}`))
	}))
	defer srv.Close()
	tok := func() (string, error) { return "gh-secret", nil }
	got, err := TokenExpiry(context.Background(), srv.Client(), srv.URL, tok)
	if err != nil || !got.Equal(time.Date(2031, 3, 15, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("%v %v", got, err)
	}
	header = ""
	if got, err := TokenExpiry(context.Background(), srv.Client(), srv.URL, tok); err != nil || !got.IsZero() {
		t.Fatalf("none: %v %v", got, err)
	}
	if _, err := TokenExpiry(context.Background(), srv.Client(), srv.URL, func() (string, error) { return "other", nil }); err == nil {
		t.Fatal("a refused token gave no error")
	}
}

// The runner asks at most every six hours and sends the answer once.
func TestAskExpiry(t *testing.T) {
	asked := 0
	exp := time.Date(2031, 3, 15, 8, 0, 0, 0, time.UTC)
	r := &Runner{WorkerTokenExpiry: func(context.Context) (time.Time, error) { asked++; return exp, nil }}
	r.askExpiry(context.Background())
	if asked != 1 || r.expiry == nil || r.expiry.Expires == nil || !r.expiry.Expires.Equal(exp) {
		t.Fatalf("%d %v", asked, r.expiry)
	}
	r.expiry = nil // sent
	r.askExpiry(context.Background())
	if asked != 1 || r.expiry != nil {
		t.Fatalf("asked again within six hours: %d", asked)
	}
	// A token without expiry is news too: it clears the one the coordinator holds.
	exp, r.expiryAt = time.Time{}, time.Time{}
	r.askExpiry(context.Background())
	if r.expiry == nil || r.expiry.Expires != nil {
		t.Fatalf("no expiry: %+v", r.expiry)
	}
}
