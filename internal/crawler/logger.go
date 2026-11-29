package crawler

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/skobkin/magnetico-web/metadata"
)

// Level is a crawler log level.
type Level int8

const (
	LevelDebug Level = iota
	LevelInfo
	LevelWarn
	LevelError
)

// ParseLevel accepts debug, info, warn and error.
func ParseLevel(s string) (Level, error) {
	switch strings.TrimSpace(s) {
	case "debug":
		return LevelDebug, nil
	case "info":
		return LevelInfo, nil
	case "warn":
		return LevelWarn, nil
	case "error":
		return LevelError, nil
	}
	return LevelInfo, fmt.Errorf("unknown log level %q (want debug, info, warn or error)", s)
}

// Logger filters crawler log lines by level. Lines keep their historical text;
// only debug lines get a "debug: " prefix. A nil *Logger discards everything.
type Logger struct {
	min    Level
	printf func(format string, args ...any)
}

// NewLogger returns a logger that writes lines at min or above through printf
// (log.Printf in production).
func NewLogger(min Level, printf func(format string, args ...any)) *Logger {
	return &Logger{min: min, printf: printf}
}

// Enabled reports whether lines at lv are written.
func (l *Logger) Enabled(lv Level) bool {
	return l != nil && l.printf != nil && lv >= l.min
}

func (l *Logger) logf(lv Level, format string, args ...any) {
	if !l.Enabled(lv) {
		return
	}
	if lv == LevelDebug {
		format = "debug: " + format
	}
	l.printf(format, args...)
}

func (l *Logger) Debugf(format string, args ...any) { l.logf(LevelDebug, format, args...) }
func (l *Logger) Infof(format string, args ...any)  { l.logf(LevelInfo, format, args...) }
func (l *Logger) Warnf(format string, args ...any)  { l.logf(LevelWarn, format, args...) }
func (l *Logger) Errorf(format string, args ...any) { l.logf(LevelError, format, args...) }

// health tracks one remote operation (the existence lookup, delivery) across
// failures and recoveries. Tracking is separate from logging: every failure
// updates the outage, whether or not a line is written, and the caller's own
// throttle decides about each line. A recovery is reported only after an
// actual success, and only when a line of that outage was written, so the log
// never shows a recovery without a matching failure line.
type health struct {
	mu        sync.Mutex
	failing   bool
	since     time.Time // first failure of the current outage
	attempts  uint64    // failed attempts in the current outage
	reported  bool      // a failure line of the current outage was written
	lastStart time.Time // when the first line of the last reported outage was written

	// outageNow mirrors failing for a reader that must not take mu: crawler
	// telemetry's sampler shares no lock with delivery (telemetry spec §2).
	outageNow atomic.Bool
}

// startInterval bounds how often a new outage may be reported, across all
// throttle keys, so a flapping service cannot produce a pair of lines per flap.
const startInterval = time.Minute

// outage describes the current outage after a failure.
type outage struct {
	attempts uint64        // failed attempts so far, including this one
	since    time.Duration // time since the first failure
	reported bool          // a line of this outage was already written
	// mayReport is false while an unreported outage is within startInterval of
	// the last reported one. Otherwise a line may be written, subject to the
	// caller's own throttle.
	mayReport bool
}

// failed records a failed attempt. When the caller writes a line about it, it
// calls reportedNow.
func (h *health) failed(now time.Time) outage {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.failing {
		h.failing, h.since, h.attempts, h.reported = true, now, 0, false
		h.outageNow.Store(true)
	}
	h.attempts++
	may := h.reported || h.lastStart.IsZero() || now.Sub(h.lastStart) >= startInterval
	return outage{attempts: h.attempts, since: now.Sub(h.since), reported: h.reported, mayReport: may}
}

// reportedNow records that a failure line of the current outage was written
// at now, so its recovery will be reported too.
func (h *health) reportedNow(now time.Time) {
	h.mu.Lock()
	if h.failing && !h.reported {
		h.reported, h.lastStart = true, now
	}
	h.mu.Unlock()
}

