// Package store is the coordinator's Postgres: the connection pool, the transaction helper every
// use case runs in, and the schema's migrations. The rules it keeps are docs/DESIGN.md §5.
package store

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Store is a pool of connections to one database, reached through PgBouncer in transaction mode.
type Store struct {
	pool *pgxpool.Pool
	// retryFor bounds how long InTx keeps retrying one transaction: while a database's writer
	// moves (a failover), commits are refused for a while.
	retryFor time.Duration
	// attemptTimeout bounds one attempt (connect, statements, COMMIT).
	attemptTimeout time.Duration
	session        Session
}

// Session is what every transaction of a Store is told about who runs it (set per transaction:
// the pooler forbids session settings). The zero Session is the public schema, no deployment and
// no write scope.
type Session struct {
	// Schema holds the coordinator's tables; empty is public. A live server and the test suite
	// never share one (DESIGN §5).
	Schema string
	// Deployment names the running coordinator (e.g. "main"); each outbox row is stamped with it
	// and only its own rows are delivered (DESIGN §3).
	Deployment string
	// WriteScope is the JSON list of the repositories it may write to (DESIGN §3, write scope);
	// empty means no limit, which only tests use.
	WriteScope string
}

// WithSession returns a Store on the same pool whose transactions run as session.
func (s *Store) WithSession(session Session) *Store {
	c := *s
	c.session = session
	return &c
}

// Session is the store's session.
func (s *Store) Session() Session { return s.session }

func (ss Session) searchPath() string {
	if ss.Schema == "" || ss.Schema == "public" {
		return `"$user", public`
	}
	return pgx.Identifier{ss.Schema}.Sanitize() + ", public" // public: the extensions (pg_trgm)
}

// Open connects to the database at url (a postgres:// URL or key=value string).
func Open(ctx context.Context, url string) (*Store, error) {
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		return nil, fmt.Errorf("store: parse url: %w", err)
	}
	configureForPooler(cfg)
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("store: open pool: %w", err)
	}
	return &Store{pool: pool, retryFor: 90 * time.Second, attemptTimeout: 30 * time.Second}, nil
}

// configureForPooler makes pgx keep no state on a server connection beyond one transaction:
// PgBouncer in transaction mode hands each transaction to whichever server connection is free,
// so a named prepared statement or a cached description could be missing on the next one.
// Statements run as unnamed prepared statements (parse, bind and execute in one round).
func configureForPooler(cfg *pgxpool.Config) {
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeExec
	cfg.ConnConfig.StatementCacheCapacity = 0
	cfg.ConnConfig.DescriptionCacheCapacity = 0
}

// Close closes every connection of the pool.
func (s *Store) Close() { s.pool.Close() }
