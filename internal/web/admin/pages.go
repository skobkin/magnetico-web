package admin

import (
	"encoding/base64"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/skobkin/magnetico-web/internal/web/admin/access"
	"github.com/skobkin/magnetico-web/internal/web/admin/data"
	"github.com/skobkin/magnetico-web/internal/web/admin/stats"
	"github.com/skobkin/magnetico-web/internal/web/server"
)

func init() {
	extraTabs = []struct{ key, label, href string }{
		{"crawlers", "Crawlers", "/admin/crawlers"},
		{"quarantine", "Quarantine", "/admin/quarantine"},
		{"users", "Users", "/admin/users"},
		{"invitations", "Invitations", "/admin/invitations"},
		{"trackers", "Trackers", "/admin/trackers"},
	}
}

func (h *Handlers) installPages(rt *server.Router) {
	rt.Handle("GET /admin/crawlers", server.KindRequest, server.Admin, http.HandlerFunc(h.crawlersPage))
	rt.Handle("GET /admin/quarantine", server.KindRequest, server.Admin, http.HandlerFunc(h.quarantinePage))
	rt.Handle("GET /admin/users", server.KindRequest, server.Admin, http.HandlerFunc(h.usersPage))
	rt.Handle("GET /admin/invitations", server.KindRequest, server.Admin, http.HandlerFunc(h.invitationsPage))
	rt.Handle("GET /admin/trackers", server.KindRequest, server.Admin, http.HandlerFunc(h.trackersPage))
}

// ---- cursors and parameters (strict) -------------------------------------------------------

var (
	cursorAlphabet = regexp.MustCompile(`^[A-Za-z0-9_-]{1,100}$`)
	nameCursor     = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

// encodeName and decodeName are the opaque keyset cursor of the crawlers list.
func encodeName(name string) string { return base64.RawURLEncoding.EncodeToString([]byte(name)) }

func decodeName(s string) (string, bool) {
	if !cursorAlphabet.MatchString(s) {
		return "", false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil || !nameCursor.Match(b) {
		return "", false
	}
	return string(b), true
}

func encodeID(id int64) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(id, 10)))
}

func decodeID(s string) (int64, bool) {
	if !cursorAlphabet.MatchString(s) {
		return 0, false
	}
	b, err := base64.RawURLEncoding.Strict().DecodeString(s)
	if err != nil || len(b) == 0 || len(b) > 19 || (len(b) > 1 && b[0] == '0') {
		return 0, false
	}
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(string(b), 10, 64)
	if err != nil || n <= 0 || n >= 1<<62 {
		return 0, false
	}
	return n, true
}

// param returns the single value of a query parameter; more than one value, or
// one longer than max bytes, is invalid.
func param(r *http.Request, key string, max int) (string, bool) {
	vs := r.URL.Query()[key]
	switch {
	case len(vs) == 0:
		return "", true
	case len(vs) > 1 || len(vs[0]) > max:
		return "", false
	}
	return vs[0], true
}

func (h *Handlers) badRequest(w http.ResponseWriter, r *http.Request) {
	noStore(w)
	h.srv.ErrorPage(w, r, http.StatusBadRequest)
}

func (h *Handlers) unavailable(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() == nil {
		h.srv.Logger().Warn("admin page failed", "request_id", server.RequestID(r.Context()), "error_type", errType(err))
	}
	w.Header().Set("Retry-After", "5")
	noStore(w)
	h.srv.ErrorPage(w, r, http.StatusServiceUnavailable)
}

// readAt formats the time a cached answer was read, in UTC to the second.
func readAt(t time.Time) string { return t.UTC().Format("2006-01-02 15:04:05 UTC") }

func ts(t time.Time) string { return t.UTC().Format("2006-01-02 15:04") }

func optTS(t *time.Time) string {
	if t == nil {
		return dash
	}
	return ts(*t)
}

// ---- crawlers ------------------------------------------------------------------------------