// succeeded records a success. recovered is true when it ends an outage that
// was reported; attempts and d describe that outage.
func (h *health) succeeded(now time.Time) (recovered bool, attempts uint64, d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.failing {
		return false, 0, 0
	}
	recovered, attempts, d = h.reported, h.attempts, now.Sub(h.since)
	h.failing, h.attempts, h.reported = false, 0, false
	h.outageNow.Store(false)
	return recovered, attempts, d
}

// inOutage reports whether an outage is in progress without taking mu.
func (h *health) inOutage() bool { return h.outageNow.Load() }

// limiter bounds repetitive lines per key: at most one per interval, with the
// number of suppressed lines reported on the next one. Keys come from a fixed
// vocabulary, so the map stays small.
type limiter struct {
	mu         sync.Mutex
	interval   time.Duration
	last       map[string]time.Time
	suppressed map[string]uint64
}

func newLimiter(interval time.Duration) *limiter {
	return &limiter{interval: interval, last: map[string]time.Time{}, suppressed: map[string]uint64{}}
}

// allow reports whether a line for key may be written now and how many lines
// for the key were suppressed since the last one written.
func (l *limiter) allow(key string, now time.Time) (ok bool, suppressed uint64) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if t, seen := l.last[key]; seen && now.Sub(t) < l.interval {
		l.suppressed[key]++
		return false, 0
	}
	l.last[key] = now
	suppressed = l.suppressed[key]
	delete(l.suppressed, key)
	return true, suppressed
}

// RetrievalDebugInterval bounds the debug lines about metadata retrieval: at
// most one per distinct event (outcome, category, stage, cause) per interval.
const RetrievalDebugInterval = 10 * time.Second

// roundElapsed keeps millisecond precision, which is enough to tell a refused
// connect from a deadline that held a leech slot.
func roundElapsed(d time.Duration) time.Duration { return d.Round(time.Millisecond) }

// RetrievalObserver returns the metadata.SinkOptions.Observe hook that writes
// bounded debug lines about retrieval attempts, or nil when debug logging is
// off (the sink then does no per-event work). The lines carry controlled
// tokens and counts only: no info hash, peer address or peer-supplied text.
func RetrievalObserver(log *Logger) func(metadata.RetrievalEvent) {
	if !log.Enabled(LevelDebug) {
		return nil
	}
	lim := newLimiter(RetrievalDebugInterval)
	return func(ev metadata.RetrievalEvent) {
		var key string
		switch ev.Outcome {
		case metadata.OutcomeAttemptFailed:
			key = "failed/" + ev.Failure.Kind.String() + "/" + ev.Failure.Stage.String() + "/" + ev.Failure.Cause
		case metadata.OutcomeSucceeded:
			key = "succeeded"
		case metadata.OutcomeExhausted:
			key = "exhausted"
		default:
			return
		}
		ok, suppressed := lim.allow(key, time.Now())
		if !ok {
			return
		}
		suffix := ""
		if suppressed > 0 {
			suffix = fmt.Sprintf(" (%d similar lines suppressed)", suppressed)
		}
		switch ev.Outcome {
		case metadata.OutcomeAttemptFailed:
			log.Debugf("leech: attempt %d failed: category=%s stage=%s cause=%s elapsed=%s%s",
				ev.Attempts, ev.Failure.Kind, ev.Failure.Stage, ev.Failure.Cause, roundElapsed(ev.Elapsed), suffix)
		case metadata.OutcomeSucceeded:
			log.Debugf("leech: metadata retrieved (%d bytes) after %d attempts, last attempt elapsed=%s%s",
				ev.Size, ev.Attempts, roundElapsed(ev.Elapsed), suffix)
		case metadata.OutcomeExhausted:
			log.Debugf("leech: every candidate peer failed after %d attempts, total elapsed=%s%s",
				ev.Attempts, roundElapsed(ev.Elapsed), suffix)
		}
	}
}
