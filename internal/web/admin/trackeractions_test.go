package admin

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/skobkin/magnetico-web/internal/web/accounts"
	"github.com/skobkin/magnetico-web/internal/web/admin/manage"
	"github.com/skobkin/magnetico-web/internal/web/trackercheck"
	webtrackers "github.com/skobkin/magnetico-web/internal/web/trackers"
)

// fakeChecker stands in for the background checks: no test sends a packet.
type fakeChecker struct {
	started []int64
	running bool
	err     error
}

func (f *fakeChecker) Start(_ context.Context, id int64) error {
	if f.err == nil {
		f.started = append(f.started, id)
	}
	return f.err
}

func (f *fakeChecker) Running() bool { return f.running }

type trackerFixture struct {
	checker   *fakeChecker
	refreshed int
	log       bytes.Buffer
}

// withTrackers wires the tracker editor; checks turns manual checks on.
func withTrackers(f *trackerFixture, checks bool) func(*actionEnv) {
	return func(e *actionEnv) {
		cfg := manage.Config{Accounts: e.store, Trackers: webtrackers.NewEditor(e.pool), Logger: slog.New(slog.NewTextHandler(&f.log, nil)),
			TrackersChanged: func() { f.refreshed++ }}
		if checks {
			cfg.Checks = f.checker
			e.check = TrackerCheck{Enabled: true}
		}
		e.actions.Manager = manage.New(cfg)
	}
}

func (e *actionEnv) trackerID(url string) int64 {
	e.t.Helper()
	var id int64
	if err := e.pool.QueryRow(e.ctx, `SELECT id FROM magnetico_web.trackers WHERE url = $1`, url).Scan(&id); err != nil {
		e.t.Fatalf("%s: %v", url, err)
	}
	return id
}

const newTracker = "udp://tracker.example.org:6969/announce"

func TestTrackersAreAddedEditedAndRemoved(t *testing.T) {
	f := &trackerFixture{checker: &fakeChecker{}}
	e := newActionEnv(t, withTrackers(f, true))
	contains(t, e.get("/admin/trackers"), `<form method="post" action="/admin/trackers"`, `name="url"`, `name="position"`)

	page := e.change("/admin/trackers", url.Values{"url": {newTracker}, "position": {""}}, "/admin/trackers?done=tracker-added")
	id := e.trackerID(newTracker)
	path := "/admin/trackers/" + num(id)
	contains(t, page, "The tracker was added", newTracker, `href="`+path+`/edit"`, `data-confirm="remove-`+num(id)+`"`, `action="`+path+`/check"`)
	if f.refreshed != 1 {
		t.Errorf("the served list was refreshed %d times, want 1", f.refreshed)
	}

	e.refused("/admin/trackers", url.Values{"url": {newTracker}}, http.StatusConflict, "already in the list")
	e.refused("/admin/trackers", url.Values{"url": {"ftp://x.example.org"}}, http.StatusBadRequest, "scheme must be")
	e.refused("/admin/trackers", url.Values{}, http.StatusBadRequest, "1 to 2048")
	for _, pos := range []string{"0", "-1", "x", "999"} {
		e.refused("/admin/trackers", url.Values{"url": {"udp://other.example.org:1/announce"}, "position": {pos}}, http.StatusConflict, "position must be between")
	}

	contains(t, e.get(path+"/edit"), `action="`+path+`/edit"`, `value="`+newTracker+`"`)
	const moved = "https://tracker.example.org/announce"
	contains(t, e.change(path+"/edit", url.Values{"url": {moved}, "position": {"1"}}, "/admin/trackers?done=tracker-updated"), "The tracker was saved", moved)
	var position int
	if err := e.pool.QueryRow(e.ctx, `SELECT position FROM magnetico_web.trackers WHERE id = $1 AND url = $2`, id, moved).Scan(&position); err != nil || position != 1 {
		t.Fatalf("position %d, %v", position, err)
	}
	// A refused edit keeps what was typed.
	e.refused(path+"/edit", url.Values{"url": {"nonsense"}, "position": {"1"}}, http.StatusBadRequest, `value="nonsense"`)

	contains(t, e.get(path+"/remove"), `<form method="post" action="`+path+`/remove"`, moved)
	contains(t, e.change(path+"/remove", nil, "/admin/trackers?done=tracker-removed"), "The tracker was removed")
	e.refused(path+"/remove", nil, http.StatusNotFound, "")
	e.refused(path+"/edit", url.Values{"url": {moved}}, http.StatusNotFound, "")
	for _, p := range []string{path + "/edit", path + "/remove"} {
		if rec := e.do("GET", p, nil); rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: %d, want 404", p, rec.Code)
		}
	}
	e.refused("/admin/trackers/x/remove", nil, http.StatusBadRequest, "")
	if f.refreshed != 3 {
		t.Errorf("the served list was refreshed %d times, want 3", f.refreshed)
	}

	log := f.log.String()
	for _, action := range []string{"tracker.add", "tracker.update", "tracker.remove"} {
		contains(t, log, "action="+action+" actor_id="+num(e.rootID)+" target="+num(id)+" outcome=ok")
	}
	lacks(t, log, "example.org")
}

