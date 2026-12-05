package persistence

// Read-only queries of the web service (docs/wip/07E-web-search-details-plan.md
// §3): reads by id, keyset search, and the split file-list reads (cheap
// identity, header for memory admission, blob). They run over a caller-owned
// pool, never write, and execute inside a READ ONLY transaction whose
// statement_timeout never exceeds the remaining request budget.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/codec"
)

// Errors of the web read path (in addition to errors.go).
var (
	// ErrStatementTimeout: PostgreSQL cancelled the statement at its
	// statement_timeout while the request context was still live.
	ErrStatementTimeout = errors.New("statement timeout")
	// ErrBudgetExhausted: too little of the request deadline remained to start a
	// statement. It also matches context.DeadlineExceeded.
	ErrBudgetExhausted = errors.New("request budget exhausted before the statement could start")
	// ErrAnchorNotFound: the row an anchor-only cursor refers to no longer exists.
	ErrAnchorNotFound = errors.New("cursor anchor row not found")
	// ErrBlobChanged: the blob is missing or its row version differs from the
	// identity the caller validated; the caller may retry from the identity.
	// (An unchanged blob over the stored-size limit is ErrCorruptBlob, not this.)
	ErrBlobChanged = errors.New("file list blob changed")
	// ErrInvalidSearch: a SearchSpec that violates the documented bounds.
	ErrInvalidSearch = errors.New("invalid search specification")
)

// Bounds of a search.
const (
	MaxSearchLimit = 100
	MaxSearchTerms = 8
)

// Statement-timeout budget constants (plan §5.2).
const (
	minStatement      = 100 * time.Millisecond
	minMargin         = 50 * time.Millisecond
	maxMargin         = 500 * time.Millisecond
	noDeadlineTimeout = 60 * time.Second
)

// searchWalkBudget is how long a date- or size-ordered name search may walk the
// ordered index before it is run again without one (#57), unless
// WithSearchWalkBudget says otherwise. The walk finds common words within
// milliseconds; for words that rarely occur together, which the planner cannot
// foresee, it reads the whole table where the trigram index answers in
// milliseconds.
const searchWalkBudget = 50 * time.Millisecond

// StatementTimeout derives the PostgreSQL statement_timeout from the time
// remaining before the request deadline. ok is false when too little remains to
// start a statement; otherwise the result is positive and strictly below
// remaining. margin = clamp(remaining/10, 50 ms, 500 ms).
func StatementTimeout(remaining time.Duration) (d time.Duration, ok bool) {
	margin := min(max(remaining/10, minMargin), maxMargin)
	if remaining <= margin+minStatement {
		return 0, false
	}
	return (remaining - margin).Truncate(time.Millisecond), true
}

// Reader is the read-only torrent query surface of the web service.
type Reader struct {
	pool       *pgxpool.Pool
	limits     codec.Limits
	now        func() time.Time
	walkBudget time.Duration
}

// ReaderOption changes a setting of a new Reader.
type ReaderOption func(*Reader)

// WithSearchWalkBudget sets how long a date- or size-ordered word search may
// walk the ordered index before it is run again without one. The budget is
// rounded down to whole milliseconds, PostgreSQL's unit; below one millisecond
// the second run is off, and the search runs once, planned for its words.
func WithSearchWalkBudget(d time.Duration) ReaderOption {
	// A statement_timeout of 0 would be no limit, so it is never sent.
	return func(r *Reader) { r.walkBudget = d.Truncate(time.Millisecond) }
}

// NewReader returns a Reader over a caller-owned pool (the caller closes it).
// A word search walks under its budget only on connections the pool prepared
// with CalibrateSearchWalk.
func NewReader(pool *pgxpool.Pool, limits codec.Limits, opts ...ReaderOption) *Reader {
	r := &Reader{pool: pool, limits: limits, now: time.Now, walkBudget: searchWalkBudget}
	for _, opt := range opts {
		opt(r)
	}
	return r
}

