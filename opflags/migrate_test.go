package opflags

import (
	"strings"
	"testing"
)

// migrateDefaults returns SchemaInitOptions equivalent to the built-in flag
// defaults of `migrate schema-init`.
func migrateDefaults() SchemaInitOptions {
	return SchemaInitOptions{
		DatabaseURL: "postgres://magnetico:magnetico@localhost:5432/magnetico?sslmode=disable",
	}
}

func TestApplyYamlConfig_MigrateKeyApplied(t *testing.T) {
	t.Parallel()

	data := []byte("queueDir: /q/file-only\nmigrateDatabaseURL: postgres://migrate-file@localhost/db\n")

	o := &OpFlags{Crawl: defaults(), Migrate: MigrateOptions{SchemaInit: migrateDefaults()}}
	if err := o.applyYamlConfig(data, map[string]bool{}); err != nil {
		t.Fatalf("applyYamlConfig() error = %v", err)
	}

	if o.Crawl.QueueDir != "/q/file-only" {
		t.Errorf("Crawl.QueueDir = %s, want the file value", o.Crawl.QueueDir)
	}
	if o.Migrate.SchemaInit.DatabaseURL != "postgres://migrate-file@localhost/db" {
		t.Errorf("Migrate.SchemaInit.DatabaseURL = %s, want the file value", o.Migrate.SchemaInit.DatabaseURL)
	}
}

func TestApplyYamlConfig_MigrateKeyUnknownTypoRejected(t *testing.T) {
	t.Parallel()

	data := []byte("migrateDatabaseurl: postgres://typo@localhost/db\n")

	o := &OpFlags{Crawl: defaults(), Migrate: MigrateOptions{SchemaInit: migrateDefaults()}}
	err := o.applyYamlConfig(data, map[string]bool{})
	if err == nil || !strings.Contains(err.Error(), "migrateDatabaseurl") {
		t.Errorf("expected unknown-key error mentioning migrateDatabaseurl, got: %v", err)
	}
}

func TestApplyYamlConfig_MigrateExplicitCLIBeatsFile(t *testing.T) {
	t.Parallel()

	data := []byte("migrateDatabaseURL: postgres://migrate-file@localhost/db\n")

	o := &OpFlags{Crawl: defaults(), Migrate: MigrateOptions{SchemaInit: migrateDefaults()}}
	explicit := map[string]bool{"database": true}
	if err := o.applyYamlConfig(data, explicit); err != nil {
		t.Fatalf("applyYamlConfig() error = %v", err)
	}

	if o.Migrate.SchemaInit.DatabaseURL != migrateDefaults().DatabaseURL {
		t.Errorf("explicit CLI flag was overwritten by the file: %s", o.Migrate.SchemaInit.DatabaseURL)
	}
}

func TestApplyEnvMigrateConfig_Precedence(t *testing.T) {
	fileValue := "postgres://migrate-file@localhost/db"
	envValue := "postgres://migrate-env@localhost/db"

	t.Run("EnvBeatsFile", func(t *testing.T) {
		t.Setenv(migrateDatabaseEnvName, envValue)

		o := &OpFlags{Crawl: defaults(), Migrate: MigrateOptions{SchemaInit: migrateDefaults()}}
		if err := o.applyYamlConfig([]byte("migrateDatabaseURL: "+fileValue+"\n"), map[string]bool{}); err != nil {
			t.Fatalf("applyYamlConfig() error = %v", err)
		}
		if err := o.applyEnvMigrateConfig(map[string]bool{}); err != nil {
			t.Fatalf("applyEnvMigrateConfig() error = %v", err)
		}

		if o.Migrate.SchemaInit.DatabaseURL != envValue {
			t.Errorf("DatabaseURL = %s, want the env value", o.Migrate.SchemaInit.DatabaseURL)
		}
	})

	t.Run("EnvIgnoredWhenFlagExplicit", func(t *testing.T) {
		t.Setenv(migrateDatabaseEnvName, envValue)

		o := &OpFlags{Crawl: defaults(), Migrate: MigrateOptions{SchemaInit: migrateDefaults()}}
		if err := o.applyEnvMigrateConfig(map[string]bool{"database": true}); err != nil {
			t.Fatalf("applyEnvMigrateConfig() error = %v", err)
		}

		if o.Migrate.SchemaInit.DatabaseURL != migrateDefaults().DatabaseURL {
			t.Errorf("DatabaseURL = %s, want the CLI/default value", o.Migrate.SchemaInit.DatabaseURL)
		}
	})

	t.Run("EmptyEnvTreatedAsUnset", func(t *testing.T) {
		t.Setenv(migrateDatabaseEnvName, "")

		o := &OpFlags{Crawl: defaults(), Migrate: MigrateOptions{SchemaInit: migrateDefaults()}}
		if err := o.applyEnvMigrateConfig(map[string]bool{}); err != nil {
			t.Fatalf("applyEnvMigrateConfig() error = %v", err)
		}

		if o.Migrate.SchemaInit.DatabaseURL != migrateDefaults().DatabaseURL {
			t.Errorf("DatabaseURL = %s, want the default (empty env is unset)", o.Migrate.SchemaInit.DatabaseURL)
		}
	})

	t.Run("UnknownMigrateEnvRejected", func(t *testing.T) {
		t.Setenv("MAGNETICO_MIGRATE_BOGUS", "1")

		o := &OpFlags{Crawl: defaults(), Migrate: MigrateOptions{SchemaInit: migrateDefaults()}}
		err := o.applyEnvMigrateConfig(map[string]bool{})
		if err == nil || !strings.Contains(err.Error(), "MAGNETICO_MIGRATE_BOGUS") {
			t.Errorf("expected unknown-variable error, got: %v", err)
		}
	})
}