// crawlerView is one row of the crawlers list. The list stays narrow: name,
// state, last contact and the main totals. Counts and sizes are compact with
// the exact value in a tooltip; times are relative with the UTC time in one.
type crawlerView struct {
	ID, ShortID, Name, State, StateClass string
	Disabled                             *tipped // nil: not disabled, or the time is unknown
	Connected                            bool
	LastSeen                             tipped
	LastIP                               string
	Received, Enqueued, Bytes, Rejected  tipped
	// Telemetry is the freshness of the crawler's telemetry with its age;
	// Version the reported version (crawler-telemetry-v1 §8.1).
	Telemetry, TelemetryClass, Version string
}

type crawlersPage struct {
	chrome
	Problem        string
	Items          []crawlerView
	NextHref       string
	StatsAvailable bool
	// TelemetryAvailable: the telemetry columns can be filled.
	TelemetryAvailable bool
	// Stale and FetchedAt say how current the page is: the data may come from
	// the cache, and after a failed refresh it is the last known good.
	Stale     bool
	FetchedAt string
	// NoAdd says why a crawler cannot be added; empty if it can.
	NoAdd string
}

func (h *Handlers) crawlersPage(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r, false)
	if !ok {
		return
	}
	after := stats.Cursor{}
	if v, ok := param(r, "after", 100); !ok {
		h.badRequest(w, r)
		return
	} else if v != "" {
		name, ok := decodeName(v)
		if !ok {
			h.badRequest(w, r)
			return
		}
		after.Name = name
	}
	h.renderCrawlers(w, r, p, after, http.StatusOK, h.chrome(r, "crawlers"))
}

func (h *Handlers) renderCrawlers(w http.ResponseWriter, r *http.Request, p access.Principal, after stats.Cursor, status int, c chrome) {
	page, f, err := h.stats.Crawlers(r.Context(), p, after)
	if err != nil {
		h.unavailable(w, r, err)
		return
	}
	pg := buildCrawlersPage(c, page, f, time.Now())
	if pg.Problem == "" {
		add, _, err := h.store.CrawlerWrites(r.Context(), p)
		if err != nil {
			h.unavailable(w, r, err)
			return
		}
		if !add {
			pg.NoAdd = noCrawlerAdd
		}
	}
	h.render(w, r, status, "admin_crawlers", pg)
}

// buildCrawlersPage turns one page of the registry into its view; relative
// times are measured from now (the moment the page is served).
func buildCrawlersPage(c chrome, page stats.CrawlerPage, f stats.Freshness, now time.Time) crawlersPage {
	pg := crawlersPage{chrome: c, StatsAvailable: page.StatsAvailable, TelemetryAvailable: page.TelemetryAvailable, Stale: f.Stale, FetchedAt: readAt(f.FetchedAt)}
	if page.Ingest.State != stats.IngestOK {
		pg.Problem = ingestProblem("crawler registry", page.Ingest)
		return pg
	}
	for _, c := range page.Items {
		v := crawlerView{ID: c.ID, ShortID: shortID(c.ID), Name: c.Name}
		if c.DisabledAt != nil {
			d := relTime(*c.DisabledAt, now)
			v.Disabled = &d
		}
		// Four different things: disabled, inactive, never connected and unknown.
		switch c.ActivityClass(page.StatsAvailable) {
		case stats.ActivityActive:
			v.State, v.StateClass = "active", "ok"
		case stats.ActivityInactive:
			v.State, v.StateClass = "inactive", "warning"
		case stats.ActivityNever:
			v.State, v.StateClass = "never connected", "pending"
		case stats.ActivityDisabled:
			v.State, v.StateClass = "disabled", "error"
		default:
			v.State, v.StateClass = "activity unavailable", "pending"
		}
		if a := c.Activity; a != nil {
			v.Connected = true
			v.LastSeen, v.LastIP = relTime(a.LastSeen, now), orDash(a.LastIP)
			v.Received, v.Enqueued, v.Bytes, v.Rejected = tipCount(a.Received), tipCount(a.Enqueued), tipBytes(a.BytesBody), tipCount(a.Rejected)
		}
		switch t := c.Telemetry; {
		case !page.TelemetryAvailable:
			v.Telemetry, v.TelemetryClass, v.Version = stats.TelemetryUnavailable.String(), telemetryClass(stats.TelemetryUnavailable), dash
		case t == nil:
			v.Telemetry, v.TelemetryClass, v.Version = stats.TelemetryNone.String(), telemetryClass(stats.TelemetryNone), dash
		default:
			v.Telemetry, v.TelemetryClass, v.Version = t.State.String()+" · "+fmtDuration(t.Age)+" ago", telemetryClass(t.State), t.Version
		}
		pg.Items = append(pg.Items, v)
	}
	if page.Next != nil {
		pg.NextHref = "/admin/crawlers?after=" + encodeName(page.Next.Name)
	}
	return pg
}

