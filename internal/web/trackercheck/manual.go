package trackercheck

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

var (
	// ErrNoTracker is a check of a tracker that is not in the list.
	ErrNoTracker = errors.New("no such tracker")
	// ErrStopped is a check asked for while the service is not running checks
	// (before Run or during shutdown).
	ErrStopped = errors.New("the tracker check is not running")
)

// Manual runs the checks an administrator asks for (#94). Start takes the run
// lock before it returns, so a check that cannot run is refused at once; the
// probing then goes on in the background for as long as the service runs. It
// shares the run lock with the scheduled check and `web tracker check`.
type Manual struct {
	store  *Store
	runner *Runner
	log    *slog.Logger

	mu     sync.Mutex
	base   context.Context // the service lifetime, set by Run
	active int
	wg     sync.WaitGroup
}

// NewManual returns a Manual over pool. Run must be a background task of the
// server.
func NewManual(pool *pgxpool.Pool, log *slog.Logger) *Manual {
	return &Manual{store: NewStore(pool), runner: NewRunner(), log: log}
}

// Run holds the service lifetime context of the checks and returns when ctx
// has ended and the running checks have stopped (server.AddBackground).
func (m *Manual) Run(ctx context.Context) {
	m.mu.Lock()
	m.base = ctx
	m.mu.Unlock()
	<-ctx.Done()
	m.mu.Lock()
	m.base = nil // no later Start adds to wg
	m.mu.Unlock()
	m.wg.Wait()
}

// Running reports whether a check started here is still going on.
func (m *Manual) Running() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active > 0
}

// Start checks the tracker id, or every tracker when id is 0. request bounds
// only what happens before Start returns. ErrBusy: another check is running;
// ErrNoTracker: no tracker has this id.
func (m *Manual) Start(request context.Context, id int64) error {
	ctx, cancel, err := m.begin()
	if err != nil {
		return err
	}
	lock, targets, err := m.prepare(request, ctx, cancel, id)
	if err != nil {
		m.end(cancel)
		return err
	}
	go func() {
		defer m.end(cancel)
		defer lock.Release()
		m.run(lock, targets)
	}()
	return nil
}

// begin registers a run and returns its context.
func (m *Manual) begin() (context.Context, context.CancelFunc, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.base == nil || m.base.Err() != nil {
		return nil, nil, ErrStopped
	}
	m.active++
	m.wg.Add(1)
	ctx, cancel := context.WithTimeout(m.base, runTimeout)
	return ctx, cancel, nil
}

func (m *Manual) end(cancel context.CancelFunc) {
	cancel()
	m.mu.Lock()
	m.active--
	m.mu.Unlock()
	m.wg.Done()
}

// prepare takes the run lock and reads the targets; both are given up when
// the request ends first.
func (m *Manual) prepare(request, ctx context.Context, cancel context.CancelFunc, id int64) (*RunLock, []Target, error) {
	stop := context.AfterFunc(request, cancel)
	defer stop()
	lock, err := m.store.Lock(ctx)
	if err != nil {
		return nil, nil, err
	}
	targets, err := m.store.Targets(ctx)
	if err == nil && id != 0 {
		targets, err = only(targets, id)
	}
	if err != nil {
		lock.Release()
		return nil, nil, err
	}
	return lock, targets, nil
}

func only(targets []Target, id int64) ([]Target, error) {
	for _, t := range targets {
		if t.ID == id {
			return []Target{t}, nil
		}
	}
	return nil, ErrNoTracker
}

func (m *Manual) run(lock *RunLock, targets []Target) {
	ctx := lock.Context()
	started := time.Now()
	results, err := m.runner.Check(ctx, targets)
	if lock.Lost() {
		m.log.Warn(lockLost)
		return
	}
	if err != nil {
		return // shutdown or the run timeout; nothing is recorded
	}
	if err := lock.Record(ctx, time.Now(), results); err != nil {
		switch {
		case lock.Lost():
			m.log.Warn(lockLostWriting)
		case ctx.Err() == nil:
			m.log.Warn("tracker check results could not be stored", "error_type", errType(err))
		}
		return
	}
	logFinished(m.log, "manual tracker check finished", results, time.Since(started))
}
