package opflags

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func crawlEnv(t *testing.T) {
	t.Helper()
	t.Setenv("MAGNETICO_CRAWL_INGEST_TOKEN", goodToken)
	t.Setenv("MAGNETICO_CRAWL_INGEST_URL", "https://ingest.example.org")
}

func TestCrawlLoggingDefaults(t *testing.T) {
	crawlEnv(t)
	o := &OpFlags{}
	if _, err := o.parseArgs([]string{"crawl"}); err != nil {
		t.Fatal(err)
	}
	if o.Crawl.LogLevel != "info" || o.Crawl.SummaryInterval != 5*time.Minute {
		t.Fatalf("defaults: level %q interval %v", o.Crawl.LogLevel, o.Crawl.SummaryInterval)
	}
}

func TestCrawlLoggingSources(t *testing.T) {
	crawlEnv(t)
	cfg := filepath.Join(t.TempDir(), "c.yml")
	if err := os.WriteFile(cfg, []byte("logLevel: warn\nsummaryInterval: 1m\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Config file.
	o := &OpFlags{}
	if _, err := o.parseArgs([]string{"--config-file-path", cfg, "crawl"}); err != nil {
		t.Fatal(err)
	}
	if o.Crawl.LogLevel != "warn" || o.Crawl.SummaryInterval != time.Minute {
		t.Fatalf("file: %q %v", o.Crawl.LogLevel, o.Crawl.SummaryInterval)
	}

	// Environment over the file.
	t.Setenv("MAGNETICO_CRAWL_LOG_LEVEL", "debug")
	t.Setenv("MAGNETICO_CRAWL_SUMMARY_INTERVAL", "90s")
	o = &OpFlags{}
	if _, err := o.parseArgs([]string{"--config-file-path", cfg, "crawl"}); err != nil {
		t.Fatal(err)
	}
	if o.Crawl.LogLevel != "debug" || o.Crawl.SummaryInterval != 90*time.Second {
		t.Fatalf("env: %q %v", o.Crawl.LogLevel, o.Crawl.SummaryInterval)
	}

	// Flags over the environment.
	o = &OpFlags{}
	if _, err := o.parseArgs([]string{"--config-file-path", cfg, "crawl", "--log-level", "error", "--summary-interval", "1m"}); err != nil {
		t.Fatal(err)
	}
	if o.Crawl.LogLevel != "error" || o.Crawl.SummaryInterval != time.Minute {
		t.Fatalf("flags: %q %v", o.Crawl.LogLevel, o.Crawl.SummaryInterval)
	}
}

func TestCrawlLoggingValidation(t *testing.T) {
	for name, c := range map[string]struct {
		env  map[string]string
		args []string
		want string
	}{
		"unknown level":       {args: []string{"--log-level", "trace"}, want: "log-level"},
		"upper-case level":    {env: map[string]string{"MAGNETICO_CRAWL_LOG_LEVEL": "INFO"}, want: "log-level"},
		"interval too short":  {args: []string{"--summary-interval", "5s"}, want: "summary-interval"},
		"interval too long":   {env: map[string]string{"MAGNETICO_CRAWL_SUMMARY_INTERVAL": "25h"}, want: "summary-interval"},
		"interval not a time": {env: map[string]string{"MAGNETICO_CRAWL_SUMMARY_INTERVAL": "300"}, want: "MAGNETICO_CRAWL_SUMMARY_INTERVAL"},
	} {
		t.Run(name, func(t *testing.T) {
			crawlEnv(t)
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			_, err := (&OpFlags{}).parseArgs(append([]string{"crawl"}, c.args...))
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want it to mention %q", err, c.want)
			}
		})
	}
}
