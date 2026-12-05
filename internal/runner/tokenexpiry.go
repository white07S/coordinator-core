package runner

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// TokenExpiry asks GitHub when the token expires: GitHub names it in the header
// github-authentication-token-expiration of any answer to a classic or fine-grained token with an
// expiry. Zero time: the token has none. The token is sent only in the Authorization header.
func TokenExpiry(ctx context.Context, client *http.Client, apiURL string, token func() (string, error)) (time.Time, error) {
	tok, err := token()
	if err != nil {
		return time.Time{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(apiURL, "/")+"/user", nil)
	if err != nil {
		return time.Time{}, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return time.Time{}, err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return time.Time{}, fmt.Errorf("GitHub /user: %s", resp.Status)
	}
	v := strings.TrimSpace(resp.Header.Get("github-authentication-token-expiration"))
	if v == "" {
		return time.Time{}, nil
	}
	for _, layout := range []string{"2006-01-02 15:04:05 MST", "2006-01-02 15:04:05 -0700"} {
		if t, err := time.Parse(layout, v); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("GitHub /user: an expiry %q not understood", v)
}
