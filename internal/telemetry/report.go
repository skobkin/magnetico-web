package telemetry

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"math/bits"
	"regexp"
	"strconv"
)

// SessionID is a process-session UUID (version 4, canonical lowercase on the
// wire).
type SessionID [16]byte

// NewSessionID returns a random UUIDv4.
func NewSessionID() SessionID {
	var id SessionID
	if _, err := rand.Read(id[:]); err != nil {
		panic("telemetry: crypto/rand failed: " + err.Error())
	}
	id[6] = id[6]&0x0f | 0x40
	id[8] = id[8]&0x3f | 0x80
	return id
}

// String is the canonical lowercase form.
func (s SessionID) String() string {
	var b [36]byte
	hex.Encode(b[0:8], s[0:4])
	b[8] = '-'
	hex.Encode(b[9:13], s[4:6])
	b[13] = '-'
	hex.Encode(b[14:18], s[6:8])
	b[18] = '-'
	hex.Encode(b[19:23], s[8:10])
	b[23] = '-'
	hex.Encode(b[24:36], s[10:16])
	return string(b[:])
}

var uuidV4 = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

// ParseSessionID accepts only a canonical lowercase UUIDv4.
func ParseSessionID(s string) (SessionID, bool) {
	var id SessionID
	if !uuidV4.MatchString(s) {
		return id, false
	}
	raw := s[0:8] + s[9:13] + s[14:18] + s[19:23] + s[24:36]
	if _, err := hex.Decode(id[:], []byte(raw)); err != nil {
		return id, false
	}
	return id, true
}

// Build is the crawler's version (spec §4.9). These are the only strings of
// the format, each with a grammar.
type Build struct {
	Version, Commit, Go, OS, Arch string
}

var (
	reVersion = regexp.MustCompile(BuildVersionPattern)
	reCommit  = regexp.MustCompile(BuildCommitPattern)
	reGo      = regexp.MustCompile(BuildGoPattern)
	reOSArch  = regexp.MustCompile(BuildOSArchPattern)
)

// Valid reports whether every field matches its grammar.
func (b Build) Valid() bool {
	return reVersion.MatchString(b.Version) && reCommit.MatchString(b.Commit) && reGo.MatchString(b.Go) &&
		reOSArch.MatchString(b.OS) && reOSArch.MatchString(b.Arch)
}

// Gauge is one gauge of a report: the statistics of the samples taken during
// the report's interval. Present is false for a null gauge.
type Gauge struct {
	Present                bool
	Last, Min, Max, Sum, N int64
}

// Report is one telemetry report (format v1). Counters, gauges and the
// configuration are indexed like the inventory; booleans are 0 or 1 and
// log_level is its code.
type Report struct {
	V          int64
	SessionID  SessionID
	Seq        int64
	UptimeMs   int64
	IntervalMs int64
	SentAt     int64
	Final      bool
	Build      Build
	Config     [NumConfig]int64
	Counters   [NumCounters]int64
	Gauges     [NumGauges]Gauge
}

// MarshalJSON writes the report with every key of the inventory, in
// inventory order.
func (r *Report) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.Grow(4096)
	b.WriteString(`{"v":`)
	b.WriteString(strconv.FormatInt(r.V, 10))
	b.WriteString(`,"session_id":"`)
	b.WriteString(r.SessionID.String())
	fmt.Fprintf(&b, `","seq":%d,"uptime_ms":%d,"interval_ms":%d,"sent_at":%d,"final":%t`, r.Seq, r.UptimeMs, r.IntervalMs, r.SentAt, r.Final)
	b.WriteString(`,"build":{`)
	for i, kv := range [][2]string{{"version", r.Build.Version}, {"commit", r.Build.Commit}, {"go", r.Build.Go}, {"os", r.Build.OS}, {"arch", r.Build.Arch}} {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Quote(kv[0]))
		b.WriteByte(':')
		b.WriteString(strconv.Quote(kv[1]))
	}
	b.WriteString(`},"config":{`)
	for i, c := range Config {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Quote(c.Key))
		b.WriteByte(':')
		if c.Kind == ConfigBool {
			b.WriteString(strconv.FormatBool(r.Config[i] != 0))
		} else {
			b.WriteString(strconv.FormatInt(r.Config[i], 10))
		}
	}
	b.WriteString(`},"counters":{`)
	for i, c := range Counters {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Quote(c.Key))
		b.WriteByte(':')
		b.WriteString(strconv.FormatInt(r.Counters[i], 10))
	}
	b.WriteString(`},"gauges":{`)
	for i, g := range Gauges {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.Quote(g.Key))
		b.WriteByte(':')
		v := r.Gauges[i]
		if !v.Present {
			b.WriteString("null")
			continue
		}
		fmt.Fprintf(&b, `{"last":%d,"min":%d,"max":%d,"sum":%d,"n":%d}`, v.Last, v.Min, v.Max, v.Sum, v.N)
	}
	b.WriteString("}}")
	return b.Bytes(), nil
}

