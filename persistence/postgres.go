package persistence

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"math/big"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/codec"
	"github.com/skobkin/magnetico-web/internal/schemamig"
	torrentmig "github.com/skobkin/magnetico-web/persistence/migrations"
)

// connectPool opens a connection pool. Parse or connect failures are reduced
// to safe content: the SQLSTATE code and message for real PostgreSQL errors,
// the Go type otherwise. The raw error is preserved under the wrapper so
// structured inspection (errors.As on *pgconn.PgError) keeps working, while
// logging goes through controlled detail paths that never print error text.
func connectPool(ctx context.Context, rawURL string) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, rawURL)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStorageIO, err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("%w: %w", ErrStorageIO, err)
	}
	return pool, nil
}

// storeEncoderWorkers is the encoder-pool size owned by a store.
func storeEncoderWorkers() int {
	n := 4
	if runtime.NumCPU() < n {
		n = runtime.NumCPU()
	}
	return n
}

// pgxStore is the PostgreSQL Store implementation. It owns one shared
// codec.Encoder (semaphore-bounded workers with reusable compressor state)
// and one pool connection per operation via pgxpool.
type pgxStore struct {
	pool    *pgxpool.Pool
	encoder *codec.Encoder
	limits  codec.Limits

	// warnMu/throttle back the one-WARN-per-interval rule for inconsistent
	// already-present metadata (spec §4.5).
	warnMu      sync.Mutex
	lastWarnSec int64
}

func newPostgresStore(pool *pgxpool.Pool, profile codec.Profile, limits codec.Limits) *pgxStore {
	return &pgxStore{
		pool:    pool,
		encoder: codec.NewEncoder(profile, limits, storeEncoderWorkers()),
		limits:  limits,
	}
}

// MakeDatabase connects to a PostgreSQL database and checks the 0.8.0 schema
// read-only before any use (spec §6, CheckSchema): pg_trgm installed, the
// migration history up to date, no legacy shapes. Any mismatch fails fast with
// a typed error and actionable text; nothing is ever created, altered or
// migrated here. Non-postgres schemes fail closed with
// ErrStorageNotImplemented.
func MakeDatabase(ctx context.Context, rawURL string) (Store, error) {
	scheme := ""
	if parsed, err := url.Parse(rawURL); err == nil {
		scheme = parsed.Scheme
	}
	switch scheme {
	case "postgres", "postgresql":
		// supported below
	default:
		return nil, fmt.Errorf("%w (requested scheme %q)", ErrStorageNotImplemented, scheme)
	}

	pool, err := connectPool(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	store := newPostgresStore(pool, codec.DefaultProfile(), codec.DefaultLimits())
	if err := store.verifyStartup(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return store, nil
}

// verifyStartup is CheckSchema over the store's pool.
func (s *pgxStore) verifyStartup(ctx context.Context) error {
	return CheckSchema(ctx, s.pool)
}

// CheckSchema is the read-only startup check of magneticod (plan §10),
// shared by every process that reads or writes torrents: no legacy layout
// anywhere, pg_trgm installed, and a migration history equal to this binary's
// list. A magneticod schema without history is refused with its structural
// findings unless it is exactly the 0.8.0-rc2 structure, which is reported as
// adoption pending (ingest adopts it at startup; `migrate schema up` does it
// by hand). There is no exhaustive structural comparison of a schema with
// history: the versioned migrations are the authority. It never creates,
// alters or migrates anything.
//
// Errors: ErrUnsupportedSchema (absent or not RC2, with the schema-init hint),
// ErrLegacySchema, ErrMissingExtension, a *schemamig.StatusError (adoption or
// migrations pending, unknown or mismatched history), or ErrStorageIO.
func CheckSchema(ctx context.Context, pool *pgxpool.Pool) error {
	inv, err := readInventory(ctx, pool)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrStorageIO, err)
	}
	state, details := inv.classify()
	switch state {
	case stateFresh:
		return stateError(stateUnsupported, details)
	case stateLegacy:
		return stateError(state, details)
	}
	if !inv.trgm {
		return ErrMissingExtension
	}
	if !inv.hasHistory() && state != stateOK {
		return stateError(stateUnsupported, details)
	}
	// The one structural invariant kept for a schema with history: the three
	// secondary indexes the application's queries depend on. Their absence
	// means a `migrate torrents` import with deferred indexes is in progress
	// (or an index was dropped by hand); the application never runs on it.
	var missing []string
	for _, index := range expectedIndexes {
		if !containsString(inv.indexes, index) {
			missing = append(missing, "missing index magneticod."+index+
				" (an import with deferred secondary indexes is in progress, or the index was dropped)")
		}
	}
	if len(missing) > 0 {
		return stateError(stateUnsupported, missing)
	}
	err = schemamig.RequireCurrent(ctx, pool, torrentmig.Set(), "")
	var se *schemamig.StatusError
	if err != nil && !errors.As(err, &se) {
		return fmt.Errorf("%w: %w", ErrStorageIO, err)
	}
	return err
}

