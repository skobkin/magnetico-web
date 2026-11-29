package opflags

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// defaults returns CrawlOptions equivalent to the built-in flag defaults.
func defaults() CrawlOptions {
	return CrawlOptions{
		IngestURL:           "https://ingest.example.org",
		IngestToken:         "0123456789abcdef0123456789abcdef",
		QueueDir:            "magnetico-crawl-queue",
		QueueMaxBytes:       1 << 30,
		LeechMaxActive:      32,
		PyroscopeURL:        "",
		IndexerAddrs:        []string{"0.0.0.0:0"},
		IndexerMaxNeighbors: 5000,
		LeechDeadline:       600,
		LeechMaxN:           1000,
		MaxRPS:              500,
		BootstrappingNodes: []string{
			"dht.tgragnato.it:80", "dht.tgragnato.it:443", "dht.tgragnato.it:1337",
			"dht.tgragnato.it:6969", "dht.tgragnato.it:6881", "dht.tgragnato.it:25401",
		},
		FilterNodesCIDRs:  []string{""},
		LogLevel:          "info",
		SummaryInterval:   5 * time.Minute,
		TelemetryInterval: time.Minute,
	}
}

func TestApplyYamlConfig_SparseFileKeepsDefaults(t *testing.T) {
	t.Parallel()

	data := []byte("queueDir: /q/file-only\n")

	o := &OpFlags{Crawl: defaults()}
	if err := o.applyYamlConfig(data, map[string]bool{}); err != nil {
		t.Fatalf("applyYamlConfig() error = %v", err)
	}

	expected := defaults()
	expected.QueueDir = "/q/file-only"

	if !reflect.DeepEqual(o.Crawl, expected) {
		t.Errorf("sparse file changed fields other than queueDir:\n got %+v\nwant %+v", o.Crawl, expected)
	}
}

func TestApplyYamlConfig_ExplicitValuesApplied(t *testing.T) {
	t.Parallel()

	data := []byte("maxRPS: 123\nindexerAddrs:\n  - 127.0.0.1:6881\n  - 127.0.0.2:6881\n")

	o := &OpFlags{Crawl: defaults()}
	if err := o.applyYamlConfig(data, map[string]bool{}); err != nil {
		t.Fatalf("applyYamlConfig() error = %v", err)
	}

	if o.Crawl.MaxRPS != 123 {
		t.Errorf("MaxRPS = %d, want 123", o.Crawl.MaxRPS)
	}
	if len(o.Crawl.IndexerAddrs) != 2 || o.Crawl.IndexerAddrs[0] != "127.0.0.1:6881" || o.Crawl.IndexerAddrs[1] != "127.0.0.2:6881" {
		t.Errorf("IndexerAddrs = %v, want two explicit addresses", o.Crawl.IndexerAddrs)
	}
}

func TestApplyYamlConfig_ZeroishValuesApply(t *testing.T) {
	t.Parallel()

	// A file that explicitly sets a zero-ish value must apply it; it must not
	// be mistaken for an absent key.
	data := []byte("leechMaxN: 0\nfilterNodesCIDRs: []\n")

	o := &OpFlags{Crawl: defaults()}
	if err := o.applyYamlConfig(data, map[string]bool{}); err != nil {
		t.Fatalf("applyYamlConfig() error = %v", err)
	}

	if o.Crawl.LeechMaxN != 0 {
		t.Errorf("LeechMaxN = %d, want 0", o.Crawl.LeechMaxN)
	}
	if o.Crawl.FilterNodesCIDRs == nil || len(o.Crawl.FilterNodesCIDRs) != 0 {
		t.Errorf("FilterNodesCIDRs = %#v, want empty non-nil slice", o.Crawl.FilterNodesCIDRs)
	}
}

