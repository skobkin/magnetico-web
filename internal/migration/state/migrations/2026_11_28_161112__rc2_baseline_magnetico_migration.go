package migrations

import "github.com/skobkin/magnetico-web/internal/schemamig"

// The 0.8.0-rc2 baseline of the magnetico_migration schema: the DDL that release created,
// fully expanded, rendered once from 0.8.0-rc2 (e73dfb3f) by the rc2gen generator
// (docs/wip/10-automatic-schema-migrations-plan.md §4). It refers to no living
// Go definition. Published migrations are immutable: never edit or regenerate
// this file; a change is a new migration.
var _ = register(schemamig.Def{
	ID:          "2026_11_28_161112__rc2_baseline_magnetico_migration",
	Description: "0.8.0-rc2 baseline of the magnetico_migration schema (operational marker v2)",
	Up: schemamig.SQL(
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
		`ALTER TABLE magnetico_migration.progress
        ADD COLUMN IF NOT EXISTS data_revision BIGINT NOT NULL DEFAULT 0`,
		`CREATE TABLE IF NOT EXISTS magnetico_migration.operational_schema (
        component TEXT PRIMARY KEY,
        version INTEGER NOT NULL,
        upgraded_at TIMESTAMPTZ NOT NULL DEFAULT now()
    )`,
		`CREATE TABLE IF NOT EXISTS magnetico_migration.verification_runs (
        seq BIGINT GENERATED ALWAYS AS IDENTITY,
        verification_id UUID PRIMARY KEY,
        run_id UUID NOT NULL REFERENCES magnetico_migration.progress(run_id),
        kind TEXT NOT NULL CHECK (kind IN ('decode','content')),
        state TEXT NOT NULL CHECK (state IN ('running','interrupted','completed_pass','completed_fail','aborted')),
        phase TEXT NOT NULL CHECK (phase IN ('scanning','extras','complete')),
        start_data_revision BIGINT NOT NULL,
        source_identity JSONB,
        source_fingerprint JSONB,
        source_checkpoint BIGINT,
        target_checkpoint BIGINT,
        expected_source_ids BIGINT,
        observed_source_ids BIGINT,
        expected_target_ids BIGINT,
        observed_target_ids BIGINT,
        verified_count BIGINT NOT NULL DEFAULT 0,
        mismatch_count BIGINT NOT NULL DEFAULT 0,
        unverifiable_count BIGINT NOT NULL DEFAULT 0,
        assumed_single_count BIGINT NOT NULL DEFAULT 0,
        issue_count BIGINT NOT NULL DEFAULT 0,
        settings JSONB NOT NULL,
        started_at TIMESTAMPTZ NOT NULL DEFAULT now(),
        updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
        completed_at TIMESTAMPTZ,
        UNIQUE (seq)
    )`,
		`CREATE INDEX IF NOT EXISTS verification_runs_recent
        ON magnetico_migration.verification_runs (kind, started_at DESC)`,
		`CREATE TABLE IF NOT EXISTS magnetico_migration.verification_issues (
        id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
        verification_id UUID NOT NULL REFERENCES magnetico_migration.verification_runs(verification_id),
        source_id BIGINT,
        info_hash BYTEA,
        code TEXT NOT NULL,
        stage TEXT NOT NULL,
        severity TEXT NOT NULL CHECK (severity IN ('info','mismatch','coverage','unverifiable')),
        details JSONB,
        created_at TIMESTAMPTZ NOT NULL DEFAULT now()
    )`,
		`CREATE UNIQUE INDEX IF NOT EXISTS verification_issues_unique
        ON magnetico_migration.verification_issues (verification_id, source_id, code)
        WHERE source_id IS NOT NULL`,
		`CREATE UNIQUE INDEX IF NOT EXISTS verification_issues_run_code_unique
        ON magnetico_migration.verification_issues (verification_id, code)
        WHERE source_id IS NULL`,
		`CREATE INDEX IF NOT EXISTS verification_issues_by_run
        ON magnetico_migration.verification_issues (verification_id)`,
		`CREATE TABLE IF NOT EXISTS magnetico_migration.retry_runs (
        retry_id UUID PRIMARY KEY,
        run_id UUID NOT NULL REFERENCES magnetico_migration.progress(run_id),
        state TEXT NOT NULL CHECK (state IN ('running','interrupted','completed_clean','completed_remaining','aborted')),
        start_data_revision BIGINT NOT NULL,
        current_data_revision BIGINT NOT NULL,
        unresolved_at_start BIGINT NOT NULL,
        last_source_id BIGINT,
        attempted_count BIGINT NOT NULL DEFAULT 0,
        fixed_count BIGINT NOT NULL DEFAULT 0,
        still_invalid_count BIGINT NOT NULL DEFAULT 0,
        missing_count BIGINT NOT NULL DEFAULT 0,
        source_fingerprint JSONB,
        accepted_source_repair BOOLEAN NOT NULL DEFAULT FALSE,
        previous_fingerprint JSONB,
        settings JSONB NOT NULL,
        started_at TIMESTAMPTZ NOT NULL DEFAULT now(),
        updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
        completed_at TIMESTAMPTZ
    )`,
		`CREATE INDEX IF NOT EXISTS retry_runs_by_run
        ON magnetico_migration.retry_runs (run_id)`,
		`CREATE TABLE IF NOT EXISTS magnetico_migration.retry_attempts (
        id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
        retry_id UUID NOT NULL REFERENCES magnetico_migration.retry_runs(retry_id),
        run_id UUID NOT NULL,
        source_id BIGINT NOT NULL,
        source_info_hash BYTEA,
        outcome TEXT NOT NULL CHECK (outcome IN ('fixed','still_invalid','missing_source')),
        stage TEXT NOT NULL,
        code TEXT NOT NULL,
        details JSONB,
        attempted_at TIMESTAMPTZ NOT NULL DEFAULT now()
    )`,
		`CREATE UNIQUE INDEX IF NOT EXISTS retry_attempts_unique
        ON magnetico_migration.retry_attempts (retry_id, source_id)`,
		`CREATE INDEX IF NOT EXISTS retry_attempts_by_run
        ON magnetico_migration.retry_attempts (run_id, attempted_at)`,
		`INSERT INTO magnetico_migration.operational_schema (component, version)
    VALUES ('core', 2) ON CONFLICT (component) DO NOTHING`,
	),
	Down: schemamig.Irreversible("the 0.8.0-rc2 baseline is the oldest supported structure; " +
		"`magnetico migrate schema down --drop-history --schema magnetico_migration` removes the history for a return to 0.8.0-rc2"),
})