func (s *pgxStore) AddTorrent(ctx context.Context, meta Torrent, files []File) (bool, int32, error) {
	if err := validateIngest(meta, files, s.limits); err != nil {
		return false, 0, err
	}

	// Performance hint only (spec §4): skip the encode work for known
	// infohashes; the transaction below remains the concurrency authority.
	if exists, err := s.DoesTorrentExist(ctx, meta.InfoHash); err == nil && exists {
		id, err := s.fetchExisting(ctx, s.pool, meta, len(files))
		if err != nil {
			return false, 0, fmt.Errorf("%w: %w", ErrStorageIO, err)
		}
		return false, id, nil
	}

	blobNeeded := !noBlobEligible(meta, files)
	var blob []byte
	if blobNeeded {
		var err error
		blob, _, err = s.encoder.Encode(files)
		if err != nil {
			// Codec failures caused by invalid incoming metadata: the
			// throttled WARN + drop + metric path, never a DB failure.
			return false, 0, wrapEncodeError(err)
		}
	}

	var (
		id      int32
		created bool
	)
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `INSERT INTO magneticod.torrents
            (info_hash, name, total_size, discovered_on, file_count)
            VALUES ($1, $2, $3, $4, $5)
            ON CONFLICT (info_hash) DO NOTHING
            RETURNING id`,
			meta.InfoHash, meta.Name, meta.TotalSize, meta.DiscoveredOn, int32(len(files)),
		).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			// Already present: keep the stored row untouched; warn once per
			// interval if the new metadata disagrees (infohash hex only).
			existingID, err := s.fetchExisting(ctx, tx, meta, len(files))
			if err != nil {
				return err
			}
			id, created = existingID, false
			return nil
		}
		if err != nil {
			return err
		}
		created = true

		if blobNeeded {
			if _, err := tx.Exec(ctx, `INSERT INTO magneticod.torrent_file_blobs
                (torrent_id, data) VALUES ($1, $2)`, id, blob); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return false, 0, fmt.Errorf("%w: %w", ErrStorageIO, err)
	}
	return created, id, nil
}

// fetchExisting loads the stored summary of an already-present infohash and
// applies the inconsistent-metadata warning policy (one WARN per interval,
// infohash hex only). Used by both the presence-hint fast path and the
// transactional conflict path.
func (s *pgxStore) fetchExisting(ctx context.Context, q queryer, meta Torrent, fileCount int) (int32, error) {
	var (
		id    int32
		name  string
		total int64
		count int32
	)
	if err := q.QueryRow(ctx, `SELECT id, name, total_size, file_count
        FROM magneticod.torrents WHERE info_hash = $1`, meta.InfoHash,
	).Scan(&id, &name, &total, &count); err != nil {
		return 0, err
	}
	if name != meta.Name || total != meta.TotalSize || int(count) != fileCount {
		s.warnInconsistentMetadata()
	}
	return id, nil
}

// inconsistentMetadataWarnInterval spaces out the already-present-with-
// different-metadata warnings.
const inconsistentMetadataWarnInterval = time.Hour