func TestApplyConfig_MigrateCommandUsesItsOwnEnvNamespace(t *testing.T) {
	// A crawl-run variable must not leak into migrate and vice versa.
	t.Setenv("MAGNETICO_MIGRATE_DATABASE", "postgres://migrate-env@localhost/db")
	t.Setenv("MAGNETICO_CRAWL_QUEUE_DIR", "/q/crawl-env")

	o := &OpFlags{Crawl: defaults(), Migrate: MigrateOptions{SchemaInit: migrateDefaults()}}
	if err := o.applyConfig(map[string]bool{}, "migrate"); err != nil {
		t.Fatalf("applyConfig(migrate) error = %v", err)
	}
	if o.Migrate.SchemaInit.DatabaseURL != "postgres://migrate-env@localhost/db" {
		t.Errorf("migrate DatabaseURL = %s, want the migrate env value", o.Migrate.SchemaInit.DatabaseURL)
	}
	if o.Crawl.QueueDir != defaults().QueueDir {
		t.Errorf("crawl QueueDir = %s, want the default (crawl env is not applied in migrate runs)", o.Crawl.QueueDir)
	}

	o = &OpFlags{Crawl: defaults(), Migrate: MigrateOptions{SchemaInit: migrateDefaults()}}
	if err := o.applyConfig(map[string]bool{}, "crawl"); err != nil {
		t.Fatalf("applyConfig(crawl) error = %v", err)
	}
	if o.Crawl.QueueDir != "/q/crawl-env" {
		t.Errorf("crawl QueueDir = %s, want the crawl env value", o.Crawl.QueueDir)
	}
	if o.Migrate.SchemaInit.DatabaseURL != migrateDefaults().DatabaseURL {
		t.Errorf("migrate DatabaseURL = %s, want the default (migrate env is not applied in crawl runs)", o.Migrate.SchemaInit.DatabaseURL)
	}
}

func TestParseArgs_MigrateSubcommands(t *testing.T) {
	t.Run("BareMigrateIsAUsageError", func(t *testing.T) {
		o := &OpFlags{}
		_, err := o.parseArgs([]string{"migrate"})
		if err == nil || !strings.Contains(err.Error(), "schema-init") || !strings.Contains(err.Error(), "torrents") ||
			!strings.Contains(err.Error(), "verify-decode") || !strings.Contains(err.Error(), "verify-content") ||
			!strings.Contains(err.Error(), "errors") || !strings.Contains(err.Error(), "cleanup") {
			t.Errorf("parseArgs([migrate]) error = %v, want a usage error naming the subcommands", err)
		}
	})

	t.Run("SchemaInitDefaults", func(t *testing.T) {
		o := &OpFlags{}
		command, err := o.parseArgs([]string{"migrate", "schema-init"})
		if err != nil {
			t.Fatalf("parseArgs([migrate schema-init]) error = %v", err)
		}
		if command != "migrate" {
			t.Errorf("command = %q, want migrate", command)
		}
		if o.Migrate.SchemaInit.DatabaseURL != migrateDefaults().DatabaseURL {
			t.Errorf("DatabaseURL = %s, want the built-in default", o.Migrate.SchemaInit.DatabaseURL)
		}
	})

	t.Run("CLIFlagWinsOverEnv", func(t *testing.T) {
		t.Setenv(migrateDatabaseEnvName, "postgres://migrate-env@localhost/db")

		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "schema-init", "--database", "postgres://cli@localhost/db"}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		if o.Migrate.SchemaInit.DatabaseURL != "postgres://cli@localhost/db" {
			t.Errorf("DatabaseURL = %s, want the CLI value", o.Migrate.SchemaInit.DatabaseURL)
		}
	})

	t.Run("EnvWinsWithoutFlag", func(t *testing.T) {
		t.Setenv(migrateDatabaseEnvName, "postgres://migrate-env@localhost/db")

		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "schema-init"}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		if o.Migrate.SchemaInit.DatabaseURL != "postgres://migrate-env@localhost/db" {
			t.Errorf("DatabaseURL = %s, want the env value", o.Migrate.SchemaInit.DatabaseURL)
		}
	})
}

// torrentsDefaults returns TorrentsOptions equivalent to the built-in flag
// defaults of `migrate torrents`.
func torrentsDefaults() TorrentsOptions {
	return TorrentsOptions{
		DatabaseURL:      "postgres://magnetico:magnetico@localhost:5432/magnetico?sslmode=disable",
		Workers:          4,
		BatchSize:        256,
		MaxInflightBytes: 67108864,
		RetryErrors:      retryErrorsDefaults(),
	}
}

// verifyDefaults returns VerifyOptions equivalent to the built-in flag
// defaults of `migrate verify-decode` / `migrate verify-content`.
func verifyDefaults() VerifyOptions {
	return VerifyOptions{
		DatabaseURL:      "postgres://magnetico:magnetico@localhost:5432/magnetico?sslmode=disable",
		Workers:          4,
		BatchSize:        256,
		MaxInflightBytes: 67108864,
	}
}

