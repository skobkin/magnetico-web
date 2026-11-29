package migrations

import "github.com/skobkin/magnetico-web/internal/schemamig"

// The 0.8.0-rc2 baseline of the magnetico_web schema: the DDL that release created,
// fully expanded, rendered once from 0.8.0-rc2 (e73dfb3f) by the rc2gen generator
// (docs/wip/10-automatic-schema-migrations-plan.md §4). It refers to no living
// Go definition. Published migrations are immutable: never edit or regenerate
// this file; a change is a new migration.
var _ = register(schemamig.Def{
	ID:          "2026_11_28_161112__rc2_baseline_magnetico_web",
	Description: "0.8.0-rc2 baseline of the magnetico_web schema",
	Up: schemamig.SQL(
		`CREATE SCHEMA magnetico_web`,
		`CREATE TABLE magnetico_web.web_version (
    version    INTEGER PRIMARY KEY,
    applied_on TIMESTAMPTZ NOT NULL DEFAULT now()
)`,
		`CREATE TABLE magnetico_web.users (
    id                  BIGINT GENERATED ALWAYS AS IDENTITY,
    username            TEXT NOT NULL,
    email               TEXT,
    email_verified_at   TIMESTAMPTZ,
    password_hash       TEXT,
    active              BOOLEAN NOT NULL DEFAULT true,
    role                TEXT NOT NULL DEFAULT 'user',
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    password_changed_at TIMESTAMPTZ,
    last_login_at       TIMESTAMPTZ,
    CONSTRAINT users_pkey PRIMARY KEY (id),
    CONSTRAINT users_username_key UNIQUE (username),
    CONSTRAINT users_username_length CHECK (char_length(username) BETWEEN 1 AND 25),
    CONSTRAINT users_role_check CHECK (role IN ('user', 'admin')),
    CONSTRAINT users_email_length CHECK (email IS NULL OR char_length(email) BETWEEN 3 AND 254),
    CONSTRAINT users_verified_needs_email CHECK (email_verified_at IS NULL OR email IS NOT NULL),
    CONSTRAINT users_password_hash_nonempty CHECK (password_hash IS NULL OR password_hash <> '')
)`,
		`CREATE UNIQUE INDEX users_verified_email_key
    ON magnetico_web.users (lower(email)) WHERE email_verified_at IS NOT NULL`,
		`CREATE TABLE magnetico_web.sessions (
    token_hash   BYTEA NOT NULL,
    user_id      BIGINT NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_seen_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at   TIMESTAMPTZ NOT NULL,
    remember     BOOLEAN NOT NULL,
    CONSTRAINT sessions_pkey PRIMARY KEY (token_hash),
    CONSTRAINT sessions_token_hash_len CHECK (octet_length(token_hash) = 32),
    CONSTRAINT sessions_expiry_after_creation CHECK (expires_at > created_at),
    CONSTRAINT sessions_user_fkey FOREIGN KEY (user_id) REFERENCES magnetico_web.users (id)
)`,
		`CREATE INDEX sessions_user_id_idx ON magnetico_web.sessions (user_id)`,
		`CREATE TABLE magnetico_web.api_tokens (
    id           BIGINT GENERATED ALWAYS AS IDENTITY,
    token_hash   BYTEA NOT NULL,
    user_id      BIGINT NOT NULL,
    label        TEXT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ,
    expires_at   TIMESTAMPTZ,
    revoked_at   TIMESTAMPTZ,
    CONSTRAINT api_tokens_pkey PRIMARY KEY (id),
    CONSTRAINT api_tokens_token_hash_key UNIQUE (token_hash),
    CONSTRAINT api_tokens_token_hash_len CHECK (octet_length(token_hash) = 32),
    CONSTRAINT api_tokens_label_length CHECK (label IS NULL OR char_length(label) BETWEEN 1 AND 100),
    CONSTRAINT api_tokens_user_fkey FOREIGN KEY (user_id) REFERENCES magnetico_web.users (id)
)`,
		`CREATE INDEX api_tokens_user_id_idx ON magnetico_web.api_tokens (user_id)`,
		`CREATE TABLE magnetico_web.rss_tokens (
    id           BIGINT GENERATED ALWAYS AS IDENTITY,
    token_hash   BYTEA NOT NULL,
    user_id      BIGINT NOT NULL,
    label        TEXT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    last_used_at TIMESTAMPTZ,
    expires_at   TIMESTAMPTZ,
    revoked_at   TIMESTAMPTZ,
    legacy       BOOLEAN NOT NULL DEFAULT false,
    CONSTRAINT rss_tokens_pkey PRIMARY KEY (id),
    CONSTRAINT rss_tokens_token_hash_key UNIQUE (token_hash),
    CONSTRAINT rss_tokens_token_hash_len CHECK (octet_length(token_hash) = 32),
    CONSTRAINT rss_tokens_label_length CHECK (label IS NULL OR char_length(label) BETWEEN 1 AND 100),
    CONSTRAINT rss_tokens_user_fkey FOREIGN KEY (user_id) REFERENCES magnetico_web.users (id)
)`,
		`CREATE INDEX rss_tokens_user_id_idx ON magnetico_web.rss_tokens (user_id)`,
		`CREATE TABLE magnetico_web.invites (
    id         BIGINT GENERATED ALWAYS AS IDENTITY,
    owner_id   BIGINT NOT NULL,
    code       TEXT NOT NULL,
    used_by    BIGINT,
    used_at    TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ,
    revoked_at TIMESTAMPTZ,
    CONSTRAINT invites_pkey PRIMARY KEY (id),
    CONSTRAINT invites_code_key UNIQUE (code),
    CONSTRAINT invites_code_format CHECK (code ~ '^[A-Za-z0-9_-]{22,64}$'),
    CONSTRAINT invites_used_at_needs_used_by CHECK (used_at IS NULL OR used_by IS NOT NULL),
    CONSTRAINT invites_owner_fkey FOREIGN KEY (owner_id) REFERENCES magnetico_web.users (id),
    CONSTRAINT invites_used_by_fkey FOREIGN KEY (used_by) REFERENCES magnetico_web.users (id)
)`,
		`CREATE INDEX invites_owner_id_idx ON magnetico_web.invites (owner_id)`,
		`CREATE TABLE magnetico_web.one_time_tokens (
    token_hash BYTEA NOT NULL,
    user_id    BIGINT NOT NULL,
    purpose    TEXT NOT NULL,
    email      TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    expires_at TIMESTAMPTZ NOT NULL,
    CONSTRAINT one_time_tokens_pkey PRIMARY KEY (token_hash),
    CONSTRAINT one_time_tokens_token_hash_len CHECK (octet_length(token_hash) = 32),
    CONSTRAINT one_time_tokens_purpose_check CHECK (purpose IN ('setup', 'reset', 'email_verify')),
    CONSTRAINT one_time_tokens_email_iff_verify CHECK ((purpose = 'email_verify') = (email IS NOT NULL)),
    CONSTRAINT one_time_tokens_email_length CHECK (email IS NULL OR char_length(email) BETWEEN 3 AND 254),
    CONSTRAINT one_time_tokens_expiry_after_creation CHECK (expires_at > created_at),
    CONSTRAINT one_time_tokens_user_fkey FOREIGN KEY (user_id) REFERENCES magnetico_web.users (id)
)`,
		`CREATE UNIQUE INDEX one_time_tokens_one_per_kind
    ON magnetico_web.one_time_tokens (user_id, (purpose = 'email_verify'))`,
		`CREATE TABLE magnetico_web.trackers (
    id         BIGINT GENERATED ALWAYS AS IDENTITY,
    url        TEXT NOT NULL,
    position   INTEGER NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT trackers_pkey PRIMARY KEY (id),
    CONSTRAINT trackers_url_key UNIQUE (url),
    CONSTRAINT trackers_url_format CHECK (char_length(url) <= 2048 AND url ~* '^(udp|https?|wss?)://[^[:space:]]+$'),
    CONSTRAINT trackers_position_positive CHECK (position > 0)
)`,
		`CREATE TABLE magnetico_web.settings (
    key        TEXT NOT NULL,
    value      JSONB NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    CONSTRAINT settings_pkey PRIMARY KEY (key),
    CONSTRAINT settings_key_format CHECK (key ~ '^[a-z][a-z0-9_.-]{0,99}$')
)`,
		`INSERT INTO magnetico_web.web_version (version) VALUES (1)`,
		`INSERT INTO magnetico_web.trackers (url, position) VALUES ('udp://tracker.opentrackr.org:1337/announce', 1)`,
		`INSERT INTO magnetico_web.trackers (url, position) VALUES ('udp://tracker.open-internet.nl:6969/announce', 2)`,
		`INSERT INTO magnetico_web.trackers (url, position) VALUES ('udp://tracker.piratepublic.com:1337/announce', 3)`,
		`INSERT INTO magnetico_web.trackers (url, position) VALUES ('udp://9.rarbg.to:2710/announce', 4)`,
		`INSERT INTO magnetico_web.trackers (url, position) VALUES ('udp://tracker.zer0day.to:1337/announce', 5)`,
		`INSERT INTO magnetico_web.trackers (url, position) VALUES ('http://nyaa.tracker.wf:7777/announce', 6)`,
		`INSERT INTO magnetico_web.trackers (url, position) VALUES ('http://t.nyaatracker.com:80/announce', 7)`,
		`INSERT INTO magnetico_web.trackers (url, position) VALUES ('udp://open.stealth.si:80/announce', 8)`,
		`INSERT INTO magnetico_web.trackers (url, position) VALUES ('udp://bt.xxx-tracker.com:2710/announce', 9)`,
		`INSERT INTO magnetico_web.trackers (url, position) VALUES ('udp://exodus.desync.com:6969/announce', 10)`,
		`INSERT INTO magnetico_web.trackers (url, position) VALUES ('udp://open.demonii.si:1337/announce', 11)`,
		`INSERT INTO magnetico_web.trackers (url, position) VALUES ('udp://tracker.torrent.eu.org:451/announce', 12)`,
		`INSERT INTO magnetico_web.settings (key, value) VALUES ('trackers.seed', '{"count":12,"sha256":"f599174962ae3d0839f997b9b0ee76418596328e022dc3ebe91577daaacfc633","source":"master:config/public_trackers.json","version":1}'::jsonb)`,
	),
	Down: schemamig.Irreversible("the 0.8.0-rc2 baseline is the oldest supported structure; " +
		"`magnetico migrate schema down --drop-history --schema magnetico_web` removes the history for a return to 0.8.0-rc2"),
})
