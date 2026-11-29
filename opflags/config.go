package opflags

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/goccy/go-yaml"
	"github.com/jessevdk/go-flags"
)

const (
	envPrefix        = "MAGNETICO_CRAWL_"
	crawlTokenEnv    = envPrefix + "INGEST_TOKEN"
	migrateEnvPrefix = "MAGNETICO_MIGRATE_"

	// migrationEnvPrefix configures the migration source DSN outside the
	// command line (it has no CLI flag, so it can never appear in `ps`
	// output) and is validated — unknown names rejected — for every migrate
	// subcommand.
	migrationEnvPrefix = "MAGNETICO_MIGRATION_"

	// migrateDatabaseYamlKey and migrateDatabaseEnvName configure the
	// target DSN of the migrate subcommands outside the command line.
	migrateDatabaseYamlKey = "migrateDatabaseURL"
	migrateDatabaseEnvName = migrateEnvPrefix + "DATABASE"

	// migrateSourceDatabaseYamlKey and migrationSourceEnvName configure the
	// `migrate torrents` source DSN outside the command line (env over
	// file; there is no flag, so no explicit-map entry exists).
	migrateSourceDatabaseYamlKey = "migrateSourceDatabaseURL"

	// migrateUsersSourceYamlKey and migrationUsersSourceEnvName configure the
	// legacy PHP application's database for `migrate users` (a different
	// database from the torrent source). Config file and environment only.
	migrateUsersSourceYamlKey   = "migrateUsersSourceDatabaseURL"
	migrationUsersSourceEnvName = migrationEnvPrefix + "USERS_SOURCE_DSN"
	migrationSourceEnvName      = migrationEnvPrefix + "SOURCE_DSN"
)

// crawlSetting describes one configurable crawl option: its CLI long name,
// its YAML key and its environment variable, plus the setters used to apply
// values from the configuration file and the environment. The value
// precedence is CLI > ENV > config file > built-in defaults.
type crawlSetting struct {
	longName string
	yamlKey  string
	envName  string
	// copyFrom applies a value decoded from the configuration file.
	copyFrom func(dst *CrawlOptions, src *CrawlOptions)
	// setFromString applies an environment-variable value.
	setFromString func(o *CrawlOptions, value string) error
}

func parseUint(value string, bitSize int) (uint, error) {
	n, err := strconv.ParseUint(value, 10, bitSize)
	if err != nil {
		return 0, err
	}
	return uint(n), nil
}

func setStringList(value string) ([]string, error) {
	return strings.Split(value, ","), nil
}

