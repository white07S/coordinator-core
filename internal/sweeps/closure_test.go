package sweeps

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/white07S/coordinator-core/internal/github"
	"github.com/white07S/coordinator-core/internal/github/fake"
)

func TestClosedBlockerEditsDoNotRepeatUnblock(t *testing.T) {
	for _, watched := range []bool{true, false} {
		name := "unwatched"
		if watched {
			name = "watched"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			repo := e.repos[1]
			if !watched {
				repo = github.Repo(e.name + "/outside")
				e.f.AddRepo(string(repo))
			}
			a := e.add(e.repos[0], validBody, "blocked")
			b := e.add(repo, validBody)
			closed := time.Now().Add(-time.Hour)
			e.edit(b, func(is *fake.Issue) { is.State = "closed"; is.ClosedAt = &closed })
			e.link(a, b)
			e.poll()
			e.poll()
			e.sweep()
			e.count(2, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)

			// B gets a comment after the sweep; A still has its pre-delivery blocked label.
			// Two polls also let a broken observation reset settle, so it cannot hide a bad cause.
			e.edit(b, func(is *fake.Issue) {
				is.UpdatedAt = time.Now()
				is.Comments = append(is.Comments, fake.Comment{ID: 900, Body: "Thanks", CreatedAt: is.UpdatedAt, UpdatedAt: is.UpdatedAt})
			})
			e.poll()
			e.poll()
			e.sweep()
			e.count(2, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
			e.drain()
			got := e.f.Issue(a.repo, a.number)
			if slices.Contains(got.Labels, "blocked") || len(got.Comments) != 1 {
				t.Fatalf("first closure: %+v", got)
			}

			// A later blocker must not cause B's old closure to be announced again.
			c := e.add(repo, validBody)
			e.link(a, b, c)
			e.edit(a, func(is *fake.Issue) { is.Labels = append(is.Labels, "blocked"); is.UpdatedAt = time.Now() })
			e.edit(b, func(is *fake.Issue) { is.Title = "Edited after closing"; is.UpdatedAt = time.Now() })
			e.poll()
			e.sweep()
			e.drain()
			if !slices.Contains(e.f.Issue(a.repo, a.number).Labels, "blocked") {
				t.Fatal("open C did not keep A blocked")
			}
			e.edit(c, func(is *fake.Issue) { at := time.Now(); is.State = "closed"; is.ClosedAt = &at; is.UpdatedAt = at })
			e.poll()
			e.poll()
			e.sweep()
			e.drain()
			got = e.f.Issue(a.repo, a.number)
			if slices.Contains(got.Labels, "blocked") || len(got.Comments) != 2 || !strings.HasPrefix(got.Comments[1].Body, "Unblocked by "+c.String()+"\n") {
				t.Fatalf("later closure repeated B or missed C: %+v", got)
			}
		})
	}
}

func TestClosedBlockerEditsPreserveClosureObservation(t *testing.T) {
	for _, watched := range []bool{true, false} {
		name := "unwatched"
		if watched {
			name = "watched"
		}
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			repo := e.repos[1] // Read A's links before B's watched issue stream.
			if !watched {
				repo = github.Repo(e.name + "/outside")
				e.f.AddRepo(string(repo))
			}
			a := e.add(e.repos[0], validBody, "blocked")
			b := e.add(repo, validBody)
			e.link(a, b)
			e.edit(b, func(is *fake.Issue) { at := time.Now(); is.State = "closed"; is.ClosedAt = &at; is.UpdatedAt = at })
			e.poll()
			e.sweep()
			e.count(0, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
			for range 3 {
				e.edit(b, func(is *fake.Issue) { is.Title += " edit"; is.UpdatedAt = time.Now() })
				e.poll()
				e.sweep()
				// Every new read is after the original closure observation despite B's edits.
				e.count(2, `select count(*) from outbox where order_key like $1 || '/%'`, e.name)
			}
			e.drain()
			if got := e.f.Issue(a.repo, a.number); slices.Contains(got.Labels, "blocked") || len(got.Comments) != 1 {
				t.Fatalf("edited closure starved: %+v", got)
			}
		})
	}
}
