package admin

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/skobkin/magnetico-web/internal/web/accounts"
	"github.com/skobkin/magnetico-web/internal/web/admin/access"
	"github.com/skobkin/magnetico-web/internal/web/admin/manage"
	"github.com/skobkin/magnetico-web/internal/web/server"
	"github.com/skobkin/magnetico-web/internal/web/trackercheck"
	webtrackers "github.com/skobkin/magnetico-web/internal/web/trackers"
)

// The changes of the public tracker list and the checks asked for (#94).

const noTrackerWrite = "Changes are off: the web database role lacks the privilege to change the tracker list (see docs/web-deployment.md)."

func (h *Handlers) installTrackerActions(rt *server.Router) {
	read := func(pattern string, fn http.HandlerFunc) {
		rt.Handle(pattern, server.KindRequest, server.Admin, fn)
	}
	change := func(pattern string, fn http.HandlerFunc) {
		rt.Handle(pattern, server.KindRequest, server.AdminForm, fn)
	}
	change("POST /admin/trackers", h.addTracker)
	read("GET /admin/trackers/{id}/edit", h.editTrackerPage)
	change("POST /admin/trackers/{id}/edit", h.editTracker)
	read("GET /admin/trackers/{id}/remove", h.removeTrackerPage)
	change("POST /admin/trackers/{id}/remove", h.removeTracker)
	change("POST /admin/trackers/{id}/check", h.checkTracker)
	change("POST /admin/trackers/check", h.checkAllTrackers)
}

func trackerPath(id int64) string { return "/admin/trackers/" + strconv.FormatInt(id, 10) }

func removeTrackerConfirmation(id int64, url, csrf string) confirmation {
	n := strconv.FormatInt(id, 10)
	return confirmation{ID: "remove-" + n, Action: trackerPath(id) + "/remove", Label: "Remove", Title: "Remove tracker " + n + "?",
		Text:    url + " is removed from the list added to magnet links, with its check results.",
		Confirm: "Remove tracker", Back: "/admin/trackers", CSRFToken: csrf}
}

