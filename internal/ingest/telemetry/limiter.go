package telemetry

import (
	"container/list"
	"math"
	"sync"
	"time"
)

// In-process per-crawler rate limit (spec §3.3): a token bucket per crawler,
// burst 8, refill 16 per minute, in a map of at most 4,096 entries with the
// least recently used one evicted. An eviction can only grant a fresh
// bucket; the database rate window still holds across instances.
const (
	LimiterBurst   = 8
	LimiterPerMin  = 16
	LimiterEntries = 4096
)

// Limiter is safe for concurrent use.
type Limiter struct {
	mu      sync.Mutex
	now     func() time.Time
	entries map[string]*list.Element
	lru     *list.List
	max     int
}

type bucket struct {
	key    string
	tokens float64
	at     time.Time
}

// NewLimiter builds a limiter; now may be nil (time.Now).
func NewLimiter(now func() time.Time) *Limiter {
	if now == nil {
		now = time.Now
	}
	return &Limiter{now: now, entries: map[string]*list.Element{}, lru: list.New(), max: LimiterEntries}
}

// Allow takes a token for the crawler. When none is left it returns false
// and the whole seconds until the next token (at least 1).
func (l *Limiter) Allow(crawlerID string) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	rate := float64(LimiterPerMin) / 60 // tokens per second
	var b *bucket
	if e, ok := l.entries[crawlerID]; ok {
		l.lru.MoveToFront(e)
		b = e.Value.(*bucket)
		if dt := now.Sub(b.at).Seconds(); dt > 0 {
			b.tokens = math.Min(LimiterBurst, b.tokens+dt*rate)
		}
		b.at = now
	} else {
		if l.lru.Len() >= l.max {
			oldest := l.lru.Back()
			l.lru.Remove(oldest)
			delete(l.entries, oldest.Value.(*bucket).key)
		}
		b = &bucket{key: crawlerID, tokens: LimiterBurst, at: now}
		l.entries[crawlerID] = l.lru.PushFront(b)
	}
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	return false, max(int(math.Ceil((1-b.tokens)/rate)), 1)
}

// Len is the number of buckets held.
func (l *Limiter) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lru.Len()
}
