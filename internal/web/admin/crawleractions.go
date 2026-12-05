package admin

import (
	"errors"
	"net/http"
	"time"

	"github.com/skobkin/magnetico-web/internal/crawlercred"
	"github.com/skobkin/magnetico-web/internal/web/admin/access"
	"github.com/skobkin/magnetico-web/internal/web/admin/stats"
	"github.com/skobkin/magnetico-web/internal/web/server"
)

// The changes of the crawler registry (#94). They work when the registry lives
// in the web database and the role has the optional write grants.

const (
	noCrawlerAdd     = "Adding is off: the web database role lacks the privilege to register crawlers (see docs/web-deployment.md)."
	noCrawlerChange  = "Changes are off: the web database role lacks the privilege to change crawlers (see docs/web-deployment.md)."
	propagation      = "Running ingest instances apply a change within 60 seconds."
	shownOnceWarning = "The token is shown only now and cannot be recovered. Copy it now."
	setVariableNote  = "Give the token to this crawler as MAGNETICO_CRAWL_INGEST_TOKEN."
)

func (h *Handlers) installCrawlerActions(rt *server.Router) {
	read := func(pattern string, fn http.HandlerFunc) {
		rt.Handle(pattern, server.KindRequest, server.Admin, fn)
	}
	change := func(pattern string, fn http.HandlerFunc) {
		rt.Handle(pattern, server.KindRequest, server.AdminForm, fn)
	}
	change("POST /admin/crawlers", h.addCrawler)
	read("GET /admin/crawlers/{id}/rotate-token", h.crawlerConfirm(rotateConfirmation))
	change("POST /admin/crawlers/{id}/rotate-token", h.rotateCrawler)
	read("GET /admin/crawlers/{id}/disable", h.crawlerConfirm(disableCrawlerConfirmation))
	change("POST /admin/crawlers/{id}/disable", h.setCrawlerEnabled(false, "crawler-disabled"))
	change("POST /admin/crawlers/{id}/enable", h.setCrawlerEnabled(true, "crawler-enabled"))
}

func crawlerPath(id string) string { return "/admin/crawlers/" + id }

func rotateConfirmation(id, name, csrf string) confirmation {
	return confirmation{ID: "rotate-token", Action: crawlerPath(id) + "/rotate-token", Label: "Rotate token", Title: "Rotate the token of " + name + "?",
		Text:    "A new token is created and shown once. The old one stops working on running ingest instances within 60 seconds, so give the crawler the new token.",
		Confirm: "Rotate token", Back: crawlerPath(id), CSRFToken: csrf}
}

func disableCrawlerConfirmation(id, name, csrf string) confirmation {
	return confirmation{ID: "disable", Action: crawlerPath(id) + "/disable", Label: "Disable crawler", Title: "Disable " + name + "?",
		Text:    "Its token is refused, on running ingest instances within 60 seconds. The identity, token and statistics are kept; it can be enabled again.",
		Confirm: "Disable crawler", Back: crawlerPath(id), CSRFToken: csrf}
}

// crawlerFailure is the status and text of a refused crawler change.
func crawlerFailure(err error) (int, string, bool) {
	switch {
	case errors.Is(err, crawlercred.ErrInvalidName):
		return http.StatusBadRequest, err.Error(), true
	case errors.Is(err, crawlercred.ErrNameTaken):
		return http.StatusConflict, err.Error(), true
	case deniedByDatabase(err):
		return http.StatusConflict, noPrivilege, true
	}
	return 0, "", false
}

// readCrawler reads the crawler of the request path; ok=false means the
// response was written.
func (h *Handlers) readCrawler(w http.ResponseWriter, r *http.Request) (access.Principal, stats.CrawlerDetail, bool) {
	var d stats.CrawlerDetail
	p, ok := h.principal(w, r, false)
	if !ok {
		return p, d, false
	}
	id := r.PathValue("id")
	if !canonicalUUID.MatchString(id) {
		h.badRequest(w, r)
		return p, d, false
	}
	d, f, err := h.stats.Crawler(r.Context(), p, id)
	switch {
	case errors.Is(err, stats.ErrNotFound):
		noStore(w)
		h.srv.ErrorPage(w, r, http.StatusNotFound)
	case err != nil:
		h.unavailable(w, r, err)
	case d.Ingest.State != stats.IngestOK:
		h.render(w, r, http.StatusConflict, "admin_crawler", buildCrawlerDetail(h.chrome(r, "crawlers"), viewOverview, d, f, time.Now()))
	default:
		return p, d, true
	}
	return p, d, false
}

func (h *Handlers) crawlerConfirm(build func(id, name, csrf string) confirmation) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		_, d, ok := h.readCrawler(w, r)
		if !ok {
			return
		}
		c := h.chrome(r, "crawlers")
		h.render(w, r, http.StatusOK, "admin_confirm", confirmPage{chrome: c, C: build(d.Crawler.ID, d.Crawler.Name, c.CSRFToken)})
	}
}