// position reads the optional position field: empty is 0 (append, or
// unchanged); anything that is not a positive number becomes -1, which the
// editor refuses with the range it accepts.
func position(s string) int {
	if s = strings.TrimSpace(s); s == "" {
		return 0
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 1 {
		return -1
	}
	return n
}

// trackerFailure is the status and text of a refused change or check.
func trackerFailure(err error) (int, string, bool) {
	var refused *webtrackers.RefusedError
	switch {
	case errors.Is(err, accounts.ErrInvalid):
		return http.StatusBadRequest, err.Error(), true
	case errors.As(err, &refused):
		return http.StatusConflict, refused.Error(), true
	case errors.Is(err, manage.ErrChecksOff):
		return http.StatusConflict, "Checks from the web service are turned off (MAGNETICO_WEB_TRACKER_CHECK_ENABLED=false).", true
	case errors.Is(err, trackercheck.ErrBusy):
		return http.StatusConflict, "A check is already running.", true
	case errors.Is(err, trackercheck.ErrStopped):
		return http.StatusServiceUnavailable, "The service is not running checks just now. Try again.", true
	case deniedByDatabase(err):
		return http.StatusConflict, noPrivilege, true
	}
	return 0, "", false
}

// trackerControls fills the management controls of the trackers page.
func (h *Handlers) trackerControls(r *http.Request, p access.Principal, pg *trackersPage) error {
	canWrite, err := h.store.TrackerWrites(r.Context(), p)
	if err != nil {
		return err
	}
	if !canWrite {
		pg.NoWrite = noTrackerWrite
	}
	pg.Running = h.actions.Manager.ChecksRunning()
	for i := range pg.Items {
		if !canWrite {
			break
		}
		t := &pg.Items[i]
		c := removeTrackerConfirmation(t.ID, t.URL, pg.CSRFToken)
		t.Remove = &c
		t.Edit = trackerPath(t.ID) + "/edit"
	}
	return nil
}

func (h *Handlers) renderTrackers(w http.ResponseWriter, r *http.Request, p access.Principal, status int, c chrome) {
	rows, err := h.store.Trackers(r.Context(), p)
	if err != nil {
		h.unavailable(w, r, err)
		return
	}
	pg := buildTrackersPage(c, rows, h.trackerCheck, time.Now())
	if err := h.trackerControls(r, p, &pg); err != nil {
		h.unavailable(w, r, err)
		return
	}
	h.render(w, r, status, "admin_trackers", pg)
}

// trackerRefused shows the list with the reason a change was refused.
func (h *Handlers) trackerRefused(w http.ResponseWriter, r *http.Request, p access.Principal, err error) {
	if errors.Is(err, trackercheck.ErrNoTracker) || errors.Is(err, accounts.ErrNotFound) {
		noStore(w)
		h.srv.ErrorPage(w, r, http.StatusNotFound)
		return
	}
	status, text, ok := trackerFailure(err)
	if !ok {
		h.unavailable(w, r, err)
		return
	}
	h.renderTrackers(w, r, p, status, withError(h.chrome(r, "trackers"), text))
}

// readTracker reads the tracker of the request path; ok=false means the
// response was written.
func (h *Handlers) readTracker(w http.ResponseWriter, r *http.Request) (access.Principal, webtrackers.Entry, bool) {
	var t webtrackers.Entry
	p, ok := h.principal(w, r, false)
	if !ok {
		return p, t, false
	}
	id, ok := pathID(r)
	if !ok {
		h.badRequest(w, r)
		return p, t, false
	}
	t, err := h.actions.Manager.Tracker(r.Context(), p, id)
	if err != nil {
		h.failed(w, r, err)
		return p, t, false
	}
	return p, t, true
}

func (h *Handlers) addTracker(w http.ResponseWriter, r *http.Request) {
	p, ok := h.principal(w, r, false)
	if !ok {
		return
	}
	err := h.actions.Manager.AddTracker(r.Context(), p, strings.TrimSpace(r.PostFormValue("url")), position(r.PostFormValue("position")))
	if err != nil {
		h.trackerRefused(w, r, p, err)
		return
	}
	seeOther(w, "/admin/trackers?done=tracker-added")
}

type trackerEditPage struct {
	chrome
	ID, Action, URL, Position string
}

func (h *Handlers) renderTrackerEdit(w http.ResponseWriter, r *http.Request, status int, c chrome, id int64, url, pos string) {
	h.render(w, r, status, "admin_tracker_edit", trackerEditPage{chrome: c, ID: strconv.FormatInt(id, 10), Action: trackerPath(id) + "/edit", URL: url, Position: pos})
}

func (h *Handlers) editTrackerPage(w http.ResponseWriter, r *http.Request) {
	_, t, ok := h.readTracker(w, r)
	if !ok {
		return
	}
	h.renderTrackerEdit(w, r, http.StatusOK, h.chrome(r, "trackers"), t.ID, t.URL, strconv.Itoa(t.Position))
}

func (h *Handlers) editTracker(w http.ResponseWriter, r *http.Request) {
	p, t, ok := h.readTracker(w, r)
	if !ok {
		return
	}
	url, pos := strings.TrimSpace(r.PostFormValue("url")), r.PostFormValue("position")
	if err := h.actions.Manager.UpdateTracker(r.Context(), p, t.ID, url, position(pos)); err != nil {
		status, text, ok := trackerFailure(err)
		if !ok {
			h.failed(w, r, err)
			return
		}
		// The edit page again, with what was typed.
		h.renderTrackerEdit(w, r, status, withError(h.chrome(r, "trackers"), text), t.ID, url, pos)
		return
	}
	seeOther(w, "/admin/trackers?done=tracker-updated")
}

func (h *Handlers) removeTrackerPage(w http.ResponseWriter, r *http.Request) {
	_, t, ok := h.readTracker(w, r)
	if !ok {
		return
	}
	c := h.chrome(r, "trackers")
	h.render(w, r, http.StatusOK, "admin_confirm", confirmPage{chrome: c, C: removeTrackerConfirmation(t.ID, t.URL, c.CSRFToken)})
}

func (h *Handlers) removeTracker(w http.ResponseWriter, r *http.Request) {
	p, t, ok := h.readTracker(w, r)
	if !ok {
		return
	}
	if err := h.actions.Manager.RemoveTracker(r.Context(), p, t.ID); err != nil {
		h.trackerRefused(w, r, p, err)
		return
	}
	seeOther(w, "/admin/trackers?done=tracker-removed")
}

func (h *Handlers) checkTracker(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		h.badRequest(w, r)
		return
	}
	h.check(w, r, id)
}

func (h *Handlers) checkAllTrackers(w http.ResponseWriter, r *http.Request) { h.check(w, r, 0) }

func (h *Handlers) check(w http.ResponseWriter, r *http.Request, id int64) {
	p, ok := h.principal(w, r, false)
	if !ok {
		return
	}
	if err := h.actions.Manager.CheckTrackers(r.Context(), p, id); err != nil {
		h.trackerRefused(w, r, p, err)
		return
	}
	seeOther(w, "/admin/trackers?done=check-started")
}
