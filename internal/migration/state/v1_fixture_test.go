package state

// migrationSchemaDDL is the v1 (04A) operational schema, a test fixture only:
// the v1 → v2 compatibility upgrade (EnsureOperationalSchema) and the RC2
// baseline generator start from it. Production never executes it; the schema
// migration runner creates magnetico_migration.
var migrationSchemaDDL = []string{
	`CREATE SCHEMA IF NOT EXISTS magnetico_migration`,
	`CREATE TABLE IF NOT EXISTS magnetico_migration.progress (
        run_id UUID PRIMARY KEY,
        phase TEXT NOT NULL,
        source_fingerprint JSONB NOT NULL,
        source_adapter TEXT NOT NULL,
        contract_version INTEGER NOT NULL,
        codec_profile TEXT NOT NULL,
        expected_total BIGINT NOT NULL,
        source_min_id BIGINT NOT NULL,
        source_max_id BIGINT NOT NULL,
        source_file_rows BIGINT NOT NULL,
        last_processed_id BIGINT NOT NULL,
        scanned_count BIGINT NOT NULL,
        success_count BIGINT NOT NULL,
        error_count BIGINT NOT NULL,
        run_error_count BIGINT NOT NULL DEFAULT 0,
        blob_count BIGINT NOT NULL DEFAULT 0,
        defer_indexes BOOLEAN NOT NULL,
        indexes_deferred BOOLEAN NOT NULL DEFAULT FALSE,
        options JSONB NOT NULL,
        started_at TIMESTAMPTZ NOT NULL DEFAULT now(),
        updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
        data_revision BIGINT NOT NULL DEFAULT 0
    )`,
	`CREATE TABLE IF NOT EXISTS magnetico_migration.errors (
        id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
        run_id UUID NOT NULL REFERENCES magnetico_migration.progress(run_id),
        scope TEXT NOT NULL CHECK (scope IN ('record','run')),
        source_id BIGINT,
        source_info_hash BYTEA,
        stage TEXT NOT NULL,
        category TEXT NOT NULL,
        code TEXT NOT NULL,
        details JSONB,
        attempts INTEGER NOT NULL DEFAULT 1,
        resolved BOOLEAN NOT NULL DEFAULT FALSE,
        resolved_at TIMESTAMPTZ,
        created_at TIMESTAMPTZ NOT NULL DEFAULT now()
    )`,
	`CREATE UNIQUE INDEX IF NOT EXISTS errors_run_record_unique
        ON magnetico_migration.errors (run_id, source_id) WHERE scope = 'record'`,
}
