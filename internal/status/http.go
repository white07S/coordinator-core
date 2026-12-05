package status

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"
)

// Handler is everything the status listener answers: GET /api/status, and GET of the built page
// in page ("/" is its index.html; its assets beside it); with a theme, also GET /theme.css, its
// CSS, linked from index.html after the page's own, and its attributes on <html>. Nothing else:
// no MCP, no runner API, no directory listing, no other method. A nil page serves none (the API
// still answers).
func Handler(read func(*http.Request) (Snapshot, error), page fs.FS, theme *Theme, log *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		switch {
		case r.URL.Path == "/api/status":
			snap, err := read(r)
			if err != nil {
				log.Warn("status: reading the snapshot", "err", err)
				http.Error(w, "the store could not be read", http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Cache-Control", "no-store")
			_ = json.NewEncoder(w).Encode(snap)
		case r.URL.Path == "/theme.css" && theme != nil:
			w.Header().Set("Content-Type", "text/css; charset=utf-8")
			w.Header().Set("Cache-Control", "no-cache")
			_, _ = w.Write(theme.CSS)
		default:
			servePage(w, r, page, theme)
		}
	})
}

// Theme is a deployment's look for the page (config server.status_theme): CSS loaded after the
// page's own, and data-* attributes on <html>.
type Theme struct {
	CSS        []byte
	Attributes map[string]string
}

// CheckTheme says whether the page's index.html can take the theme (it has <html> and </head>),
// so that a deployment learns it at start rather than from a broken page.
func CheckTheme(page fs.FS, t *Theme) error {
	index, err := fs.ReadFile(page, "index.html")
	if err != nil {
		return err
	}
	_, err = themed(index, t)
	return err
}

// themed is index.html with the theme: its attributes on <html> and its stylesheet last in <head>.
func themed(index []byte, t *Theme) ([]byte, error) {
	s := string(index)
	open := strings.Index(s, "<html")
	end := strings.Index(s, "</head>")
	if open < 0 || end < 0 {
		return nil, errors.New("status: index.html has no <html> or </head>")
	}
	var attrs strings.Builder
	for _, name := range slices.Sorted(maps.Keys(t.Attributes)) {
		fmt.Fprintf(&attrs, " %s=\"%s\"", name, html.EscapeString(t.Attributes[name]))
	}
	at := open + len("<html")
	s = s[:end] + "<link rel=\"stylesheet\" href=\"/theme.css\">\n" + s[end:]
	return []byte(s[:at] + attrs.String() + s[at:]), nil
}

// servePage serves one regular file of the built page; "/" is index.html.
func servePage(w http.ResponseWriter, r *http.Request, page fs.FS, theme *Theme) {
	name := strings.TrimPrefix(path.Clean(r.URL.Path), "/")
	if name == "" {
		name = "index.html"
	}
	if page == nil || strings.HasPrefix(name, "api/") || !fs.ValidPath(name) {
		http.NotFound(w, r)
		return
	}
	info, err := fs.Stat(page, name)
	if err != nil || !info.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	if name == "index.html" {
		w.Header().Set("Cache-Control", "no-cache")
		if theme != nil {
			index, err := fs.ReadFile(page, name)
			if err == nil {
				index, err = themed(index, theme)
			}
			if err != nil {
				http.Error(w, "the page could not be read", http.StatusInternalServerError)
				return
			}
			// No Last-Modified: the file's time says nothing of the theme, which changes with
			// the configuration, so a revalidation always gets the page as served now.
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			http.ServeContent(w, r, name, time.Time{}, bytes.NewReader(index))
			return
		}
	} else if strings.HasPrefix(name, "assets/") {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable") // Vite names them by content
	}
	http.ServeFileFS(w, r, page, name)
}
