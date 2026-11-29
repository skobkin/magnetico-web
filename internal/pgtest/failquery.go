package pgtest

import (
	"context"
	"fmt"
	"net"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5"
)

// ConnResetAddress is the server address that ConnResetError names.
const ConnResetAddress = "10.0.0.9:5432"

// ConnResetError is what the driver returns when the server connection is
// reset during a query: its text names the client and server addresses
// (connection details that must never reach a refusal or a log line).
func ConnResetError() error {
	return fmt.Errorf("failed to receive message: %w", &net.OpError{
		Op: "read", Net: "tcp",
		Source: &net.TCPAddr{IP: net.IPv4(10, 0, 0, 5), Port: 51234},
		Addr:   &net.TCPAddr{IP: net.IPv4(10, 0, 0, 9), Port: 5432},
		Err:    syscall.ECONNRESET,
	})
}

// FailingTx is tx whose Query and QueryRow return err for every statement
// containing Marker (a connection lost in the middle of a read-only check);
// every other statement runs on tx.
type FailingTx struct {
	pgx.Tx
	Marker string
	Err    error
}

func (t FailingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, t.Marker) {
		return nil, t.Err
	}
	return t.Tx.Query(ctx, sql, args...)
}

func (t FailingTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if strings.Contains(sql, t.Marker) {
		return errRow{t.Err}
	}
	return t.Tx.QueryRow(ctx, sql, args...)
}

type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

// FailingBeginner begins FailingTx transactions on DB.
type FailingBeginner struct {
	DB interface {
		BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error)
	}
	Marker string
	Err    error
}

func (b FailingBeginner) BeginTx(ctx context.Context, opts pgx.TxOptions) (pgx.Tx, error) {
	tx, err := b.DB.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return FailingTx{Tx: tx, Marker: b.Marker, Err: b.Err}, nil
}