// retryErrorsDefaults returns RetryErrorsOptions equivalent to the built-in
// flag defaults of `migrate torrents retry-errors`.
func retryErrorsDefaults() RetryErrorsOptions {
	return RetryErrorsOptions{
		DatabaseURL:      "postgres://magnetico:magnetico@localhost:5432/magnetico?sslmode=disable",
		Workers:          4,
		BatchSize:        256,
		MaxInflightBytes: 67108864,
	}
}

func TestParseArgs_TorrentsSubcommand(t *testing.T) {
	t.Run("DefaultsAndSubcommandRecording", func(t *testing.T) {
		o := &OpFlags{}
		command, err := o.parseArgs([]string{"migrate", "torrents"})
		if err != nil {
			t.Fatalf("parseArgs([migrate torrents]) error = %v", err)
		}
		if command != "migrate" {
			t.Errorf("command = %q, want migrate", command)
		}
		if o.Migrate.Subcommand != "torrents" {
			t.Errorf("Migrate.Subcommand = %q, want torrents", o.Migrate.Subcommand)
		}
		if o.Migrate.Torrents != torrentsDefaults() {
			t.Errorf("Torrents = %+v, want the built-in defaults", o.Migrate.Torrents)
		}
	})

	t.Run("CLIFlags", func(t *testing.T) {
		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "torrents",
			"--database", "postgres://cli@localhost/db",
			"--workers", "8",
			"--batch-size", "100",
			"--max-inflight-bytes", "33554432",
			"--defer-secondary-indexes",
		}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		got := o.Migrate.Torrents
		if got.DatabaseURL != "postgres://cli@localhost/db" {
			t.Errorf("DatabaseURL = %s, want the CLI value", got.DatabaseURL)
		}
		if got.Workers != 8 || got.BatchSize != 100 || got.MaxInflightBytes != 33554432 || !got.DeferSecondaryIndexes {
			t.Errorf("Torrents = %+v, want the CLI values", got)
		}
	})

	t.Run("TargetEnvAppliesWithoutFlag", func(t *testing.T) {
		t.Setenv(migrateDatabaseEnvName, "postgres://migrate-env@localhost/db")

		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "torrents"}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		if o.Migrate.Torrents.DatabaseURL != "postgres://migrate-env@localhost/db" {
			t.Errorf("DatabaseURL = %s, want the env value", o.Migrate.Torrents.DatabaseURL)
		}
	})

	t.Run("ExplicitTargetFlagBeatsEnv", func(t *testing.T) {
		t.Setenv(migrateDatabaseEnvName, "postgres://migrate-env@localhost/db")

		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "torrents", "--database", "postgres://cli@localhost/db"}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		if o.Migrate.Torrents.DatabaseURL != "postgres://cli@localhost/db" {
			t.Errorf("DatabaseURL = %s, want the CLI value", o.Migrate.Torrents.DatabaseURL)
		}
	})

	t.Run("SourceEnvApplies", func(t *testing.T) {
		t.Setenv(migrationSourceEnvName, "postgres://source-env@localhost/legacy")

		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "torrents"}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		if o.Migrate.Torrents.SourceDatabaseURL != "postgres://source-env@localhost/legacy" {
			t.Errorf("SourceDatabaseURL = %s, want the env value", o.Migrate.Torrents.SourceDatabaseURL)
		}
	})

	t.Run("SourceEnvBeatsFile", func(t *testing.T) {
		t.Setenv(migrationSourceEnvName, "postgres://source-env@localhost/legacy")

		o := &OpFlags{Migrate: MigrateOptions{Subcommand: "torrents"}}
		data := []byte("migrateSourceDatabaseURL: postgres://source-file@localhost/legacy\n")
		// parseArgs with a config file would need a real file on disk; apply
		// the layers directly (the parseArgs-level wiring is covered above).
		if err := o.applyYamlConfig(data, map[string]bool{}); err != nil {
			t.Fatalf("applyYamlConfig() error = %v", err)
		}
		if err := o.applyEnvMigrateConfig(map[string]bool{}); err != nil {
			t.Fatalf("applyEnvMigrateConfig() error = %v", err)
		}
		if err := o.applyEnvMigrationConfig(); err != nil {
			t.Fatalf("applyEnvMigrationConfig() error = %v", err)
		}
		if o.Migrate.Torrents.SourceDatabaseURL != "postgres://source-env@localhost/legacy" {
			t.Errorf("SourceDatabaseURL = %s, want the env value to beat the file", o.Migrate.Torrents.SourceDatabaseURL)
		}
	})

	t.Run("EmptySourceEnvTreatedAsUnset", func(t *testing.T) {
		t.Setenv(migrationSourceEnvName, "")

		o := &OpFlags{Migrate: MigrateOptions{Subcommand: "torrents"}}
		if err := o.applyYamlConfig([]byte("migrateSourceDatabaseURL: postgres://source-file@localhost/legacy\n"), map[string]bool{}); err != nil {
			t.Fatalf("applyYamlConfig() error = %v", err)
		}
		if err := o.applyEnvMigrationConfig(); err != nil {
			t.Fatalf("applyEnvMigrationConfig() error = %v", err)
		}
		if o.Migrate.Torrents.SourceDatabaseURL != "postgres://source-file@localhost/legacy" {
			t.Errorf("SourceDatabaseURL = %s, want the file value (empty env is unset)", o.Migrate.Torrents.SourceDatabaseURL)
		}
	})

	t.Run("UnknownMigrationEnvRejected", func(t *testing.T) {
		t.Setenv("MAGNETICO_MIGRATION_BOGUS", "1")

		o := &OpFlags{Migrate: MigrateOptions{Subcommand: "torrents"}}
		err := o.applyEnvMigrationConfig()
		if err == nil || !strings.Contains(err.Error(), "MAGNETICO_MIGRATION_BOGUS") {
			t.Errorf("expected unknown-variable error, got: %v", err)
		}
	})
}