var crawlSettings = []crawlSetting{
	{
		longName: "ingest-url", yamlKey: "ingestURL", envName: "MAGNETICO_CRAWL_INGEST_URL",
		copyFrom:      func(dst, src *CrawlOptions) { dst.IngestURL = src.IngestURL },
		setFromString: func(o *CrawlOptions, v string) error { o.IngestURL = v; return nil },
	},
	{
		longName: "queue-dir", yamlKey: "queueDir", envName: "MAGNETICO_CRAWL_QUEUE_DIR",
		copyFrom:      func(dst, src *CrawlOptions) { dst.QueueDir = src.QueueDir },
		setFromString: func(o *CrawlOptions, v string) error { o.QueueDir = v; return nil },
	},
	{
		longName: "queue-max-bytes", yamlKey: "queueMaxBytes", envName: "MAGNETICO_CRAWL_QUEUE_MAX_BYTES",
		copyFrom: func(dst, src *CrawlOptions) { dst.QueueMaxBytes = src.QueueMaxBytes },
		setFromString: func(o *CrawlOptions, v string) (err error) {
			o.QueueMaxBytes, err = strconv.ParseInt(v, 10, 64)
			return
		},
	},
	{
		longName: "leech-max-active", yamlKey: "leechMaxActive", envName: "MAGNETICO_CRAWL_LEECH_MAX_ACTIVE",
		copyFrom: func(dst, src *CrawlOptions) { dst.LeechMaxActive = src.LeechMaxActive },
		setFromString: func(o *CrawlOptions, v string) error {
			n, err := parseUint(v, strconv.IntSize)
			o.LeechMaxActive = n
			return err
		},
	},
	{
		longName: "pyroscope", yamlKey: "pyroscopeURL", envName: "MAGNETICO_CRAWL_PYROSCOPE",
		copyFrom:      func(dst, src *CrawlOptions) { dst.PyroscopeURL = src.PyroscopeURL },
		setFromString: func(o *CrawlOptions, v string) error { o.PyroscopeURL = v; return nil },
	},
	{
		longName: "log-level", yamlKey: "logLevel", envName: "MAGNETICO_CRAWL_LOG_LEVEL",
		copyFrom:      func(dst, src *CrawlOptions) { dst.LogLevel = src.LogLevel },
		setFromString: func(o *CrawlOptions, v string) error { o.LogLevel = strings.TrimSpace(v); return nil },
	},
	{
		longName: "summary-interval", yamlKey: "summaryInterval", envName: "MAGNETICO_CRAWL_SUMMARY_INTERVAL",
		copyFrom: func(dst, src *CrawlOptions) { dst.SummaryInterval = src.SummaryInterval },
		setFromString: func(o *CrawlOptions, v string) (err error) {
			o.SummaryInterval, err = time.ParseDuration(strings.TrimSpace(v))
			return err
		},
	},
	{
		longName: "indexer-addr", yamlKey: "indexerAddrs", envName: "MAGNETICO_CRAWL_INDEXER_ADDR",
		copyFrom:      func(dst, src *CrawlOptions) { dst.IndexerAddrs = src.IndexerAddrs },
		setFromString: func(o *CrawlOptions, v string) error { l, err := setStringList(v); o.IndexerAddrs = l; return err },
	},
	{
		longName: "indexer-max-neighbors", yamlKey: "indexerMaxNeighbors", envName: "MAGNETICO_CRAWL_INDEXER_MAX_NEIGHBORS",
		copyFrom: func(dst, src *CrawlOptions) { dst.IndexerMaxNeighbors = src.IndexerMaxNeighbors },
		setFromString: func(o *CrawlOptions, v string) error {
			n, err := parseUint(v, strconv.IntSize)
			o.IndexerMaxNeighbors = n
			return err
		},
	},
	{
		longName: "leech-deadline", yamlKey: "leechDeadline", envName: "MAGNETICO_CRAWL_LEECH_DEADLINE",
		copyFrom: func(dst, src *CrawlOptions) { dst.LeechDeadline = src.LeechDeadline },
		setFromString: func(o *CrawlOptions, v string) error {
			n, err := parseUint(v, strconv.IntSize)
			o.LeechDeadline = n
			return err
		},
	},
	{
		longName: "leech-max-n", yamlKey: "leechMaxN", envName: "MAGNETICO_CRAWL_LEECH_MAX_N",
		copyFrom: func(dst, src *CrawlOptions) { dst.LeechMaxN = src.LeechMaxN },
		setFromString: func(o *CrawlOptions, v string) error {
			n, err := parseUint(v, strconv.IntSize)
			o.LeechMaxN = n
			return err
		},
	},
	{
		longName: "max-rps", yamlKey: "maxRPS", envName: "MAGNETICO_CRAWL_MAX_RPS",
		copyFrom: func(dst, src *CrawlOptions) { dst.MaxRPS = src.MaxRPS },
		setFromString: func(o *CrawlOptions, v string) error {
			n, err := parseUint(v, strconv.IntSize)
			o.MaxRPS = n
			return err
		},
	},
	{
		longName: "bootstrap-node", yamlKey: "bootstrappingNodes", envName: "MAGNETICO_CRAWL_BOOTSTRAP_NODE",
		copyFrom: func(dst, src *CrawlOptions) { dst.BootstrappingNodes = src.BootstrappingNodes },
		setFromString: func(o *CrawlOptions, v string) error {
			l, err := setStringList(v)
			o.BootstrappingNodes = l
			return err
		},
	},
	{
		longName: "filter-nodes-cidrs", yamlKey: "filterNodesCIDRs", envName: "MAGNETICO_CRAWL_FILTER_NODES_CIDRS",
		copyFrom:      func(dst, src *CrawlOptions) { dst.FilterNodesCIDRs = src.FilterNodesCIDRs },
		setFromString: func(o *CrawlOptions, v string) error { l, err := setStringList(v); o.FilterNodesCIDRs = l; return err },
	},
	{
		longName: "deny-cidrs", yamlKey: "denyCIDRs", envName: "MAGNETICO_CRAWL_DENY_CIDRS",
		copyFrom:      func(dst, src *CrawlOptions) { dst.DenyCIDRs = src.DenyCIDRs },
		setFromString: func(o *CrawlOptions, v string) error { l, err := setStringList(v); o.DenyCIDRs = l; return err },
	},
	{
		longName: "allow-non-global-addrs", yamlKey: "allowNonGlobalAddrs", envName: "MAGNETICO_CRAWL_ALLOW_NON_GLOBAL_ADDRS",
		copyFrom: func(dst, src *CrawlOptions) { dst.AllowNonGlobalAddrs = src.AllowNonGlobalAddrs },
		setFromString: func(o *CrawlOptions, v string) error {
			b, err := parseBool(v)
			o.AllowNonGlobalAddrs = b
			return err
		},
	},
	{
		longName: "telemetry-interval", yamlKey: "telemetryInterval", envName: "MAGNETICO_CRAWL_TELEMETRY_INTERVAL",
		copyFrom: func(dst, src *CrawlOptions) { dst.TelemetryInterval = src.TelemetryInterval },
		setFromString: func(o *CrawlOptions, v string) (err error) {
			o.TelemetryInterval, err = time.ParseDuration(strings.TrimSpace(v))
			return err
		},
	},
	{
		longName: "telemetry-disabled", yamlKey: "telemetryDisabled", envName: "MAGNETICO_CRAWL_TELEMETRY_DISABLED",
		copyFrom: func(dst, src *CrawlOptions) { dst.TelemetryDisabled = src.TelemetryDisabled },
		setFromString: func(o *CrawlOptions, v string) error {
			b, err := parseBool(v)
			o.TelemetryDisabled = b
			return err
		},
	},
}

