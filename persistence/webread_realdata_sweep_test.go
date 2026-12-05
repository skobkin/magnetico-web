package persistence

import (
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/codec"
)

// TestMeasureRealSearchSweep looks for searches the fallback makes slower: it
// runs every pair and every single one of a set of generic words with and
// without it, and reports the totals and each search that got worse.
func TestMeasureRealSearchSweep(t *testing.T) {
	dsn := os.Getenv("MAGNETICO_MEASURE_SEARCH_DSN")
	if dsn == "" {
		t.Skip("set MAGNETICO_MEASURE_SEARCH_DSN to measure searches on a disposable database")
	}
	ctx := context.Background()
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns = 1
	cfg.AfterConnect = CalibrateSearchWalk
	// One connection each, so that neither inherits the other's cached plans.
	reader := func() *Reader {
		pool, err := pgxpool.NewWithConfig(ctx, cfg.Copy())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(pool.Close)
		// Connect and calibrate before anything is timed.
		if err := pool.Ping(ctx); err != nil {
			t.Fatal(err)
		}
		return NewReader(pool, codec.DefaultLimits())
	}
	bounded, walkOnly := reader(), reader()
	measureWalkBudget(t, bounded)
	walkOnly.walkBudget = time.Hour // never leaves room for a fallback

	words := []string{
		"1080p", "720p", "2160p", "x264", "x265", "hevc", "web", "hdtv", "dvdrip", "xvid", "bluray", "mp3", "mp4",
		"mkv", "flac", "pdf", "epub", "iso", "xxx", "season", "complete", "the", "2019", "multi", "rus",
	}
	var searches [][]string
	for i, a := range words {
		searches = append(searches, []string{a})
		for _, b := range words[i+1:] {
			searches = append(searches, []string{a, b})
		}
	}
	measure := func(r *Reader, spec SearchSpec) time.Duration {
		var took []time.Duration
		for run := range 4 {
			searchCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
			start := time.Now()
			_, err := r.SearchTorrents(searchCtx, spec)
			d := time.Since(start)
			cancel()
			if err != nil {
				t.Fatalf("%v: %v", spec.Terms, err)
			}
			if run > 0 {
				took = append(took, d)
			}
		}
		slices.Sort(took)
		return took[1]
	}
	var before, after []time.Duration
	worse := 0
	for _, terms := range searches {
		for _, sort := range []SortKey{SortDiscovered, SortSize} {
			spec := SearchSpec{Terms: terms, Sort: sort, Desc: true, Limit: 50}
			b, a := measure(walkOnly, spec), measure(bounded, spec)
			before, after = append(before, b), append(after, a)
			if a > b*3/2+10*time.Millisecond {
				worse++
				t.Logf("worse: %v sort %d: %v -> %v", terms, sort, b.Round(time.Millisecond), a.Round(time.Millisecond))
			}
		}
	}
	for _, set := range []struct {
		name string
		d    []time.Duration
	}{{"without fallback", before}, {"with fallback", after}} {
		slices.Sort(set.d)
		n := len(set.d)
		slow := 0
		for _, d := range set.d {
			if d > 100*time.Millisecond {
				slow++
			}
		}
		t.Logf("%s: %d searches, p50 %v, p90 %v, p99 %v, max %v, over 100 ms: %d", set.name, n,
			set.d[n/2].Round(time.Millisecond/10), set.d[n*9/10].Round(time.Millisecond),
			set.d[n*99/100].Round(time.Millisecond), set.d[n-1].Round(time.Millisecond), slow)
	}
	t.Logf("searches made worse (over 1.5x + 10 ms): %d", worse)
	t.Logf("walk budget with fallback: %v", bounded.walkBudget)
}