func TestApplyYamlConfig_TorrentsKeys(t *testing.T) {
	t.Run("TargetAndSourceKeysApplied", func(t *testing.T) {
		data := []byte("migrateDatabaseURL: postgres://target-file@localhost/db\n" +
			"migrateSourceDatabaseURL: postgres://source-file@localhost/legacy\n")

		o := &OpFlags{Migrate: MigrateOptions{SchemaInit: migrateDefaults(), Torrents: torrentsDefaults()}}
		if err := o.applyYamlConfig(data, map[string]bool{}); err != nil {
			t.Fatalf("applyYamlConfig() error = %v", err)
		}
		if o.Migrate.Torrents.DatabaseURL != "postgres://target-file@localhost/db" {
			t.Errorf("Torrents.DatabaseURL = %s, want the file value", o.Migrate.Torrents.DatabaseURL)
		}
		if o.Migrate.Torrents.SourceDatabaseURL != "postgres://source-file@localhost/legacy" {
			t.Errorf("Torrents.SourceDatabaseURL = %s, want the file value", o.Migrate.Torrents.SourceDatabaseURL)
		}
		if o.Migrate.SchemaInit.DatabaseURL != "postgres://target-file@localhost/db" {
			t.Errorf("SchemaInit.DatabaseURL = %s, want the file value", o.Migrate.SchemaInit.DatabaseURL)
		}
	})

	t.Run("SourceKeyTypoRejected", func(t *testing.T) {
		data := []byte("migrateSourceDatabaseurl: postgres://typo@localhost/legacy\n")

		o := &OpFlags{Migrate: MigrateOptions{SchemaInit: migrateDefaults(), Torrents: torrentsDefaults()}}
		err := o.applyYamlConfig(data, map[string]bool{})
		if err == nil || !strings.Contains(err.Error(), "migrateSourceDatabaseurl") {
			t.Errorf("expected unknown-key error mentioning migrateSourceDatabaseurl, got: %v", err)
		}
	})

	t.Run("ExplicitTargetFlagBeatsFile", func(t *testing.T) {
		data := []byte("migrateDatabaseURL: postgres://target-file@localhost/db\n")

		o := &OpFlags{Migrate: MigrateOptions{SchemaInit: migrateDefaults(), Torrents: torrentsDefaults()}}
		if err := o.applyYamlConfig(data, map[string]bool{"database": true}); err != nil {
			t.Fatalf("applyYamlConfig() error = %v", err)
		}
		if o.Migrate.Torrents.DatabaseURL != torrentsDefaults().DatabaseURL {
			t.Errorf("Torrents.DatabaseURL = %s, want the CLI/default value", o.Migrate.Torrents.DatabaseURL)
		}
	})
}

// The migration env namespace is validated for EVERY migrate run: unknown
// MAGNETICO_MIGRATION_* variables are rejected on schema-init too, and the
// source DSN never applies to it (schema-init reads no source).
func TestApplyEnvMigrateConfig_MigrationNamespaceOnSchemaInit(t *testing.T) {
	t.Run("UnknownVariableRejected", func(t *testing.T) {
		t.Setenv("MAGNETICO_MIGRATION_BOGUS", "1")

		o := &OpFlags{Crawl: defaults(), Migrate: MigrateOptions{SchemaInit: migrateDefaults(), Torrents: torrentsDefaults()}}
		err := o.applyConfig(map[string]bool{}, "migrate")
		if err == nil || !strings.Contains(err.Error(), "MAGNETICO_MIGRATION_BOGUS") {
			t.Errorf("applyConfig(migrate) error = %v, want an unknown-variable error", err)
		}
	})

	t.Run("SourceDSNValidatedButNotApplied", func(t *testing.T) {
		t.Setenv(migrationSourceEnvName, "postgres://source-env@localhost/legacy")

		o := &OpFlags{Crawl: defaults(), Migrate: MigrateOptions{SchemaInit: migrateDefaults(), Torrents: torrentsDefaults()}}
		if err := o.applyConfig(map[string]bool{}, "migrate"); err != nil {
			t.Fatalf("applyConfig(migrate) error = %v", err)
		}
		if o.Migrate.Torrents.SourceDatabaseURL != "" {
			t.Errorf("Torrents.SourceDatabaseURL = %s, want empty (schema-init applies no source)", o.Migrate.Torrents.SourceDatabaseURL)
		}
		if o.Migrate.SchemaInit.DatabaseURL != migrateDefaults().DatabaseURL {
			t.Errorf("SchemaInit.DatabaseURL = %s, want the default", o.Migrate.SchemaInit.DatabaseURL)
		}
	})
}

