// Package mcpserver is how agents reach the coordinator: an MCP server over streamable HTTP, each
// agent with its own bearer token. Tools are thin: they name the
// agent from its token and call the packages that decide.
package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/white07S/coordinator-core/internal/store"
)

// Handler returns the MCP endpoint. Every request must carry `Authorization: Bearer <token>` of
// an enabled agent; every call is logged with that agent.
//
// The server is stateless (no MCP session to lose): a restart of the coordinator does not break
// its clients, and every call stands on its own (request ids and fencing tokens carry what must
// survive, DESIGN §2).
//
// tools registers further tool sets (ClaimTools, …), each from the package that decides.
// listen is the address the server listens on (server.listen): requests must name it in their
// Host, and an Origin, if any, must be it. Its port may be empty (tests): any port.
func Handler(s *store.Store, log *slog.Logger, version, listen string, tools ...func(*mcp.Server)) http.Handler {
	srv := mcp.NewServer(&mcp.Implementation{Name: "coordinator", Version: version}, nil)
	srv.AddReceivingMiddleware(logCalls(log))
	addSessionTools(srv, s)
	for _, add := range tools {
		add(srv)
	}

	h := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, Logger: log})
	verify := func(ctx context.Context, token string, _ *http.Request) (*auth.TokenInfo, error) {
		agent, err := agentForToken(ctx, s, token)
		if errors.Is(err, errUnknownToken) {
			return nil, fmt.Errorf("%w: %v", auth.ErrInvalidToken, err)
		}
		if err != nil {
			// A database failure: the client gets a 500 and may try again. The cause is logged
			// here (the error is the store's, never the token or its hash).
			log.Error("mcp: could not check a token", "err", err)
			return nil, errors.New("the coordinator could not check the token")
		}
		return &auth.TokenInfo{UserID: agent}, nil
	}
	authed := auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})(h)
	// Outside in: log what is refused; refuse a non-local Host (DNS rebinding), a foreign Origin
	// and cross-origin browser requests before any token is looked up; then the token; then MCP.
	_, port, _ := net.SplitHostPort(listen)
	return logRefusals(log, http.NewCrossOriginProtection().Handler(localOnly(port, authed)))
}

// localOnly refuses a request that does not come from this machine's own clients:
//   - its Host must be a loopback name (127.0.0.1, localhost, ::1) with the listen port (when one
//     is set): any other Host is a browser led here by DNS rebinding;
//   - an Origin, if sent, must be the request's own origin (http and the same Host): a
//     command-line client (Claude Code, Codex) sends none; a page of another origin, even another
//     loopback name or port, sends its own;
//   - Sec-Fetch-Site, if sent, must be same-origin or none: a browser marks a cross-site request
//     so even when it sends no Origin (an image or a no-cors GET).
//
// All on any method, GET included (the cross-origin protection after this covers only unsafe
// methods), and before the token, which would cost a database query per request.
func localOnly(port string, next http.Handler) http.Handler {
	return LocalOnly(port, next)
}

// LocalOnly is localOnly for the whole server (cmd/coordinator wraps every path with it: /healthz,
// not only /mcp).
func LocalOnly(port string, next http.Handler) http.Handler {
	return HostsOnly(port, nil, next)
}

// HostsOnly is LocalOnly that also lets in the names in hosts (the status page behind the front
// door: its public hostname, which HAProxy passes on unchanged). A named host matches on its
// name alone, with any port or none, and its Origin may be https as well as http.
func HostsOnly(port string, hosts []string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		named := isNamed(r.Host, hosts)
		if !named && !isLocal(r.Host, port) {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !strings.EqualFold(origin, "http://"+r.Host) &&
			!(named && strings.EqualFold(origin, "https://"+r.Host)) {
			http.Error(w, "forbidden origin", http.StatusForbidden)
			return
		}
		switch r.Header.Get("Sec-Fetch-Site") {
		case "", "same-origin", "none":
		default:
			http.Error(w, "forbidden cross-site request", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// isNamed: hostport's host is one of hosts (case does not matter).
func isNamed(hostport string, hosts []string) bool {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		host = hostport
	}
	for _, h := range hosts {
		if h != "" && strings.EqualFold(host, h) {
			return true
		}
	}
	return false
}

// isLocal: hostport names a loopback host, with port if port is set. (The listen port is never
// 80: config refuses it, so a Host without a port is never ours.)
func isLocal(hostport, port string) bool {
	host, p, err := net.SplitHostPort(hostport)
	if err != nil {
		host, p = hostport, ""
	}
	switch strings.Trim(host, "[]") {
	case "127.0.0.1", "localhost", "::1":
	default:
		return false
	}
	return port == "" || p == port
}

// logRefusals logs every request the server refuses or fails at the HTTP level (401, 403, 5xx):
// those never reach the MCP layer, so logCalls cannot see them. It logs the status and the
// remote address, never the Authorization header.
func logRefusals(log *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		reason := ""
		switch {
		case rec.status == http.StatusUnauthorized && r.Header.Get("Authorization") == "":
			reason = "no bearer token"
		case rec.status == http.StatusUnauthorized:
			reason = "unknown, replaced or disabled token"
		case rec.status == http.StatusForbidden:
			reason = "forbidden host or origin"
		case rec.status >= 500:
			reason = "server error"
		case rec.status >= 400:
			reason = http.StatusText(rec.status)
		default:
			return
		}
		log.Warn("mcp: request refused", "status", rec.status, "reason", reason, "method", r.Method,
			"remote", r.RemoteAddr, "user_agent", r.UserAgent(), "ms", time.Since(start).Milliseconds())
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (r *statusRecorder) WriteHeader(code int) { r.status = code; r.ResponseWriter.WriteHeader(code) }

// Flush keeps streaming responses streaming through the recorder.
func (r *statusRecorder) Flush() {
	if f, ok := r.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// agentOf is the agent a request was authenticated as.
func agentOf(req mcp.Request) string {
	if ex := req.GetExtra(); ex != nil && ex.TokenInfo != nil {
		return ex.TokenInfo.UserID
	}
	return ""
}

// toolErrorText is the start of a failed tool's text, for the log.
func toolErrorText(r *mcp.CallToolResult) string {
	for _, c := range r.Content {
		if t, ok := c.(*mcp.TextContent); ok {
			return t.Text[:min(len(t.Text), 200)]
		}
	}
	return "(no text)"
}

// logCalls logs every MCP call with the agent, the method (and tool), its duration and outcome.
func logCalls(log *slog.Logger) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			start := time.Now()
			res, err := next(ctx, method, req)
			attrs := []any{"agent", agentOf(req), "method", method, "ms", time.Since(start).Milliseconds()}
			if p, ok := req.GetParams().(*mcp.CallToolParamsRaw); ok {
				attrs = append(attrs, "tool", p.Name)
			}
			level := slog.LevelInfo
			if strings.HasPrefix(method, "notifications/") {
				level = slog.LevelDebug // the client's notifications are not calls
			}
			if r, ok := res.(*mcp.CallToolResult); ok && r.IsError {
				level = slog.LevelWarn
				attrs = append(attrs, "tool_error", toolErrorText(r))
			}
			if err != nil {
				log.Warn("mcp call failed", append(attrs, "err", err)...)
			} else {
				log.Log(ctx, level, "mcp call", attrs...)
			}
			return res, err
		}
	}
}