func orDash(s string) string {
	if s == "" {
		return dash
	}
	return s
}

// ingestProblem explains an unusable ingest schema in names only.
func ingestProblem(what string, st stats.IngestStatus) string {
	switch st.State {
	case stats.IngestMissing:
		return "The ingest schema does not exist in this database, so the " + what + " cannot be shown. Run `magnetico migrate ingest-schema-init`."
	case stats.IngestIncompatible:
		return "The ingest schema is not compatible with this version (" + strings.Join(st.Missing, ", ") +
			"), so the " + what + " cannot be shown. An older development schema is reinitialised by hand: see UPGRADE.md."
	}
	return "The web database role lacks privileges needed for the " + what + ": " + strings.Join(st.Missing, "; ") + " (see docs/web-deployment.md)."
}

// ---- quarantine ----------------------------------------------------------------------------

type quarantineView struct {
	ID, Reason, Detail, Attempts, Size, Received, Quarantined, Age string
}

type quarantinePage struct {
	chrome
	Problem  string
	Items    []quarantineView
	NextHref string
}

func (h *Handlers) quarantinePage(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r, false)
	if !ok {
		return
	}
	var after int64
	if v, ok := param(r, "after", 100); !ok {
		h.badRequest(w, r)
		return
	} else if v != "" {
		if after, ok = decodeID(v); !ok {
			h.badRequest(w, r)
			return
		}
	}
	pg := quarantinePage{chrome: h.chrome(r, "quarantine")}
	st, err := h.stats.IngestStatus(r.Context(), p)
	if err != nil {
		h.unavailable(w, r, err)
		return
	}
	if st.State != stats.IngestOK {
		pg.Problem = ingestProblem("quarantine", st)
		h.render(w, r, http.StatusOK, "admin_quarantine", pg)
		return
	}
	page, err := h.store.Quarantine(r.Context(), p, after)
	if err != nil {
		h.unavailable(w, r, err)
		return
	}
	now := time.Now()
	for _, q := range page.Items {
		pg.Items = append(pg.Items, quarantineView{ID: strconv.FormatInt(q.ID, 10), Reason: q.Reason, Detail: q.Detail, Attempts: strconv.Itoa(int(q.Attempts)),
			Size: bytesIEC(int64(q.PayloadBytes)), Received: ts(q.ReceivedAt), Quarantined: ts(q.QuarantinedAt), Age: fmtDuration(now.Sub(q.QuarantinedAt))})
	}
	if page.Next != 0 {
		pg.NextHref = "/admin/quarantine?after=" + encodeID(page.Next)
	}
	h.render(w, r, http.StatusOK, "admin_quarantine", pg)
}

// ---- users ---------------------------------------------------------------------------------

type userView struct {
	ID, Username, Email, EmailState, Role, Active, ActiveClass, Created, LastLogin, InvitedBy string
	InvitedByID                                                                               int64 // 0 if none
}