// verifyDefaultsParse is the shared body of the verify-subcommand parse
// assertions.
func verifyDefaultsParse(t *testing.T, o *OpFlags, wantSub string) {
	t.Helper()
	if o.Migrate.Subcommand != wantSub {
		t.Errorf("Migrate.Subcommand = %q, want %q", o.Migrate.Subcommand, wantSub)
	}
	var got VerifyOptions
	if wantSub == "verify-decode" {
		got = o.Migrate.VerifyDecode
	} else {
		got = o.Migrate.VerifyContent
	}
	if got != verifyDefaults() {
		t.Errorf("VerifyOptions = %+v, want the built-in defaults", got)
	}
}

func TestParseArgs_VerifySubcommands(t *testing.T) {
	t.Run("VerifyDecodeDefaults", func(t *testing.T) {
		o := &OpFlags{}
		command, err := o.parseArgs([]string{"migrate", "verify-decode"})
		if err != nil {
			t.Fatalf("parseArgs([migrate verify-decode]) error = %v", err)
		}
		if command != "migrate" {
			t.Errorf("command = %q, want migrate", command)
		}
		verifyDefaultsParse(t, o, "verify-decode")
	})

	t.Run("VerifyContentDefaults", func(t *testing.T) {
		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "verify-content"}); err != nil {
			t.Fatalf("parseArgs([migrate verify-content]) error = %v", err)
		}
		verifyDefaultsParse(t, o, "verify-content")
	})

	t.Run("CLIFlagBeatsEnv", func(t *testing.T) {
		t.Setenv(migrateDatabaseEnvName, "postgres://migrate-env@localhost/db")

		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "verify-content", "--database", "postgres://cli@localhost/db"}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		if o.Migrate.VerifyContent.DatabaseURL != "postgres://cli@localhost/db" {
			t.Errorf("DatabaseURL = %s, want the CLI value", o.Migrate.VerifyContent.DatabaseURL)
		}
	})

	t.Run("SourceEnvAppliesToVerifyContent", func(t *testing.T) {
		t.Setenv(migrationSourceEnvName, "postgres://source-env@localhost/legacy")

		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "verify-content"}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		if o.Migrate.VerifyContent.SourceDatabaseURL != "postgres://source-env@localhost/legacy" {
			t.Errorf("VerifyContent.SourceDatabaseURL = %s, want the env value", o.Migrate.VerifyContent.SourceDatabaseURL)
		}
	})

	t.Run("SourceEnvValidatedButIgnoredOnVerifyDecode", func(t *testing.T) {
		t.Setenv(migrationSourceEnvName, "postgres://source-env@localhost/legacy")

		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "verify-decode"}); err != nil {
			t.Fatalf("parseArgs([migrate verify-decode]) error = %v (a set source DSN is accepted and ignored)", err)
		}
		if o.Migrate.VerifyDecode.SourceDatabaseURL != "" {
			t.Errorf("VerifyDecode.SourceDatabaseURL = %s, want empty (verify-decode is target-only)", o.Migrate.VerifyDecode.SourceDatabaseURL)
		}
	})

	t.Run("UnknownMigrationEnvRejected", func(t *testing.T) {
		t.Setenv("MAGNETICO_MIGRATION_BOGUS", "1")

		o := &OpFlags{}
		_, err := o.parseArgs([]string{"migrate", "verify-decode"})
		if err == nil || !strings.Contains(err.Error(), "MAGNETICO_MIGRATION_BOGUS") {
			t.Errorf("parseArgs() error = %v, want an unknown-variable error", err)
		}
	})
}

func TestParseArgs_RetryErrorsNested(t *testing.T) {
	t.Run("NestedDefaultsAndSubcommandRecording", func(t *testing.T) {
		o := &OpFlags{}
		command, err := o.parseArgs([]string{"migrate", "torrents", "retry-errors"})
		if err != nil {
			t.Fatalf("parseArgs([migrate torrents retry-errors]) error = %v", err)
		}
		if command != "migrate" {
			t.Errorf("command = %q, want migrate", command)
		}
		if o.Migrate.Subcommand != "retry-errors" {
			t.Errorf("Migrate.Subcommand = %q, want retry-errors", o.Migrate.Subcommand)
		}
		if o.Migrate.Torrents.RetryErrors != retryErrorsDefaults() {
			t.Errorf("RetryErrors = %+v, want the built-in defaults", o.Migrate.Torrents.RetryErrors)
		}
	})

	t.Run("BareTorrentsStillImports", func(t *testing.T) {
		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "torrents"}); err != nil {
			t.Fatalf("parseArgs([migrate torrents]) error = %v", err)
		}
		if o.Migrate.Subcommand != "torrents" {
			t.Errorf("Migrate.Subcommand = %q, want torrents", o.Migrate.Subcommand)
		}
		if o.Migrate.Torrents != torrentsDefaults() {
			t.Errorf("Torrents = %+v, want the built-in defaults", o.Migrate.Torrents)
		}
	})

	t.Run("FlagsAndAuthorization", func(t *testing.T) {
		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "torrents", "retry-errors",
			"--database", "postgres://cli@localhost/db",
			"--workers", "8",
			"--batch-size", "64",
			"--accept-source-repairs",
		}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		got := o.Migrate.Torrents.RetryErrors
		if got.DatabaseURL != "postgres://cli@localhost/db" || got.Workers != 8 || got.BatchSize != 64 || !got.AcceptSourceRepairs {
			t.Errorf("RetryErrors = %+v, want the CLI values", got)
		}
	})

	t.Run("SourceEnvAppliesToNested", func(t *testing.T) {
		t.Setenv(migrationSourceEnvName, "postgres://source-env@localhost/legacy")

		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "torrents", "retry-errors"}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		if o.Migrate.Torrents.RetryErrors.SourceDatabaseURL != "postgres://source-env@localhost/legacy" {
			t.Errorf("RetryErrors.SourceDatabaseURL = %s, want the env value", o.Migrate.Torrents.RetryErrors.SourceDatabaseURL)
		}
	})

	// Shared options positioned before the nested command land on the
	// torrents command; the repair pass must receive them anyway.
	t.Run("ParentPositionedSharedFlagsTransfer", func(t *testing.T) {
		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "torrents",
			"--database", "postgres://parent@localhost/db",
			"--workers", "3",
			"retry-errors",
		}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		r := o.Migrate.Torrents.RetryErrors
		if r.DatabaseURL != "postgres://parent@localhost/db" {
			t.Errorf("RetryErrors.DatabaseURL = %q, want the parent-positioned value", r.DatabaseURL)
		}
		if r.Workers != 3 {
			t.Errorf("RetryErrors.Workers = %d, want 3", r.Workers)
		}
		want := retryErrorsDefaults()
		if r.BatchSize != want.BatchSize {
			t.Errorf("RetryErrors.BatchSize = %d, want the untouched default %d", r.BatchSize, want.BatchSize)
		}
	})

	// The nested position keeps precedence over the parent position.
	t.Run("NestedPositionWins", func(t *testing.T) {
		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "torrents",
			"--database", "postgres://parent@localhost/db",
			"retry-errors",
			"--database", "postgres://nested@localhost/db",
		}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		if o.Migrate.Torrents.DatabaseURL != "postgres://parent@localhost/db" {
			t.Errorf("Torrents.DatabaseURL = %q, want the parent-positioned value", o.Migrate.Torrents.DatabaseURL)
		}
		if got := o.Migrate.Torrents.RetryErrors.DatabaseURL; got != "postgres://nested@localhost/db" {
			t.Errorf("RetryErrors.DatabaseURL = %q, want the nested-positioned value", got)
		}
	})
}