// readTx runs fn in a READ ONLY transaction with a statement_timeout strictly
// below the remaining deadline. It refuses to start when the budget is gone.
func (r *Reader) readTx(ctx context.Context, fn func(tx pgx.Tx) error) error {
	// Refuse early when nothing useful remains, before touching the pool.
	if _, ok := StatementTimeout(r.remaining(ctx)); !ok {
		return fmt.Errorf("%w: %w", ErrBudgetExhausted, context.DeadlineExceeded)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	tx, err := r.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return r.classify(ctx, err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	// Recompute after BEGIN so the time already spent (pool wait, round trip)
	// is subtracted: the timeout stays strictly below the remaining budget.
	st, ok := StatementTimeout(r.remaining(ctx))
	if !ok {
		return fmt.Errorf("%w: %w", ErrBudgetExhausted, context.DeadlineExceeded)
	}
	if err := setStatementTimeout(ctx, tx, st); err != nil {
		return r.classify(ctx, err)
	}
	if err := fn(tx); err != nil {
		return r.classify(ctx, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return r.classify(ctx, err)
	}
	return nil
}

// setStatementTimeout bounds the following statements of the transaction.
func setStatementTimeout(ctx context.Context, tx pgx.Tx, d time.Duration) error {
	_, err := tx.Exec(ctx, "SET LOCAL statement_timeout = "+strconv.FormatInt(d.Milliseconds(), 10))
	return err
}

func (r *Reader) remaining(ctx context.Context) time.Duration {
	if dl, ok := ctx.Deadline(); ok {
		return dl.Sub(r.now())
	}
	return noDeadlineTimeout
}

// classify maps a failure: typed errors pass through; a dead request context
// wins (cancel vs deadline stay distinguishable); otherwise a spent budget
// passes through too, SQLSTATE 57014 is a statement timeout and everything else
// is ErrStorageIO.
func (r *Reader) classify(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, ErrTorrentNotFound), errors.Is(err, ErrIntegrityMissingBlob),
		errors.Is(err, ErrAnchorNotFound), errors.Is(err, ErrBlobChanged), errors.Is(err, ErrInvalidSearch),
		errors.Is(err, ErrCorruptBlob):
		return err
	}
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	// The database did not fail: too little time was left to ask it again.
	if errors.Is(err, ErrBudgetExhausted) {
		return err
	}
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "57014" {
		return ErrStatementTimeout
	}
	return fmt.Errorf("%w: %w", ErrStorageIO, err)
}

const torrentColumns = `id, info_hash, name, total_size, discovered_on, file_count`

func scanTorrent(row pgx.Row) (Torrent, error) {
	var t Torrent
	err := row.Scan(&t.ID, &t.InfoHash, &t.Name, &t.TotalSize, &t.DiscoveredOn, &t.FileCount)
	return t, err
}

// TorrentByID reads one torrents row. It never touches blobs.
func (r *Reader) TorrentByID(ctx context.Context, id int32) (Torrent, error) {
	var t Torrent
	err := r.readTx(ctx, func(tx pgx.Tx) error {
		var err error
		t, err = scanTorrent(tx.QueryRow(ctx, `SELECT `+torrentColumns+` FROM magneticod.torrents WHERE id = $1`, id))
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTorrentNotFound
		}
		return err
	})
	return t, err
}

// TorrentByInfoHash is the exact lookup for a 40-hex query: zero or one row.
func (r *Reader) TorrentByInfoHash(ctx context.Context, infoHash []byte) (Torrent, bool, error) {
	var t Torrent
	found := false
	err := r.readTx(ctx, func(tx pgx.Tx) error {
		var err error
		t, err = scanTorrent(tx.QueryRow(ctx, `SELECT `+torrentColumns+` FROM magneticod.torrents WHERE info_hash = $1`, infoHash))
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		found = err == nil
		return err
	})
	return t, found, err
}

// Bounds of LatestTorrents (the RSS feed: 1,000 items a page, ten pages).
const (
	MaxLatestLimit  = 1000
	MaxLatestOffset = 9000
)

