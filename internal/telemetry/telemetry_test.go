package telemetry

import (
	"encoding/json"
	"errors"
	"math"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func validReport() *Report {
	r := &Report{
		V: 1, SessionID: NewSessionID(), Seq: 3, UptimeMs: 200_000, IntervalMs: 60_000, SentAt: 1_764_400_000_123,
		Build: Build{Version: "0.8.0", Commit: "63b2585c", Go: "go1.27.4", OS: "linux", Arch: "amd64"},
	}
	for i, c := range Config {
		r.Config[i] = c.Min
	}
	r.Config[ConfigIndex("telemetry_interval_s")] = 60
	for i := range r.Counters {
		r.Counters[i] = int64(i) * 1000
	}
	for i, g := range Gauges {
		if g.Sampling == Hz1 {
			r.Gauges[i] = Gauge{Present: true, Last: 5, Min: 1, Max: 9, Sum: 300, N: 60}
		} else {
			r.Gauges[i] = Gauge{Present: true, Last: 7, Min: 7, Max: 7, Sum: 7, N: 1}
		}
	}
	return r
}

func encode(t *testing.T, r *Report) []byte {
	t.Helper()
	b, err := r.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestInventoryTotalsAndNames(t *testing.T) {
	if NumCounters != 59 || NumGauges != 15 || NumConfig != 16 {
		t.Fatalf("inventory: %d counters, %d gauges, %d config (spec §4: 59, 15, 16)", NumCounters, NumGauges, NumConfig)
	}
	ident := regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	seen := map[string]bool{}
	check := func(k string) {
		if !ident.MatchString(k) || len(k)+len("config_")+len("_last") > 63 || seen[k] {
			t.Errorf("key %q: not a column identifier, too long or duplicate", k)
		}
		seen[k] = true
		for _, bad := range []string{"payload", "token", "info_hash", "infohash", "password", "secret", "name", "email", "detail", "reason", "addr", "url", "path", "peer"} {
			if strings.Contains(k, bad) {
				t.Errorf("key %q suggests forbidden content (%s)", k, bad)
			}
		}
	}
	for _, m := range Counters {
		check(m.Key)
	}
	for _, m := range Gauges {
		check(m.Key)
	}
	for _, c := range Config {
		check(c.Key)
		if c.Min > c.Max || c.Max > Cap || c.Min < 0 {
			t.Errorf("config %s bounds %d..%d", c.Key, c.Min, c.Max)
		}
	}
	for _, m := range append(Counters[:], Gauges[:]...) {
		if m.Group < 0 || m.Group >= NumGroups {
			t.Errorf("%s: group %d", m.Key, m.Group)
		}
	}
	hz := 0
	for _, g := range Gauges {
		if g.Sampling == Hz1 {
			hz++
		}
	}
	if hz != 3 {
		t.Fatalf("%d 1 Hz gauges, want 3 (leech_active, precheck_buffer, delivery_failing)", hz)
	}
}

// The report struct holds no string outside Build and no map or slice: the
// format has no free text, label or array (spec §3.1, §6.5).
func TestReportStructHasNoFreeFields(t *testing.T) {
	var walk func(tp reflect.Type, path string)
	walk = func(tp reflect.Type, path string) {
		switch tp.Kind() {
		case reflect.String:
			if !strings.HasPrefix(path, "Report.Build.") {
				t.Errorf("%s is a string outside build", path)
			}
		case reflect.Map, reflect.Slice, reflect.Interface, reflect.Pointer:
			t.Errorf("%s is a %s", path, tp.Kind())
		case reflect.Struct:
			for i := 0; i < tp.NumField(); i++ {
				walk(tp.Field(i).Type, path+"."+tp.Field(i).Name)
			}
		case reflect.Array:
			walk(tp.Elem(), path+"[]")
		}
	}
	walk(reflect.TypeOf(Report{}), "Report")
}

func TestRoundTripCarriesEveryInventoryKey(t *testing.T) {
	r := validReport()
	r.Gauges[GaugeIndex("rss_bytes")] = Gauge{}
	r.Config[ConfigIndex("filter_allowlist")] = 1
	b := encode(t, r)
	var top map[string]json.RawMessage
	if err := json.Unmarshal(b, &top); err != nil {
		t.Fatal(err)
	}
	for _, section := range []struct {
		name string
		keys []string
	}{{"counters", counterKeys}, {"gauges", gaugeNames}, {"config", configKeys}, {"build", buildKeys}} {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(top[section.name], &obj); err != nil {
			t.Fatal(err)
		}
		if len(obj) != len(section.keys) {
			t.Errorf("%s: %d keys, inventory %d", section.name, len(obj), len(section.keys))
		}
		for _, k := range section.keys {
			if _, ok := obj[k]; !ok {
				t.Errorf("%s lacks %s", section.name, k)
			}
		}
	}
	got, err := Decode(b)
	if err != nil {
		t.Fatal(err)
	}
	if *got != *r {
		t.Fatalf("round trip differs:\n%+v\n%+v", got, r)
	}
	if err := got.Validate(); err != nil {
		t.Fatal(err)
	}
	if len(b) > MaxBodyBytes/2 {
		t.Fatalf("a report is %d bytes; the spec expects about 4 KiB", len(b))
	}
}

func TestStrictDecoding(t *testing.T) {
	base := string(encode(t, validReport()))
	cases := map[string]string{
		"unknown top-level key":   strings.Replace(base, `"final":false`, `"final":false,"extra":1`, 1),
		"unknown counter":         strings.Replace(base, `"counters":{`, `"counters":{"bogus":1,`, 1),
		"unknown gauge member":    strings.Replace(base, `"n":60}`, `"n":60,"p99":1}`, 1),
		"duplicate key":           strings.Replace(base, `"final":false`, `"final":false,"final":false`, 1),
		"duplicate counter":       strings.Replace(base, `"counters":{`, `"counters":{"dht_results":0,`, 1),
		"trailing data":           base + `{}`,
		"trailing garbage":        base + `x`,
		"missing key":             strings.Replace(base, `"final":false,`, ``, 1),
		"missing counter":         strings.Replace(base, `"dht_results":0,`, ``, 1),
		"fraction":                strings.Replace(base, `"seq":3`, `"seq":3.0`, 1),
		"exponent":                strings.Replace(base, `"seq":3`, `"seq":3e0`, 1),
		"string number":           strings.Replace(base, `"seq":3`, `"seq":"3"`, 1),
		"overflow":                strings.Replace(base, `"seq":3`, `"seq":9223372036854775808`, 1),
		"bool as number":          strings.Replace(base, `"final":false`, `"final":0`, 1),
		"null scalar":             strings.Replace(base, `"seq":3`, `"seq":null`, 1),
		"array":                   strings.Replace(base, `"seq":3`, `"seq":[3]`, 1),
		"uppercase uuid":          strings.Replace(base, `"session_id":"`, `"session_id":"A`, 1),
		"config bool as int":      strings.Replace(base, `"filter_allowlist":false`, `"filter_allowlist":0`, 1),
		"config int as bool":      strings.Replace(base, `"log_level":0`, `"log_level":false`, 1),
		"log level as string":     strings.Replace(base, `"log_level":0`, `"log_level":"debug"`, 1),
		"not an object":           `[]`,
		"empty":                   ``,
		"gauge member missing":    strings.Replace(base, `,"n":60}`, `}`, 1),
		"gauge as number":         strings.Replace(base, `"leech_active":{`, `"leech_active":5,"x":{`, 1),
		"build member as number":  strings.Replace(base, `"os":"linux"`, `"os":1`, 1),
		"counters as array":       strings.Replace(base, `"counters":{`, `"counters":[{`, 1),
		"nested unknown in build": strings.Replace(base, `"arch":"amd64"`, `"arch":"amd64","tag":"x"`, 1),
	}
	for name, body := range cases {
		if body == base {
			t.Fatalf("%s: the case did not change the body", name)
		}
		if _, err := Decode([]byte(body)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
}

func TestVersion(t *testing.T) {
	base := string(encode(t, validReport()))
	for name, body := range map[string]string{
		"v2":              strings.Replace(base, `"v":1`, `"v":2`, 1),
		"v2 with new key": strings.Replace(strings.Replace(base, `"v":1`, `"v":2`, 1), `"final":false`, `"final":false,"new":1`, 1),
		"v0":              strings.Replace(base, `"v":1`, `"v":0`, 1),
	} {
		if _, err := Decode([]byte(body)); !errors.Is(err, ErrUnsupportedVersion) {
			t.Errorf("%s: %v", name, err)
		}
	}
	r := validReport()
	r.V = 2
	if err := r.Validate(); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatal(err)
	}
}

func TestNullGauges(t *testing.T) {
	for i, g := range Gauges {
		r := validReport()
		r.Gauges[i] = Gauge{}
		got, err := Decode(encode(t, r))
		if err != nil {
			t.Fatal(err)
		}
		err = got.Validate()
		if g.Nullable() != (err == nil) {
			t.Errorf("%s null: %v (nullable %t)", g.Key, err, g.Nullable())
		}
	}
	// A final report with an interval under one second: every 1 Hz gauge null.
	r := validReport()
	r.IntervalMs, r.Final = 400, true
	for i, g := range Gauges {
		if g.Sampling == Hz1 {
			r.Gauges[i] = Gauge{}
		}
	}
	if err := r.Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestBounds(t *testing.T) {
	C, G := Cap, GaugeMax
	type mut func(r *Report)
	ok := func(name string, m mut) {
		t.Helper()
		r := validReport()
		m(r)
		if err := r.Validate(); err != nil {
			t.Errorf("%s refused: %v", name, err)
		}
		if got, err := Decode(encode(t, r)); err != nil || *got != *r {
			t.Errorf("%s: round trip %v", name, err)
		}
	}
	bad := func(name string, m mut) {
		t.Helper()
		r := validReport()
		m(r)
		if err := r.Validate(); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s accepted: %v", name, err)
		}
	}
	hz := GaugeIndex("leech_active")
	rt := GaugeIndex("queue_bytes")

	ok("seq C", func(r *Report) { r.Seq = C })
	ok("seq C-1", func(r *Report) { r.Seq = C - 1 })
	bad("seq C+1", func(r *Report) { r.Seq = C + 1 })
	bad("seq 0", func(r *Report) { r.Seq = 0 })
	ok("seq 1", func(r *Report) { r.Seq, r.IntervalMs = 1, r.UptimeMs })
	bad("seq 1 interval != uptime", func(r *Report) { r.Seq = 1 })
	ok("uptime max", func(r *Report) { r.UptimeMs = MaxUptimeMs })
	bad("uptime max+1", func(r *Report) { r.UptimeMs = MaxUptimeMs + 1 })
	bad("uptime 0", func(r *Report) { r.UptimeMs, r.IntervalMs = 0, 0 })
	ok("interval = uptime", func(r *Report) { r.IntervalMs = r.UptimeMs })
	bad("interval > uptime", func(r *Report) { r.IntervalMs = r.UptimeMs + 1 })
	bad("interval 0", func(r *Report) { r.IntervalMs = 0 })
	ok("sent_at min", func(r *Report) { r.SentAt = SentAtMin })
	bad("sent_at min-1", func(r *Report) { r.SentAt = SentAtMin - 1 })
	ok("sent_at max-1", func(r *Report) { r.SentAt = SentAtMax - 1 })
	bad("sent_at max", func(r *Report) { r.SentAt = SentAtMax })
	ok("counter C", func(r *Report) { r.Counters[0] = C })
	ok("counter C-1", func(r *Report) { r.Counters[0] = C - 1 })
	bad("counter C+1", func(r *Report) { r.Counters[0] = C + 1 })
	bad("counter negative", func(r *Report) { r.Counters[5] = -1 })
	ok("gauge 2^44", func(r *Report) { r.Gauges[rt] = Gauge{true, G, G, G, G, 1} })
	ok("gauge 2^44-1", func(r *Report) { r.Gauges[rt] = Gauge{true, G - 1, G - 1, G - 1, G - 1, 1} })
	bad("gauge 2^44+1", func(r *Report) { r.Gauges[rt] = Gauge{true, G + 1, G + 1, G + 1, G + 1, 1} })
	bad("gauge negative", func(r *Report) { r.Gauges[rt] = Gauge{true, -1, -1, -1, -1, 1} })
	bad("min > last", func(r *Report) { r.Gauges[hz] = Gauge{true, 1, 2, 9, 300, 60} })
	bad("last > max", func(r *Report) { r.Gauges[hz] = Gauge{true, 10, 1, 9, 300, 60} })
	bad("report-time n 2", func(r *Report) { r.Gauges[rt] = Gauge{true, 7, 7, 7, 14, 2} })
	bad("report-time sum != last", func(r *Report) { r.Gauges[rt] = Gauge{true, 7, 7, 7, 8, 1} })
	bad("report-time n 0", func(r *Report) { r.Gauges[rt] = Gauge{true, 7, 7, 7, 7, 0} })
	bad("report-time min < last", func(r *Report) { r.Gauges[rt] = Gauge{true, 7, 6, 7, 7, 1} })
	bad("report-time max > last", func(r *Report) { r.Gauges[rt] = Gauge{true, 7, 7, 8, 7, 1} })
	bad("report-time sum < last", func(r *Report) { r.Gauges[rt] = Gauge{true, 7, 7, 7, 6, 1} })
	ok("report-time 0", func(r *Report) { r.Gauges[rt] = Gauge{true, 0, 0, 0, 0, 1} })
	// n ≤ min(⌊interval/1000⌋ + 2, 7200)
	ok("n at interval bound", func(r *Report) { r.Gauges[hz] = Gauge{true, 5, 1, 9, 62 * 5, 62} })
	bad("n past interval bound", func(r *Report) { r.Gauges[hz] = Gauge{true, 5, 1, 9, 63 * 5, 63} })
	ok("n 7200", func(r *Report) {
		r.UptimeMs, r.IntervalMs = 10_000_000, 9_000_000
		r.Gauges[hz] = Gauge{true, 5, 1, 9, 7200 * 5, 7200}
	})
	bad("n 7201", func(r *Report) {
		r.UptimeMs, r.IntervalMs = 10_000_000, 9_000_000
		r.Gauges[hz] = Gauge{true, 5, 1, 9, 7201 * 5, 7201}
	})
	bad("n 0", func(r *Report) { r.Gauges[hz] = Gauge{true, 5, 1, 9, 0, 0} })
	// sum against min·n and max·n
	ok("sum = min·n", func(r *Report) { r.Gauges[hz] = Gauge{true, 5, 1, 9, 60, 60} })
	bad("sum < min·n", func(r *Report) { r.Gauges[hz] = Gauge{true, 5, 1, 9, 59, 60} })
	ok("sum = max·n", func(r *Report) { r.Gauges[hz] = Gauge{true, 5, 1, 9, 540, 60} })
	bad("sum > max·n", func(r *Report) { r.Gauges[hz] = Gauge{true, 5, 1, 9, 541, 60} })
	ok("sum extreme", func(r *Report) {
		r.UptimeMs, r.IntervalMs = 10_000_000, 9_000_000
		r.Gauges[hz] = Gauge{true, G, G, G, G * 7200, 7200}
	})
	bad("sum extreme+1", func(r *Report) {
		r.UptimeMs, r.IntervalMs = 10_000_000, 9_000_000
		r.Gauges[hz] = Gauge{true, G, G, G, G*7200 + 1, 7200}
	})
	bad("sum negative", func(r *Report) { r.Gauges[hz] = Gauge{true, 0, 0, 0, -1, 1} })
	// configuration
	for i, c := range Config {
		ok("config "+c.Key+" min", func(r *Report) { r.Config[i] = c.Min })
		ok("config "+c.Key+" max", func(r *Report) { r.Config[i] = c.Max })
		if c.Min > 0 {
			bad("config "+c.Key+" min-1", func(r *Report) { r.Config[i] = c.Min - 1 })
		}
		if c.Kind != ConfigBool {
			bad("config "+c.Key+" max+1", func(r *Report) { r.Config[i] = c.Max + 1 })
		}
	}
	bad("bad uuid version", func(r *Report) { r.SessionID[6] = 0x10 })
	bad("bad build", func(r *Report) { r.Build.Commit = "HEAD" })
}

// The 128-bit check: products beyond 64 bits are compared exactly.
func TestSumCheckIs128Bit(t *testing.T) {
	if sumWithin(math.MaxInt64, 1<<62, 1<<62, 4) {
		t.Fatal("min·n = 2^64 accepted a smaller sum")
	}
	if !sumWithin(math.MaxInt64, 0, 1<<62, 4) {
		t.Fatal("max·n = 2^64 refused a smaller sum")
	}
	if sumWithin(5, 1, 1, 4) || !sumWithin(4, 1, 1, 4) {
		t.Fatal("small products")
	}
}

func TestBuildGrammars(t *testing.T) {
	good := []Build{
		{"dev", "unknown", "go1.27.4", "linux", "amd64"},
		{"0.8.0-rc3+meta_1", strings.Repeat("a", 40), "go1.27rc1", "darwin", "arm64"},
		{strings.Repeat("v", 64), "abcdef0", "go" + strings.Repeat("1", 32), strings.Repeat("x", 16), "riscv64"},
	}
	for _, b := range good {
		if !b.Valid() {
			t.Errorf("refused %+v", b)
		}
	}
	bad := []Build{
		{"", "unknown", "go1", "linux", "amd64"},
		{"-dev", "unknown", "go1", "linux", "amd64"},
		{strings.Repeat("v", 65), "unknown", "go1", "linux", "amd64"},
		{"dev", "abcdef", "go1", "linux", "amd64"},
		{"dev", strings.Repeat("a", 41), "go1", "linux", "amd64"},
		{"dev", "ABCDEF0", "go1", "linux", "amd64"},
		{"dev", "unknown", "go", "linux", "amd64"},
		{"dev", "unknown", "go1 x", "linux", "amd64"},
		{"dev", "unknown", "go1", "Linux", "amd64"},
		{"dev", "unknown", "go1", "linux", strings.Repeat("a", 17)},
		{"dev/../x", "unknown", "go1", "linux", "amd64"},
		{"http://x", "unknown", "go1", "linux", "amd64"},
	}
	for _, b := range bad {
		if b.Valid() {
			t.Errorf("accepted %+v", b)
		}
	}
}

func TestSessionID(t *testing.T) {
	for range 100 {
		id := NewSessionID()
		got, ok := ParseSessionID(id.String())
		if !ok || got != id {
			t.Fatalf("%s does not parse back", id)
		}
	}
	for _, s := range []string{"", "4f0c0000-0000-4000-8000-00000000000", "4F0C0000-0000-4000-8000-000000000000",
		"4f0c0000-0000-1000-8000-000000000000", "4f0c0000-0000-4000-c000-000000000000", "{4f0c0000-0000-4000-8000-000000000000}"} {
		if _, ok := ParseSessionID(s); ok {
			t.Errorf("accepted %q", s)
		}
	}
}

// satAdd is SatAddSQL in Go, for values in [0, Cap]: the oracle of the test
// below.
func satAdd(a, b int64) int64 {
	if b > Cap-a {
		return Cap
	}
	return a + b
}

func TestSaturatingAddition(t *testing.T) {
	if got := SatAddSQL("a", "b"); got != "CASE WHEN b > 4611686018427387904 - a THEN 4611686018427387904 ELSE a + b END" {
		t.Fatalf("SatAddSQL: %s", got)
	}
	for _, tc := range [][3]int64{{0, 0, 0}, {Cap - 1, 1, Cap}, {Cap, 1, Cap}, {Cap, Cap, Cap}, {Cap - 1, 0, Cap - 1}, {1, Cap - 2, Cap - 1}, {Cap / 2, Cap/2 + 1, Cap}} {
		if got := satAdd(tc[0], tc[1]); got != tc[2] {
			t.Errorf("satAdd(%d, %d) = %d, want %d", tc[0], tc[1], got, tc[2])
		}
	}
}