func TestApplyYamlConfig_FansOutToAllMigrateCommands(t *testing.T) {
	data := []byte("migrateDatabaseURL: postgres://target-file@localhost/db\n" +
		"migrateSourceDatabaseURL: postgres://source-file@localhost/legacy\n")

	o := &OpFlags{
		Crawl: defaults(),
		Migrate: MigrateOptions{
			SchemaInit:    migrateDefaults(),
			Torrents:      torrentsDefaults(),
			VerifyDecode:  verifyDefaults(),
			VerifyContent: verifyDefaults(),
			Errors:        errorsDefaults(),
			Cleanup:       cleanupDefaults(),
		},
	}
	if err := o.applyYamlConfig(data, map[string]bool{}); err != nil {
		t.Fatalf("applyYamlConfig() error = %v", err)
	}

	for _, tc := range []struct {
		name string
		url  string
	}{
		{"SchemaInit", o.Migrate.SchemaInit.DatabaseURL},
		{"Torrents", o.Migrate.Torrents.DatabaseURL},
		{"VerifyDecode", o.Migrate.VerifyDecode.DatabaseURL},
		{"VerifyContent", o.Migrate.VerifyContent.DatabaseURL},
		{"RetryErrors", o.Migrate.Torrents.RetryErrors.DatabaseURL},
		{"Errors", o.Migrate.Errors.DatabaseURL},
		{"ErrorsExport", o.Migrate.Errors.Export.DatabaseURL},
		{"Cleanup", o.Migrate.Cleanup.DatabaseURL},
	} {
		if tc.url != "postgres://target-file@localhost/db" {
			t.Errorf("%s.DatabaseURL = %s, want the file value", tc.name, tc.url)
		}
	}
	if o.Migrate.Torrents.SourceDatabaseURL != "postgres://source-file@localhost/legacy" ||
		o.Migrate.VerifyContent.SourceDatabaseURL != "postgres://source-file@localhost/legacy" ||
		o.Migrate.Torrents.RetryErrors.SourceDatabaseURL != "postgres://source-file@localhost/legacy" ||
		o.Migrate.Errors.Export.SourceDatabaseURL != "postgres://source-file@localhost/legacy" {
		t.Errorf("source fan-out missed a field: torrents=%q verify-content=%q retry=%q export=%q",
			o.Migrate.Torrents.SourceDatabaseURL, o.Migrate.VerifyContent.SourceDatabaseURL,
			o.Migrate.Torrents.RetryErrors.SourceDatabaseURL, o.Migrate.Errors.Export.SourceDatabaseURL)
	}
	if o.Crawl.QueueDir != defaults().QueueDir {
		t.Errorf("Crawl.QueueDir = %s, want the default (crawl key is separate)", o.Crawl.QueueDir)
	}
}

// errorsDefaults returns ErrorsOptions equivalent to the built-in flag
// defaults of `migrate errors`.
func errorsDefaults() ErrorsOptions {
	return ErrorsOptions{
		DatabaseURL: "postgres://magnetico:magnetico@localhost:5432/magnetico?sslmode=disable",
		Export:      errorsExportDefaults(),
	}
}

// errorsExportDefaults returns ErrorsExportOptions equivalent to the
// built-in flag defaults of `migrate errors export`.
func errorsExportDefaults() ErrorsExportOptions {
	return ErrorsExportOptions{
		DatabaseURL:    "postgres://magnetico:magnetico@localhost:5432/magnetico?sslmode=disable",
		Output:         "-",
		MaxEvents:      10000000,
		MaxRecords:     1000000,
		MaxOutputBytes: 8589934592,
		MaxBlobBytes:   67108864,
	}
}

