// Package faultproxy sits between pgx and the pooler in tests and injects the failures DESIGN §5
// must survive: a connection lost just before or just after COMMIT reaches the server, a COMMIT
// answer withheld, connections refused or never answered.
package faultproxy

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"net/url"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Proxy reads the frontend protocol (client → server) to find COMMIT; the backend side is copied
// as bytes. Connections through it must use sslmode=disable so that the protocol is readable.
type Proxy struct {
	t        testing.TB
	ln       net.Listener
	upstream string

	RefuseUntil atomic.Int64 // unix nanos: until then, accepted connections are closed at once
	// CutAfterCommit: the next COMMIT is forwarded to the server, its answer is withheld, and the
	// connection is closed after the server had time to commit (an unknown outcome that did
	// commit). CutBeforeCommit: the next COMMIT is dropped and the connection closed (an unknown
	// outcome that did not commit).
	CutAfterCommit  atomic.Bool
	CutBeforeCommit atomic.Bool
	// StallAfterCommit: the next COMMIT is forwarded and the server's answer withheld, but the
	// connection stays open (the client gives up on its own deadline).
	StallAfterCommit atomic.Bool
	// Blackhole: connections are accepted and never answered.
	Blackhole atomic.Bool
	Cuts      atomic.Int32
	// CommitSeen: the server answered a withheld COMMIT with "COMMIT": it did commit.
	CommitSeen atomic.Bool

	wg sync.WaitGroup
}

// New starts a proxy to upstream (host:port), closed with the test.
func New(t testing.TB, upstream string) *Proxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &Proxy{t: t, ln: ln, upstream: upstream}
	p.wg.Add(1)
	go p.serve()
	t.Cleanup(func() { ln.Close(); p.wg.Wait() })
	return p
}

// Addr is the proxy's host:port.
func (p *Proxy) Addr() string { return p.ln.Addr().String() }

// URL rewrites a postgres:// URL to go through the proxy, with sslmode=disable.
func (p *Proxy) URL(t testing.TB, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	u.Host = p.Addr()
	q := u.Query()
	q.Set("sslmode", "disable")
	u.RawQuery = q.Encode()
	return u.String()
}

// Upstream is the host:port of a postgres:// URL.
func Upstream(t testing.TB, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Host
}

func (p *Proxy) serve() {
	defer p.wg.Done()
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		if time.Now().UnixNano() < p.RefuseUntil.Load() {
			c.Close()
			continue
		}
		if p.Blackhole.Load() {
			p.wg.Add(1)
			go func() { defer p.wg.Done(); _, _ = io.Copy(io.Discard, c); c.Close() }()
			continue
		}
		p.wg.Add(1)
		go p.handle(c)
	}
}

func (p *Proxy) handle(client net.Conn) {
	defer p.wg.Done()
	defer client.Close()
	server, err := net.Dial("tcp", p.upstream)
	if err != nil {
		return
	}
	defer server.Close()

	var withhold atomic.Bool // stop passing the server's answers to the client
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The server side closed (or failed): close the client side too, as a real network
		// path would. pgx's cancel request waits for exactly this.
		defer client.Close()
		buf := make([]byte, 32<<10)
		var withheld []byte
		for {
			n, err := server.Read(buf)
			if n > 0 && withhold.Load() {
				withheld = append(withheld, buf[:n]...)
				// CommandComplete ('C') with the tag "COMMIT": the server committed.
				if bytes.Contains(withheld, []byte("C\x00\x00\x00\x0bCOMMIT\x00")) {
					p.CommitSeen.Store(true)
				}
			}
			if n > 0 && !withhold.Load() {
				if _, werr := client.Write(buf[:n]); werr != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()

	// The startup message has no type byte: a length, then the rest.
	if err := copyStartup(client, server); err != nil {
		return
	}
	commitPending := false // a COMMIT sent with the extended protocol runs at the next Sync
	for {
		typ, msg, err := readMessage(client)
		if err != nil {
			return
		}
		isCommit := (typ == 'Q' && isCommitSQL(msg)) || (typ == 'P' && isCommitSQL(parseQuery(msg)))
		if typ == 'P' && isCommit {
			commitPending = true
		}
		runsCommit := (typ == 'Q' && isCommit) || (typ == 'S' && commitPending)
		if runsCommit && p.CutBeforeCommit.CompareAndSwap(true, false) {
			p.Cuts.Add(1)
			return // the server never sees it; closing aborts the transaction
		}
		if runsCommit && p.CutAfterCommit.CompareAndSwap(true, false) {
			withhold.Store(true)
			if _, err := server.Write(frame(typ, msg)); err != nil {
				return
			}
			// Wait for the server's answer (withheld from the client), then cut.
			for deadline := time.Now().Add(5 * time.Second); !p.CommitSeen.Load() && time.Now().Before(deadline); {
				time.Sleep(10 * time.Millisecond)
			}
			p.Cuts.Add(1)
			return
		}
		if runsCommit && p.StallAfterCommit.CompareAndSwap(true, false) {
			withhold.Store(true)
		}
		if typ == 'S' {
			commitPending = false
		}
		if _, err := server.Write(frame(typ, msg)); err != nil {
			return
		}
		if typ == 'X' {
			return // Terminate: closing both sides ends the copier too
		}
	}
}

func copyStartup(client, server net.Conn) error {
	var l [4]byte
	if _, err := io.ReadFull(client, l[:]); err != nil {
		return err
	}
	rest := make([]byte, binary.BigEndian.Uint32(l[:])-4)
	if _, err := io.ReadFull(client, rest); err != nil {
		return err
	}
	_, err := server.Write(append(l[:], rest...))
	return err
}

func readMessage(r io.Reader) (byte, []byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	body := make([]byte, binary.BigEndian.Uint32(h[1:])-4)
	_, err := io.ReadFull(r, body)
	return h[0], body, err
}

func frame(typ byte, body []byte) []byte {
	out := make([]byte, 5, 5+len(body))
	out[0] = typ
	binary.BigEndian.PutUint32(out[1:], uint32(len(body)+4))
	return append(out, body...)
}

// isCommitSQL: the statement is COMMIT (not, say, BEGIN … READ COMMITTED).
func isCommitSQL(q []byte) bool {
	q = bytes.TrimSpace(bytes.TrimRight(q, "\x00"))
	return bytes.EqualFold(q, []byte("commit")) || bytes.EqualFold(q, []byte("commit;"))
}

// parseQuery returns the query text of a Parse message: a statement name and the query, each
// ending in a zero byte.
func parseQuery(msg []byte) []byte {
	_, rest, _ := bytes.Cut(msg, []byte{0})
	q, _, _ := bytes.Cut(rest, []byte{0})
	return q
}