// applyConfig overlays the configuration file and the environment onto the
// parsed options of the active command, enforcing CLI > ENV > config file >
// defaults. The config file is shared across subcommands: it is decoded
// strictly against every documented key of all subcommands (so a typo in an
// unused section is still an error), and only the active command's settings
// are merged in.
// explicit maps the long names of options set on the command line.
func (o *OpFlags) applyConfig(explicit map[string]bool, command string) error {
	// The config file location itself follows CLI > ENV.
	configPath := o.ConfigFilePath
	if !explicit["config-file-path"] {
		if value, ok := os.LookupEnv("MAGNETICO_CONFIG_FILE_PATH"); ok && value != "" {
			configPath = value
		}
	}

	if configPath != "" {
		data, err := os.ReadFile(configPath)
		if err != nil {
			return err
		}
		if err := o.applyYamlConfig(data, explicit); err != nil {
			return err
		}
	}

	switch command {
	case "crawl":
		return o.applyEnvConfig(explicit)
	case "ingest":
		return o.applyEnvIngestConfig(explicit)
	case "web":
		return o.applyEnvWebConfig(explicit)
	case "migrate":
		if err := o.applyEnvMigrateConfig(explicit); err != nil {
			return err
		}
		return o.applyEnvMigrationConfig()
	default:
		return fmt.Errorf("unknown command %q", command)
	}
}

