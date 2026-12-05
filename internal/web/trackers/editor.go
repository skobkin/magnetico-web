package trackers

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/advisory"
	"github.com/skobkin/magnetico-web/internal/web/accounts"
)

// Entry is one tracker of the list.
type Entry struct {
	Position int
	ID       int64
	URL      string
}

// RefusedError is a change the list does not allow. Its text is fixed or made
// of numbers only (never a URL), so it may be shown to the user.
type RefusedError struct{ msg string }

func (e *RefusedError) Error() string { return e.msg }

func refused(format string, args ...any) error {
	return &RefusedError{msg: fmt.Sprintf(format, args...)}
}

// Editor edits magnetico_web.trackers for the operator CLI and the
// administrator section. Every write runs in one transaction under
// advisory.TrackersWrite (the same key the seed and the tracker check use) and
// leaves positions dense, 1..n.
type Editor struct{ pool *pgxpool.Pool }

// NewEditor returns an Editor over pool, which needs INSERT, UPDATE and DELETE
// on the tracker table.
func NewEditor(pool *pgxpool.Pool) *Editor { return &Editor{pool: pool} }

type querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
}

func list(ctx context.Context, q querier) ([]Entry, error) {
	rows, err := q.Query(ctx, `SELECT position, id, url FROM magnetico_web.trackers ORDER BY position, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Entry
	for rows.Next() {
		var x Entry
		if err := rows.Scan(&x.Position, &x.ID, &x.URL); err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// List returns the trackers in order.
func (e *Editor) List(ctx context.Context) ([]Entry, error) { return list(ctx, e.pool) }

func (e *Editor) write(ctx context.Context, fn func(tx pgx.Tx, cur []Entry) error) error {
	tx, err := e.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.Background()) }() // after Commit this is a no-op by design
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, advisory.TrackersWrite); err != nil {
		return err
	}
	cur, err := list(ctx, tx)
	if err != nil {
		return err
	}
	if err := fn(tx, cur); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE magnetico_web.trackers t SET position = r.rn, updated_at = now()
        FROM (SELECT id, row_number() OVER (ORDER BY position, id)::int AS rn FROM magnetico_web.trackers) r
        WHERE t.id = r.id AND t.position <> r.rn`); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// find resolves an all-digits argument as an id and anything else as an exact URL.
func find(cur []Entry, ref string) (Entry, error) {
	if id, err := strconv.ParseInt(ref, 10, 64); err == nil && isDigits(ref) {
		return findID(cur, id)
	}
	for _, x := range cur {
		if x.URL == ref {
			return x, nil
		}
	}
	return Entry{}, refused("no tracker with that URL")
}

func findID(cur []Entry, id int64) (Entry, error) {
	for _, x := range cur {
		if x.ID == id {
			return x, nil
		}
	}
	return Entry{}, refused("no tracker with id %d", id)
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func duplicate(cur []Entry, url string) error {
	for _, x := range cur {
		if x.URL == url {
			return refused("that tracker is already in the list")
		}
	}
	return nil
}

// Add inserts at position (0: append).
func (e *Editor) Add(ctx context.Context, rawURL string, position int) (Entry, error) {
	var added Entry
	if err := accounts.ValidateTrackerURL(rawURL); err != nil {
		return added, err
	}
	err := e.write(ctx, func(tx pgx.Tx, cur []Entry) error {
		if err := duplicate(cur, rawURL); err != nil {
			return err
		}
		pos := position
		if pos == 0 {
			pos = len(cur) + 1
		}
		if pos < 1 || pos > len(cur)+1 {
			return refused("position must be between 1 and %d", len(cur)+1)
		}
		if _, err := tx.Exec(ctx, `UPDATE magnetico_web.trackers SET position = position + 1, updated_at = now() WHERE position >= $1`, pos); err != nil {
			return err
		}
		added = Entry{Position: pos, URL: rawURL}
		return tx.QueryRow(ctx, `INSERT INTO magnetico_web.trackers (url, position) VALUES ($1, $2) RETURNING id`, rawURL, pos).Scan(&added.ID)
	})
	return added, err
}

// Remove deletes the tracker named by id or exact URL.
func (e *Editor) Remove(ctx context.Context, ref string) (Entry, error) {
	var gone Entry
	err := e.write(ctx, func(tx pgx.Tx, cur []Entry) error {
		x, err := find(cur, ref)
		if err != nil {
			return err
		}
		gone = x
		_, err = tx.Exec(ctx, `DELETE FROM magnetico_web.trackers WHERE id = $1`, x.ID)
		return err
	})
	return gone, err
}

// Move puts the tracker named by id or exact URL at position.
func (e *Editor) Move(ctx context.Context, ref string, position int) (Entry, error) {
	var moved Entry
	err := e.write(ctx, func(tx pgx.Tx, cur []Entry) error {
		x, err := find(cur, ref)
		if err != nil {
			return err
		}
		moved, err = move(ctx, tx, cur, x, position)
		return err
	})
	return moved, err
}

// move needs a dense, ordered cur, so that x.Position is its index+1.
func move(ctx context.Context, tx pgx.Tx, cur []Entry, x Entry, position int) (Entry, error) {
	if position < 1 || position > len(cur) {
		return Entry{}, refused("position must be between 1 and %d", len(cur))
	}
	var err error
	switch {
	case position > x.Position:
		_, err = tx.Exec(ctx, `UPDATE magnetico_web.trackers SET position = position - 1, updated_at = now() WHERE position > $1 AND position <= $2`, x.Position, position)
	case position < x.Position:
		_, err = tx.Exec(ctx, `UPDATE magnetico_web.trackers SET position = position + 1, updated_at = now() WHERE position >= $2 AND position < $1`, x.Position, position)
	}
	if err != nil {
		return Entry{}, err
	}
	x.Position = position
	_, err = tx.Exec(ctx, `UPDATE magnetico_web.trackers SET position = $2, updated_at = now() WHERE id = $1`, x.ID, position)
	return x, err
}

// Update sets the URL and the position (0: unchanged) of the tracker id. A new
// URL forgets the check results of the old one: the row is replaced under the
// same id and creation time, which drops its tracker_status row through the
// foreign key (no role needs DELETE on that table).
func (e *Editor) Update(ctx context.Context, id int64, rawURL string, position int) (Entry, error) {
	var updated Entry
	if err := accounts.ValidateTrackerURL(rawURL); err != nil {
		return updated, err
	}
	err := e.write(ctx, func(tx pgx.Tx, cur []Entry) error {
		x, err := findID(cur, id)
		if err != nil {
			return err
		}
		if rawURL != x.URL {
			if err := duplicate(cur, rawURL); err != nil {
				return err
			}
			var created time.Time
			if err := tx.QueryRow(ctx, `DELETE FROM magnetico_web.trackers WHERE id = $1 RETURNING created_at`, id).Scan(&created); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `INSERT INTO magnetico_web.trackers (id, url, position, created_at)
                OVERRIDING SYSTEM VALUE VALUES ($1, $2, $3, $4)`, id, rawURL, x.Position, created); err != nil {
				return err
			}
			x.URL = rawURL
		}
		updated = x
		if position == 0 || position == x.Position {
			return nil
		}
		updated, err = move(ctx, tx, cur, x, position)
		return err
	})
	if err != nil {
		return Entry{}, err
	}
	return updated, nil
}
