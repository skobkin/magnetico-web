package torrents

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/skobkin/magnetico-web/internal/web/search"
	"github.com/skobkin/magnetico-web/persistence"
)

// countingSearch and countingDetails count every call into the torrent store.
type countingSearch struct {
	Searcher
	n *atomic.Int64
}

func (c countingSearch) Search(ctx context.Context, p search.Params) (search.Result, error) {
	c.n.Add(1)
	return c.Searcher.Search(ctx, p)
}

type countingDetails struct {
	Details
	n *atomic.Int64
}

func (c countingDetails) TorrentByID(ctx context.Context, id int32) (persistence.Torrent, error) {
	c.n.Add(1)
	return c.Details.TorrentByID(ctx, id)
}

// Opening the site (the exact root, also the destination after sign-in) shows
// the search form and a link to the latest torrents without querying the
// torrent store; the latest torrents are one click (or an empty search) away.
func TestLandingRunsNoTorrentQuery(t *testing.T) {
	var calls atomic.Int64
	e := newEnv(t, func(o *envOpts) {
		o.deps = func(d *Deps) {
			d.Search = countingSearch{Searcher: d.Search, n: &calls}
			d.Details = countingDetails{Details: d.Details, n: &calls}
		}
	})
	e.seed("landing needle", 5, 1, nil)
	c := e.client()
	c.signIn()
	if loc := c.res.Header.Get("Location"); loc != "/" {
		t.Fatalf("sign-in redirects to %q, want /", loc)
	}

	if res := c.get("/"); res.StatusCode != 200 {
		t.Fatalf("GET /: %d", res.StatusCode)
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("the landing page made %d torrent store calls, want 0", n)
	}
	for _, want := range []string{
		`<form class="searchbox" method="get" action="/torrents" role="search">`,
		`name="q" value=""`,
		`<a class="btn small" href="/torrents">Latest torrents`,
		`Search rules`,
		`<a href="/">Search</a>`,
	} {
		if !strings.Contains(c.body, want) {
			t.Errorf("landing page lacks %q", want)
		}
	}
	if strings.Contains(c.body, "landing needle") || strings.Contains(c.body, "<table") {
		t.Error("the landing page must not list torrents")
	}

	// An empty search still lists the latest torrents.
	if res := c.get("/torrents?q="); res.StatusCode != 200 || !strings.Contains(c.body, "landing needle") ||
		!strings.Contains(c.body, "Latest torrents</h2>") {
		t.Fatalf("empty search: %d", res.StatusCode)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("store calls after one search = %d, want 1", n)
	}
}