// applyYamlConfig merges the parsed file into the live options. The file is
// decoded twice: once into a generic map to learn which keys are present, and
// once strictly into the combined view of every subcommand's documented keys
// (unknown keys are an error — including those of inactive subcommands). Only
// present keys are merged, so a sparse file never replaces defaults with zero
// values; explicitly configured zero-ish values are real values and apply.
func (o *OpFlags) applyYamlConfig(data []byte, explicit map[string]bool) error {
	var present map[string]any
	if err := yaml.Unmarshal(data, &present); err != nil {
		return fmt.Errorf("config file: %s", redactSecrets(err.Error()))
	}

	if _, stale := present["databaseURL"]; stale {
		return errors.New("config file: the crawl key databaseURL was removed: the crawler no longer connects to PostgreSQL " +
			"(configure ingestURL and the MAGNETICO_CRAWL_INGEST_TOKEN environment variable instead; see UPGRADE.md)")
	}

	var file struct {
		CrawlOptions             `yaml:",inline"`
		MigrateDatabaseURL       string `yaml:"migrateDatabaseURL"`
		MigrateSourceDatabaseURL string `yaml:"migrateSourceDatabaseURL"`
		// MigrateUsersSourceDatabaseURL is the legacy PHP users database.
		MigrateUsersSourceDatabaseURL string `yaml:"migrateUsersSourceDatabaseURL"`
		// Web is the `web:` section; its keys are checked by mergeWebYaml.
		Web any `yaml:"web"`
	}
	if err := yaml.UnmarshalWithOptions(data, &file, yaml.Strict()); err != nil {
		return fmt.Errorf("config file: %s", redactSecrets(err.Error()))
	}

	for _, s := range crawlSettings {
		if _, found := present[s.yamlKey]; !found {
			continue
		}
		if explicit[s.longName] {
			continue
		}
		s.copyFrom(&o.Crawl, &file.CrawlOptions)
	}

	if err := o.mergeWebYaml(file.Web, explicit); err != nil {
		return err
	}

	// The migrate target DSN key feeds whichever migrate subcommand runs.
	if _, found := present[migrateDatabaseYamlKey]; found && !explicit["database"] {
		o.Migrate.SchemaInit.DatabaseURL = file.MigrateDatabaseURL
		o.Migrate.IngestSchemaInit.DatabaseURL = file.MigrateDatabaseURL
		o.Migrate.StatsSchemaInit.DatabaseURL = file.MigrateDatabaseURL
		o.Migrate.WebSchemaInit.DatabaseURL = file.MigrateDatabaseURL
		o.Migrate.Schema.Status.DatabaseURL = file.MigrateDatabaseURL
		o.Migrate.Schema.Up.DatabaseURL = file.MigrateDatabaseURL
		o.Migrate.Schema.Down.DatabaseURL = file.MigrateDatabaseURL
		o.Migrate.Torrents.DatabaseURL = file.MigrateDatabaseURL
		o.Migrate.VerifyDecode.DatabaseURL = file.MigrateDatabaseURL
		o.Migrate.VerifyContent.DatabaseURL = file.MigrateDatabaseURL
		o.Migrate.Torrents.RetryErrors.DatabaseURL = file.MigrateDatabaseURL
		o.Migrate.Errors.DatabaseURL = file.MigrateDatabaseURL
		o.Migrate.Errors.Export.DatabaseURL = file.MigrateDatabaseURL
		o.Migrate.Cleanup.DatabaseURL = file.MigrateDatabaseURL
		o.Migrate.Users.DatabaseURL = file.MigrateDatabaseURL
		o.Migrate.Users.Verify.DatabaseURL = file.MigrateDatabaseURL
	}

	// The migration source DSN has no CLI flag, so there is no explicit
	// guard: the file value always applies to every source-connected command
	// (env overrides it later). verify-decode is target-only and never reads
	// it; cleanup consumes no source either.
	if _, found := present[migrateSourceDatabaseYamlKey]; found {
		o.Migrate.Torrents.SourceDatabaseURL = file.MigrateSourceDatabaseURL
		o.Migrate.VerifyContent.SourceDatabaseURL = file.MigrateSourceDatabaseURL
		o.Migrate.Torrents.RetryErrors.SourceDatabaseURL = file.MigrateSourceDatabaseURL
		o.Migrate.Errors.Export.SourceDatabaseURL = file.MigrateSourceDatabaseURL
	}
	// The users source has its own key (never shared with the torrent source).
	if _, found := present[migrateUsersSourceYamlKey]; found {
		o.Migrate.Users.SourceDatabaseURL = file.MigrateUsersSourceDatabaseURL
		o.Migrate.Users.Verify.SourceDatabaseURL = file.MigrateUsersSourceDatabaseURL
	}

	return nil
}

