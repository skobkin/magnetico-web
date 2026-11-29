package app

import (
	"net/netip"
	"testing"
	"time"

	"github.com/skobkin/magnetico-web/internal/telemetry"
	"github.com/skobkin/magnetico-web/opflags"
)

func TestTelemetryConfigIsWithinTheFormatBounds(t *testing.T) {
	o := &opflags.CrawlOptions{
		TelemetryInterval: time.Minute, LeechMaxActive: 32, LeechDeadline: 600, LeechMaxN: 1000, MaxRPS: 500,
		IndexerMaxNeighbors: 5000, IndexerAddrs: []string{"0.0.0.0:0"}, BootstrappingNodes: []string{"a:1", "b:2"},
		DenyPrefixes: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8")}, QueueMaxBytes: 1 << 30, LogLevel: "warn",
		SummaryInterval: 5 * time.Minute, PyroscopeURL: "https://secret.example/",
	}
	c := telemetryConfig(o)
	for i, k := range telemetry.Config {
		if c[i] < k.Min || c[i] > k.Max {
			t.Errorf("%s = %d outside %d..%d", k.Key, c[i], k.Min, k.Max)
		}
	}
	want := map[string]int64{
		"telemetry_interval_s": 60, "indexer_count": 1, "bootstrap_node_count": 2, "deny_cidr_count": 1,
		"filter_allowlist": 0, "log_level": 2, "summary_interval_s": 300, "pyroscope_enabled": 1, "queue_max_bytes": 1 << 30,
	}
	for k, v := range want {
		if got := c[telemetry.ConfigIndex(k)]; got != v {
			t.Errorf("%s = %d, want %d", k, got, v)
		}
	}
}