func TestApplyYamlConfig_CLIBeatsFile(t *testing.T) {
	t.Parallel()

	data := []byte("queueDir: /q/file\nmaxRPS: 123\n")

	o := &OpFlags{Crawl: defaults()}
	explicit := map[string]bool{"queue-dir": true}
	if err := o.applyYamlConfig(data, explicit); err != nil {
		t.Fatalf("applyYamlConfig() error = %v", err)
	}

	if o.Crawl.QueueDir != defaults().QueueDir {
		t.Errorf("explicit CLI flag was overwritten by the file: %s", o.Crawl.QueueDir)
	}
	if o.Crawl.MaxRPS != 123 {
		t.Errorf("MaxRPS = %d, want 123 (file value for a non-explicit flag)", o.Crawl.MaxRPS)
	}
}

func TestApplyYamlConfig_UnknownKeyRejected(t *testing.T) {
	t.Parallel()

	data := []byte("queueDir: /q/x\nrunWeb: true\n")

	o := &OpFlags{Crawl: defaults()}
	err := o.applyYamlConfig(data, map[string]bool{})
	if err == nil || !strings.Contains(err.Error(), "runWeb") {
		t.Errorf("expected unknown-key error mentioning runWeb, got: %v", err)
	}
}

func TestApplyYamlConfig_DerivedFieldRejected(t *testing.T) {
	t.Parallel()

	// The payloads are the shapes that strict decoding silently accepted
	// before the field was excluded: an empty list and null decode into the
	// []net.IPNet field without error and were then ignored by the merge
	// layer. (Scalar, non-empty-list and mapping payloads already failed with
	// type errors, and camelCase was rejected only by accident of verbatim
	// key matching.) yaml:"-" makes any shape a loud unknown-field error.
	tests := []struct {
		name string
		data string
		key  string
	}{
		{
			name: "lowercase render name with empty list",
			data: "queueDir: /q/x\nfilternodesipnets: []\n",
			key:  "filternodesipnets",
		},
		{
			name: "lowercase render name with null",
			data: "queueDir: /q/x\nfilternodesipnets: null\n",
			key:  "filternodesipnets",
		},
		{
			name: "camelCase",
			data: "queueDir: /q/x\nfilterNodesIpNets:\n  - ip: [10, 0, 0, 0]\n    mask: [255, 255, 0, 0]\n",
			key:  "filterNodesIpNets",
		},
		{
			name: "derived deny prefixes",
			data: "queueDir: /q/x\ndenyPrefixes: []\n",
			key:  "denyPrefixes",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			o := &OpFlags{Crawl: defaults()}
			err := o.applyYamlConfig([]byte(tt.data), map[string]bool{})
			if err == nil || !strings.Contains(err.Error(), `unknown field "`+tt.key+`"`) {
				t.Errorf("expected unknown-field error naming %s, got: %v", tt.key, err)
			}
		})
	}
}

func TestApplyYamlConfig_CidrsApplyAndIpNetsStayDerived(t *testing.T) {
	t.Parallel()

	data := []byte("filterNodesCIDRs:\n  - 192.168.1.0/24\n")

	o := &OpFlags{Crawl: defaults()}
	if err := o.applyYamlConfig(data, map[string]bool{}); err != nil {
		t.Fatalf("applyYamlConfig() error = %v", err)
	}

	if len(o.Crawl.FilterNodesCIDRs) != 1 || o.Crawl.FilterNodesCIDRs[0] != "192.168.1.0/24" {
		t.Errorf("FilterNodesCIDRs = %v, want [192.168.1.0/24]", o.Crawl.FilterNodesCIDRs)
	}
	if o.Crawl.FilterNodesIpNets != nil {
		t.Errorf("FilterNodesIpNets = %v, want nil before check() derives it", o.Crawl.FilterNodesIpNets)
	}

	// check() derives it. The bootstrapping nodes are replaced because the
	// upstream defaults are rejected in filter mode.
	crawl := o.Crawl
	crawl.BootstrappingNodes = []string{"internal:6881"}
	if err := crawl.check(); err != nil {
		t.Fatalf("check() error = %v", err)
	}
	if len(crawl.FilterNodesIpNets) != 1 || crawl.FilterNodesIpNets[0].String() != "192.168.1.0/24" {
		t.Errorf("FilterNodesIpNets = %v, want the derived 192.168.1.0/24", crawl.FilterNodesIpNets)
	}
}