// applyEnvConfig applies MAGNETICO_CRAWL_* variables and rejects unknown ones.
// Empty values are treated as unset so that template-based deployments can
// safely expand unset placeholders.
func (o *OpFlags) applyEnvConfig(explicit map[string]bool) error {
	if _, stale := os.LookupEnv("MAGNETICO_CRAWL_DATABASE"); stale {
		return errors.New("MAGNETICO_CRAWL_DATABASE was removed: the crawler no longer connects to PostgreSQL " +
			"(set MAGNETICO_CRAWL_INGEST_URL and MAGNETICO_CRAWL_INGEST_TOKEN instead; see UPGRADE.md)")
	}
	o.Crawl.IngestToken = os.Getenv(crawlTokenEnv)
	for _, s := range crawlSettings {
		if explicit[s.longName] {
			continue
		}
		if value, ok := os.LookupEnv(s.envName); ok && value != "" {
			if err := s.setFromString(&o.Crawl, value); err != nil {
				return fmt.Errorf("%s: %w", s.envName, err)
			}
		}
	}

	known := make(map[string]bool, len(crawlSettings)+1)
	known[envPrefix] = true
	known[crawlTokenEnv] = true
	for _, s := range crawlSettings {
		known[s.envName] = true
	}

	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(name, envPrefix) || known[name] {
			continue
		}
		names := make([]string, 0, len(crawlSettings))
		for _, s := range crawlSettings {
			names = append(names, s.envName)
		}
		return fmt.Errorf(
			"unknown environment variable %s; known variables: MAGNETICO_CONFIG_FILE_PATH, %s",
			name, strings.Join(names, ", "),
		)
	}

	return nil
}

// applyEnvMigrateConfig applies MAGNETICO_MIGRATE_* variables and rejects
// unknown ones, with the same empty-means-unset rule as the crawl variables.
// The target DSN feeds whichever migrate subcommand runs.
func (o *OpFlags) applyEnvMigrateConfig(explicit map[string]bool) error {
	if !explicit["database"] {
		if value, ok := os.LookupEnv(migrateDatabaseEnvName); ok && value != "" {
			o.Migrate.SchemaInit.DatabaseURL = value
			o.Migrate.IngestSchemaInit.DatabaseURL = value
			o.Migrate.StatsSchemaInit.DatabaseURL = value
			o.Migrate.WebSchemaInit.DatabaseURL = value
			o.Migrate.Schema.Status.DatabaseURL = value
			o.Migrate.Schema.Up.DatabaseURL = value
			o.Migrate.Schema.Down.DatabaseURL = value
			o.Migrate.Torrents.DatabaseURL = value
			o.Migrate.VerifyDecode.DatabaseURL = value
			o.Migrate.VerifyContent.DatabaseURL = value
			o.Migrate.Torrents.RetryErrors.DatabaseURL = value
			o.Migrate.Errors.DatabaseURL = value
			o.Migrate.Errors.Export.DatabaseURL = value
			o.Migrate.Cleanup.DatabaseURL = value
			o.Migrate.Users.DatabaseURL = value
			o.Migrate.Users.Verify.DatabaseURL = value
		}
	}

	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(name, migrateEnvPrefix) || name == migrateDatabaseEnvName {
			continue
		}
		return fmt.Errorf(
			"unknown environment variable %s; known variables: MAGNETICO_CONFIG_FILE_PATH, %s",
			name, migrateDatabaseEnvName,
		)
	}

	return nil
}

