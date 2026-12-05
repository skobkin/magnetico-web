package persistence

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/codec"
)

// searchPool is a pool as the web service builds it, with every connection
// calibrated (#57); tune changes its configuration first. It is connected on
// return, so a later search's statements do not include the calibration.
func searchPool(t *testing.T, dsn string, tune func(*pgxpool.Config)) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.AfterConnect = CalibrateSearchWalk
	if tune != nil {
		tune(cfg)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := pool.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	return pool
}

// calibrated is what an idle connection of pool has learnt.
func calibrated(t *testing.T, pool *pgxpool.Pool) (string, bool) {
	t.Helper()
	conn, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	message, ok := conn.Conn().PgConn().CustomData()[walkTimeoutMessage].(string)
	return message, ok
}

const (
	germanTimeout     = "storniere Anfrage wegen Zeitüberschreitung der Anfrage"
	germanUserRequest = "storniere Anfrage wegen Benutzeraufforderung"
)

// german words the two cancellations as a server with German messages does.
var german = strings.NewReplacer(
	"canceling statement due to statement timeout", germanTimeout,
	"canceling statement due to user request", germanUserRequest,
).Replace

// translated rewrites the message of every error the server sends, so that
// translated messages are tested on a server that has no such locale.
func translated(translate func(string) string) func(*pgxpool.Config) {
	return func(cfg *pgxpool.Config) {
		dial := cfg.ConnConfig.DialFunc
		cfg.ConnConfig.TLSConfig, cfg.ConnConfig.Fallbacks = nil, nil
		cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
			c, err := dial(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &translatingConn{Conn: c, translate: translate}, nil
		}
	}
}

// translatingConn reads the server's messages one at a time and rewrites the
// error responses.
type translatingConn struct {
	net.Conn
	translate func(string) string
	pending   []byte
}

func (c *translatingConn) Read(p []byte) (int, error) {
	if len(c.pending) == 0 {
		header := make([]byte, 5) // type and length, which counts itself
		if _, err := io.ReadFull(c.Conn, header); err != nil {
			return 0, err
		}
		body := make([]byte, binary.BigEndian.Uint32(header[1:])-4)
		if _, err := io.ReadFull(c.Conn, body); err != nil {
			return 0, err
		}
		c.pending = append(header, body...)
		if header[0] == 'E' {
			var e pgproto3.ErrorResponse
			if err := e.Decode(body); err != nil {
				return 0, err
			}
			e.Message = c.translate(e.Message)
			var err error
			if c.pending, err = e.Encode(nil); err != nil {
				return 0, err
			}
		}
	}
	n := copy(p, c.pending)
	c.pending = c.pending[n:]
	return n, nil
}

// plainRole creates a role that can log in and nothing else.
func plainRole(t *testing.T, dsn string) string {
	t.Helper()
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	role := fmt.Sprintf("plain_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE ROLE "+role+" LOGIN"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(ctx, "DROP OWNED BY "+role+"; DROP ROLE "+role); err != nil {
			t.Errorf("drop the role: %v", err)
		}
		_ = admin.Close(ctx)
	})
	return role
}

