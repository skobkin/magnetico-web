package persistence

// Explicitly invoked end-to-end search measurement through the Reader against an
// existing disposable database holding real names (#57). It is skipped unless
// MAGNETICO_MEASURE_SEARCH_DSN is set, only reads, and logs no row contents.

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/codec"
)

// measureWalkBudget overrides the reader's walk budget from
// MAGNETICO_MEASURE_WALK_BUDGET. A budget longer than the 60 s request deadline,
// such as 1h, runs every search once: the measurement without the fallback.
func measureWalkBudget(t *testing.T, r *Reader) *Reader {
	if v := os.Getenv("MAGNETICO_MEASURE_WALK_BUDGET"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			t.Fatal(err)
		}
		// statement_timeout counts whole milliseconds, and 0 means no limit.
		if d < time.Millisecond {
			t.Fatalf("MAGNETICO_MEASURE_WALK_BUDGET=%s: the least budget is 1ms", v)
		}
		r.walkBudget = d
	}
	return r
}

func TestMeasureRealSearch(t *testing.T) {
	dsn := os.Getenv("MAGNETICO_MEASURE_SEARCH_DSN")
	if dsn == "" {
		t.Skip("set MAGNETICO_MEASURE_SEARCH_DSN to measure searches on a disposable database")
	}
	ctx := context.Background()

	// A fresh one-connection pool per shape, so no shape inherits the cached
	// plans of another.
	var budget time.Duration // of the last reader; the same for all
	reader := func(t *testing.T) (*Reader, *pgxpool.Pool) {
		cfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		cfg.MaxConns = 1
		cfg.AfterConnect = CalibrateSearchWalk
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal(err)
		}
		// Connect and calibrate before anything is timed.
		if err := pool.Ping(ctx); err != nil {
			t.Fatal(err)
		}
		r := measureWalkBudget(t, NewReader(pool, codec.DefaultLimits()))
		budget = r.walkBudget
		return r, pool
	}

	// Keyset anchors 43 % into each order, as explain-sample.sh takes them.
	anchor := func(col string) *Anchor {
		_, pool := reader(t)
		defer pool.Close()
		var a Anchor
		err := pool.QueryRow(ctx, `SELECT `+col+`, id FROM magneticod.torrents ORDER BY `+col+` DESC, id DESC
		    OFFSET (SELECT count(*) * 43 / 100 FROM magneticod.torrents) LIMIT 1`).Scan(&a.Int, &a.ID)
		if err != nil {
			t.Fatal(err)
		}
		return &a
	}
	byDate, bySize := anchor("discovered_on"), anchor("total_size")

	newest := func(terms ...string) SearchSpec {
		return SearchSpec{Terms: terms, Sort: SortDiscovered, Desc: true, Limit: 50}
	}
	size := func(terms ...string) SearchSpec {
		return SearchSpec{Terms: terms, Sort: SortSize, Desc: true, Limit: 50}
	}
	oldest := func(terms ...string) SearchSpec {
		return SearchSpec{Terms: terms, Sort: SortDiscovered, Limit: 50}
	}
	after := func(s SearchSpec, a *Anchor) SearchSpec { s.After = a; return s }
	byName := func(terms ...string) SearchSpec { return SearchSpec{Terms: terms, Sort: SortName, Limit: 50} }

	for _, shape := range []struct {
		name string
		spec SearchSpec
	}{
		{"empty-newest", newest()},
		{"empty-size", size()},
		{"deep-keyset-newest", after(newest(), byDate)},
		{"deep-keyset-size", after(size(), bySize)},
		{"common-newest", newest("1080p")},
		{"common-size", size("1080p")},
		{"common-name", byName("1080p")},
		{"common-deep-keyset", after(newest("1080p"), byDate)},
		{"mid-newest", newest("flac")},
		{"selective-newest", newest("ddp5")},
		{"rare-single-newest", newest("ubuntu")},
		{"old-format-newest", newest("dvdrip")},
		{"cyrillic-newest", newest("сезон")},
		{"no-hit", newest("zzqxj")},
		{"together-newest", newest("1080p", "x264")},
		{"together-size", size("1080p", "x264")},
		{"rare-mp4-flac-newest", newest("mp4", "flac")},
		{"rare-mp4-flac-size", size("mp4", "flac")},
		{"rare-mp4-flac-oldest", oldest("mp4", "flac")},
		{"rare-mp4-flac-deep-keyset", after(newest("mp4", "flac"), byDate)},
		{"rare-pdf-1080p-newest", newest("pdf", "1080p")},
		{"rare-pdf-1080p-size", size("pdf", "1080p")},
		{"rare-mp3-x265-newest", newest("mp3", "x265")},
		{"rare-epub-720p-newest", newest("epub", "720p")},
		{"three-terms-newest", newest("mp4", "flac", "1080p")},
	} {
		r, pool := reader(t)
		var took []time.Duration
		var rows int
		// One run to warm the cache, then three measured ones.
		for run := range 4 {
			searchCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
			start := time.Now()
			page, err := r.SearchTorrents(searchCtx, shape.spec)
			d := time.Since(start)
			cancel()
			if err != nil {
				t.Errorf("%s: %v", shape.name, err)
				break
			}
			rows = len(page.Items)
			if run > 0 {
				took = append(took, d)
			}
		}
		pool.Close()
		if len(took) == 3 {
			slices.Sort(took)
			t.Logf("| %-28s | %3d rows | %9.1f ms |", shape.name, rows, float64(took[1].Microseconds())/1000)
		}
	}
	// With a '|', so that reader.sh keeps it: an exported override shows.
	t.Logf("| walk budget: %v |", budget)
}
