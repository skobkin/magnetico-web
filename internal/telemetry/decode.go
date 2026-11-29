package telemetry

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strconv"
)

// MaxBodyBytes bounds a request body (spec §3.1).
const MaxBodyBytes = 16 << 10

var integer = regexp.MustCompile(`^-?(0|[1-9][0-9]*)$`)

// Decode parses a report strictly: unknown keys, duplicate keys, a missing
// required key, a wrong JSON type, a non-integer number and trailing data are
// errors. A report whose v is not 1 is ErrUnsupportedVersion even when the
// rest would not decode; every other failure is ErrInvalid. Decode does not
// apply the bounds of Validate.
func Decode(data []byte) (*Report, error) {
	r, err := decodeStrict(data)
	if err == nil {
		if r.V != Version {
			return nil, ErrUnsupportedVersion
		}
		return r, nil
	}
	var probe struct {
		V json.RawMessage `json:"v"`
	}
	if json.Unmarshal(data, &probe) == nil && probe.V != nil && string(probe.V) != "1" {
		return nil, ErrUnsupportedVersion
	}
	return nil, ErrInvalid
}

type parser struct{ dec *json.Decoder }

var errDecode = errors.New("decode")

func (p *parser) token() (json.Token, error) {
	t, err := p.dec.Token()
	if err != nil {
		return nil, errDecode
	}
	return t, nil
}

func (p *parser) open() error {
	t, err := p.token()
	if err != nil {
		return err
	}
	if d, ok := t.(json.Delim); !ok || d != '{' {
		return errDecode
	}
	return nil
}

// members reads the members of an object whose '{' is consumed. Each key
// must be one of keys, at most once, and all of them must occur; value
// consumes the member's value.
func (p *parser) members(keys []string, value func(i int) error) error {
	seen := make([]bool, len(keys))
	for p.dec.More() {
		t, err := p.token()
		if err != nil {
			return err
		}
		k, ok := t.(string)
		if !ok {
			return errDecode
		}
		i := indexOf(keys, k)
		if i < 0 || seen[i] {
			return errDecode
		}
		seen[i] = true
		if err := value(i); err != nil {
			return err
		}
	}
	if t, err := p.token(); err != nil || t != json.Delim('}') {
		return errDecode
	}
	for _, s := range seen {
		if !s {
			return errDecode
		}
	}
	return nil
}

func indexOf(keys []string, k string) int {
	for i, x := range keys {
		if x == k {
			return i
		}
	}
	return -1
}

func (p *parser) int() (int64, error) {
	t, err := p.token()
	if err != nil {
		return 0, err
	}
	n, ok := t.(json.Number)
	if !ok || !integer.MatchString(string(n)) {
		return 0, errDecode
	}
	v, err := strconv.ParseInt(string(n), 10, 64)
	if err != nil {
		return 0, errDecode
	}
	return v, nil
}

func (p *parser) bool() (bool, error) {
	t, err := p.token()
	if err != nil {
		return false, err
	}
	b, ok := t.(bool)
	if !ok {
		return false, errDecode
	}
	return b, nil
}

func (p *parser) string() (string, error) {
	t, err := p.token()
	if err != nil {
		return "", err
	}
	s, ok := t.(string)
	if !ok {
		return "", errDecode
	}
	return s, nil
}

var (
	topKeys   = []string{"v", "session_id", "seq", "uptime_ms", "interval_ms", "sent_at", "final", "build", "config", "counters", "gauges"}
	buildKeys = []string{"version", "commit", "go", "os", "arch"}
	gaugeKeys = []string{"last", "min", "max", "sum", "n"}
)

func keysOf[T any](items []T, key func(T) string) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = key(it)
	}
	return out
}

var (
	configKeys  = keysOf(Config[:], func(c ConfigKey) string { return c.Key })
	counterKeys = keysOf(Counters[:], func(m Metric) string { return m.Key })
	gaugeNames  = keysOf(Gauges[:], func(m Metric) string { return m.Key })
)

func decodeStrict(data []byte) (*Report, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	p := &parser{dec: dec}
	r := &Report{}
	if err := p.open(); err != nil {
		return nil, err
	}
	err := p.members(topKeys, func(i int) error {
		var err error
		switch topKeys[i] {
		case "v":
			r.V, err = p.int()
		case "session_id":
			var s string
			if s, err = p.string(); err == nil {
				var ok bool
				if r.SessionID, ok = ParseSessionID(s); !ok {
					err = errDecode
				}
			}
		case "seq":
			r.Seq, err = p.int()
		case "uptime_ms":
			r.UptimeMs, err = p.int()
		case "interval_ms":
			r.IntervalMs, err = p.int()
		case "sent_at":
			r.SentAt, err = p.int()
		case "final":
			r.Final, err = p.bool()
		case "build":
			err = p.build(&r.Build)
		case "config":
			err = p.config(&r.Config)
		case "counters":
			if err = p.open(); err == nil {
				err = p.members(counterKeys, func(j int) (e error) { r.Counters[j], e = p.int(); return })
			}
		case "gauges":
			if err = p.open(); err == nil {
				err = p.members(gaugeNames, func(j int) error { return p.gauge(&r.Gauges[j]) })
			}
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errDecode // trailing data
	}
	return r, nil
}

func (p *parser) build(b *Build) error {
	if err := p.open(); err != nil {
		return err
	}
	fields := []*string{&b.Version, &b.Commit, &b.Go, &b.OS, &b.Arch}
	return p.members(buildKeys, func(i int) (err error) { *fields[i], err = p.string(); return })
}

func (p *parser) config(c *[NumConfig]int64) error {
	if err := p.open(); err != nil {
		return err
	}
	return p.members(configKeys, func(i int) error {
		if Config[i].Kind == ConfigBool {
			b, err := p.bool()
			if b {
				c[i] = 1
			}
			return err
		}
		v, err := p.int()
		c[i] = v
		return err
	})
}

func (p *parser) gauge(g *Gauge) error {
	t, err := p.token()
	if err != nil {
		return err
	}
	if t == nil {
		return nil // null
	}
	if t != json.Delim('{') {
		return errDecode
	}
	g.Present = true
	fields := []*int64{&g.Last, &g.Min, &g.Max, &g.Sum, &g.N}
	return p.members(gaugeKeys, func(i int) (err error) { *fields[i], err = p.int(); return })
}
