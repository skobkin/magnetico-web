package repocheck

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/skobkin/magnetico-web/internal/opstats"
	"github.com/skobkin/magnetico-web/internal/telemetry"
)

// The metric names of the crawler telemetry contract equal the inventory
// (internal/telemetry), which generates the report struct, the decoder and
// the telemetry tables (internal/opstats; the drift test compares those with
// the frozen migration).
func TestTelemetrySpecNamesEqualTheInventory(t *testing.T) {
	spec := readRepo(t, "docs/specs/crawler-telemetry-v1.md")
	start, end := strings.Index(spec, "\n## 4. "), strings.Index(spec, "\n## 5. ")
	if start < 0 || end < start {
		t.Fatal("no §4 in the telemetry spec")
	}
	section := spec[start:end]
	row := regexp.MustCompile("(?m)^\\| `([a-z0-9_]+)` \\| ([a-z]+)")
	var counters, gauges, config []string
	for _, m := range row.FindAllStringSubmatch(section, -1) {
		switch m[2] {
		case "counter":
			counters = append(counters, m[1])
		case "gauge":
			gauges = append(gauges, m[1])
		case "int", "bool", "integer":
			config = append(config, m[1])
		}
	}
	var wantC, wantG, wantK []string
	for _, c := range telemetry.Counters {
		wantC = append(wantC, c.Key)
	}
	for _, g := range telemetry.Gauges {
		wantG = append(wantG, g.Key)
	}
	for _, c := range telemetry.Config {
		wantK = append(wantK, c.Key)
	}
	sameSetIn(t, "telemetry counters", counters, wantC)
	sameSetIn(t, "telemetry gauges", gauges, wantG)
	sameSetIn(t, "telemetry configuration", config, wantK)
	if !strings.Contains(section, fmt.Sprintf("**Totals:** %d counters and %d gauges.", telemetry.NumCounters, telemetry.NumGauges)) {
		t.Error("the totals line of §4 does not match the inventory")
	}
	for _, tbl := range opstats.GroupTableNames(opstats.GroupTelemetry) {
		if !strings.Contains(spec, tbl) {
			t.Errorf("table %s is not in the telemetry spec", tbl)
		}
	}
	for _, re := range []string{telemetry.BuildVersionPattern, telemetry.BuildCommitPattern, telemetry.BuildGoPattern, telemetry.BuildOSArchPattern} {
		if !strings.Contains(spec, strings.ReplaceAll(re, "|", "\\|")) && !strings.Contains(spec, re) {
			t.Errorf("the build grammar %s is not in the telemetry spec", re)
		}
	}
}

func sameSetIn(t *testing.T, what string, doc, schema []string) {
	t.Helper()
	have, want := map[string]bool{}, map[string]bool{}
	for _, n := range doc {
		have[n] = true
	}
	for _, n := range schema {
		want[n] = true
		if !have[n] {
			t.Errorf("%s: %q is in the inventory but not in docs/specs/crawler-telemetry-v1.md §4", what, n)
		}
	}
	for _, n := range doc {
		if !want[n] {
			t.Errorf("%s: %q is documented in docs/specs/crawler-telemetry-v1.md §4 but not in the inventory", what, n)
		}
	}
}
