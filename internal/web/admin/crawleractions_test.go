package admin

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/skobkin/magnetico-web/internal/crawlercred"
	"github.com/skobkin/magnetico-web/internal/ingest/pgqueue"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	"github.com/skobkin/magnetico-web/internal/web/accounts"
	"github.com/skobkin/magnetico-web/internal/web/admin/manage"
)

var tokenOnPage = regexp.MustCompile(`mgc_[A-Za-z0-9_-]{20,}`)

// withIngest puts the ingest schema into the test database and lets the
// changes reach its registry.
func withIngest(t *testing.T) func(*actionEnv) {
	return func(e *actionEnv) {
		t.Helper()
		if err := pgqueue.InitSchema(e.ctx, e.dsn); err != nil {
			t.Fatal(err)
		}
		e.actions.Manager = manage.New(manage.Config{Accounts: e.store, Crawlers: crawlercred.New(e.pool),
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	}
}

func (e *actionEnv) known(token string) bool {
	e.t.Helper()
	_, err := crawlercred.New(e.pool).LookupDigest(e.ctx, crawlercred.Digest(token))
	if err != nil && !errors.Is(err, crawlercred.ErrNotFound) {
		e.t.Fatal(err)
	}
	return err == nil
}

// secretOnce posts a change that shows a crawler token and returns it.
func (e *actionEnv) secretOnce(path string, form url.Values) (token, page string) {
	e.t.Helper()
	rec := e.do("POST", path, form)
	if rec.Code != http.StatusOK {
		e.t.Fatalf("POST %s: %d %s", path, rec.Code, rec.Body)
	}
	h := rec.Header()
	if h.Get("Cache-Control") != "private, no-store" || h.Get("Referrer-Policy") != "no-referrer" {
		e.t.Errorf("POST %s: headers %v", path, h)
	}
	page = rec.Body.String()
	if token = tokenOnPage.FindString(page); token == "" {
		e.t.Fatalf("POST %s: no token on the page:\n%s", path, page)
	}
	return token, page
}

func TestCrawlersAreAddedRotatedDisabledAndEnabled(t *testing.T) {
	e := newActionEnv(t, withIngest(t))
	// Read before the change: the cached list must not hide it.
	contains(t, e.get("/admin/crawlers"), `<form method="post" action="/admin/crawlers"`, `name="name"`, "No crawler is registered")

	first, page := e.secretOnce("/admin/crawlers", url.Values{"name": {"node-1"}})
	var id string
	if err := e.pool.QueryRow(e.ctx, `SELECT crawler_id::text FROM magnetico_ingest.crawlers`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	path := "/admin/crawlers/" + id
	contains(t, page, id, "MAGNETICO_CRAWL_INGEST_TOKEN", "shown only now", `href="`+path+`"`)
	if !e.known(first) {
		t.Fatal("the token on the page is not the crawler's")
	}
	list := e.get("/admin/crawlers")
	contains(t, list, "node-1")
	lacks(t, list, first)

	e.refused("/admin/crawlers", url.Values{"name": {"NODE-1"}}, http.StatusConflict, "already exists")
	e.refused("/admin/crawlers", url.Values{"name": {"bad name"}}, http.StatusBadRequest, "invalid crawler name")
	e.refused("/admin/crawlers", url.Values{}, http.StatusBadRequest, "invalid crawler name")

	detail := e.get(path)
	contains(t, detail, `action="`+path+`/rotate-token"`, `action="`+path+`/disable"`, "within 60 seconds")
	lacks(t, detail, "Enable crawler", first)
	contains(t, e.get(path+"/rotate-token"), `<form method="post" action="`+path+`/rotate-token"`, "node-1")
	contains(t, e.get(path+"/disable"), `<form method="post" action="`+path+`/disable"`, "node-1")

	second, page := e.secretOnce(path+"/rotate-token", url.Values{})
	contains(t, page, "The old token stops working")
	if second == first || e.known(first) || !e.known(second) {
		t.Fatal("the token was not replaced")
	}

	contains(t, e.change(path+"/disable", nil, path+"?done=crawler-disabled"), "The crawler was disabled", "Enable crawler", "disabled")
	contains(t, e.change(path+"/enable", nil, path+"?done=crawler-enabled"), "The crawler was enabled", `action="`+path+`/disable"`)

	missing := "/admin/crawlers/00000000-0000-4000-8000-000000000000"
	for _, p := range []string{missing + "/disable", missing + "/enable", missing + "/rotate-token"} {
		e.refused(p, nil, http.StatusNotFound, "")
	}
	for _, p := range []string{missing + "/disable", missing + "/rotate-token"} {
		if rec := e.do("GET", p, nil); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", p, rec.Code)
		}
	}
	e.refused("/admin/crawlers/nope/disable", nil, http.StatusBadRequest, "")
}

// A role that may only read the registry sees disabled controls and why.
func TestCrawlerControlsAreOffWithoutTheGrants(t *testing.T) {
	var id string
	e := newActionEnv(t, withIngest(t), func(e *actionEnv) {
		c, err := crawlercred.New(e.pool).Add(e.ctx, "node-1")
		if err != nil {
			t.Fatal(err)
		}
		id = c.ID
		pool := readerRole(t, e, []string{"magnetico_web", "magnetico_ingest"},
			`GRANT SELECT (crawler_id, name, enabled, created_at, token_rotated_at, disabled_at) ON magnetico_ingest.crawlers TO %s`,
			`GRANT SELECT (id, reason_code, detail, attempts, payload_bytes, received_at, quarantined_at) ON magnetico_ingest.quarantine TO %s`)
		e.readPool = pool
		e.actions.Manager = manage.New(manage.Config{Accounts: accounts.New(pool), Crawlers: crawlercred.New(pool),
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	})
	list := e.get("/admin/crawlers")
	contains(t, list, "lacks the privilege", `<button type="submit" class="btn primary" disabled`)
	detail := e.get("/admin/crawlers/" + id)
	contains(t, detail, "lacks the privilege")
	lacks(t, detail, `data-confirm="rotate-token"`, `data-confirm="disable"`)
	e.refused("/admin/crawlers", url.Values{"name": {"node-2"}}, http.StatusConflict, "lacks the privilege")
	e.refused("/admin/crawlers/"+id+"/disable", nil, http.StatusConflict, "lacks the privilege")
}

// A registry the pages cannot use is not written either: the same answer for a
// POST sent without them (a page left open, or a request made by hand).
func TestCrawlerChangesNeedAUsableIngestSchema(t *testing.T) {
	t.Run("incompatible", func(t *testing.T) {
		var id string
		e := newActionEnv(t, withIngest(t), func(e *actionEnv) {
			c, err := crawlercred.New(e.pool).Add(e.ctx, "node-1")
			if err != nil {
				t.Fatal(err)
			}
			id = c.ID
			// Incompatible, although every statement of the changes would run.
			e.exec(`ALTER TABLE magnetico_ingest.quarantine DROP COLUMN detail`)
		})
		for _, p := range []string{"/admin/crawlers", "/admin/crawlers/" + id + "/disable", "/admin/crawlers/" + id + "/enable", "/admin/crawlers/" + id + "/rotate-token"} {
			e.refused(p, url.Values{"name": {"node-2"}}, http.StatusConflict, "not compatible")
		}
		if n := e.count(`SELECT count(*) FROM magnetico_ingest.crawlers WHERE enabled AND token_rotated_at IS NULL`); n != 1 {
			t.Errorf("%d untouched crawlers, want the 1 there was", n)
		}
		if n := e.count(`SELECT count(*) FROM magnetico_ingest.crawlers`); n != 1 {
			t.Errorf("%d crawlers, want 1", n)
		}
	})
	t.Run("missing", func(t *testing.T) {
		e := newActionEnv(t, func(e *actionEnv) {
			e.actions.Manager = manage.New(manage.Config{Accounts: e.store, Crawlers: crawlercred.New(e.pool),
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
		})
		id := "/admin/crawlers/00000000-0000-4000-8000-000000000000"
		for _, p := range []string{"/admin/crawlers", id + "/disable", id + "/enable", id + "/rotate-token"} {
			e.refused(p, url.Values{"name": {"node-2"}}, http.StatusConflict, "does not exist in this database")
		}
	})
}

// readerRole creates a role with USAGE on schemas, SELECT on the web schema and
// the extra grants, and returns a pool that connects as it.
func readerRole(t *testing.T, e *actionEnv, schemas []string, extra ...string) *pgxpool.Pool {
	t.Helper()
	role := pgtest.QuoteIdent("adm_" + pgtest.RandomSuffix())
	e.exec(`CREATE ROLE ` + role + ` LOGIN`)
	t.Cleanup(func() {
		_, _ = e.pool.Exec(context.Background(), `DROP OWNED BY `+role)
		_, _ = e.pool.Exec(context.Background(), `DROP ROLE `+role)
	})
	e.exec(`GRANT USAGE ON SCHEMA ` + strings.Join(schemas, ", ") + ` TO ` + role)
	e.exec(`GRANT SELECT ON ALL TABLES IN SCHEMA magnetico_web TO ` + role)
	for _, g := range extra {
		e.exec(strings.ReplaceAll(g, "%s", role))
	}
	cfg, err := pgxpool.ParseConfig(e.dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.User = strings.Trim(role, `"`)
	pool, err := pgxpool.NewWithConfig(e.ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}
