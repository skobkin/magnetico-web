package cli

// MAGNETICO_WEB_SEARCH_WALK_BUDGET reaches the search of the running service
// (#57): the in-process service is the binary's own wiring.

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/opflags"
)

func TestSearchWalkBudgetSettingReachesTheSearch(t *testing.T) {
	s := newHarnessSec(t, nil)
	s.web.stop()

	for _, tt := range []struct {
		name string
		mod  func(o *opflags.WebOptions)
		// second says whether the search is run again; not before earliest.
		second   bool
		earliest time.Duration
	}{
		{"options that name no budget keep the default", nil, true, 0},
		{"a longer budget", func(o *opflags.WebOptions) { o.SearchWalkBudget = 2 * time.Second }, true, 1500 * time.Millisecond},
		{"off", func(o *opflags.WebOptions) { o.SearchFallbackDisabled = true }, false, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s.web = startInprocWeb(t, s.dsn, tt.mod)
			defer s.web.stop()
			b := s.login("alice", secUserPW)
			ctx := context.Background()
			lock, err := pgx.Connect(ctx, s.dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = lock.Close(ctx) }()
			// A search waits for this lock, so each of its statements runs into
			// its timeout and can be seen while it waits.
			if _, err := lock.Exec(ctx, `BEGIN; LOCK TABLE magneticod.torrents IN ACCESS EXCLUSIVE MODE`); err != nil {
				t.Fatal(err)
			}
			obs, err := pgx.Connect(ctx, s.dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = obs.Close(ctx) }()
			waiting := func(like string) bool {
				var n int
				if err := obs.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
				    WHERE datname = current_database() AND pid <> pg_backend_pid()
				      AND wait_event_type = 'Lock' AND query LIKE $1`, like).Scan(&n); err != nil {
					t.Fatal(err)
				}
				return n > 0
			}

			req, err := http.NewRequest("GET", b.base+"/torrents?q=needle", nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range b.c.Jar.Cookies(req.URL) {
				req.AddCookie(c)
			}
			status := make(chan int, 1)
			start := time.Now()
			go func() {
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					status <- -1
					return
				}
				_ = resp.Body.Close()
				status <- resp.StatusCode
			}()

			for !waiting("%FROM magneticod.torrents WHERE name ILIKE%") {
				if time.Since(start) > 10*time.Second {
					t.Fatal("the search never reached the table lock")
				}
				time.Sleep(10 * time.Millisecond)
			}
			// The second statement orders by expressions. How long after the start
			// of its transaction it began is read from the server, so that a late
			// test goroutine does not change the answer.
			secondAfter := func() (time.Duration, bool) {
				var sec float64
				err := obs.QueryRow(ctx, `SELECT EXTRACT(EPOCH FROM query_start - xact_start)::float8 FROM pg_stat_activity
				    WHERE datname = current_database() AND pid <> pg_backend_pid()
				      AND wait_event_type = 'Lock' AND query LIKE '%+ 0 DESC%'`).Scan(&sec)
				if errors.Is(err, pgx.ErrNoRows) {
					return 0, false
				}
				if err != nil {
					t.Fatal(err)
				}
				return time.Duration(sec * float64(time.Second)), true
			}
			// A second run is waited for; its absence is watched for a while.
			limit := 2 * time.Second
			if tt.second {
				limit = 30 * time.Second
			}
			var seen time.Duration
			var again bool
			for watch := time.Now(); !again && time.Since(watch) < limit; {
				if seen, again = secondAfter(); !again {
					time.Sleep(10 * time.Millisecond)
				}
			}
			switch {
			case tt.second && !again:
				t.Error("the search was not run a second time")
			case tt.second && (seen < tt.earliest || seen >= tt.earliest+2*time.Second):
				t.Errorf("run again after %v, want from %v to under %v", seen, tt.earliest, tt.earliest+2*time.Second)
			case !tt.second && again:
				t.Errorf("run again after %v, want one run", seen)
			}

			if _, err := lock.Exec(ctx, `ROLLBACK`); err != nil {
				t.Fatal(err)
			}
			if code := <-status; code != http.StatusOK {
				t.Errorf("search: status %d", code)
			}
		})
	}
}