func TestApplyEnvConfig_Precedence(t *testing.T) {
	// t.Setenv forbids parallel execution.
	data := []byte("queueDir: /q/file\nmaxRPS: 123\n")

	t.Run("EnvBeatsFile", func(t *testing.T) {
		t.Setenv("MAGNETICO_CRAWL_QUEUE_DIR", "/q/env")

		o := &OpFlags{Crawl: defaults()}
		if err := o.applyYamlConfig(data, map[string]bool{}); err != nil {
			t.Fatalf("applyYamlConfig() error = %v", err)
		}
		if err := o.applyEnvConfig(map[string]bool{}); err != nil {
			t.Fatalf("applyEnvConfig() error = %v", err)
		}

		if o.Crawl.QueueDir != "/q/env" {
			t.Errorf("DatabaseURL = %s, want the env value", o.Crawl.QueueDir)
		}
		if o.Crawl.MaxRPS != 123 {
			t.Errorf("MaxRPS = %d, want the file value", o.Crawl.MaxRPS)
		}
	})

	t.Run("EnvIgnoredWhenFlagExplicit", func(t *testing.T) {
		t.Setenv("MAGNETICO_CRAWL_QUEUE_DIR", "/q/env")

		o := &OpFlags{Crawl: defaults()}
		explicit := map[string]bool{"queue-dir": true}
		if err := o.applyEnvConfig(explicit); err != nil {
			t.Fatalf("applyEnvConfig() error = %v", err)
		}

		if o.Crawl.QueueDir != defaults().QueueDir {
			t.Errorf("DatabaseURL = %s, want the CLI/default value", o.Crawl.QueueDir)
		}
	})

	t.Run("EnvListSplitsOnCommas", func(t *testing.T) {
		t.Setenv("MAGNETICO_CRAWL_BOOTSTRAP_NODE", "host1:6881,host2:6881")

		o := &OpFlags{Crawl: defaults()}
		if err := o.applyEnvConfig(map[string]bool{}); err != nil {
			t.Fatalf("applyEnvConfig() error = %v", err)
		}

		if len(o.Crawl.BootstrappingNodes) != 2 || o.Crawl.BootstrappingNodes[0] != "host1:6881" {
			t.Errorf("BootstrappingNodes = %v, want two comma-separated hosts", o.Crawl.BootstrappingNodes)
		}
	})

	t.Run("EmptyEnvTreatedAsUnset", func(t *testing.T) {
		t.Setenv("MAGNETICO_CRAWL_QUEUE_DIR", "")

		o := &OpFlags{Crawl: defaults()}
		if err := o.applyEnvConfig(map[string]bool{}); err != nil {
			t.Fatalf("applyEnvConfig() error = %v", err)
		}

		if o.Crawl.QueueDir != defaults().QueueDir {
			t.Errorf("DatabaseURL = %s, want the default (empty env is unset)", o.Crawl.QueueDir)
		}
	})

	t.Run("UnknownEnvRejected", func(t *testing.T) {
		t.Setenv("MAGNETICO_CRAWL_BOGUS", "1")

		o := &OpFlags{Crawl: defaults()}
		err := o.applyEnvConfig(map[string]bool{})
		if err == nil || !strings.Contains(err.Error(), "MAGNETICO_CRAWL_BOGUS") {
			t.Errorf("expected unknown-variable error, got: %v", err)
		}
	})

	t.Run("DerivedFieldEnvRejected", func(t *testing.T) {
		t.Setenv("MAGNETICO_CRAWL_FILTER_NODES_IP_NETS", "10.0.0.0/8")

		o := &OpFlags{Crawl: defaults()}
		err := o.applyEnvConfig(map[string]bool{})
		if err == nil || !strings.Contains(err.Error(), "MAGNETICO_CRAWL_FILTER_NODES_IP_NETS") {
			t.Errorf("expected unknown-variable error, got: %v", err)
		}
	})

	t.Run("ConversionErrorReported", func(t *testing.T) {
		t.Setenv("MAGNETICO_CRAWL_MAX_RPS", "not-a-number")

		o := &OpFlags{Crawl: defaults()}
		err := o.applyEnvConfig(map[string]bool{})
		if err == nil || !strings.Contains(err.Error(), "MAGNETICO_CRAWL_MAX_RPS") {
			t.Errorf("expected conversion error naming the variable, got: %v", err)
		}
	})
}

