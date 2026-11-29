package telemetry

import (
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	wire "github.com/skobkin/magnetico-web/internal/telemetry"
)

// model is the ingest decision logic without the database: decide plus the
// session admission and the session state, exactly as Store.submit applies
// them. The database-backed property test checks the store against it.
type model struct {
	sessions map[wire.SessionID]*modelSession
}

type modelSession struct {
	session
	stored      int64 // Σ stored deltas of dht_results
	rebaselined bool
}

func newModel() *model { return &model{sessions: map[wire.SessionID]*modelSession{}} }

func (m *model) submit(r *wire.Report, received time.Time) decision {
	ms := m.sessions[r.SessionID]
	var s session
	if ms != nil {
		s = ms.session
	}
	d := decide(s, r, gapLimitMs(r))
	// Each session is live by its own last accepted interval (spec §5.3).
	reactivates := s.known && !s.ended && !isLive(s.lastReceived, s.lastIntervalS, received) && (d.result == Stored || d.result == Rebaselined)
	if !s.known || reactivates {
		live, total := 0, 0
		for _, o := range m.sessions {
			total++
			if !o.ended && isLive(o.lastReceived, o.lastIntervalS, received) {
				live++
			}
		}
		if live >= MaxLiveSessions || (!s.known && total >= MaxSessions) {
			return decision{result: Refused}
		}
	}
	if d.result != Stored && d.result != Rebaselined {
		return d
	}
	if ms == nil {
		ms = &modelSession{}
		m.sessions[r.SessionID] = ms
	}
	ms.known, ms.lastSeq, ms.lastUp, ms.counters, ms.lastReceived, ms.lastIntervalS = true, r.Seq, r.UptimeMs, r.Counters, received, reportIntervalS(r)
	ms.ended = ms.ended || r.Final
	if d.result == Stored {
		ms.stored += d.delta[0]
	} else {
		ms.rebaselined = true
	}
	return d
}

// delivery is one report as it arrives at ingest.
type delivery struct{ r *wire.Report }

// sequence generates the deliveries of one crawler: 1 to 3 processes
// (restarts), each with 2 to 10 reports and its own reporting interval, with
// loss, duplication, local reordering, pauses beyond the gap limit and final
// reports.
func sequence(rng *rand.Rand) []delivery {
	var out []delivery
	for range 1 + rng.IntN(3) {
		s := wire.NewSessionID()
		interval := []int64{15, 60, 300, 900}[rng.IntN(4)]
		var sent []*wire.Report
		uptime, value := int64(1000+rng.IntN(60_000)), int64(0)
		if rng.IntN(20) == 0 {
			uptime = G + 1 + int64(rng.IntN(1000)) // a first report after a long pause
		}
		n := 2 + rng.IntN(9)
		for seq := int64(1); seq <= int64(n); seq++ {
			if seq > 1 {
				step := int64(60_000)
				if rng.IntN(15) == 0 {
					step = G + 60_000 // a pause beyond the gap limit
				}
				uptime += step
			}
			value += int64(rng.IntN(1000))
			r := withInterval(rep(s, seq, uptime, value), interval)
			r.Final = seq == int64(n) && rng.IntN(2) == 0
			sent = append(sent, r)
		}
		// Local reordering: swap neighbours.
		for i := 0; i+1 < len(sent); i++ {
			if rng.IntN(6) == 0 {
				sent[i], sent[i+1] = sent[i+1], sent[i]
			}
		}
		for _, r := range sent {
			switch x := rng.IntN(100); {
			case x < 15: // lost
			case x < 30: // duplicated
				out = append(out, delivery{r}, delivery{r})
			default:
				out = append(out, delivery{r})
			}
		}
		// A late duplicate of an earlier report (still inside the horizon).
		if len(sent) > 0 && rng.IntN(4) == 0 {
			out = append(out, delivery{sent[rng.IntN(len(sent))]})
		}
	}
	return out
}

// checkConservation: per session, Σ stored deltas never exceeds the true
// count up to the newest advancing report, and equals it when nothing was
// rebaselined.
func checkConservation(t *testing.T, m *model, label string) {
	t.Helper()
	for id, s := range m.sessions {
		truth := s.counters[0]
		if s.stored > truth {
			t.Fatalf("%s: session %s stored %d > true %d", label, id, s.stored, truth)
		}
		if !s.rebaselined && s.stored != truth {
			t.Fatalf("%s: session %s stored %d, true %d, nothing rebaselined", label, id, s.stored, truth)
		}
	}
}

// The conservation property over 10,000 random sequences (spec §12, plan
// C5) on the decision logic itself.
func TestConservationProperty(t *testing.T) {
	rng := rand.New(rand.NewPCG(72, 2026))
	for i := range 10_000 {
		m := newModel()
		at := future
		for _, d := range sequence(rng) {
			at = at.Add(time.Minute)
			m.submit(d.r, at)
		}
		checkConservation(t, m, fmt.Sprintf("sequence %d", i))
	}
}

// The store against the model: the same random sequences through the
// database give the same result for every report, the same totals, and a
// minute row exactly for the minutes that received a stored report.
func TestStoreMatchesTheModel(t *testing.T) {
	e := newTEnv(t)
	rng := rand.New(rand.NewPCG(7, 72))
	n := 150
	if testing.Short() {
		n = 20
	}
	for i := range n {
		crawler := fmt.Sprintf("00000000-0000-4000-8000-%012d", 1000+i)
		m := newModel()
		at := future.Add(time.Duration(i) * 24 * time.Hour)
		storedMinutes := map[time.Time]bool{}
		for j, d := range sequence(rng) {
			at = at.Add(time.Minute)
			e.at(crawler, at)
			want := m.submit(d.r, at)
			got, err := e.submit(crawler, d.r)
			if err != nil || got != want.result {
				t.Fatalf("sequence %d delivery %d (seq %d): store %q %v, model %q", i, j, d.r.Seq, got, err, want.result)
			}
			if got == Stored {
				storedMinutes[at] = true
			}
		}
		checkConservation(t, m, fmt.Sprintf("sequence %d", i))
		var total int64
		for _, s := range m.sessions {
			total += s.stored
		}
		if got := max(counterSum(e, "crawler_telemetry_hour", crawler), 0); got != total {
			t.Fatalf("sequence %d: database total %d, model %d", i, got, total)
		}
		rows, err := e.pool.Query(bg, `SELECT bucket_start FROM magnetico_stats.crawler_telemetry_minute WHERE crawler_id = $1`, crawler)
		if err != nil {
			t.Fatal(err)
		}
		k := 0
		for rows.Next() {
			var b time.Time
			if err := rows.Scan(&b); err != nil {
				t.Fatal(err)
			}
			if !storedMinutes[b.UTC()] {
				t.Fatalf("sequence %d: a minute row %v without a stored report", i, b)
			}
			k++
		}
		rows.Close()
		if k != len(storedMinutes) {
			t.Fatalf("sequence %d: %d minute rows for %d stored minutes", i, k, len(storedMinutes))
		}
	}
}