func buildUserView(u data.UserRow) userView {
	v := userView{ID: strconv.FormatInt(u.ID, 10), Username: u.Username, Email: orDash(u.Email), Role: u.Role, Created: ts(u.CreatedAt),
		LastLogin: optTS(u.LastLoginAt), InvitedBy: orDash(u.InvitedBy), InvitedByID: u.InvitedByID, Active: "active", ActiveClass: "ok"}
	switch {
	case u.Email == "":
		v.EmailState = "none"
	case u.EmailVerifiedAt != nil:
		v.EmailState = "verified"
	default:
		v.EmailState = "unverified"
	}
	if !u.Active {
		v.Active, v.ActiveClass = "disabled", "warning"
	}
	return v
}

type usersPage struct {
	chrome
	Query    string
	Items    []userView
	NextHref string
}

func (h *Handlers) usersPage(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r, false)
	if !ok {
		return
	}
	q, ok := param(r, "q", 4*data.MaxSearch)
	if !ok || data.ValidSearch(q) != nil {
		h.badRequest(w, r)
		return
	}
	var after int64
	if v, ok := param(r, "after", 100); !ok {
		h.badRequest(w, r)
		return
	} else if v != "" {
		if after, ok = decodeID(v); !ok {
			h.badRequest(w, r)
			return
		}
	}
	page, err := h.store.Users(r.Context(), p, q, after)
	if err != nil {
		if errors.Is(err, data.ErrBadInput) {
			h.badRequest(w, r)
			return
		}
		h.unavailable(w, r, err)
		return
	}
	pg := usersPage{chrome: h.chrome(r, "users"), Query: q}
	for _, u := range page.Items {
		pg.Items = append(pg.Items, buildUserView(u))
	}
	if page.Next != 0 {
		href := "/admin/users?after=" + encodeID(page.Next)
		if q != "" {
			href += "&q=" + urlQueryEscape(q)
		}
		pg.NextHref = href
	}
	h.render(w, r, http.StatusOK, "admin_users", pg)
}

// ---- invitations ---------------------------------------------------------------------------

type invitationView struct {
	ID, Owner, UsedBy, Status, StatusClass, Created, Used, Expires, Revoked string
	OwnerID, UsedByID                                                       int64
	Revoke                                                                  *confirmation // nil: not revocable
}

func buildInvitationView(i data.InvitationRow) invitationView {
	cls := map[string]string{"used": "ok", "unused": "ok", "expired": "warning", "revoked": "error"}[i.Status]
	return invitationView{ID: strconv.FormatInt(i.ID, 10), Owner: i.Owner, UsedBy: orDash(i.UsedBy), Status: i.Status, StatusClass: cls,
		Created: ts(i.CreatedAt), Used: optTS(i.UsedAt), Expires: optTS(i.ExpiresAt), Revoked: optTS(i.RevokedAt), OwnerID: i.OwnerID, UsedByID: i.UsedByID}
}

type invitationsPage struct {
	chrome
	Items    []invitationView
	NextHref string
}

func (h *Handlers) invitationsPage(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r, false)
	if !ok {
		return
	}
	var after int64
	if v, ok := param(r, "after", 100); !ok {
		h.badRequest(w, r)
		return
	} else if v != "" {
		if after, ok = decodeID(v); !ok {
			h.badRequest(w, r)
			return
		}
	}
	page, err := h.store.Invitations(r.Context(), p, after)
	if err != nil {
		h.unavailable(w, r, err)
		return
	}
	pg := invitationsPage{chrome: withNotice(h.chrome(r, "invitations"), r)}
	for _, i := range page.Items {
		v := buildInvitationView(i)
		if i.UsedByID == 0 && i.RevokedAt == nil {
			c := revokeInvitationConfirmation(i.ID, "/admin/invitations", "", pg.CSRFToken)
			v.Revoke = &c
		}
		pg.Items = append(pg.Items, v)
	}
	if page.Next != 0 {
		pg.NextHref = "/admin/invitations?after=" + encodeID(page.Next)
	}
	h.render(w, r, http.StatusOK, "admin_invitations", pg)
}