func (s *pgxStore) warnInconsistentMetadata() {
	s.warnMu.Lock()
	defer s.warnMu.Unlock()
	now := time.Now().Unix()
	if s.lastWarnSec != 0 && now-s.lastWarnSec < int64(inconsistentMetadataWarnInterval/time.Second) {
		return
	}
	s.lastWarnSec = now
	log.Printf("[persistence] an already-present infohash was offered again with different metadata (dropped; infohash suppressed)")
}

func (s *pgxStore) GetTorrent(ctx context.Context, infoHash []byte) (Torrent, error) {
	var t Torrent
	err := s.pool.QueryRow(ctx, `SELECT id, info_hash, name, total_size, discovered_on, file_count
        FROM magneticod.torrents WHERE info_hash = $1`, infoHash,
	).Scan(&t.ID, &t.InfoHash, &t.Name, &t.TotalSize, &t.DiscoveredOn, &t.FileCount)
	if errors.Is(err, pgx.ErrNoRows) {
		return Torrent{}, ErrTorrentNotFound
	}
	if err != nil {
		return Torrent{}, fmt.Errorf("%w: %w", ErrStorageIO, err)
	}
	return t, nil
}

func (s *pgxStore) GetFiles(ctx context.Context, infoHash []byte) ([]File, error) {
	var (
		name      string
		totalSize int64
		fileCount int32
		blob      []byte
	)
	err := s.pool.QueryRow(ctx, `SELECT t.name, t.total_size, t.file_count, b.data
        FROM magneticod.torrents t
        LEFT JOIN magneticod.torrent_file_blobs b ON b.torrent_id = t.id
        WHERE t.info_hash = $1`, infoHash,
	).Scan(&name, &totalSize, &fileCount, &blob)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrTorrentNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStorageIO, err)
	}

	meta := Torrent{Name: name, TotalSize: totalSize, FileCount: fileCount}
	if blob == nil {
		return SingleFileList(meta) // the intentional no-blob representation, or ErrIntegrityMissingBlob
	}
	return DecodeFileList(meta, blob, s.limits)
}

func (s *pgxStore) QueryTorrents(ctx context.Context, query TorrentQuery) ([]Torrent, error) {
	if query.MaxTuples <= 0 {
		return nil, fmt.Errorf("%w: MaxTuples must be positive, got %d", ErrInvalidMetadata, query.MaxTuples)
	}
	// The limit travels as an int32 bind parameter; an int that does not fit
	// must be rejected, not silently truncated.
	if query.MaxTuples > math.MaxInt32 {
		return nil, fmt.Errorf("%w: MaxTuples %d exceeds the int32 parameter limit", ErrInvalidMetadata, query.MaxTuples)
	}
	order := ""
	switch query.OrderBy {
	case ByDiscoveredOnDesc:
		order = "discovered_on DESC, id DESC"
	case ByTotalSizeDesc:
		order = "total_size DESC, id DESC"
	default:
		return nil, fmt.Errorf("%w: unknown ordering %d", ErrInvalidMetadata, int(query.OrderBy))
	}

	// Substring search: the pattern is escaped in Go and passed as a bound
	// parameter — user input is never interpolated into SQL text. The
	// escaping makes `%`, `_` and `\` literals; the trigram GIN index
	// accelerates the ILIKE.
	sql := `SELECT id, info_hash, name, total_size, discovered_on, file_count
        FROM magneticod.torrents`
	var args []any
	if query.SearchString != "" {
		pattern := "%" + escapeLikePattern(query.SearchString) + "%"
		sql += fmt.Sprintf(" WHERE name ILIKE $%d", len(args)+1)
		args = append(args, pattern)
	}
	sql += " ORDER BY " + order
	sql += fmt.Sprintf(" LIMIT $%d", len(args)+1)
	args = append(args, int32(query.MaxTuples))

	rows, err := s.pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStorageIO, err)
	}
	defer rows.Close()

	var out []Torrent
	for rows.Next() {
		var t Torrent
		if err := rows.Scan(&t.ID, &t.InfoHash, &t.Name, &t.TotalSize, &t.DiscoveredOn, &t.FileCount); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrStorageIO, err)
		}
		out = append(out, t)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStorageIO, err)
	}
	return out, nil
}