// Errors of Decode and Validate. A caller reports ErrUnsupportedVersion as
// unsupported_version and every other error as invalid_report, without
// saying which field failed.
var (
	ErrUnsupportedVersion = errors.New("telemetry: unsupported report version")
	ErrInvalid            = errors.New("telemetry: invalid report")
)

// Validate applies every bound of spec §3.1. The decoder already enforced
// the types, the key set and the integer ranges of the JSON numbers.
func (r *Report) Validate() error {
	if r.V != Version {
		return ErrUnsupportedVersion
	}
	switch {
	case r.SessionID[6]>>4 != 4 || r.SessionID[8]>>6 != 2:
		return ErrInvalid
	case r.Seq < 1 || r.Seq > Cap:
		return ErrInvalid
	case r.UptimeMs < 1 || r.UptimeMs > MaxUptimeMs:
		return ErrInvalid
	case r.IntervalMs < 1 || r.IntervalMs > r.UptimeMs:
		return ErrInvalid
	case r.Seq == 1 && r.IntervalMs != r.UptimeMs:
		return ErrInvalid
	case r.SentAt < SentAtMin || r.SentAt >= SentAtMax:
		return ErrInvalid
	case !r.Build.Valid():
		return ErrInvalid
	}
	for i, c := range Config {
		if v := r.Config[i]; v < c.Min || v > c.Max {
			return ErrInvalid
		}
	}
	for _, v := range r.Counters {
		if v < 0 || v > Cap {
			return ErrInvalid
		}
	}
	maxN := min(r.IntervalMs/1000+2, MaxSamples)
	for i, m := range Gauges {
		g := r.Gauges[i]
		if !g.Present {
			if !m.Nullable() {
				return ErrInvalid
			}
			continue
		}
		if g.Min < 0 || g.Min > g.Last || g.Last > g.Max || g.Max > GaugeMax {
			return ErrInvalid
		}
		if m.Sampling == AtReport {
			// One sample: n = 1 and min = max = last = sum (spec §3.1).
			if g.N != 1 || g.Min != g.Last || g.Max != g.Last || g.Sum != g.Last {
				return ErrInvalid
			}
			continue
		}
		if g.N < 1 || g.N > maxN {
			return ErrInvalid
		}
		if !sumWithin(g.Sum, g.Min, g.Max, g.N) {
			return ErrInvalid
		}
	}
	return nil
}

// sumWithin checks min·n ≤ sum ≤ max·n in 128-bit arithmetic (all operands
// are non-negative).
func sumWithin(sum, lo, hi, n int64) bool {
	if sum < 0 {
		return false
	}
	return !less128(uint64(sum), uint64(lo), uint64(n)) && !greater128(uint64(sum), uint64(hi), uint64(n))
}

// less128 reports sum < a·n.
func less128(sum, a, n uint64) bool {
	h, l := bits.Mul64(a, n)
	return h > 0 || sum < l
}

// greater128 reports sum > a·n.
func greater128(sum, a, n uint64) bool {
	h, l := bits.Mul64(a, n)
	return h == 0 && sum > l
}