// cleanupDefaults returns CleanupOptions equivalent to the built-in flag
// defaults of `migrate cleanup`.
func cleanupDefaults() CleanupOptions {
	return CleanupOptions{
		DatabaseURL: "postgres://magnetico:magnetico@localhost:5432/magnetico?sslmode=disable",
	}
}

func TestParseArgs_ErrorsExportNested(t *testing.T) {
	t.Run("NestedDefaultsAndSubcommandRecording", func(t *testing.T) {
		o := &OpFlags{}
		command, err := o.parseArgs([]string{"migrate", "errors", "export"})
		if err != nil {
			t.Fatalf("parseArgs([migrate errors export]) error = %v", err)
		}
		if command != "migrate" {
			t.Errorf("command = %q, want migrate", command)
		}
		if o.Migrate.Subcommand != "export" {
			t.Errorf("Migrate.Subcommand = %q, want export", o.Migrate.Subcommand)
		}
		if o.Migrate.Errors.Export != errorsExportDefaults() {
			t.Errorf("Errors.Export = %+v, want the built-in defaults", o.Migrate.Errors.Export)
		}
	})

	t.Run("BareErrorsIsAUsageError", func(t *testing.T) {
		o := &OpFlags{}
		_, err := o.parseArgs([]string{"migrate", "errors"})
		if err == nil || !strings.Contains(err.Error(), "export") {
			t.Errorf("parseArgs([migrate errors]) error = %v, want a usage error naming export", err)
		}
	})

	t.Run("Flags", func(t *testing.T) {
		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "errors", "export",
			"--database", "postgres://cli@localhost/db",
			"--output", "/tmp/export.jsonl",
			"--manifest",
			"--include-records",
			"--include-blobs",
			"--only-unresolved",
			"--verification-id", "abc",
			"--max-events", "100",
			"--max-records", "10",
			"--max-output-bytes", "1000000",
			"--max-blob-bytes", "4096",
		}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		got := o.Migrate.Errors.Export
		if got.DatabaseURL != "postgres://cli@localhost/db" ||
			got.Output != "/tmp/export.jsonl" || !got.Manifest ||
			!got.IncludeRecords || !got.IncludeBlobs || !got.OnlyUnresolved ||
			got.VerificationID != "abc" ||
			got.MaxEvents != 100 || got.MaxRecords != 10 ||
			got.MaxOutputBytes != 1000000 || got.MaxBlobBytes != 4096 {
			t.Errorf("Errors.Export = %+v, want the CLI values", got)
		}
	})

	// Shared --database positioned before the nested command lands on the
	// errors command; the export must receive it anyway (retry-errors
	// precedent).
	t.Run("ParentPositionedDatabaseTransfers", func(t *testing.T) {
		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "errors",
			"--database", "postgres://parent@localhost/db",
			"export",
		}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		if got := o.Migrate.Errors.Export.DatabaseURL; got != "postgres://parent@localhost/db" {
			t.Errorf("Errors.Export.DatabaseURL = %q, want the parent-positioned value", got)
		}
	})

	t.Run("NestedPositionWins", func(t *testing.T) {
		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "errors",
			"--database", "postgres://parent@localhost/db",
			"export",
			"--database", "postgres://nested@localhost/db",
		}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		if o.Migrate.Errors.DatabaseURL != "postgres://parent@localhost/db" {
			t.Errorf("Errors.DatabaseURL = %q, want the parent-positioned value", o.Migrate.Errors.DatabaseURL)
		}
		if got := o.Migrate.Errors.Export.DatabaseURL; got != "postgres://nested@localhost/db" {
			t.Errorf("Errors.Export.DatabaseURL = %q, want the nested-positioned value", got)
		}
	})

	t.Run("SourceEnvApplies", func(t *testing.T) {
		t.Setenv(migrationSourceEnvName, "postgres://source-env@localhost/legacy")

		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "errors", "export"}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		if o.Migrate.Errors.Export.SourceDatabaseURL != "postgres://source-env@localhost/legacy" {
			t.Errorf("Export.SourceDatabaseURL = %s, want the env value", o.Migrate.Errors.Export.SourceDatabaseURL)
		}
	})

	// The target DSN env feeds the export like every other migrate command.
	t.Run("TargetEnvApplies", func(t *testing.T) {
		t.Setenv(migrateDatabaseEnvName, "postgres://migrate-env@localhost/db")

		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "errors", "export"}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		if o.Migrate.Errors.Export.DatabaseURL != "postgres://migrate-env@localhost/db" {
			t.Errorf("Export.DatabaseURL = %s, want the env value", o.Migrate.Errors.Export.DatabaseURL)
		}
	})

	// The source DSN is validated as a known variable on cleanup but never
	// applied (cleanup consumes no source).
	t.Run("SourceEnvValidatedButIgnoredOnCleanup", func(t *testing.T) {
		t.Setenv(migrationSourceEnvName, "postgres://source-env@localhost/legacy")

		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "cleanup"}); err != nil {
			t.Fatalf("parseArgs([migrate cleanup]) error = %v (a set source DSN is accepted and ignored)", err)
		}
		if o.Migrate.Cleanup.DatabaseURL != cleanupDefaults().DatabaseURL {
			t.Errorf("Cleanup.DatabaseURL = %s, want the default", o.Migrate.Cleanup.DatabaseURL)
		}
	})
}

