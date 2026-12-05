package persistence

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// walkTimeoutMessage is the key under which a connection keeps what its server
// says when statement_timeout cancels a statement.
const walkTimeoutMessage = "magnetico.statement_timeout_message"

// calibrationTimeout bounds one connection's calibration, which a stalled
// server would otherwise hold open: pgxpool gives the hook no deadline.
const calibrationTimeout = 10 * time.Second

// CalibrateSearchWalk is the pgxpool AfterConnect hook of a Reader's pool
// (#57). A word search that its walk budget cut off is run again, and must not
// be when someone else cancelled it, for example with pg_cancel_backend. Both
// are SQLSTATE 57014, and only the message tells them apart, in whatever
// language the server speaks. So a new connection asks: it lets two statements
// time out and keeps their message if both say the same.
//
// A connection that learns nothing is kept, and its searches run once, without
// a walk budget. The hook needs no privilege beyond pg_sleep, which PUBLIC may
// execute by default. It returns an error only when the connection is left
// unusable.
func CalibrateSearchWalk(ctx context.Context, conn *pgx.Conn) error {
	ctx, cancel := context.WithTimeout(ctx, calibrationTimeout)
	defer cancel()
	first, err := provokeStatementTimeout(ctx, conn)
	if err != nil || first == "" {
		return err
	}
	// Someone else cancelling a probe would give another message.
	second, err := provokeStatementTimeout(ctx, conn)
	if err != nil || second != first {
		return err
	}
	conn.PgConn().CustomData()[walkTimeoutMessage] = first
	return nil
}

// provokeStatementTimeout runs a statement into a 1 ms statement_timeout and
// returns the server's message, or "" when it ended in any other way.
func provokeStatementTimeout(ctx context.Context, conn *pgx.Conn) (string, error) {
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return "", err
	}
	var message string
	if err := setStatementTimeout(ctx, tx, time.Millisecond); err == nil {
		// The sleep bounds the probe where the timeout does not fire.
		_, err := tx.Exec(ctx, "SELECT pg_sleep(1)")
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "57014" {
			message = pe.Message
		}
	}
	// This ends the timeout too: it was set for the transaction only.
	return message, tx.Rollback(ctx)
}
