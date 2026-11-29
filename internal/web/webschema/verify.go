package webschema

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Sentinels. Their messages are fixed, actionable and free of data.
var (
	// ErrWebSchemaMissing: the magnetico_web schema or its web_version table
	// is absent.
	ErrWebSchemaMissing = errors.New(
		"the magnetico_web schema is missing or incomplete: initialize it with `magnetico migrate web-schema-init` before starting the web service")

	// ErrWebSchemaUnsupported: a magnetico_web schema without migration
	// history that is not exactly the 0.8.0-rc2 structure, so it cannot be
	// adopted. It is never repaired automatically.
	ErrWebSchemaUnsupported = errors.New(
		"the magnetico_web schema is not the supported version; refusing to use or modify it (no automatic repair exists)")

	// ErrWebPrivileges: the database role lacks a required privilege.
	ErrWebPrivileges = errors.New(
		"the database role lacks privileges required by the web service (see docs/web-deployment.md for the minimum GRANT statements)")
)

// StateError carries a refused state with the catalog objects that caused it
// (schema-qualified names and privilege names only, never data). It unwraps
// to ErrWebSchemaUnsupported or ErrWebPrivileges.
type StateError struct {
	Err     error
	Details []string
}

func (e *StateError) Error() string { return e.Err.Error() + ": " + strings.Join(e.Details, "; ") }
func (e *StateError) Unwrap() error { return e.Err }

// querier is the subset of pgx.Tx / pgx.Conn used here.
type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}