// The message comes from the server itself, so it is right in any language, and
// learning it needs no privilege. The connection is left as it was found.
func TestCalibrateSearchWalk(t *testing.T) {
	e := newReaderEnv(t)
	role := plainRole(t, e.dsn)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cfg, err := pgx.ParseConfig(e.dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.User = role
	conn, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	if err := CalibrateSearchWalk(ctx, conn); err != nil {
		t.Fatal(err)
	}
	got, _ := conn.PgConn().CustomData()[walkTimeoutMessage].(string)

	var timeout string
	if err := conn.QueryRow(ctx, "SHOW statement_timeout").Scan(&timeout); err != nil {
		t.Fatal(err)
	}
	if status := conn.PgConn().TxStatus(); status != 'I' || timeout != "0" {
		t.Errorf("after calibration: transaction status %q, statement_timeout %q, want idle and 0", status, timeout)
	}
	if _, err := conn.Exec(ctx, "SET statement_timeout = 1"); err != nil {
		t.Fatal(err)
	}
	_, err = conn.Exec(ctx, "SELECT pg_sleep(1)")
	var pe *pgconn.PgError
	if !errors.As(err, &pe) || got != pe.Message {
		t.Errorf("calibrated %q, the server says %v", got, err)
	}
}

// A translated server's timeout is recognised by its own words.
func TestSearchFallsBackWithTranslatedMessages(t *testing.T) {
	e := newReaderEnv(t)
	e.seed(t, "needle", 1, 1, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	tracer := &releaseOnRollback{sqlRecorder: &sqlRecorder{}}
	pool := searchPool(t, e.dsn, func(cfg *pgxpool.Config) {
		translated(german)(cfg)
		cfg.ConnConfig.Tracer = tracer
	})
	if message, _ := calibrated(t, pool); message != germanTimeout {
		t.Fatalf("calibrated %q, want %q", message, germanTimeout)
	}
	tracer.reset()
	tracer.release = lockTorrents(t, e.dsn) // the walk waits until its timeout

	page, err := NewReader(pool, codec.DefaultLimits()).SearchTorrents(ctx,
		SearchSpec{Terms: []string{"needle"}, Sort: SortDiscovered, Desc: true, Limit: 5})
	if err != nil || len(page.Items) != 1 {
		t.Fatalf("%d items, %v", len(page.Items), err)
	}
	if sqls, _ := tracer.payload(); len(sqls) != 2 || !strings.Contains(sqls[1], "+ 0 DESC") {
		t.Errorf("data statements = %q, want the walk and its fallback", sqls)
	}
}

// releaseOnRollback records statements and releases a lock once the walk is
// being rolled back, so that only the walk waits for it.
type releaseOnRollback struct {
	*sqlRecorder
	release func()
}

func (r *releaseOnRollback) TraceQueryStart(ctx context.Context, c *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if isSavepointRollback(q.SQL) && r.release != nil {
		r.release()
	}
	return r.sqlRecorder.TraceQueryStart(ctx, c, q)
}

// A connection that did not learn the message cannot tell a cut-off walk from a
// cancellation, so its searches run once instead of walking under a budget.
func TestSearchRunsOnceOnAnUncalibratedConnection(t *testing.T) {
	var probes atomic.Int32
	tests := []struct {
		name string
		pool func(t *testing.T, e *readerEnv, rec *sqlRecorder) *pgxpool.Pool
	}{
		{"no hook", func(t *testing.T, e *readerEnv, rec *sqlRecorder) *pgxpool.Pool {
			return searchPool(t, e.dsn, func(cfg *pgxpool.Config) {
				cfg.AfterConnect, cfg.ConnConfig.Tracer = nil, rec
			})
		}},
		// As when someone else cancels one of the probes.
		{"the probes disagree", func(t *testing.T, e *readerEnv, rec *sqlRecorder) *pgxpool.Pool {
			return searchPool(t, e.dsn, func(cfg *pgxpool.Config) {
				translated(func(m string) string { return fmt.Sprintf("%s (%d)", m, probes.Add(1)) })(cfg)
				cfg.ConnConfig.Tracer = rec
			})
		}},
		{"the probe fails", func(t *testing.T, e *readerEnv, rec *sqlRecorder) *pgxpool.Pool {
			role := plainRole(t, e.dsn)
			if _, err := e.pool.Exec(context.Background(), `REVOKE EXECUTE ON FUNCTION pg_catalog.pg_sleep(double precision) FROM PUBLIC;
			    GRANT USAGE ON SCHEMA magneticod TO `+role+`; GRANT SELECT ON magneticod.torrents TO `+role); err != nil {
				t.Fatal(err)
			}
			return searchPool(t, e.dsn, func(cfg *pgxpool.Config) {
				cfg.ConnConfig.User, cfg.ConnConfig.Tracer = role, rec
			})
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := newReaderEnv(t)
			e.seed(t, "needle", 1, 1, 1)
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			rec := &sqlRecorder{}
			pool := tt.pool(t, e, rec)
			if message, ok := calibrated(t, pool); ok {
				t.Fatalf("calibrated %q, want nothing", message)
			}
			rec.reset()

			page, err := NewReader(pool, codec.DefaultLimits()).SearchTorrents(ctx,
				SearchSpec{Terms: []string{"needle"}, Sort: SortDiscovered, Desc: true, Limit: 5})
			if err != nil || len(page.Items) != 1 {
				t.Fatalf("%d items, %v", len(page.Items), err)
			}
			savepoint := slices.ContainsFunc(rec.sqls, func(s string) bool { return strings.HasPrefix(s, "savepoint") })
			if sqls, _ := rec.payload(); savepoint || len(sqls) != 1 {
				t.Errorf("statements = %q, want one search and no walk", rec.sqls)
			}
		})
	}
}
