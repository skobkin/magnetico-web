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
| The piece length is not a power of two, or is below 16 KiB (checked first; v1-only torrents are not affected) | `piece_length` |
| A v2 file entry's properties hold no `length` (the tree's root included) | `no_length` |
| A node, the root included, has both a `length` and entries under it | `file_with_entries` |

The last three came from a second review (2026-12-05) and follow BEP 52: "It must be a power of two and at least
16KiB"; `length` "describes a file, not a directory" and such a node "must not have any sibling entries"; the root
"must not be a file". This reverses #89's note that a node with both properties and children was not a defect. A
directory whose properties hold no `length` is still accepted. `metainfo.FileTree` now also records `HasLength`.

Single file versus multi-file is now decided by the v1 `files` list. `metainfo.FileTree` records whether a node had
the `""` entry (`HasProperties`).

Behaviour that changed beyond the issue's cases: a single-file hybrid whose v2 tree is itself the file was accepted
before and is refused now; two tests that expected it were updated.

## Rejection counts

`metadata.VerifyRejections` counts the attempts that failed verification: `infohash_mismatch`, `too_deep`, `decode`,
`v2_only`, `pieces`, the eight hybrid reasons, `no_files`, `other`. They are attempts, not info hashes. They appear in
the new `verify` group of the crawl summary line (`docs/crawler.md`). No protocol, telemetry key or schema changed.

## Checks

- `go test ./metadata/... ./metainfo/... ./internal/crawler/... ./internal/repocheck/...`: pass.
- `go test -run='^$' -fuzz=FuzzFileTreeLegacyEquivalence -fuzztime=60s ./metainfo`: pass (15.2 million executions).
- `go build ./...`, `go vet ./...`, `go vet -tags loadtest,diag ./...`, `golangci-lint fmt --diff ./...`,
  `golangci-lint run ./...`: clean, 0 issues.
- Mutation check: removing the padding-only refusal, the single-file path comparison, the `name.utf-8` alternative,
  the empty-node refusal or the root-directory check each makes a test fail.
- Independent review of the diff by a sub-agent: no findings; two wording nits fixed.

After the second review:

- Nine mutations (both halves of the piece length rule, the missing-length checks at the root and below it, the
  node-with-entries checks, the decoder forgetting an earlier `length`, and the search's cancellation rule of #57)
  each failed a test.
- `FuzzFileTreeLegacyEquivalence`, 90 s: pass (18.5 million executions).
- The largest accepted metadata made of file nodes only (388,362 of them, 10 MiB), refused at the first file: about
  0.37–0.42 s per run before and after; allocations rose from 3.50 to 4.27 million objects and from 162 to 174 MB,
  because the decoder now records whether `length` was there.

## Not verified

- No measurement on the live DHT of how many torrents the strict rules refuse. The new counters are meant to show it.
- Creators other than libtorrent were not checked for how they name the single file in the v2 tree.
- libtorrent (`RC_2_0`, `src/torrent_info.cpp`, read 2026-12-05, not run) applies the same piece length rule and also
  refuses a file without `length` and a node with both. It differs both ways elsewhere: it raises no error for an empty
  dictionary node, which this check refuses as #89 asks; it refuses any `""` entry beside other entries, with or without
  `length`; and it requires a 32-byte `pieces root` for a non-empty file, which this check does not look at.
