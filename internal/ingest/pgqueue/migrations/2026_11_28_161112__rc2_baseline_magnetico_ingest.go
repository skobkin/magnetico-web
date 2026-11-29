package migrations

import "github.com/skobkin/magnetico-web/internal/schemamig"

// The 0.8.0-rc2 baseline of the magnetico_ingest schema: the DDL that release created,
// fully expanded, rendered once from 0.8.0-rc2 (e73dfb3f) by the rc2gen generator
// (docs/wip/10-automatic-schema-migrations-plan.md §4). It refers to no living
// Go definition. Published migrations are immutable: never edit or regenerate
// this file; a change is a new migration.
var _ = register(schemamig.Def{
	ID:          "2026_11_28_161112__rc2_baseline_magnetico_ingest",
	Description: "0.8.0-rc2 baseline of the magnetico_ingest schema",
	Up: schemamig.SQL(
		`CREATE SCHEMA magnetico_ingest`,
		`CREATE TABLE magnetico_ingest.ingest_version (version INTEGER PRIMARY KEY)`,
		`CREATE TABLE magnetico_ingest.queue (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    info_hash BYTEA NOT NULL UNIQUE,
    format SMALLINT NOT NULL,
    payload BYTEA NOT NULL,
    payload_bytes INTEGER NOT NULL CHECK (payload_bytes >= 0),
    received_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    attempts INTEGER NOT NULL DEFAULT 0,
    next_attempt_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_error_code TEXT
) WITH (autovacuum_vacuum_scale_factor = 0.02, autovacuum_vacuum_threshold = 200,
        autovacuum_vacuum_cost_delay = 2)`,
		`CREATE TABLE magnetico_ingest.quarantine (
    id BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    info_hash BYTEA NOT NULL,
    format SMALLINT NOT NULL,
    payload BYTEA NOT NULL,
    payload_bytes INTEGER NOT NULL CHECK (payload_bytes >= 0),
    reason_code TEXT NOT NULL,
    detail TEXT,
    attempts INTEGER NOT NULL,
    received_at TIMESTAMPTZ NOT NULL,
    quarantined_at TIMESTAMPTZ NOT NULL DEFAULT now()
)`,
		`CREATE TABLE magnetico_ingest.usage (
    id SMALLINT PRIMARY KEY CHECK (id = 1),
    used_bytes BIGINT NOT NULL CHECK (used_bytes >= 0)
)`,
		`INSERT INTO magnetico_ingest.usage (id, used_bytes) VALUES (1, 0)`,
		`CREATE FUNCTION magnetico_ingest.usage_add() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE d BIGINT;
BEGIN
    SELECT COALESCE(SUM(payload_bytes), 0) INTO d FROM newtab;
    IF d <> 0 THEN
        UPDATE magnetico_ingest.usage SET used_bytes = used_bytes + d WHERE id = 1;
    END IF;
    RETURN NULL;
END $$`,
		`CREATE FUNCTION magnetico_ingest.usage_sub() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE d BIGINT;
BEGIN
    SELECT COALESCE(SUM(payload_bytes), 0) INTO d FROM oldtab;
    IF d <> 0 THEN
        UPDATE magnetico_ingest.usage SET used_bytes = used_bytes - d WHERE id = 1;
    END IF;
    RETURN NULL;
END $$`,
		`CREATE FUNCTION magnetico_ingest.reject_mutation() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'magnetico_ingest: % on %.% is not allowed (it would desynchronise usage accounting)',
        TG_OP, TG_TABLE_SCHEMA, TG_TABLE_NAME;
END $$`,
		`CREATE TABLE magnetico_ingest.crawlers (
    crawler_id UUID PRIMARY KEY,
    name TEXT NOT NULL CONSTRAINT crawlers_name_format
        CHECK (char_length(name) BETWEEN 1 AND 64 AND name ~ '^[A-Za-z0-9][A-Za-z0-9._-]*$'),
    token_hash BYTEA NOT NULL CONSTRAINT crawlers_token_hash_len CHECK (octet_length(token_hash) = 32),
    enabled BOOLEAN NOT NULL DEFAULT true,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    token_rotated_at TIMESTAMPTZ,
    disabled_at TIMESTAMPTZ,
    CONSTRAINT crawlers_token_hash_key UNIQUE (token_hash)
)`,
		`CREATE UNIQUE INDEX crawlers_name_lower ON magnetico_ingest.crawlers (lower(name))`,
		`CREATE TRIGGER queue_usage_ins AFTER INSERT ON magnetico_ingest.queue
    REFERENCING NEW TABLE AS newtab FOR EACH STATEMENT EXECUTE FUNCTION magnetico_ingest.usage_add()`,
		`CREATE TRIGGER queue_usage_del AFTER DELETE ON magnetico_ingest.queue
    REFERENCING OLD TABLE AS oldtab FOR EACH STATEMENT EXECUTE FUNCTION magnetico_ingest.usage_sub()`,
		`CREATE TRIGGER quarantine_usage_ins AFTER INSERT ON magnetico_ingest.quarantine
    REFERENCING NEW TABLE AS newtab FOR EACH STATEMENT EXECUTE FUNCTION magnetico_ingest.usage_add()`,
		`CREATE TRIGGER quarantine_usage_del AFTER DELETE ON magnetico_ingest.quarantine
    REFERENCING OLD TABLE AS oldtab FOR EACH STATEMENT EXECUTE FUNCTION magnetico_ingest.usage_sub()`,
		`CREATE TRIGGER queue_no_payload_update BEFORE UPDATE OF payload_bytes, payload ON magnetico_ingest.queue
    FOR EACH ROW EXECUTE FUNCTION magnetico_ingest.reject_mutation()`,
		`CREATE TRIGGER quarantine_no_payload_update BEFORE UPDATE OF payload_bytes, payload ON magnetico_ingest.quarantine
    FOR EACH ROW EXECUTE FUNCTION magnetico_ingest.reject_mutation()`,
		`CREATE TRIGGER queue_no_truncate BEFORE TRUNCATE ON magnetico_ingest.queue
    FOR EACH STATEMENT EXECUTE FUNCTION magnetico_ingest.reject_mutation()`,
		`CREATE TRIGGER quarantine_no_truncate BEFORE TRUNCATE ON magnetico_ingest.quarantine
    FOR EACH STATEMENT EXECUTE FUNCTION magnetico_ingest.reject_mutation()`,
		`INSERT INTO magnetico_ingest.ingest_version (version) VALUES (1)`,
	),
	Down: schemamig.Irreversible("the 0.8.0-rc2 baseline is the oldest supported structure; " +
		"`magnetico migrate schema down --drop-history --schema magnetico_ingest` removes the history for a return to 0.8.0-rc2"),
})