func TestParseArgs_Cleanup(t *testing.T) {
	t.Run("DefaultsAndSubcommandRecording", func(t *testing.T) {
		o := &OpFlags{}
		command, err := o.parseArgs([]string{"migrate", "cleanup"})
		if err != nil {
			t.Fatalf("parseArgs([migrate cleanup]) error = %v", err)
		}
		if command != "migrate" {
			t.Errorf("command = %q, want migrate", command)
		}
		if o.Migrate.Subcommand != "cleanup" {
			t.Errorf("Migrate.Subcommand = %q, want cleanup", o.Migrate.Subcommand)
		}
		if o.Migrate.Cleanup != cleanupDefaults() {
			t.Errorf("Cleanup = %+v, want the built-in defaults (no authorization defaults to true)", o.Migrate.Cleanup)
		}
	})

	t.Run("FlagsAndAttestations", func(t *testing.T) {
		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "cleanup",
			"--database", "postgres://cli@localhost/db",
			"--dry-run",
			"--execute",
			"--confirm-backup",
			"--confirm-export",
			"--evidence-manifest", "/tmp/export.manifest.json",
			"--force-unverified",
			"--reason", "operator-approved teardown",
			"--allow-missing-export-evidence",
			"--confirm-history-loss",
		}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		got := o.Migrate.Cleanup
		if got.DatabaseURL != "postgres://cli@localhost/db" ||
			!got.DryRun || !got.Execute || !got.ConfirmBackup || !got.ConfirmExport ||
			got.EvidenceManifest != "/tmp/export.manifest.json" ||
			!got.ForceUnverified || got.Reason != "operator-approved teardown" ||
			!got.AllowMissingExportEvidence || !got.ConfirmHistoryLoss {
			t.Errorf("Cleanup = %+v, want the CLI values", got)
		}
	})

	t.Run("TargetEnvApplies", func(t *testing.T) {
		t.Setenv(migrateDatabaseEnvName, "postgres://migrate-env@localhost/db")

		o := &OpFlags{}
		if _, err := o.parseArgs([]string{"migrate", "cleanup"}); err != nil {
			t.Fatalf("parseArgs() error = %v", err)
		}
		if o.Migrate.Cleanup.DatabaseURL != "postgres://migrate-env@localhost/db" {
			t.Errorf("Cleanup.DatabaseURL = %s, want the env value", o.Migrate.Cleanup.DatabaseURL)
		}
	})
}

func TestMigrateSchemaCommandsParse(t *testing.T) {
	cases := []struct {
		args []string
		sub  string
	}{
		{[]string{"migrate", "schema", "status", "--json"}, "schema-status"},
		{[]string{"migrate", "schema", "status", "--schema", "magnetico_web"}, "schema-status"},
		{[]string{"migrate", "schema", "up", "--dry-run", "--wait", "30s"}, "schema-up"},
		{[]string{"migrate", "schema", "down", "2026_12_05_120000__add_crawler_telemetry", "--dry-run"}, "schema-down"},
		{[]string{"migrate", "schema", "down", "--drop-history", "--schema", "magneticod", "--allow-other-sessions"}, "schema-down"},
	}
	for _, c := range cases {
		o := &OpFlags{}
		cmd, err := o.parseArgs(c.args)
		if err != nil || cmd != "migrate" || o.Migrate.Subcommand != c.sub {
			t.Errorf("%v: cmd=%q sub=%q err=%v", c.args, cmd, o.Migrate.Subcommand, err)
		}
	}
	o := &OpFlags{}
	if _, err := o.parseArgs([]string{"migrate", "schema", "down", "2026_12_05_120000__x"}); err != nil || o.Migrate.Schema.Down.Args.ID != "2026_12_05_120000__x" {
		t.Fatalf("id: %q %v", o.Migrate.Schema.Down.Args.ID, err)
	}
	for _, bad := range [][]string{
		{"migrate", "schema"},
		{"migrate", "schema", "down"},
		{"migrate", "schema", "down", "--drop-history"},
		{"migrate", "schema", "down", "2026_12_05_120000__x", "--schema", "magneticod"},
		{"migrate", "schema", "down", "2026_12_05_120000__x", "--drop-history", "--schema", "magneticod"},
		{"migrate", "schema", "down", "--to", "x"},
		{"migrate", "schema", "down", "--steps", "2"},
	} {
		if _, err := (&OpFlags{}).parseArgs(bad); err == nil {
			t.Errorf("%v accepted", bad)
		}
	}
	// The migrate DSN precedence reaches the new commands.
	t.Setenv("MAGNETICO_MIGRATE_DATABASE", "postgres://env@localhost/db")
	o = &OpFlags{}
	if _, err := o.parseArgs([]string{"migrate", "schema", "up"}); err != nil || o.Migrate.Schema.Up.DatabaseURL != "postgres://env@localhost/db" {
		t.Fatalf("env DSN: %q %v", o.Migrate.Schema.Up.DatabaseURL, err)
	}
	if !strings.HasPrefix(o.Migrate.Schema.Status.DatabaseURL, "postgres://env@") || !strings.HasPrefix(o.Migrate.Schema.Down.DatabaseURL, "postgres://env@") {
		t.Fatal("env DSN not applied to status and down")
	}
}
