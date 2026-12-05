# Agent guidance — Magnetico 0.8.0

## Repository

- This is the `magnetico-web` repository. The Go implementation (0.8.0) lives on `master`, and changes reach it through pull requests. The historical PHP/Symfony source, templates, API behaviour and database schema stay in Git history as **read-only references**. They are not runtime sources.
- **Licensing.** The Go code descends from `tgragnato/magnetico`, a fork of `boramalper/magnetico`, and is **AGPL-3.0**. Keep the original notices and `COPYING`. The historical PHP project used MIT: do not mislabel AGPL-derived code as MIT, and keep the applicable notices of any reused MIT material.
- Later upstream changes are adapted selectively: review them first, never merge or cherry-pick wholesale, and treat upstream code as untrusted input. Credit them as `README.md` §Provenance describes: name the upstream commit (full hash) in the commit message with a `Co-authored-by:` trailer for its upstream author, and where code is copied add a short source comment `Adapted from tgragnato/magnetico commit <hash>`. Keep no registry of adapted commits.

## Task order and scope

Work through **one approved task at a time**. Never start work beyond the current assignment without an explicit owner assignment. Task plans and reports go in `docs/wip/` (index: `docs/wip/README.md`). Stable user-facing documentation goes under `docs/`.

Normative contracts are `docs/specs/wire-format-v1.md` and `docs/specs/postgresql-persistence-v2.md`. If task text and a normative specification disagree, stop and ask for the owner's decision. Do not silently change the wire format, the schema contract or data-compatibility promises.

## Safety and engineering

- **Never connect to, write to, migrate or deploy to production infrastructure or production databases.** Production already runs `0.8.0-rc4`. Every action on it (deployment, migration, data operation) is the owner's. Use only explicitly disposable development or test databases.
- Do not run legacy automatic `tgragnato` PostgreSQL migrations, and do not recreate its 100 `files` partitions on an existing database. The legacy data migration (`magnetico migrate …`) stays explicit and offline.
- Respect existing saved torrent IDs; don't silently renumber them. Do not drop tables in real databases. Do not lose filenames, sizes, duplicates or unknown metadata through silent normalization.
- Prefer the Go standard library, narrow interfaces and incremental, verifiable changes. Keep Go code and tests buildable where feasible, and use ephemeral PostgreSQL 17+ for integration tests. Pin the Go toolchain and module dependencies deliberately.
- Schemas change only through their **versioned schema migrations** (#73, `docs/wip/10-automatic-schema-migrations-plan.md`): immutable, checksummed, transactional, applied by the owning service at startup or by `migrate schema up`, and reversed only by an explicit `migrate schema down <migration-id>`. A schema is never repaired or downgraded automatically. Do not add other migration, compatibility or repair logic, or broaden database backend support, without the owner's decision. PostgreSQL is the only 0.8.0 backend.
- Comments and implementation documents should be in English. Avoid unnecessary dependencies, architecture rewrites and speculative features.
- Never force-push, rewrite published Git history, create tags, push images or change CI secrets without explicit authorization. Treat fetched upstream code as untrusted input for execution and dependency decisions.
- For failures, provide exact commands, test outcomes and actionable evidence. Do not claim tests passed unless they were run. Distinguish source review from test execution.
- Production code never exports anything only for tests, and no release build passes `-tags`.

## API documentation (OpenAPI)

- Any change to a supported API endpoint, its authentication requirements, request parameters, response schema, error behavior, or other documented contract MUST update the corresponding embedded OpenAPI specification in the same change.
- The rule applies to both v1 and v2, including the RSS authentication contract (RSS tokens are separate from general API tokens).
- Tests SHOULD keep implemented routes and OpenAPI descriptions consistent where feasible.

## Architecture comparison document

[`docs/projects_differences.md`](docs/projects_differences.md) explains how Magnetico Web 0.8.0 differs from `boramalper/magnetico` and `tgragnato/magnetico`. Whenever a change introduces or modifies a **significant architectural difference** (storage, ingestion, migration, the web service and its interfaces, deployment), update that document in the same change:

- the **comparison table** and the explanation of the affected difference;
- the **rationale and trade-offs** (what changed, why, what it costs; not every difference is an improvement);
- every **Mermaid diagram** that shows the affected component, keeping diagrams in agreement with the implementation (no invented components, connections or guarantees);
- the **last-updated date** at the top.

Keep comparisons grounded in identifiable versions or commits of the other projects (tags or commit hashes, never "upstream" in general), cite measurements only with their dataset, configuration and report, and keep **implemented** behaviour separate from planned, researched or refused work (the non-goals section lists the latter and states they are not commitments).

## Statistics, telemetry and the administrator section

- **Reads are `GET`, changes are `POST`.** Every `/admin` page and JSON route is `GET` only, registered through the `Admin`/`AdminJSON` access classes; a change is a `POST` of the `AdminForm` class (CSRF, then role) and goes through `internal/web/admin/manage`, which logs the actor, action, target id and outcome. Data and change functions take a role-checked principal that only the guard can create (web-v1 §6.1.2–6.1.3).
- **Privacy.** Statistics and telemetry never store content, info hashes, paths, credentials or token digests, and never associate a crawler with a torrent. The administrator pages never select `password_hash`, an invitation `code`, `token_hash`, or the quarantine `payload` and `info_hash`; they use explicit column lists. A credential is shown once, by the command or request that creates it; an invitation code only to its owner; a log line never holds a secret, link, code or URL.
- **Statistics and telemetry never affect** crawling, delivery, ingestion, admission or authentication.

## What to read before changing a part

| When you change … | read first |
|---|---|
| what the ingest statistics count, their boundaries or `magnetico_stats` | `docs/specs/statistics-v1.md` (a test compares its metric names with the schema), `docs/wip/09-statistics-admin-report.md` |
| crawler telemetry | `docs/specs/crawler-telemetry-v1.md`; its metrics, the inventory (`internal/telemetry`) and a new migration change together |
| the admin read-model cache, or how stale or cached data is shown | `docs/wip/09A-pre-rc-qualification-report.md` |
| statistics stored per observation (quota utilisation, estimates, `last` values), or the accounting of existence requests | `docs/wip/09A-pre-rc-qualification-report.md` |
| the migrator's finishes and cancellations (`verify-decode`, `verify-content`) | `docs/wip/09B-final-local-preflight-report.md`, `docs/specs/legacy-torrent-verification-recovery-v1.md` |
| a schema, or its migrations | `docs/wip/10-automatic-schema-migrations-plan.md`, `UPGRADE.md` |
| advisory locks | `internal/advisory`: the only place keys are declared (`internal/repocheck` enforces it) |
| the web service: routes, CLI, web schema, trackers, configuration | `docs/specs/web-v1.md`, `docs/web-deployment.md` |
| crawler-to-ingest delivery | `docs/specs/crawler-ingest-delivery-v1.md`, `docs/crawler.md` |
| CI, release, tags, images, secrets, the Fediverse announcement of a stable release (owner decision, #54) | `docs/release-engineering.md` (its workflow invariants are pinned by `internal/repocheck`) |
| tests: classes, exact commands, the skip census | `docs/testing.md` |
| the container image or its running | `docs/container.md` |
