package torrents

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/skobkin/magnetico-web/codec"
	"github.com/skobkin/magnetico-web/internal/web/search"
)

func TestAnonymousAndRoot(t *testing.T) {
	e := newEnv(t)
	id := e.seed("x", 5, 1, nil)
	c := e.client()
	for _, p := range []string{"/torrents", fmt.Sprintf("/torrents/%d", id)} {
		res := c.get(p)
		if res.StatusCode != 303 || !strings.HasPrefix(res.Header.Get("Location"), "/login?next=") {
			t.Errorf("anonymous GET %s: %d %q", p, res.StatusCode, res.Header.Get("Location"))
		}
	}
	// The JSON file-view endpoints never redirect: 401 problem+json.
	for _, p := range []string{fmt.Sprintf("/torrents/%d/files", id), fmt.Sprintf("/torrents/%d/files/tree", id),
		fmt.Sprintf("/torrents/%d/files?dir=0_1&offset=0&limit=5", id), "/torrents/424242/files/tree"} {
		res := c.get(p)
		if res.StatusCode != 401 || res.Header.Get("Location") != "" || res.Header.Get("Content-Type") != "application/problem+json" {
			t.Errorf("anonymous GET %s: %d %q %q", p, res.StatusCode, res.Header.Get("Location"), res.Header.Get("Content-Type"))
		}
		if strings.Contains(c.body, "tree") && strings.Contains(c.body, `"dirs"`) {
			t.Errorf("anonymous GET %s leaked file data", p)
		}
	}
	if res := c.get("/"); res.StatusCode != 303 || !strings.HasPrefix(res.Header.Get("Location"), "/login") {
		t.Errorf("anonymous GET /: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	c.signIn()
	if res := c.get("/"); res.StatusCode != 200 {
		t.Errorf("GET /: %d %q", res.StatusCode, res.Header.Get("Location"))
	}
	if res := c.do("POST", "/torrents", url.Values{}); res.StatusCode != 405 && res.StatusCode != 403 {
		t.Errorf("POST /torrents: %d", res.StatusCode)
	}
	if res := c.get("/torrents/nope/x"); res.StatusCode != 404 {
		t.Errorf("unknown path: %d", res.StatusCode)
	}
}

func TestSearchPaginationBothDirections(t *testing.T) {
	e := newEnv(t)
	for i := 0; i < 55; i++ {
		e.seed(fmt.Sprintf("item %03d", i), int64(1000+i%7), int64(10_000+i), nil) // size ties
	}
	e.seed("unrelated", 1, 1, nil)
	c := e.signedIn()

	for _, tc := range []struct{ sort, order string }{{"discovered", "desc"}, {"discovered", "asc"}, {"size", "desc"}, {"name", "asc"}, {"name", "desc"}} {
		t.Run(tc.sort+"-"+tc.order, func(t *testing.T) {
			base := "/torrents?q=item&sort=" + tc.sort + "&order=" + tc.order + "&size=20"
			var fwd []int32
			next := base
			var pages [][]int32
			var prevLink string
			for next != "" {
				if res := c.get(next); res.StatusCode != 200 {
					t.Fatalf("%s: %d", next, res.StatusCode)
				}
				ids := c.rowIDs()
				pages = append(pages, ids)
				fwd = append(fwd, ids...)
				prevLink = c.link("prev")
				next = c.link("next")
				for _, l := range []string{next, prevLink} {
					if l != "" && (!strings.Contains(l, "q=item") || !strings.Contains(l, "sort="+tc.sort) ||
						!strings.Contains(l, "order="+tc.order) || !strings.Contains(l, "size=20")) {
						t.Fatalf("link loses parameters: %s", l)
					}
				}
			}
			if len(fwd) != 55 || len(pages) != 3 {
				t.Fatalf("got %d rows in %d pages", len(fwd), len(pages))
			}
			seen := map[int32]bool{}
			for _, id := range fwd {
				if seen[id] {
					t.Fatalf("duplicate %d", id)
				}
				seen[id] = true
			}
			// Backward from the last page reproduces the earlier pages exactly.
			for i := len(pages) - 1; i > 0; i-- {
				if prevLink == "" {
					t.Fatalf("no previous link on page %d", i+1)
				}
				c.get(prevLink)
				if got := c.rowIDs(); !slices.Equal(got, pages[i-1]) {
					t.Fatalf("backward page %d = %v, want %v", i, got, pages[i-1])
				}
				prevLink = c.link("prev")
			}
			if prevLink != "" {
				t.Fatal("first page must have no previous link")
			}
		})
	}
}

const errorCallout = `<div class="callout callout-error" role="alert">`

// calloutProblem tells why body does not show msg as an error that is not
// bound to the search form (#99): an alert callout, with no in-form notice and
// no claim that there are no torrents. It is "" when the page is right.
func calloutProblem(body, msg string) string {
	at := strings.Index(body, errorCallout)
	switch {
	case at < 0:
		return "no error callout"
	case !strings.Contains(body[at:], msg):
		return "the callout lacks " + msg
	case strings.Contains(body, `class="notice`):
		return "it has an in-form notice"
	case strings.Contains(body, "No torrents found"):
		return "it shows the empty state"
	}
	return ""
}

func TestSearchStatesAndErrors(t *testing.T) {
	e := newEnv(t)
	e.seed("ubuntu desktop", 5, 5, nil)
	c := e.signedIn()

	c.get("/torrents?q=nomatchatall")
	if c.res.StatusCode != 200 || !strings.Contains(c.body, "No torrents match") {
		t.Fatalf("empty result: %d", c.res.StatusCode)
	}
	c.get("/torrents?q=ab+ubuntu")
	if !strings.Contains(c.body, "shorter than 3") || !strings.Contains(c.body, "ubuntu") {
		t.Fatal("short words must be reported as ignored")
	}
	for name, q := range map[string]string{"nul": "a%00bcd", "invalid-utf8": "%ff%fe%fdabc", "too-long": strings.Repeat("a", 600)} {
		if res := c.get("/torrents?q=" + q); res.StatusCode != 400 || !strings.Contains(c.body, "not valid") {
			t.Errorf("%s: %d", name, res.StatusCode)
		}
		// A validation error of the search form stays next to it.
		if !strings.Contains(c.body, `<div class="notice error" role="alert">`) || strings.Contains(c.body, "callout-error") {
			t.Errorf("%s: the validation error must be an in-form notice, not a callout", name)
		}
	}
	if res := c.get("/torrents?q=ubuntu&cursor=garbage"); res.StatusCode != 400 || !strings.Contains(c.body, "no longer valid") {
		t.Errorf("bad cursor: %d", res.StatusCode)
	}
	if p := calloutProblem(c.body, "This page link is no longer valid for the current search."); p != "" {
		t.Errorf("bad cursor: %s", p)
	}
	// Info-hash lookup.
	var hash string
	if err := e.pool.QueryRow(tctx(t), `SELECT encode(info_hash,'hex') FROM magneticod.torrents LIMIT 1`).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	c.get("/torrents?q=" + strings.ToUpper(hash))
	if len(c.rowIDs()) != 1 {
		t.Fatal("info-hash lookup must find exactly one row")
	}
	c.get("/torrents?q=" + strings.Repeat("0", 40))
	if !strings.Contains(c.body, "No torrent has that info hash") {
		t.Fatal("missing-hash empty state")
	}
	// Escaping: a hostile name is escaped, not interpreted.
	e.seed(`<script>alert(1)</script> hostile`, 1, 9, nil)
	c.get("/torrents?q=hostile")
	if strings.Contains(c.body, "<script>alert") || !strings.Contains(c.body, "&lt;script&gt;") {
		t.Fatal("name not escaped")
	}
	c.get(`/torrents?q="><script>x</script>`)
	if strings.Contains(c.body, "<script>x") {
		t.Fatal("query echo not escaped")
	}
}

func TestSearchTimeoutBusyAndLoginResponsiveness(t *testing.T) {
	e := newEnv(t, func(o *envOpts) {
		o.searchConc = 1
		o.searchWait = 150 * time.Millisecond
		o.searchTO = 1500 * time.Millisecond
	})
	e.seed("ubuntu", 5, 5, nil)
	c := e.signedIn()

	// Block the torrents table so a real search statement waits on the lock.
	tx, err := e.pool.Begin(tctx(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(tctx(t), `LOCK TABLE magneticod.torrents IN ACCESS EXCLUSIVE MODE`); err != nil {
		t.Fatal(err)
	}

	// A search without a deadline of its own takes the only slot and keeps it
	// until released, however late the requests below are scheduled.
	params, err := search.ParseParams("ubuntu", "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	holdCtx, release := context.WithCancel(context.Background())
	defer release()
	held := make(chan error, 1)
	go func() { _, err := e.search.Search(holdCtx, params); held <- err }()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var n int
		if err := e.pool.QueryRow(tctx(t), `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the holding search never blocked on the lock")
		}
	}

	type out struct {
		code int
		body string
		ra   string
	}
	get := func(cc *client) out {
		cc.get("/torrents?q=ubuntu")
		return out{cc.res.StatusCode, cc.body, cc.res.Header.Get("Retry-After")}
	}
	results := make(chan out, 2)
	for i := 0; i < 2; i++ {
		go func() {
			cc := e.client()
			cc.jar = c.jar
			results <- get(cc)
		}()
	}
	// While a search is stuck, login and other pages stay responsive.
	e.client().signIn()
	for i := 0; i < 2; i++ {
		r := <-results
		if r.code != 503 || !strings.Contains(r.body, "busy") {
			t.Fatalf("with the slot held: %d: %.200s, want busy", r.code, r.body)
		}
		if r.ra != "5" {
			t.Errorf("busy Retry-After %q", r.ra)
		}
		if p := calloutProblem(r.body, "The server is busy."); p != "" {
			t.Errorf("busy page: %s", p)
		}
	}
	select {
	case err := <-held:
		t.Fatalf("the holding search ended early: %v", err)
	default:
	}
	release()
	if err := <-held; !errors.Is(err, context.Canceled) {
		t.Fatalf("released search: %v", err)
	}

	// With the slot free, a search runs into the lock and its own deadline.
	r := get(c)
	if r.code != 503 || !strings.Contains(r.body, "did not finish") {
		t.Fatalf("with the table locked: %d: %.200s, want a timeout", r.code, r.body)
	}
	if r.ra != "30" || strings.Contains(r.body, "not valid") {
		t.Errorf("timeout page: ra=%q", r.ra)
	}
	if p := calloutProblem(r.body, "The search did not finish in the configured time"); p != "" {
		t.Errorf("timeout page: %s", p)
	}
	_ = tx.Rollback(context.Background())
	if res := c.get("/torrents?q=ubuntu"); res.StatusCode != 200 {
		t.Fatalf("search after the lock is released: %d", res.StatusCode)
	}
}

// A failing database answers 503 + Retry-After, as load shedding does, but it is
// a fault: the handler diagnostic and the access line stay at ERROR (load
// shedding is WARN). The torrents table is renamed away to make every read fail.
func TestStorageFaultsAreLoggedAtError(t *testing.T) {
	e := newEnv(t)
	id := e.seed("fault demo", 0, 100, []codec.File{{Path: "a/b.bin", Size: 1}, {Path: "a/c.bin", Size: 2}})
	c := e.signedIn()
	e.exec(`ALTER TABLE magneticod.torrents RENAME TO torrents_gone`)
	for _, tc := range []struct{ name, path, handler string }{
		{"search", "/torrents?q=x", `msg="search storage error"`},
		{"file list", fmt.Sprintf("/torrents/%d/files?dir=", id), `msg="file list storage error"`},
	} {
		e.log.reset()
		res := c.get(tc.path)
		if res.StatusCode != 503 || res.Header.Get("Retry-After") == "" {
			t.Fatalf("%s: %d retry=%q\n%s", tc.name, res.StatusCode, res.Header.Get("Retry-After"), c.body)
		}
		if tc.name == "search" {
			if p := calloutProblem(c.body, "The torrent database is temporarily unavailable."); p != "" {
				t.Errorf("%s: %s", tc.name, p)
			}
		}
		var access, handler string
		for _, l := range strings.Split(e.log.String(), "\n") {
			switch {
			case strings.Contains(l, "msg=request") && strings.Contains(l, "status=503"):
				access = l
			case strings.Contains(l, tc.handler):
				handler = l
			}
		}
		if !strings.Contains(access, "level=ERROR") {
			t.Errorf("%s: access line is not ERROR: %q\n%s", tc.name, access, e.log.String())
		}
		if !strings.Contains(handler, "level=ERROR") {
			t.Errorf("%s: handler diagnostic missing or not ERROR: %q\n%s", tc.name, handler, e.log.String())
		}
	}
}
