package manage

import (
	"context"
	"errors"

	"github.com/skobkin/magnetico-web/internal/web/accounts"
	"github.com/skobkin/magnetico-web/internal/web/admin/access"
	webtrackers "github.com/skobkin/magnetico-web/internal/web/trackers"
)

// ErrChecksOff is a check asked for while the service must not reach trackers
// (MAGNETICO_WEB_TRACKER_CHECK_ENABLED=false).
var ErrChecksOff = errors.New("tracker checks are turned off")

// Checker runs tracker checks in the background (trackercheck.Manual).
type Checker interface {
	// Start checks the tracker id, or every tracker when id is 0.
	Start(request context.Context, id int64) error
	Running() bool
}

// Tracker reads one tracker with its whole URL; accounts.ErrNotFound if there
// is none.
func (m *Manager) Tracker(ctx context.Context, p access.Principal, tracker int64) (webtrackers.Entry, error) {
	if err := p.Check(); err != nil {
		return webtrackers.Entry{}, err
	}
	all, err := m.cfg.Trackers.List(ctx)
	if err != nil {
		return webtrackers.Entry{}, err
	}
	for _, t := range all {
		if t.ID == tracker {
			return t, nil
		}
	}
	return webtrackers.Entry{}, accounts.ErrNotFound
}

// changeTrackers runs a change of the list and then has the served list
// reloaded. The log names the tracker by id, never by URL.
func (m *Manager) changeTrackers(ctx context.Context, p access.Principal, action string, fn func() (webtrackers.Entry, string, error)) error {
	err := m.actNew(ctx, p, action, func() (string, error) {
		_, target, err := fn()
		return target, err
	})
	if err == nil && m.cfg.TrackersChanged != nil {
		m.cfg.TrackersChanged()
	}
	return err
}

// AddTracker inserts a tracker at position (0: append).
func (m *Manager) AddTracker(ctx context.Context, p access.Principal, url string, position int) error {
	return m.changeTrackers(ctx, p, "tracker.add", func() (webtrackers.Entry, string, error) {
		t, err := m.cfg.Trackers.Add(ctx, url, position)
		if err != nil {
			return t, "", err
		}
		return t, id(t.ID), nil
	})
}

// UpdateTracker sets the URL and the position (0: unchanged).
func (m *Manager) UpdateTracker(ctx context.Context, p access.Principal, tracker int64, url string, position int) error {
	return m.changeTrackers(ctx, p, "tracker.update", func() (webtrackers.Entry, string, error) {
		t, err := m.cfg.Trackers.Update(ctx, tracker, url, position)
		return t, id(tracker), err
	})
}

// RemoveTracker deletes the tracker.
func (m *Manager) RemoveTracker(ctx context.Context, p access.Principal, tracker int64) error {
	return m.changeTrackers(ctx, p, "tracker.remove", func() (webtrackers.Entry, string, error) {
		t, err := m.cfg.Trackers.Remove(ctx, id(tracker))
		return t, id(tracker), err
	})
}

// CheckTrackers starts a check of one tracker, or of all when tracker is 0.
func (m *Manager) CheckTrackers(ctx context.Context, p access.Principal, tracker int64) error {
	target := "all"
	if tracker != 0 {
		target = id(tracker)
	}
	return m.act(ctx, p, "tracker.check", target, func() error {
		if m.cfg.Checks == nil {
			return ErrChecksOff
		}
		return m.cfg.Checks.Start(ctx, tracker)
	})
}

// ChecksRunning reports whether a check started here is going on.
func (m *Manager) ChecksRunning() bool { return m.cfg.Checks != nil && m.cfg.Checks.Running() }