func TestApplyConfig_ConfigFilePathFromEnv(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yml")
	content := "queueDir: /q/envfile\n"
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("failed to write config file: %v", err)
	}
	t.Setenv("MAGNETICO_CONFIG_FILE_PATH", path)

	o := &OpFlags{Crawl: defaults()}
	if err := o.applyConfig(map[string]bool{}, "crawl"); err != nil {
		t.Fatalf("applyConfig() error = %v", err)
	}

	if o.Crawl.QueueDir != "/q/envfile" {
		t.Errorf("DatabaseURL = %s, want the file value via MAGNETICO_CONFIG_FILE_PATH", o.Crawl.QueueDir)
	}
}

func TestApplyConfig_MissingFileError(t *testing.T) {
	o := &OpFlags{
		ConfigFilePath: filepath.Join(t.TempDir(), "does-not-exist.yml"),
		Crawl:          defaults(),
	}
	if err := o.applyConfig(map[string]bool{}, "crawl"); err == nil {
		t.Error("expected an error for a missing config file, got nil")
	}
}

// A typo on one config line must not echo a neighboring DSN's password:
// yaml diagnostics quote source lines verbatim, so every diagnostic that
// can carry file content passes through redactSecrets.
func TestApplyYamlConfig_RedactsSecretsFromDiagnostics(t *testing.T) {
	t.Parallel()

	// Unknown key: the strict decode fails and its diagnostic quotes the
	// offending line — which carries its own credential — plus context
	// lines, including one with an empty-username URL password.
	data := []byte("migrateSourceDatabaseURL: postgres://src:SourceSecret@localhost/legacy\n" +
		"migrateDatabaseURL: postgres://:TargetSecret@localhost/t\n" +
		"unknownSetting: 1\n")
	o := &OpFlags{}
	err := o.applyYamlConfig(data, map[string]bool{})
	if err == nil {
		t.Fatal("applyYamlConfig() error = nil, want an unknown-setting error")
	}
	assertRedacted := func(msg string) {
		t.Helper()
		for _, secret := range []string{"SourceSecret", "TargetSecret", "REVIEWTAIL"} {
			if strings.Contains(msg, secret) {
				t.Errorf("diagnostic leaked secret %q: %s", secret, msg)
			}
		}
	}
	assertRedacted(err.Error())
	if !strings.Contains(err.Error(), "unknownSetting") {
		t.Errorf("diagnostic lost the offending key: %s", err.Error())
	}

	// Invalid YAML syntax: the generic decode fails the same way.
	o = &OpFlags{}
	err = o.applyYamlConfig([]byte("migrateSourceDatabaseURL: postgres://src:SourceSecret@localhost/legacy\nfoo: [::"), map[string]bool{})
	if err == nil {
		t.Fatal("applyYamlConfig(invalid yaml) error = nil, want a syntax error")
	}
	assertRedacted(err.Error())

	// A YAML double-quoted value re-encodes conninfo escapes (`\\ ` spells a
	// conninfo escaped space): the raw excerpt line cannot be value-parsed
	// reliably, so credential-bearing lines are dropped whole.
	o = &OpFlags{}
	err = o.applyYamlConfig([]byte("migrateSourceDatabaseURL: \"host=localhost user=u password=HEAD\\\\ REVIEWTAIL dbname=d\"\nfoo: [::"), map[string]bool{})
	if err == nil {
		t.Fatal("applyYamlConfig(escaped DSN) error = nil, want a syntax error")
	}
	assertRedacted(err.Error())
}

