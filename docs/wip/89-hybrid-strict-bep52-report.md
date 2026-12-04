# Task 89 · Strict BEP 52 check of hybrid torrents

Issue #89. Follow-up for persisting the rejection counts: #104.

## Owner decisions (2026-12-04)

- Follow BEP 52 strictly for hybrid metadata.
- Count rejections by reason, to decide later whether a looser check would gain useful data.
- The counts go to the crawl summary log line only; persisting them through telemetry is #104.

## Rules

| Rule | Refused as |
|---|---|
| The v1 `files` list holds only padding entries | `padding_only` |
| A single-file hybrid's v2 tree is not exactly one file at `name` or `name.utf-8` with the v1 length (a tree that is itself the file included) | `single_file_shape` |
| The walk meets a node with neither the `""` entry nor children (also: no `file tree` at all) | `empty_node` |
| File count, paths, sizes or order differ | `files_mismatch` |
| Alignment or padding placement is wrong | `layout` |

Single file versus multi-file is now decided by the v1 `files` list. `metainfo.FileTree` records whether a node had
the `""` entry (`HasProperties`).

Behaviour that changed beyond the issue's cases: a single-file hybrid whose v2 tree is itself the file was accepted
before and is refused now; two tests that expected it were updated.

## Rejection counts

`metadata.VerifyRejections` counts the attempts that failed verification: `infohash_mismatch`, `too_deep`, `decode`,
`v2_only`, `pieces`, the five hybrid reasons, `no_files`, `other`. They are attempts, not info hashes. They appear in
the new `verify` group of the crawl summary line (`docs/crawler.md`). No protocol, telemetry key or schema changed.

## Checks

- `go test ./metadata/... ./metainfo/... ./internal/crawler/... ./internal/repocheck/...`: pass.
- `go test -run='^$' -fuzz=FuzzFileTreeLegacyEquivalence -fuzztime=60s ./metainfo`: pass (15.2 million executions).
- `go build ./...`, `go vet ./...`, `go vet -tags loadtest,diag ./...`, `golangci-lint fmt --diff ./...`,
  `golangci-lint run ./...`: clean, 0 issues.
- Mutation check: removing the padding-only refusal, the single-file path comparison, the `name.utf-8` alternative,
  the empty-node refusal or the root-directory check each makes a test fail.
- Independent review of the diff by a sub-agent: no findings; two wording nits fixed.

## Not verified

- No measurement on the live DHT of how many torrents the strict rules refuse. The new counters are meant to show it.
- Creators other than libtorrent were not checked for how they name the single file in the v2 tree. According to the
  reviewer's reading of libtorrent (a summarised fetch, not verbatim source), libtorrent may tolerate an empty
  dictionary node as an empty directory; this check refuses it, as #89 asks.
