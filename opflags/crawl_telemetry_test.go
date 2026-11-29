package opflags

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestCrawlTelemetryOptions(t *testing.T) {
	crawlEnv(t)
	o := &OpFlags{}
	if _, err := o.parseArgs([]string{"crawl"}); err != nil {
		t.Fatal(err)
	}
	if o.Crawl.TelemetryInterval != time.Minute || o.Crawl.TelemetryDisabled {
		t.Fatalf("defaults: %v %t", o.Crawl.TelemetryInterval, o.Crawl.TelemetryDisabled)
	}
	cfg := filepath.Join(t.TempDir(), "c.yml")
	if err := os.WriteFile(cfg, []byte("telemetryInterval: 2m\ntelemetryDisabled: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o = &OpFlags{}
	if _, err := o.parseArgs([]string{"--config-file-path", cfg, "crawl"}); err != nil {
		t.Fatal(err)
	}
	if o.Crawl.TelemetryInterval != 2*time.Minute || !o.Crawl.TelemetryDisabled {
		t.Fatalf("file: %v %t", o.Crawl.TelemetryInterval, o.Crawl.TelemetryDisabled)
	}
	t.Setenv("MAGNETICO_CRAWL_TELEMETRY_INTERVAL", "15s")
	t.Setenv("MAGNETICO_CRAWL_TELEMETRY_DISABLED", "false")
	o = &OpFlags{}
	if _, err := o.parseArgs([]string{"--config-file-path", cfg, "crawl"}); err != nil {
		t.Fatal(err)
	}
	if o.Crawl.TelemetryInterval != 15*time.Second || o.Crawl.TelemetryDisabled {
		t.Fatalf("env: %v %t", o.Crawl.TelemetryInterval, o.Crawl.TelemetryDisabled)
	}
	o = &OpFlags{}
	if _, err := o.parseArgs([]string{"--config-file-path", cfg, "crawl", "--telemetry-interval", "15m", "--telemetry-disabled"}); err != nil {
		t.Fatal(err)
	}
	if o.Crawl.TelemetryInterval != 15*time.Minute || !o.Crawl.TelemetryDisabled {
		t.Fatalf("flags: %v %t", o.Crawl.TelemetryInterval, o.Crawl.TelemetryDisabled)
	}
}

func TestCrawlTelemetryValidation(t *testing.T) {
	for name, c := range map[string]struct {
		env  map[string]string
		args []string
	}{
		"too short": {args: []string{"--telemetry-interval", "14s"}},
		"too long":  {env: map[string]string{"MAGNETICO_CRAWL_TELEMETRY_INTERVAL": "16m"}},
		"not time":  {env: map[string]string{"MAGNETICO_CRAWL_TELEMETRY_INTERVAL": "60"}},
		"bad bool":  {env: map[string]string{"MAGNETICO_CRAWL_TELEMETRY_DISABLED": "maybe"}},
	} {
		t.Run(name, func(t *testing.T) {
			crawlEnv(t)
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			_, err := (&OpFlags{}).parseArgs(append([]string{"crawl"}, c.args...))
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), "telemetry") {
				t.Fatalf("err = %v, want it to name the telemetry option", err)
			}
		})
	}
}