func TestTrackerChecksAreStartedFromThePage(t *testing.T) {
	f := &trackerFixture{checker: &fakeChecker{}}
	e := newActionEnv(t, withTrackers(f, true))
	var id int64
	if err := e.pool.QueryRow(e.ctx, `SELECT min(id) FROM magnetico_web.trackers`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	contains(t, e.get("/admin/trackers"), `action="/admin/trackers/check"`, "Check all")

	contains(t, e.change("/admin/trackers/"+num(id)+"/check", nil, "/admin/trackers?done=check-started"), "The check was started")
	e.change("/admin/trackers/check", nil, "/admin/trackers?done=check-started")
	if len(f.checker.started) != 2 || f.checker.started[0] != id || f.checker.started[1] != 0 {
		t.Fatalf("started %v", f.checker.started)
	}
	f.checker.running = true
	contains(t, e.get("/admin/trackers"), "A check is running")

	for err, want := range map[error]int{trackercheck.ErrBusy: 409, trackercheck.ErrNoTracker: 404, trackercheck.ErrStopped: 503} {
		f.checker.err = err
		if rec := e.do("POST", "/admin/trackers/check", url.Values{}); rec.Code != want {
			t.Errorf("%v: %d, want %d", err, rec.Code, want)
		}
	}
	f.checker.err = trackercheck.ErrBusy
	e.refused("/admin/trackers/check", nil, http.StatusConflict, "already running")
}

func TestTrackerChecksAreOffWithTheScheduledCheck(t *testing.T) {
	f := &trackerFixture{checker: &fakeChecker{}}
	e := newActionEnv(t, withTrackers(f, false))
	page := e.get("/admin/trackers")
	contains(t, page, "magnetico web tracker check", `<button type="submit" class="btn small" disabled>Check all</button>`)
	e.refused("/admin/trackers/check", nil, http.StatusConflict, "turned off")
	if len(f.checker.started) != 0 {
		t.Fatal("a check was started")
	}
}

func TestTrackerControlsAreOffWithoutTheGrants(t *testing.T) {
	var id int64
	e := newActionEnv(t, func(e *actionEnv) {
		if err := e.pool.QueryRow(e.ctx, `SELECT min(id) FROM magnetico_web.trackers`).Scan(&id); err != nil {
			t.Fatal(err)
		}
		pool := readerRole(t, e, []string{"magnetico_web"})
		e.readPool = pool
		e.actions.Manager = manage.New(manage.Config{Accounts: accounts.New(pool), Trackers: webtrackers.NewEditor(pool),
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	})
	page := e.get("/admin/trackers")
	contains(t, page, "lacks the privilege", `<button type="submit" class="btn primary" disabled>Add tracker</button>`)
	lacks(t, page, `data-confirm="remove-`, "/edit\"")
	e.refused("/admin/trackers", url.Values{"url": {newTracker}}, http.StatusConflict, "lacks the privilege")
	e.refused("/admin/trackers/"+strconv.FormatInt(id, 10)+"/remove", nil, http.StatusConflict, "lacks the privilege")
	if !strings.Contains(e.get("/admin/trackers"), "Public trackers") {
		t.Error("the list is gone")
	}
}