// crawlerRefused shows the crawler page with the reason a change was refused.
func (h *Handlers) crawlerRefused(w http.ResponseWriter, r *http.Request, p access.Principal, id string, err error) {
	if errors.Is(err, crawlercred.ErrNotFound) {
		noStore(w)
		h.srv.ErrorPage(w, r, http.StatusNotFound)
		return
	}
	status, text, ok := crawlerFailure(err)
	if !ok {
		h.unavailable(w, r, err)
		return
	}
	d, f, derr := h.stats.Crawler(r.Context(), p, id)
	if derr != nil {
		h.unavailable(w, r, derr)
		return
	}
	pg := buildCrawlerDetail(withError(h.chrome(r, "crawlers"), text), viewOverview, d, f, time.Now())
	if !h.crawlerControls(w, r, p, &pg) {
		return
	}
	h.render(w, r, status, "admin_crawler", pg)
}

// crawlerControls fills the management controls of the crawler page; false
// means the response was written.
func (h *Handlers) crawlerControls(w http.ResponseWriter, r *http.Request, p access.Principal, pg *crawlerDetailPage) bool {
	if pg.Problem != "" {
		return true
	}
	_, change, err := h.store.CrawlerWrites(r.Context(), p)
	if err != nil {
		h.unavailable(w, r, err)
		return false
	}
	if !change {
		pg.NoChange = noCrawlerChange
		return true
	}
	pg.Actions = []confirmation{rotateConfirmation(pg.ID, pg.Name, pg.CSRFToken)}
	if pg.Disabled != "" {
		pg.Enable = crawlerPath(pg.ID) + "/enable"
	} else {
		pg.Actions = append(pg.Actions, disableCrawlerConfirmation(pg.ID, pg.Name, pg.CSRFToken))
	}
	return true
}

func (h *Handlers) addCrawler(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r, false)
	if !ok {
		return
	}
	// The controls are not offered without a usable registry, and a request sent
	// anyway writes nothing (the crawler routes with an id: readCrawler).
	ingest, err := h.stats.IngestStatus(r.Context(), p)
	if err != nil {
		h.unavailable(w, r, err)
		return
	}
	if ingest.State != stats.IngestOK {
		h.renderCrawlers(w, r, p, stats.Cursor{}, http.StatusConflict, h.chrome(r, "crawlers"))
		return
	}
	c, err := h.actions.Manager.AddCrawler(r.Context(), p, r.PostFormValue("name"))
	h.stats.InvalidateCrawlers()
	if err != nil {
		status, text, ok := crawlerFailure(err)
		if !ok {
			h.unavailable(w, r, err)
			return
		}
		h.renderCrawlers(w, r, p, stats.Cursor{}, status, withError(h.chrome(r, "crawlers"), text))
		return
	}
	h.secret(w, r, secretPageData{
		chrome: h.chrome(r, "crawlers"), Title: "Crawler " + c.Name + " added", Warning: shownOnceWarning,
		Fields: []secretField{{"Crawler id", c.ID}, {"Token", c.Token}},
		Notes:  []string{setVariableNote, "A new token is accepted immediately."},
		Back:   crawlerPath(c.ID),
	})
}

func (h *Handlers) rotateCrawler(w http.ResponseWriter, r *http.Request) {
	p, d, ok := h.readCrawler(w, r)
	if !ok {
		return
	}
	c, err := h.actions.Manager.RotateCrawlerToken(r.Context(), p, d.Crawler.ID)
	h.stats.InvalidateCrawlers()
	if err != nil {
		h.crawlerRefused(w, r, p, d.Crawler.ID, err)
		return
	}
	notes := []string{setVariableNote, "The old token stops working on running ingest instances within 60 seconds; the new one is accepted immediately."}
	if d.Crawler.DisabledAt != nil {
		notes = append(notes, "The crawler is disabled: the token is refused until it is enabled.")
	}
	h.secret(w, r, secretPageData{
		chrome: h.chrome(r, "crawlers"), Title: "New token for " + c.Name, Warning: shownOnceWarning,
		Fields: []secretField{{"Crawler id", c.ID}, {"Token", c.Token}}, Notes: notes, Back: crawlerPath(c.ID),
	})
}

func (h *Handlers) setCrawlerEnabled(enabled bool, done string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, d, ok := h.readCrawler(w, r)
		if !ok {
			return
		}
		id := d.Crawler.ID
		err := h.actions.Manager.SetCrawlerEnabled(r.Context(), p, id, enabled)
		h.stats.InvalidateCrawlers()
		if err != nil {
			h.crawlerRefused(w, r, p, id, err)
			return
		}
		seeOther(w, crawlerPath(id)+"?done="+done)
	}
}