// applyEnvMigrationConfig applies MAGNETICO_MIGRATION_* variables for every
// migrate subcommand and rejects unknown ones, with the same
// empty-means-unset rule as the other namespaces. The source DSN has no CLI
// flag, so the env value always applies (env over file, no explicit entry)
// — to torrents, the nested retry-errors pass, verify-content and the
// nested errors export; verify-decode is target-only, schema-init is
// schema-only and cleanup consumes no source, so there the value is
// validated as a known variable and otherwise ignored.
func (o *OpFlags) applyEnvMigrationConfig() error {
	if value, ok := os.LookupEnv(migrationSourceEnvName); ok && value != "" {
		switch o.Migrate.Subcommand {
		case "torrents":
			o.Migrate.Torrents.SourceDatabaseURL = value
		case "retry-errors":
			o.Migrate.Torrents.RetryErrors.SourceDatabaseURL = value
		case "verify-content":
			o.Migrate.VerifyContent.SourceDatabaseURL = value
		case "export":
			o.Migrate.Errors.Export.SourceDatabaseURL = value
		}
	}

	// The legacy PHP users database has its own variable (a different
	// database from the torrent source); it feeds only `migrate users`.
	if value, ok := os.LookupEnv(migrationUsersSourceEnvName); ok && value != "" {
		switch o.Migrate.Subcommand {
		case "users":
			o.Migrate.Users.SourceDatabaseURL = value
		case "users-verify":
			o.Migrate.Users.Verify.SourceDatabaseURL = value
		}
	}

	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(name, migrationEnvPrefix) || name == migrationSourceEnvName || name == migrationUsersSourceEnvName {
			continue
		}
		return fmt.Errorf(
			"unknown environment variable %s; known variables: MAGNETICO_CONFIG_FILE_PATH, %s, %s",
			name, migrationSourceEnvName, migrationUsersSourceEnvName,
		)
	}

	return nil
}

// explicitOptions collects the long names of all options that were set on the
// command line (as opposed to defaulted) across the whole command tree.
//
// go-flags applies tag defaults through Option.Set as well, so Option.IsSet()
// alone is true for every option after parsing. An explicitly provided option
// skips the subsequent default application, which leaves Option.IsSetDefault()
// false for it; both checks together identify CLI-provided options.
func explicitOptions(root *flags.Command) map[string]bool {
	set := map[string]bool{}
	var walkGroup func(g *flags.Group)
	walkGroup = func(g *flags.Group) {
		for _, opt := range g.Options() {
			if opt.IsSet() && !opt.IsSetDefault() && opt.LongName != "" {
				set[opt.LongName] = true
			}
		}
		for _, child := range g.Groups() {
			walkGroup(child)
		}
	}
	var walkCommand func(c *flags.Command)
	walkCommand = func(c *flags.Command) {
		walkGroup(c.Group)
		for _, sub := range c.Commands() {
			walkCommand(sub)
		}
	}
	walkCommand(root)
	return set
}

// explicitInCommand collects the long names of the options explicitly
// provided on the command line for ONE command's own option group — the
// non-recursive counterpart of explicitOptions (nested subcommands are not
// walked), so individual parse positions can be compared independently.
func explicitInCommand(c *flags.Command) map[string]bool {
	set := map[string]bool{}
	for _, opt := range c.Options() {
		if opt.IsSet() && !opt.IsSetDefault() && opt.LongName != "" {
			set[opt.LongName] = true
		}
	}
	return set
}