func TestRedactSecrets(t *testing.T) {
	t.Parallel()

	cases := []struct{ name, in, want string }{
		{
			name: "url userinfo password",
			in:   `line 1: migrateSourceDatabaseURL: postgres://src:Sup3rSecret@localhost/legacy`,
			want: `line 1: migrateSourceDatabaseURL: postgres://src:xxxxx@localhost/legacy`,
		},
		{
			name: "url without password untouched",
			in:   `databaseURL: postgres://localhost:5432/db`,
			want: `databaseURL: postgres://localhost:5432/db`,
		},
		{
			name: "key-value DSN password",
			in:   `source: host=localhost port=5432 password=Sup3rSecret sslmode=disable`,
			want: `source: host=localhost port=5432 password=xxxxx sslmode=disable`,
		},
		{
			name: "yaml key colon form",
			in:   "password: Sup3rSecret",
			want: "password: xxxxx",
		},
		{
			name: "empty-username URL password",
			in:   `migrateSourceDatabaseURL: postgres://:Sup3rSecret@localhost/legacy`,
			want: `migrateSourceDatabaseURL: postgres://:xxxxx@localhost/legacy`,
		},
		{
			name: "quoted value with spaces",
			in:   `source: host=localhost password='HEAD SECRET_TAIL'`,
			want: `source: host=localhost password=xxxxx`,
		},
		{
			name: "percent-encoded query key",
			in:   `source: postgres://h/db?%70assword=SECRET`,
			want: `source: postgres://h/db?%70assword=xxxxx`,
		},
		{
			name: "single-quoted value with escaped quote",
			in:   `source: host=localhost password='HEAD\' SECRET_TAIL'`,
			want: `source: host=localhost password=xxxxx`,
		},
		{
			name: "unquoted value with escaped space",
			in:   `source: host=localhost password=HEAD\ SECRET_TAIL`,
			want: `source: host=localhost password=xxxxx`,
		},
		{
			name: "pwd key spelled correctly",
			in:   `source: host=localhost pwd=Sup3rSecret sslmode=disable`,
			want: `source: host=localhost pwd=xxxxx sslmode=disable`,
		},
		{
			// A YAML double-quoted scalar re-encodes conninfo escapes (`\ `
			// spells a conninfo escaped space), so the raw excerpt line cannot
			// be value-parsed reliably: credential-bearing lines drop whole.
			name: "credential excerpt line dropped whole",
			in:   "config file: [2:6] sequence end token ']' not found\n   1 | source: host=localhost password=HEAD\\\\ REVIEWTAIL dbname=d\n>  2 | foo: [:: null",
			want: "config file: [2:6] sequence end token ']' not found\n   1 | [credential-bearing configuration line redacted]\n>  2 | foo: [:: null",
		},
		{
			name: "URL userinfo excerpt line dropped whole",
			in:   "   1 | databaseURL: postgres://src:Secret@localhost/db\n>  2 | x: [",
			want: "   1 | [credential-bearing configuration line redacted]\n>  2 | x: [",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := redactSecrets(tc.in); got != tc.want {
				t.Errorf("redactSecrets() = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestKeyValueDSNEscapeShapesAcceptedByPgx pins the premise of the escape
// cases above: the backslash-escaped value shapes (an escaped quote inside
// single quotes, an escaped space in a bare value) are valid conninfo for
// pgx — so a diagnostic that leaked their tails would leak a usable secret.
func TestKeyValueDSNEscapeShapesAcceptedByPgx(t *testing.T) {
	t.Parallel()

	quoted, err := pgx.ParseConfig(`host=localhost user=u password='HEAD\' SECRET_TAIL' dbname=d`)
	if err != nil {
		t.Fatalf("ParseConfig(escaped quote) error = %v", err)
	}
	if quoted.Password != `HEAD' SECRET_TAIL` {
		t.Fatalf("quoted password = %q, want %q", quoted.Password, `HEAD' SECRET_TAIL`)
	}
	bare, err := pgx.ParseConfig(`host=localhost user=u password=HEAD\ SECRET_TAIL dbname=d`)
	if err != nil {
		t.Fatalf("ParseConfig(escaped space) error = %v", err)
	}
	if bare.Password != `HEAD SECRET_TAIL` {
		t.Fatalf("bare password = %q, want %q", bare.Password, `HEAD SECRET_TAIL`)
	}
}

func TestEgressPolicySettings(t *testing.T) {
	// t.Setenv forbids parallel execution.
	t.Run("YAML", func(t *testing.T) {
		o := &OpFlags{Crawl: defaults()}
		data := []byte("denyCIDRs:\n  - 203.0.113.0/24\nallowNonGlobalAddrs: true\n")
		if err := o.applyYamlConfig(data, map[string]bool{}); err != nil {
			t.Fatalf("applyYamlConfig() error = %v", err)
		}
		if len(o.Crawl.DenyCIDRs) != 1 || !o.Crawl.AllowNonGlobalAddrs {
			t.Fatalf("DenyCIDRs = %v, AllowNonGlobalAddrs = %v", o.Crawl.DenyCIDRs, o.Crawl.AllowNonGlobalAddrs)
		}
		if o.Crawl.DenyPrefixes != nil {
			t.Fatalf("DenyPrefixes = %v, want nil before check() derives it", o.Crawl.DenyPrefixes)
		}
		crawl := o.Crawl
		if err := crawl.check(); err != nil {
			t.Fatalf("check() error = %v", err)
		}
		if len(crawl.DenyPrefixes) != 1 || crawl.DenyPrefixes[0].String() != "203.0.113.0/24" {
			t.Fatalf("DenyPrefixes = %v, want the derived 203.0.113.0/24", crawl.DenyPrefixes)
		}
	})

	t.Run("Env", func(t *testing.T) {
		t.Setenv("MAGNETICO_CRAWL_DENY_CIDRS", "10.0.0.0/8, 2001:db8::/32")
		t.Setenv("MAGNETICO_CRAWL_ALLOW_NON_GLOBAL_ADDRS", "true")
		o := &OpFlags{Crawl: defaults()}
		if err := o.applyEnvConfig(map[string]bool{}); err != nil {
			t.Fatalf("applyEnvConfig() error = %v", err)
		}
		if len(o.Crawl.DenyCIDRs) != 2 || !o.Crawl.AllowNonGlobalAddrs {
			t.Fatalf("DenyCIDRs = %v, AllowNonGlobalAddrs = %v", o.Crawl.DenyCIDRs, o.Crawl.AllowNonGlobalAddrs)
		}
	})

	t.Run("EnvBadBool", func(t *testing.T) {
		t.Setenv("MAGNETICO_CRAWL_ALLOW_NON_GLOBAL_ADDRS", "maybe")
		o := &OpFlags{Crawl: defaults()}
		if err := o.applyEnvConfig(map[string]bool{}); err == nil {
			t.Fatal("applyEnvConfig() accepted a non-boolean value")
		}
	})

	t.Run("InvalidDenyCIDR", func(t *testing.T) {
		crawl := defaults()
		crawl.DenyCIDRs = []string{"10.0.0.0/33"}
		if err := crawl.checkDHT(); err == nil || !strings.Contains(err.Error(), "deny-cidrs") {
			t.Fatalf("checkDHT() error = %v, want a deny-cidrs error", err)
		}
	})
}