// ---- trackers ------------------------------------------------------------------------------

type trackersPage struct {
	chrome
	Items []trackerView
	// Notices about the scheduled availability check (#74).
	CheckDisabled bool
	NeverChecked  bool
	StaleSince    string // the newest result, when older than twice the interval
	// NoWrite says why the list cannot be changed; Running: a check asked for
	// here is going on (trackeractions.go).
	NoWrite string
	Running bool
}

// trackerView is one row: the tracker and its latest availability check.
// The status tooltip carries the check's detail.
type trackerView struct {
	ID                         int64
	Edit                       string        // the edit page; empty without the privilege
	Remove                     *confirmation // nil without the privilege
	Position                   int32
	URL                        string
	Status, StatusClass, Title string
	Checked, LastOK            tipped
	Failures, Latency          string
}

// trackerStatusText names a stored outcome (trackercheck.Outcome).
var trackerStatusText = map[string]string{
	"ok": "answers", "not_tracker": "not a tracker", "timeout": "no reply", "dns_error": "DNS error",
	"connect_error": "connection failed", "refused": "refused address", "invalid": "invalid URL",
	"unsupported": "not checked", "error": "error",
}

func buildTrackerView(t data.TrackerRow, now time.Time) trackerView {
	v := trackerView{ID: t.ID, Position: t.Position, URL: t.URL, Status: "never checked", StatusClass: "pending",
		Checked: tipped{Text: dash}, LastOK: tipped{Text: dash}, Failures: dash, Latency: dash}
	if t.Outcome == nil {
		return v
	}
	o := *t.Outcome
	v.Status = trackerStatusText[o]
	if v.Status == "" {
		v.Status = o
	}
	switch {
	case o == "ok":
		v.StatusClass = "ok"
		if t.Attempts > 1 {
			v.Status += " (attempt " + strconv.Itoa(int(t.Attempts)) + ")"
		}
	case o == "unsupported":
		v.StatusClass = "pending"
	case o == "refused" || o == "invalid" || t.Failures >= 2:
		v.StatusClass = "error" // will not change by itself, or failed on several runs
	default:
		v.StatusClass = "warning" // one failed run
	}
	if t.Detail != nil {
		v.Title = *t.Detail
	}
	if t.CheckedAt != nil {
		v.Checked = relTime(*t.CheckedAt, now)
	}
	if t.LastOKAt != nil {
		v.LastOK = relTime(*t.LastOKAt, now)
	} else if o != "unsupported" {
		v.LastOK = tipped{Text: "never", Title: "no successful check since the tracker was added or checks began"}
	}
	if o != "unsupported" {
		v.Failures = strconv.Itoa(int(t.Failures))
	}
	if t.LatencyMS != nil {
		v.Latency = strconv.Itoa(int(*t.LatencyMS)) + " ms"
	}
	return v
}

func (h *Handlers) trackersPage(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r, false)
	if !ok {
		return
	}
	h.renderTrackers(w, r, p, http.StatusOK, withNotice(h.chrome(r, "trackers"), r))
}

func buildTrackersPage(c chrome, rows []data.TrackerRow, tc TrackerCheck, now time.Time) trackersPage {
	pg := trackersPage{chrome: c, CheckDisabled: !tc.Enabled}
	var newest time.Time
	for _, t := range rows {
		pg.Items = append(pg.Items, buildTrackerView(t, now))
		if t.CheckedAt != nil && t.CheckedAt.After(newest) {
			newest = *t.CheckedAt
		}
	}
	switch {
	case len(rows) == 0:
	case newest.IsZero():
		pg.NeverChecked = tc.Enabled
	case tc.Enabled && tc.Interval > 0 && now.Sub(newest) > 2*tc.Interval:
		pg.StaleSince = readAt(newest)
	}
	return pg
}
