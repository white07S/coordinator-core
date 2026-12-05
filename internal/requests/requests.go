// Package requests owns idempotency for authenticated commands.
package requests

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/jackc/pgx/v5"
	"strings"
)

var (
	ErrRequestReused = errors.New("request id already used for another call")
	ErrBadRequest    = errors.New("bad request")
)

// Once runs fn at most once per request id (DESIGN §2): a retry finds the stored result and
// returns it into out without running fn. The insert is plain, so of two concurrent attempts the
// second fails on the key; the store runs it again and it finds the first one's result.
func Once[T any](ctx context.Context, tx pgx.Tx, requestID, agent, method, args string, out *T, fn func() error) error {
	requestID = strings.ToLower(requestID)
	if requestID == "" {
		return fmt.Errorf("%w: a request_id (a uuid) is required", ErrBadRequest)
	}
	// Calls with one request id run one after the other: a concurrent repeat waits here, then
	// finds the first one's result instead of deciding again against changed state. A transaction
	// lock: the pooler allows it.
	if _, err := tx.Exec(ctx, `select pg_advisory_xact_lock(hashtextextended('request:' || $1, 0))`, requestID); err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(args))
	argsHash := hex.EncodeToString(sum[:])
	var storedAgent, storedMethod, storedArgs string
	var result []byte
	err := tx.QueryRow(ctx, `select agent, method, args_hash, result from requests where request_id = $1::uuid`, requestID).
		Scan(&storedAgent, &storedMethod, &storedArgs, &result)
	switch {
	case err == nil:
		if storedAgent != agent || storedMethod != method || storedArgs != argsHash {
			return ErrRequestReused
		}
		return json.Unmarshal(result, out)
	case !errors.Is(err, pgx.ErrNoRows):
		var pgErr interface{ SQLState() string }
		if errors.As(err, &pgErr) && pgErr.SQLState() == "22P02" {
			return fmt.Errorf("%w: the request_id must be a uuid", ErrBadRequest)
		}
		return err
	}
	if err := fn(); err != nil {
		return err
	}
	b, err := json.Marshal(out)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `insert into requests (request_id, agent, method, args_hash, result) values ($1::uuid, $2, $3, $4, $5)`,
		requestID, agent, method, argsHash, string(b))
	return err
}
