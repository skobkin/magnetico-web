package migrations

import "github.com/skobkin/magnetico-web/internal/schemamig"

// Tracker availability check (#74, web-v1 §8.3.6): the latest check result of
// each tracker of the public list, its last success and the number of
// consecutive failed runs. A row goes with its tracker. Published migrations
// are immutable: never edit this file; a change is a new migration.
var _ = register(schemamig.Def{
	ID:          "2026_11_29_231048__add_tracker_status",
	Description: "tracker availability check results",
	Up: schemamig.SQL(
		`CREATE TABLE magnetico_web.tracker_status (
    tracker_id           BIGINT NOT NULL,
    checked_at           TIMESTAMPTZ NOT NULL,
    outcome              TEXT NOT NULL,
    latency_ms           INTEGER,
    attempts             SMALLINT NOT NULL,
    detail               TEXT,
    last_ok_at           TIMESTAMPTZ,
    consecutive_failures INTEGER NOT NULL DEFAULT 0,
    CONSTRAINT tracker_status_pkey PRIMARY KEY (tracker_id),
    CONSTRAINT tracker_status_tracker_fkey FOREIGN KEY (tracker_id) REFERENCES magnetico_web.trackers (id) ON DELETE CASCADE,
    CONSTRAINT tracker_status_outcome_check CHECK (outcome IN ('ok', 'not_tracker', 'timeout', 'dns_error', 'connect_error', 'refused', 'invalid', 'unsupported', 'error')),
    CONSTRAINT tracker_status_latency_range CHECK (latency_ms IS NULL OR latency_ms >= 0),
    CONSTRAINT tracker_status_attempts_range CHECK (attempts BETWEEN 1 AND 5),
    CONSTRAINT tracker_status_detail_length CHECK (detail IS NULL OR char_length(detail) BETWEEN 1 AND 200),
    CONSTRAINT tracker_status_failures_range CHECK (consecutive_failures >= 0)
)`,
	),
	Down: schemamig.SQL(
		`DROP TABLE magnetico_web.tracker_status`,
	),
	DataLoss: "drops every stored tracker check result",
})