// escapeLikePattern escapes the ILIKE metacharacters so the search string
// matches literally.
func escapeLikePattern(s string) string {
	replacer := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return replacer.Replace(s)
}

func (s *pgxStore) GetStatistics(ctx context.Context) (Statistics, error) {
	// SUM(BIGINT) is numeric in PostgreSQL, and the total_size aggregate may
	// legitimately exceed MaxInt64 (each row is capped by the CHECK, not the
	// sum), so it stays numeric and is converted with an explicit range
	// check. file_count is INTEGER and its sum cannot leave the bigint range
	// for any realizable state (MaxFiles × at most MaxInt32 rows), so the
	// bigint cast there is safe.
	var torrents, files int64
	var totalSize pgtype.Numeric
	err := s.pool.QueryRow(ctx, `SELECT COUNT(*)::bigint,
            COALESCE(SUM(file_count), 0)::bigint,
            COALESCE(SUM(total_size), 0)
        FROM magneticod.torrents`,
	).Scan(&torrents, &files, &totalSize)
	if err != nil {
		return Statistics{}, fmt.Errorf("%w: %w", ErrStorageIO, err)
	}
	total, err := numericToUint64(totalSize)
	if err != nil {
		return Statistics{}, err
	}
	return Statistics{Torrents: uint64(torrents), Files: uint64(files), TotalSize: total}, nil
}

// numericToUint64 converts a scale-carrying PostgreSQL numeric aggregate
// into a uint64. Negative, fractional, NaN, infinite, NULL and out-of-range
// values are refused with ErrStorageIO instead of being silently truncated
// or wrapped around.
func numericToUint64(n pgtype.Numeric) (uint64, error) {
	refuse := func(reason string) (uint64, error) {
		return 0, fmt.Errorf("%w: total size aggregate %s", ErrStorageIO, reason)
	}
	switch {
	case !n.Valid:
		return refuse("is NULL")
	case n.NaN:
		return refuse("is NaN")
	case n.InfinityModifier != pgtype.Finite:
		return refuse("is infinite")
	case n.Int == nil:
		return 0, nil // a valid, finite numeric with no digits is zero
	}

	bi := new(big.Int).Set(n.Int)
	switch {
	case n.Exp > 0:
		bi.Mul(bi, new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n.Exp)), nil))
	case n.Exp < 0:
		// A negative scale is a fractional aggregate: not representable as
		// a uint64 without truncation, so it is refused.
		return refuse("is not an integer")
	}
	if bi.Sign() < 0 {
		return refuse("is negative")
	}
	if !bi.IsUint64() {
		return refuse("exceeds the uint64 range")
	}
	return bi.Uint64(), nil
}

func (s *pgxStore) DoesTorrentExist(ctx context.Context, infoHash []byte) (bool, error) {
	var exists bool
	err := s.pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM magneticod.torrents WHERE info_hash = $1)`, infoHash,
	).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrStorageIO, err)
	}
	return exists, nil
}

func (s *pgxStore) ExistingInfoHashes(ctx context.Context, infoHashes [][]byte) (map[[20]byte]struct{}, error) {
	found := make(map[[20]byte]struct{})
	if len(infoHashes) == 0 {
		return found, nil
	}
	for i, h := range infoHashes {
		if len(h) != v1InfoHashLength {
			return nil, fmt.Errorf("%w: infohash %d must be exactly %d bytes, got %d",
				ErrInvalidMetadata, i, v1InfoHashLength, len(h))
		}
	}
	rows, err := s.pool.Query(ctx,
		`SELECT info_hash FROM magneticod.torrents WHERE info_hash = ANY($1)`, infoHashes)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStorageIO, err)
	}
	defer rows.Close()
	for rows.Next() {
		var h []byte
		if err := rows.Scan(&h); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrStorageIO, err)
		}
		if len(h) != v1InfoHashLength {
			return nil, fmt.Errorf("%w: stored infohash has %d bytes", ErrStorageIO, len(h))
		}
		found[[20]byte(h)] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrStorageIO, err)
	}
	return found, nil
}

func (s *pgxStore) Close() error {
	s.encoder.Close()
	s.pool.Close()
	return nil
}