// LatestTorrents returns up to limit torrents, newest first by id (the legacy
// feed order), skipping offset rows. It reads the torrents table only and
// never touches blobs. The bounds are enforced here: limit 1..MaxLatestLimit,
// offset 0..MaxLatestOffset (anything else is ErrInvalidSearch), so no caller
// can ask for an unbounded scan.
func (r *Reader) LatestTorrents(ctx context.Context, offset, limit int) ([]Torrent, error) {
	if limit < 1 || limit > MaxLatestLimit || offset < 0 || offset > MaxLatestOffset {
		return nil, ErrInvalidSearch
	}
	var out []Torrent
	err := r.readTx(ctx, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT `+torrentColumns+` FROM magneticod.torrents ORDER BY id DESC LIMIT $1 OFFSET $2`, limit, offset)
		if err != nil {
			return err
		}
		defer rows.Close()
		out = make([]Torrent, 0, min(limit, 1024))
		for rows.Next() {
			var t Torrent
			if err := rows.Scan(&t.ID, &t.InfoHash, &t.Name, &t.TotalSize, &t.DiscoveredOn, &t.FileCount); err != nil {
				return err
			}
			out = append(out, t)
		}
		return rows.Err()
	})
	return out, err
}

// FileIdentity identifies the stored file list of a torrent without reading it.
type FileIdentity struct {
	Torrent
	HasBlob bool
	Version string // blob row xmin, "" without a blob
}

// FileIdentity is the cheap per-request lookup (cache hit path): the torrents
// row plus the blob's presence and row version (xmin). It transfers no blob
// bytes and no header. The blob length is not part of the identity: the row
// version (xmin) already identifies the stored value, and the S1 measurement
// (docs/wip/07E-s1-measurements.txt) showed the lookup touches no TOAST block
// (EXPLAIN BUFFERS: shared hit=2) whether or not octet_length is selected, so
// this is a simplification, not a cost avoidance.
func (r *Reader) FileIdentity(ctx context.Context, id int32) (FileIdentity, error) {
	var fi FileIdentity
	err := r.readTx(ctx, func(tx pgx.Tx) error {
		var ver *string
		err := tx.QueryRow(ctx, `SELECT t.id, t.info_hash, t.name, t.total_size, t.discovered_on, t.file_count,
		        b.torrent_id IS NOT NULL, b.xmin::text
		    FROM magneticod.torrents t
		    LEFT JOIN magneticod.torrent_file_blobs b ON b.torrent_id = t.id
		    WHERE t.id = $1`, id).Scan(&fi.ID, &fi.InfoHash, &fi.Name, &fi.TotalSize, &fi.DiscoveredOn, &fi.FileCount,
			&fi.HasBlob, &ver)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrTorrentNotFound
		}
		if err != nil {
			return err
		}
		if ver != nil {
			fi.Version = *ver
		}
		return nil
	})
	return fi, err
}

// FileHeader returns the first codec.PeekHeaderLen bytes of the blob and its
// stored length (cache miss path only, to compute the admission weight). S1
// measurement: one TOAST block per call for a 24 MiB external value.
func (r *Reader) FileHeader(ctx context.Context, id int32) (header []byte, storedLen int, err error) {
	err = r.readTx(ctx, func(tx pgx.Tx) error {
		var n int32
		err := tx.QueryRow(ctx, `SELECT substring(data from 1 for `+strconv.Itoa(codec.PeekHeaderLen)+`), octet_length(data)
		    FROM magneticod.torrent_file_blobs WHERE torrent_id = $1`, id).Scan(&header, &n)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrIntegrityMissingBlob
		}
		storedLen = int(n)
		return err
	})
	return header, storedLen, err
}

// FileBlob fetches the blob of torrent id if its row version is still ver.
//
//   - Missing blob or a different row version: ErrBlobChanged (retryable after
//     refreshing the identity).
//   - Same version but stored larger than the codec's stored-length limit: a
//     non-retryable ErrCorruptBlob wrapping *codec.LimitError (LimitStoredBytes).
//     The size predicate runs in SQL, so the oversized bytes are never
//     transferred.
//
// There is no retry loop here; the caller decides.
func (r *Reader) FileBlob(ctx context.Context, id int32, ver string) ([]byte, error) {
	var blob []byte
	limit := min(r.limits.MaxStoredBytes, math.MaxInt32)
	err := r.readTx(ctx, func(tx pgx.Tx) error {
		var cur string
		var n int32
		err := tx.QueryRow(ctx, `SELECT xmin::text, octet_length(data),
		        CASE WHEN xmin::text = $2 AND octet_length(data) <= $3 THEN data END
		    FROM magneticod.torrent_file_blobs WHERE torrent_id = $1`,
			id, ver, int32(limit)).Scan(&cur, &n, &blob)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrBlobChanged
		}
		if err != nil {
			return err
		}
		if cur != ver {
			blob = nil
			return ErrBlobChanged
		}
		if int(n) > limit {
			blob = nil
			return fmt.Errorf("%w: %w", ErrCorruptBlob, &codec.LimitError{
				Limit: codec.LimitStoredBytes, Actual: uint64(n), Allowed: uint64(limit)})
		}
		return nil
	})
	return blob, err
}

// Limits returns the codec limits this Reader decodes under.
func (r *Reader) Limits() codec.Limits { return r.limits }

// SingleFileList is the intentional no-blob representation: a one-file torrent
// whose file is (name, total_size). A multi-file torrent without a blob is
// ErrIntegrityMissingBlob, never an empty list.
func SingleFileList(t Torrent) ([]File, error) {
	if t.FileCount == 1 {
		return []File{{Path: t.Name, Size: t.TotalSize}}, nil
	}
	return nil, ErrIntegrityMissingBlob
}

// DecodeFileList decodes a stored blob and verifies it against its torrents
// row (count, checked size sum, sum == total_size). It returns the whole list
// or ErrCorruptBlob, never a partial list. Only Torrent.FileCount and
// Torrent.TotalSize are used.
func DecodeFileList(t Torrent, blob []byte, limits codec.Limits) ([]File, error) {
	files, err := codec.Decode(blob, limits)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrCorruptBlob, err)
	}
	if len(files) != int(t.FileCount) {
		return nil, fmt.Errorf("%w: decoded %d files, torrents row says %d",
			ErrCorruptBlob, len(files), t.FileCount)
	}
	var sum int64
	for _, f := range files {
		if sum > math.MaxInt64-f.Size {
			return nil, fmt.Errorf("%w: decoded file sizes overflow", ErrCorruptBlob)
		}
		sum += f.Size
	}
	if sum != t.TotalSize {
		return nil, fmt.Errorf("%w: decoded sizes sum to %d, torrents row says %d",
			ErrCorruptBlob, sum, t.TotalSize)
	}
	return files, nil
}

// ---- keyset search ----------------------------------------------------------

// SortKey selects the sort column.
type SortKey int

const (
	SortDiscovered SortKey = iota
	SortSize
	SortName
)

// Anchor is the keyset position of a cursor: the (sort value, id) of a
// boundary row. With ByID only ID is set and the sort value is read from the
// row (names too long to carry in a cursor); a missing row is ErrAnchorNotFound.
type Anchor struct {
	ID   int32
	Int  int64  // discovered_on or total_size
	Name string // name sort
	ByID bool
}

// SearchSpec is one search page request. Terms are already normalised by the
// search service (usable words, AND, literal substrings); the SQL treats each
// as a literal, case-insensitive substring.
type SearchSpec struct {
	Terms    []string
	Sort     SortKey
	Desc     bool    // display direction
	Limit    int     // page size, 1..MaxSearchLimit
	After    *Anchor // exclusive position in traversal order; nil = first page
	Backward bool    // traverse against the display direction (After is then after the page)
}

// SearchPage is one result page in display order. Extra reports that the
// page-size+1-th row existed in the traversal direction (it is not returned).
type SearchPage struct {
	Items []Torrent
	Extra bool
}

func (s SortKey) column() (string, bool) {
	switch s {
	case SortDiscovered:
		return "discovered_on", true
	case SortSize:
		return "total_size", true
	case SortName:
		return "name", true
	}
	return "", false
}

func validSearchText(s string) bool { return utf8.ValidString(s) && !strings.ContainsRune(s, 0) }

// searchForm selects how a search statement is written. Every form returns the
// same rows in the same order.
type searchForm int

const (
	// searchRowValue compares the keyset as a row value; an ordered index can
	// serve it. This is the form the service runs first.
	searchRowValue searchForm = iota
	// searchExpanded is the OR-expanded keyset predicate (measured in the S1
	// EXPLAIN review).
	searchExpanded
	// searchUnordered writes the sort columns as expressions, so that no
	// ordered index applies and the matches come from the trigram index.
	searchUnordered
)

// BuildSearchSQL renders the keyset query for spec with a resolved (value)
// anchor. All user data are bind parameters; the SQL text depends only on the
// term count, sort, effective direction and whether an anchor is present. It
// contains no COUNT and no OFFSET.
func BuildSearchSQL(spec SearchSpec) (string, []any, error) {
	return buildSearchSQL(spec, searchRowValue)
}

func buildSearchSQL(spec SearchSpec, form searchForm) (string, []any, error) {
	col, ok := spec.Sort.column()
	if !ok || spec.Limit < 1 || spec.Limit > MaxSearchLimit || len(spec.Terms) > MaxSearchTerms {
		return "", nil, ErrInvalidSearch
	}
	var args []any
	var where []string
	for _, term := range spec.Terms {
		if term == "" || !validSearchText(term) {
			return "", nil, ErrInvalidSearch
		}
		args = append(args, "%"+escapeLikePattern(term)+"%")
		where = append(where, fmt.Sprintf("name ILIKE $%d", len(args)))
	}
	effDesc := spec.Desc != spec.Backward
	dir, op := "ASC", ">"
	if effDesc {
		dir, op = "DESC", "<"
	}
	idCol := "id"
	if form == searchUnordered {
		// The sort by name is never run in this form: text has no "+ 0".
		if spec.Sort == SortName {
			return "", nil, ErrInvalidSearch
		}
		col, idCol = col+" + 0", "id + 0"
	}
	if a := spec.After; a != nil {
		var key any
		if spec.Sort == SortName {
			if a.ByID || !validSearchText(a.Name) {
				return "", nil, ErrInvalidSearch
			}
			key = a.Name
		} else {
			key = a.Int
		}
		args = append(args, key, a.ID)
		k, i := len(args)-1, len(args)
		if form == searchExpanded {
			where = append(where, fmt.Sprintf("(%s %s $%d OR (%s = $%d AND %s %s $%d))", col, op, k, col, k, idCol, op, i))
		} else {
			where = append(where, fmt.Sprintf("(%s, %s) %s ($%d, $%d)", col, idCol, op, k, i))
		}
	}
	var b strings.Builder
	b.WriteString("SELECT " + torrentColumns + " FROM magneticod.torrents")
	if len(where) > 0 {
		b.WriteString(" WHERE " + strings.Join(where, " AND "))
	}
	args = append(args, int64(spec.Limit)+1)
	fmt.Fprintf(&b, " ORDER BY %s %s, %s %s LIMIT $%d", col, dir, idCol, dir, len(args))
	return b.String(), args, nil
}

// SearchTorrents runs one keyset page. Rows are returned in display order.
func (r *Reader) SearchTorrents(ctx context.Context, spec SearchSpec) (SearchPage, error) {
	return r.searchTorrents(ctx, spec, searchRowValue)
}

func (r *Reader) searchTorrents(ctx context.Context, spec SearchSpec, form searchForm) (SearchPage, error) {
	var page SearchPage
	err := r.readTx(ctx, func(tx pgx.Tx) error {
		if a := spec.After; a != nil && a.ByID {
			col, ok := spec.Sort.column()
			if !ok {
				return ErrInvalidSearch
			}
			resolved := Anchor{ID: a.ID}
			var dst any = &resolved.Int
			if spec.Sort == SortName {
				dst = &resolved.Name
			}
			err := tx.QueryRow(ctx, `SELECT `+col+` FROM magneticod.torrents WHERE id = $1`, a.ID).Scan(dst)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrAnchorNotFound
			}
			if err != nil {
				return err
			}
			spec.After = &resolved
		}
		var items []Torrent
		var err error
		// Only these searches can be left walking an ordered index and
		// filtering row by row: the sort by name sorts its matches, and an
		// empty query filters nothing. A budget of 0 turns the second run off.
		if form == searchRowValue && spec.Sort != SortName && len(spec.Terms) > 0 && r.walkBudget > 0 {
			items, err = r.walkOrFallBack(ctx, tx, spec)
		} else {
			items, err = querySearch(ctx, tx, spec, form)
		}
		if err != nil {
			return err
		}
		if len(items) > spec.Limit {
			page.Extra = true
			items = items[:spec.Limit]
		}
		if spec.Backward {
			for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
				items[i], items[j] = items[j], items[i]
			}
		}
		page.Items = items
		return nil
	})
	return page, err
}

// querySearch runs one search statement.
func querySearch(ctx context.Context, tx pgx.Tx, spec SearchSpec, form searchForm) ([]Torrent, error) {
	sql, args, err := buildSearchSQL(spec, form)
	if err != nil {
		return nil, err
	}
	// A word search that an ordered index can serve is planned for its words
	// each time, as an unnamed statement: a named one can turn to a generic
	// plan, which suits neither common nor rare words, and then its speed
	// depends on what the connection ran before (#57). This mode costs a round
	// trip for the description and keeps results binary: the one-round-trip
	// mode returns text, which pgx cannot read for bytea_output = escape.
	// The description and the execution each get their own statement_timeout,
	// so a parse waiting on a lock can stretch the walk beyond its budget and
	// the statement beyond the request deadline.
	if len(spec.Terms) > 0 && spec.Sort != SortName {
		args = append([]any{pgx.QueryExecModeDescribeExec}, args...)
	}
	rows, err := tx.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var items []Torrent
	for rows.Next() {
		t, err := scanTorrent(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, t)
	}
	return items, rows.Err()
}

// walkOrFallBack runs the search with the ordered index available for at most
// walkBudget, in a savepoint, and runs it again without one if the budget ends
// it. A request without time for the walk and a statement after it runs the
// search once, and so does a connection that CalibrateSearchWalk did not teach
// its server's timeout message.
//
// Only a cancellation with that message is run again. The time that has passed
// proves nothing: someone else can cancel a statement at any age.
func (r *Reader) walkOrFallBack(ctx context.Context, tx pgx.Tx, spec SearchSpec) ([]Torrent, error) {
	timeoutMessage, calibrated := tx.Conn().PgConn().CustomData()[walkTimeoutMessage].(string)
	if _, ok := StatementTimeout(r.remaining(ctx) - r.walkBudget); !ok || !calibrated {
		return querySearch(ctx, tx, spec, searchRowValue)
	}
	walk, err := tx.Begin(ctx) // SAVEPOINT
	if err != nil {
		return nil, err
	}
	if err := setStatementTimeout(ctx, walk, r.walkBudget); err != nil {
		return nil, err
	}
	items, walkErr := querySearch(ctx, walk, spec, searchRowValue)
	// The savepoint is rolled back either way: it read only, and this restores
	// the transaction's statement_timeout (after an error, the transaction too).
	if err := walk.Rollback(ctx); err != nil {
		// walkErr is only quoted: it is usually the walk's own cut-off, and
		// wrapping it would report this failure as a statement timeout.
		return nil, fmt.Errorf("roll back the search savepoint: %w (the walk: %v)", err, walkErr)
	}
	var pe *pgconn.PgError
	if !errors.As(walkErr, &pe) || pe.Code != "57014" || pe.Message != timeoutMessage || ctx.Err() != nil {
		return items, walkErr
	}
	st, ok := StatementTimeout(r.remaining(ctx))
	if !ok {
		return nil, fmt.Errorf("%w: %w", ErrBudgetExhausted, context.DeadlineExceeded)
	}
	if err := setStatementTimeout(ctx, tx, st); err != nil {
		return nil, err
	}
	return querySearch(ctx, tx, spec, searchUnordered)
}
