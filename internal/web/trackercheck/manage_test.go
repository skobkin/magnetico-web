package trackercheck

import (
	"testing"
	"time"
)

// A tracker whose URL was edited while it was probed keeps no result of the
// old URL.
func TestRecordSkipsATrackerWhoseURLChangedDuringTheRun(t *testing.T) {
	e := newDB(t)
	store := NewStore(e.runtime)
	targets, err := store.Targets(bg)
	if err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE magnetico_web.trackers SET url = 'udp://192.0.2.9:6969/announce' WHERE id = $1`, e.ids[0])
	lock, err := store.Lock(bg)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	var results []Checked
	for _, target := range targets {
		results = append(results, Checked{Target: target, Result: Result{Outcome: OK, Attempts: 1}})
	}
	if err := lock.Record(bg, time.Now(), results); err != nil {
		t.Fatal(err)
	}
	var edited, all int
	if err := e.owner.QueryRow(bg, `SELECT count(*) FILTER (WHERE tracker_id = $1), count(*) FROM magnetico_web.tracker_status`,
		e.ids[0]).Scan(&edited, &all); err != nil {
		t.Fatal(err)
	}
	if edited != 0 || all != len(e.ids)-1 {
		t.Fatalf("results: %d for the edited tracker, %d in all", edited, all)
	}
}
