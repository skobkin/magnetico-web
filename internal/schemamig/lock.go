package schemamig

import (
	"context"
	"fmt"
	"math/rand/v2"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/advisory"
)

// Lock connection parameters (plan §7).
const (
	lockPoll       = 250 * time.Millisecond
	releaseTimeout = 5 * time.Second
)

// lockReportAfter is when a waiting run names the lock's holder (a variable
// only so that the tests can shorten it).
var lockReportAfter = 5 * time.Second

// keepaliveParams make the server end a half-open lock session within about a
// minute (30 s idle + 3 × 10 s probes).
var keepaliveParams = map[string]string{
	"tcp_keepalives_idle":     "30",
	"tcp_keepalives_interval": "10",
	"tcp_keepalives_count":    "3",
}

// lockConn is the dedicated connection that holds the session advisory locks
// and runs every migration transaction. It is never a pooled connection: a
// pooled connection returned to its pool would keep its session, and its
// locks, alive for the next borrower.
type lockConn struct {
	conn *pgx.Conn
	own  bool    // opened here: closed by release
	held []int64 // session keys taken here: unlocked by release
	keep []int64 // keys a borrowed connection must still hold after release
}

// openLockConn connects with the keepalive parameters.
func openLockConn(ctx context.Context, dsn string) (*lockConn, error) {
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, err
	}
	for k, v := range keepaliveParams {
		if _, set := cfg.RuntimeParams[k]; !set {
			cfg.RuntimeParams[k] = v
		}
	}
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &lockConn{conn: conn, own: true}, nil
}

// borrowLockConn wraps a caller's connection (a legacy command's run-lock
// connection, which holds keep): release unlocks only what was taken here,
// never closes it, and checks that it still holds keep.
func borrowLockConn(conn *pgx.Conn, keep ...int64) *lockConn {
	return &lockConn{conn: conn, keep: keep}
}

// release runs on every exit path. Each key is unlocked under a fresh context
// (the caller's may be cancelled). An owned connection is then always closed,
// which ends the backend and releases every session lock even when an unlock
// failed or was never reached, so its unlock failures are harmless and not
// reported. A borrowed connection stays open with its caller: there a failed
// unlock, a key that was no longer held or a lost keep key is returned
// (ErrLockLost), and the caller must abort its operation.
func (l *lockConn) release() error {
	var lost []string
	for i := len(l.held) - 1; i >= 0; i-- {
		key := l.held[i]
		ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
		var ok bool
		err := l.conn.QueryRow(ctx, `SELECT pg_advisory_unlock($1)`, key).Scan(&ok)
		cancel()
		switch {
		case err != nil:
			lost = append(lost, "unlocking "+keyName(key)+" failed: "+describe(err))
		case !ok:
			lost = append(lost, keyName(key)+" was no longer held")
		}
	}
	l.held = nil
	if l.own {
		ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
		_ = l.conn.Close(ctx)
		cancel()
		return nil
	}
	if len(lost) == 0 { // a failed connection already answered for every key
		for _, key := range l.keep {
			ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
			owns, err := l.ownsKey(ctx, key)
			cancel()
			switch {
			case err != nil:
				lost = append(lost, "checking "+keyName(key)+" failed: "+describe(err))
			case !owns:
				lost = append(lost, "the run-lock connection no longer holds "+keyName(key))
			}
		}
	}
	if len(lost) == 0 {
		return nil
	}
	return &LockLostError{Details: lost}
}

func keyName(key int64) string {
	switch key {
	case runLockKey:
		return "MigrationRun"
	case schemaLockKey:
		return "SchemaMigrate"
	}
	return fmt.Sprintf("advisory key %d", key)
}

func (l *lockConn) tryLock(ctx context.Context, key int64) (bool, error) {
	var ok bool
	if err := l.conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&ok); err != nil {
		return false, err
	}
	if ok {
		l.held = append(l.held, key)
	}
	return ok, nil
}

// acquire polls pg_try_advisory_lock every 250 ms (jittered); there is no
// blocking pg_advisory_lock call to cancel. After 5 s it logs once which
// backend holds the key. wait bounds the total (0: until ctx ends).
func (l *lockConn) acquire(ctx context.Context, key int64, label string, wait time.Duration, log Logger) error {
	start := time.Now()
	reported := false
	for {
		ok, err := l.tryLock(ctx, key)
		if err != nil {
			return err
		}
		if ok {
			return nil
		}
		elapsed := time.Since(start)
		if !reported && elapsed >= lockReportAfter {
			reported = true
			log.Printf("%s: waiting for the schema migration lock (%s)", label, l.holder(ctx, key))
		}
		if wait > 0 && elapsed >= wait {
			return &LockWaitError{Label: label, Waited: wait.String(), Holder: l.holder(ctx, key)}
		}
		d := lockPoll/2 + rand.N(lockPoll) //nolint:gosec // G404: poll jitter, not a secret
		t := time.NewTimer(d)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

// holder describes the backend holding key in this database (advisory locks
// are per database): pid, application name and state, never query text.
func (l *lockConn) holder(ctx context.Context, key int64) string {
	var pid int32
	var app, state string
	err := l.conn.QueryRow(ctx, `SELECT a.pid, COALESCE(a.application_name, ''), COALESCE(a.state, '')
FROM pg_locks k JOIN pg_stat_activity a ON a.pid = k.pid
WHERE k.locktype = 'advisory' AND k.granted AND k.objsubid = 1
  AND k.database = (SELECT oid FROM pg_database WHERE datname = current_database())
  AND k.classid = ($1::bigint >> 32)::oid AND k.objid = ($1::bigint & 4294967295)::oid
LIMIT 1`, key).Scan(&pid, &app, &state)
	if err != nil {
		return "holder unknown"
	}
	if app == "" {
		app = "unnamed"
	}
	return fmt.Sprintf("held by pid %d, application %s, state %s", pid, app, state)
}

// ownsKey reports whether this connection's backend holds key.
func (l *lockConn) ownsKey(ctx context.Context, key int64) (bool, error) {
	var ok bool
	err := l.conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype = 'advisory'
AND pid = pg_backend_pid() AND granted AND objsubid = 1
AND classid = ($1::bigint >> 32)::oid AND objid = ($1::bigint & 4294967295)::oid)`, key).Scan(&ok)
	return ok, err
}

// runLockKey and schemaLockKey come from the one registry of keys.
const (
	runLockKey    = advisory.MigrationRun
	schemaLockKey = advisory.SchemaMigrate
)