var (
	// urlPasswordPattern matches the userinfo password of any scheme-qualified
	// URL (`scheme://user:secret@host`, empty username included:
	// `scheme://:secret@host`) — the shape of every DSN in the configuration
	// file. Hosts without userinfo never match: the `@` after the password
	// is required.
	urlPasswordPattern = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://[^:/@\s]*:)[^@\s]+@`)
	// credentialKeyPattern matches a credential given as a key/value pair —
	// in PostgreSQL key-value DSNs, URL query parameters and YAML keys
	// alike (`password=secret`, `pwd: secret`). The key may be spelled in
	// either case or percent-encoded (`%70assword=secret`, as URLs encode
	// query keys). The value may be bare — with backslash-escaped characters,
	// as conninfo spells them (`password=HEAD\ SECRET_TAIL`) — or quoted
	// with single or double quotes; quoted values may contain spaces and
	// backslash escapes (`password='HEAD\' SECRET_TAIL'`), all accepted by
	// pgx (Codex review iteration 4, finding 1).
	credentialKeyPattern = regexp.MustCompile(`((?:[pP]|%70|%50)(?:[aA]|%61|%41)(?:[sS]|%73|%53)(?:[sS]|%73|%53)(?:[wW]|%77|%57)(?:[oO]|%6[fF])(?:[rR]|%72|%52)(?:[dD]|%64|%44)|(?:[pP]|%70|%50)(?:[wW]|%77|%57)(?:[dD]|%64|%44))(\s*[=:]\s*)(?:'(?:[^'\\]|\\.)*'|"(?:[^"\\]|\\.)*"|(?:\\.|[^\s\\])+)`)
)

var (
	// excerptLinePattern matches a quoted configuration source line inside a
	// yaml diagnostic (gutter + line number + `|` + content; the offending
	// line is prefixed with `>`).
	excerptLinePattern = regexp.MustCompile(`^(>?)(\s*\d+\s*\|)(.*)$`)
	// credentialLinePattern is a deliberately LOOSE detector for a line that
	// may carry a credential: any password/pwd spelling (case classes and
	// percent escapes — a key itself is never escaped, so plain matching is
	// sound for detection) or a scheme-qualified URL with userinfo. Over-
	// matching costs a redacted diagnostic line; under-matching leaks a
	// secret.
	credentialLinePattern = regexp.MustCompile(`(?i:passw|pwd|%70|%50)|://[^/@\s]+@`)
)

// redactSecrets masks credential material that YAML diagnostics echo from
// the configuration file's source lines: the yaml library renders errors
// with the offending line (and its context) quoted verbatim, so a typo on
// one line would otherwise print a neighboring DSN — password included —
// to the terminal and any log capture.
//
// Two layers, because exact-value masking alone cannot be exhaustive there:
// the YAML representation re-encodes conninfo escapes on top of the DSN's
// own (a double-quoted scalar spells a conninfo escaped space as `\\ `), so
// a value parser working on the raw line inevitably misses shapes. Layer 1
// masks the recognized value shapes in place (error text, inline DSNs);
// layer 2 drops any quoted source line that may carry a credential whole —
// the line number survives, the content does not (Codex review iteration 5,
// finding 1).
func redactSecrets(msg string) string {
	msg = urlPasswordPattern.ReplaceAllString(msg, "${1}xxxxx@")
	msg = credentialKeyPattern.ReplaceAllString(msg, "${1}${2}xxxxx")
	lines := strings.Split(msg, "\n")
	for i, line := range lines {
		if m := excerptLinePattern.FindStringSubmatch(line); m != nil &&
			credentialLinePattern.MatchString(m[3]) {
			lines[i] = m[1] + m[2] + " [credential-bearing configuration line redacted]"
		}
	}
	return strings.Join(lines, "\n")
}
