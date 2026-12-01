# Release engineering

How a tag becomes native binaries on Forgejo and a multi-platform image on Docker Hub and GHCR, what runs for every
pull request, and what an operator must configure. Read [`container.md`](container.md) for using the image and
[`testing.md`](testing.md) for the test classes.

The shape is deliberately the conventional one of the owner's other repositories: one verification workflow for every
pull request, one tag-only release workflow in which **GoReleaser** creates the Forgejo release and the **Woodpecker
buildx plugin** pushes the image. (Task 08 and Task 09A had built a custom qualification and promotion system around
it; Task 09B removed it: byte-for-byte identity between what a pull request verified and what a tag publishes is not a
requirement.)

## Configured versus verified

| Item | State |
|---|---|
| `Dockerfile`, `.dockerignore`, `.goreleaser.yaml`, the five workflow files in `.woodpecker/` | **configured and committed**; the workflow files are linted with `woodpecker-cli lint` (v3.20.1, `announce.yaml` with v3.21.0; `--plugins-privileged woodpeckerci/plugin-docker-buildx`, see below) and pinned by `internal/repocheck` |
| `ci.yaml` and `release.yaml` | **run on the Woodpecker server**: `0.8.0-rc0` and `0.8.0-rc1` were published by `release.yaml` (both images in both registries, a Forgejo prerelease with both archives and `checksums.txt`); the `0.8.0-rc0` image was unversioned, fixed in `0.8.0-rc1` (`docs/wip/rc0-automated-acceptance-report.md`, D1) |
| `rebuild.yaml` | **not yet run on the Woodpecker server**: what `prepare-rebuild` writes was built (not pushed) by the real plugin image in dry-run mode outside Woodpecker (`docs/wip/rc0-automated-acceptance-report.md`, D1), and its registry reads (tags and manifest digests) were checked against the real Docker Hub and GHCR (see below) |
| `announce.yaml` | **not yet run on the Woodpecker server**: `woodpecker-cli lint` (v3.21.0) accepts it; `compose` was run locally in the pinned image against the real `0.8.0-rc4` release notes, and `post` in the pinned curl image against a local HTTPS stub of the Mastodon API (header, body, refusals, redirect; no real instance was contacted) |
| `goreleaser check` and a snapshot build of both archives, `ci/native-smoke.sh` | **verified locally** (also inside the pinned `goreleaser/goreleaser:v2.20.1` image) |
| The image (amd64 and arm64 in one `docker buildx` invocation), `ci/image-smoke.sh` on amd64, Trivy for both platforms | **verified locally** during Task 08 and Task 09A; not part of any workflow |
| arm64 image | **built and scanned; never executed** |

## Roles

Forgejo (`git.skobk.in/skobkin/magnetico-web`) is the primary repository, GitHub (`skobkin/magnetico-web`) a mirror,
Woodpecker the CI. Forgejo hosts the **native release artifacts** (releases) but is **not** an OCI registry
publication target. Images go to `docker.io/skobkin/magnetico-web` and `ghcr.io/skobkin/magnetico-web` only.

## Tags

Existing tags are `0.2.0-symfony6-rc1` … `0.7.1` (PHP era). The Go line continues the same numbering. New tags must
start with `MAJOR.MINOR.PATCH`; whatever follows is not restricted (owner decision):

```
^[0-9]+[.][0-9]+[.][0-9]+        e.g. 0.8.0-rc1, 0.8.0-rc2, 0.8.0, 0.8.1
```

(release candidates are spelled `-rcN`, without a dot, as in the historical tags). The workflows write the dots as
`[.]`, never `\.`: Woodpecker substitutes variables over the whole file before parsing it and consumes one level of
backslashes, which made the expression invalid (`internal/repocheck` refuses a backslash in the workflow files). A tag
that does not start with a version triggers **neither** workflow, so it can never publish. Because the suffix is not
checked, the tag must still be valid for both consumers: SemVer for GoReleaser and the Docker tag alphabet
(`[A-Za-z0-9_.-]`, at most 128 characters) for the image; a `+build` suffix, for example, would fail `release-docker`
after `release-forgejo` succeeded (see the recovery section). A tag with a suffix publishes its version tag
(`0.8.0-rc1`) and a **prerelease** on Forgejo (GoReleaser's `prerelease: auto`); a stable tag publishes the stable version and a stable release.
**Every release tag, prereleases included, also moves `latest`** in both registries (owner decision): `latest` is the
most recently published release, not the newest stable one. No other floating alias is applied.

## What runs when

| Event | `ci.yaml` (verification) | `release.yaml` | Forgejo release | OCI publication |
|---|---|---|---|---|
| push to `master` | yes, every step; the suite runs once, under `race` (`test` skips itself: the pull request ran it on the same merged state) | no | no | no |
| push to any other branch | no (its pull request verifies it) | no | no | no |
| pull request | yes, **merged state** (no secrets, no privilege, no registry); without `race`, and the migration end-to-end tests only when `ci/affected` selects `internal/e2e/cli` | no | no | no |
| tag matching the grammar | yes, every step | yes, after `ci` | yes | yes |
| manual run | yes, every step | no | no | no |
| manual run with `FORCE_REBUILD=true` | no | no | no | `rebuild.yaml`: the image of a published release, rebuilt (see below) |
| cron job `security-check` | no | no | no | no (`security.yaml`: `govulncheck` and a scan of the published image) |

A stable tag (`X.Y.Z`, no suffix) also runs `announce.yaml` after `release.yaml`: the release is announced on the
Fediverse (see below).

Only `master` gets push pipelines (owner decision): every other branch, the 0.8.0 branch included, is verified by its
pull request alone, so no branch has two pipelines.

## Verification: `ci.yaml`

These run in this order of dependency; none needs a secret or a privilege. All of them run for every event except
two. `race` never runs for a pull request; it runs for `master`, tags (a release waits for it) and manual runs. A push
to `master` runs the suite under `race` only: `test` skips itself there. A pull request skips the migration end-to-end
tests in `test` and runs them in `migration-e2e` only when `ci/affected` selects their package, `internal/e2e/cli` (the
selection `test` makes, `./...` when it cannot tell); every other event runs them in
its suite (`race` for `master`, `test` and `race` for a tag), so `master` and a release always have them.

The clone is the plugin's default single commit (`partial: true`, which overrides `depth` with 1): only `merge-target`
needs history, for a pull request, and fetches it there (`git fetch --unshallow`; without it the merge fails with
"refusing to merge unrelated histories"). `release.yaml` clones the whole history (`depth: 0`, `partial: false`) for
GoReleaser's changelog.

The Go steps share one module and build cache per pipeline (`GOMODCACHE`, `GOCACHE` under `/woodpecker/cache`, on the
workspace base volume, outside the repository tree): a module is downloaded and a package compiled once per pipeline.
Nothing is kept between pipelines, so no privilege, host volume or trusted repository is needed.

| Step | What it checks |
|---|---|
| `merge-target` | a pull request is tested **merged** into its target branch (a conflict fails) |
| `migration-checksums` | pull requests only: published schema migrations are immutable; every line of a `migrations/checksums.txt` at the merge target must still be there, in order (`ci/migration-checksums.sh`; lines may only be appended) |
| `fmt`, `lint` | `golangci-lint fmt --diff` and `golangci-lint run` (0 issues) |
| `vet`, `build` | `go vet` for both tag sets (`loadtest,diag` must stay compilable), a static build, `--version` |
| `dockerfile-lint` | `hadolint` |
| `frontend-selftest` | the Node self-tests of the administrator charts under three time zones; plain Node in an image pinned by version and digest, **only here**, never in a build of the product |
| `test` | the whole suite (unit, PostgreSQL integration, real-binary end-to-end, security regression, fault injection, the OpenAPI document and the real binary's responses against it, and `internal/repocheck`: the workflow files' own security properties) against a disposable PostgreSQL 17 with `MAGNETICO_TEST_REQUIRE_POSTGRES=1`, `-p 3`, `-timeout 20m`, and the skip census (a test skipped for a reason not on `ci/skip-allowlist.txt` fails the run); git and jq are installed and `REPOCHECK_REQUIRE_TOOLS=1` makes the script tests that need them fail instead of skipping; a pull request skips the migration end-to-end tests here |
| `migration-e2e` | pull requests only: the offline migrator's end-to-end tests (`TestFault*`, the `TestMigrate*BinarySmoke` tests, `TestImportWithReadOnlySourceRole`; the pattern `test` skips for a pull request), when `ci/affected` selects `internal/e2e/cli`: anything the binary is built from, the package's own files, or a change it cannot place; otherwise it logs `skipped:` |
| `race` | the whole suite with `-race` (git and jq installed, as in `test`), never for a pull request; the only suite of a push to `master` |
| `govulncheck` | pinned v1.10.0 on the step's Go 1.27.4 toolchain, both tag sets |
| `native-snapshot`, `native-smoke` | `goreleaser check`, a snapshot build of both archives and `ci/native-smoke.sh`: checksums, licence files, the uPlot script embedded in the executable, `CGO_ENABLED=0`, the right `GOARCH`, no build tags, the Go floor |

Timing-sensitive suites run alone: `-p 3` is verified for a quiet agent and failures are never rerun, so every lighter
check runs first, side by side, `test` waits for all of them, and `migration-e2e` (pull requests) or `race` (everything
else) runs last. No step depends on either: Woodpecker does not document what a required dependency
on a step left out by its `when` does.

**What a pull request may skip.** `merge-target` writes the files the pull request changes (its merged state against
the target) to `.git/ci-changed-files`, and `ci/changed.sh RULE` tells a step whether any of them can affect it: `fmt`,
`lint`, `vet` and `build` skip when only `docs/` changes, `govulncheck` when no Go code and no module file changes,
`native-snapshot` and `native-smoke` when nothing that goes into the archives changes (only `docs/`, test files, and
test-only code). `test` runs only the packages the pull request can affect (`ci/affected`): the changed packages, every
package importing changed code, the end-to-end tests of a binary built from changed code, and the tests that read the
changed files from outside their own directory, declared in `ci/test-readers.txt` (a repository check fails when a test
reads outside its directory and its package is not declared there). The tests that ask `go list` for another package's
import graph (the layering checks of `internal/web` and `internal/ingest/stats`) run for every change, since imports
cannot show what they inspect; the same check fails when such a test's package is not declared. `migration-e2e` follows
the same selection: it runs when `internal/e2e/cli` is selected. A change to `docs/` alone runs the repository checks
and the layering checks only. A skipped step logs `skipped: <why>` and succeeds, so the order above never changes. Only a pull
request skips: a push to `master`, a tag and a manual run check everything, so a release never has a fast path and a
wrong skip is caught on `master`. No list, an empty list, a change to `.woodpecker/`, `go.mod`/`go.sum` or the skip
tools, or a changed file that is in no Go package and matches no line of `ci/test-readers.txt` runs everything.

**Checks that cannot safely run in a pull-request workflow.** Building and running the container image needs a
privileged Docker daemon (the buildx plugin and a `dind` service), and pull-request code runs in `ci.yaml`. They are
therefore **not** part of it; they run on a developer machine before a tag:

```sh
docker buildx build --platform linux/amd64,linux/arm64 \
  --output type=oci,tar=false,dest=.ci/image,name=staged.invalid/magnetico-web:staged .
tar -C .ci/image -cf - . | docker load
sh ci/image-smoke.sh --platform linux/amd64 staged.invalid/magnetico-web:staged   # run, credentials, schemas, SIGTERM, assets, non-root
trivy image --input .ci/image --platform linux/amd64 --severity HIGH,CRITICAL --ignore-unfixed --exit-code 1   # and linux/arm64
```

`hadolint` (in `ci.yaml`) and the Dockerfile's own comments cover the static part; the runtime part of the image is
otherwise first exercised by the real release build.

## Release: `release.yaml`, tags only

```
tag ─► ci.yaml (every gate above, same commit)
   └─► release.yaml   (depends_on: [ci])
         release-forgejo   goreleaser release --clean   ► Forgejo release (+ both archives and checksums.txt)
         release-docker    plugin-docker-buildx          ► docker.io/skobkin/magnetico-web:<tag> and ghcr.io/…:<tag>, both also :latest
```

* **Publication waits for verification.** `depends_on: [ci]` is a standard Woodpecker workflow dependency: a failed
  `ci` workflow (tests, race suite, lint, vulnerability check, ...) means `release.yaml` does not run.
* **`release-forgejo`** is a plain `goreleaser release --clean` in the pinned `goreleaser/goreleaser:v2.20.1` image: the
  archives for `linux/amd64` and `linux/arm64` (reproducible: commit-dated entries, `-trimpath`, no tags), the SHA-256
  `checksums.txt`, the generated changelog as the release notes, `prerelease: auto`. The image ships Go 1.27.3 with
  `GOTOOLCHAIN=local`, which silently ignores `go.mod`'s `toolchain go1.27.4`: the step sets `GOTOOLCHAIN=go1.27.4+auto`.
  The Forgejo API URL is derived from `CI_FORGE_URL` (set by Woodpecker).
* **`release-docker`** is `woodpeckerci/plugin-docker-buildx:6` with `linux/amd64,linux/arm64`, SBOM and provenance
  attestations, `pull_image: true`, the tags `${CI_COMMIT_TAG}` and `latest`, build arguments `VERSION` and `COMMIT`, and logins
  for both registries. `build_args` must be a **mapping** (`VERSION: "${CI_COMMIT_TAG}"`): the plugin reads it as a
  JSON string map, Woodpecker encodes a mapping as JSON but a list as a single comma-joined string, which the plugin
  keeps under the key `*`, so a list silently builds `version=dev` with an empty commit (the `0.8.0-rc0` image did).
  The values are quoted so that no commit SHA is ever parsed as a YAML number. Its automatic labels are off (they would replace the Dockerfile's
  `org.opencontainers.image.source`, the GitHub mirror that links the GHCR package to the repository, with the Forgejo
  URL). **No registry cache** is configured (a cache is a poisoning surface; BuildKit cache mounts suffice).
* **Untrusted code never sees credentials.** `ci.yaml` (the only workflow pull requests reach) has no `from_secret`, no
  registry login, no cache and no privileged step; `release.yaml` runs for tags only. Secrets are used by
  `release-forgejo` (Forgejo token) and `release-docker` (registry credentials) and nowhere else in it; the
  announcement credentials only by `post` in `announce.yaml` (`internal/repocheck`).
* **The Go security floor is 1.27.4 everywhere** (`golang:1.27.4-*` step images, the Dockerfile's compiler stage, the
  GoReleaser steps as above); `native-smoke` and `image-smoke` assert the built Go version.

## Forced rebuild: `rebuild.yaml`

Ported from the owner's phanpy-docker pipeline. It builds the image of a **published** release again, from the
release's own source, with freshly pulled base images and no build cache: it picks up security fixes of the base
images (Alpine packages) without a new release. A fix in Go or a Go module is a code change and needs a new release.

Start a **manual pipeline on `master`** with the variable `FORCE_REBUILD=true`, and optionally
`REBUILD_TAG=<release tag>` (default: the newest stable release of the Go line, `ci/release-tag.sh`; before the first
stable release, the newest release candidate). Nothing else starts it, and `ci.yaml` does not run for such a manual
run. `ci/prepare-rebuild.sh` (step `prepare-rebuild`):

* refuses without `FORCE_REBUILD` (also checked by the workflow's `when`), a PHP-era tag, a rebuild tag (`X.Y.Z-rN`), a
  tag that is not a valid image tag, and a release that **neither** registry has (that is published by its tag, not
  rebuilt); a registry that cannot be read fails the run (it is never taken for one without tags);
* numbers the rebuild with the next `-rN` that neither registry has for that release (read anonymously: both
  images are public);
* writes the image tags **`X.Y.Z-rN` and `X.Y.Z`**: the release tag moves to the rebuild (owner decision; whoever
  pins the old digest keeps it, and the previous image stays reachable by its digest);
* adds **`latest`** only when `latest` references the rebuilt release **in both registries** at that moment (the
  manifest digest of `latest` equals that of `X.Y.Z`, compared per registry): rebuilding the release that `latest`
  points to (including one rebuilt before) moves `latest` to the rebuild with it; rebuilding an older release never moves `latest` backwards; a
  registry without `latest`, or registries that disagree, leave `latest` untouched everywhere (the step log says
  which). A manifest that cannot be read fails the run;
* checks the release out.

`rebuild-docker` is `release-docker` with the cache off, the tags from `prepare-rebuild` (`tags_file`) and the build
arguments `VERSION` (the release tag, so `magnetico --version` still reports the release) and `COMMIT` from its env
file: the plugin loads `env_file` (`.rebuild.env`, written by `prepare-rebuild`) into its own environment at start-up
and `build_args_from_env: [VERSION, COMMIT]` forwards those two variables as build arguments. The plugin ignores a
missing env file, so `prepare-rebuild` failing to write it would build an unversioned image; the step fails instead of
continuing without it. Its repositories, platforms, labels, SBOM, provenance and logins are pinned equal to `release-docker` by
`internal/repocheck`. The Forgejo release and its archives are not touched. **Not yet verified on Woodpecker:**
whether `evaluate` sees a variable of a manual run (if it does not, the rebuild simply does not start: say so and the
gate moves into the step).

## Scheduled security check: `security.yaml`

Cheap (no build, no suite, no secret), started only by a cron job named **`security-check`** (repository settings, for
example weekly, on `master`; until the 0.8.0 merge, on the 0.8.0 branch, because a cron pipeline reads the workflow
files of its branch). It asks two questions even when nobody pushes:

* `govulncheck`: the same check as in `ci.yaml` (pinned by `internal/repocheck`): a reachable Go vulnerability needs a
  code or toolchain change and a new release;
* `image-scan`: Trivy (pinned by version and digest, the flags of the local scan above) against the **published**
  image of the current release (`ci/release-tag.sh`), both platforms: a fixable HIGH or CRITICAL finding fails the
  run. In a base-image package it is fixed by a forced rebuild, in Go or a Go module by a new release. Before the first
  Go-line release nothing is scanned.

## Release announcement: `announce.yaml`, stable tags only

Owner decision (#54). After `release.yaml` has published a **stable** release (`^[0-9]+[.][0-9]+[.][0-9]+$`: no
suffix, so release candidates are never announced), a status goes to a Fediverse account through the Mastodon API
(Mastodon, GoToSocial, or any server that implements it):

```
stable tag ─► ci.yaml ─► release.yaml ─► announce.yaml   (depends_on: [release])
                                           compose   alpine, no secret: release notes from the public Forgejo API ► status.json
                                           post      curl: POST <INSTANCE_BASE_URL>/api/v1/statuses
```

* **Only after a successful release.** A workflow waits until all its dependencies finished successfully; when
  `release` fails, `announce` does not run. Nothing depends on `announce`.
* **The status**: `magnetico-web <tag> released`, the release page (`$CI_REPO_URL/releases/tag/<tag>`), the release
  notes (GoReleaser's changelog, read by tag from `$CI_FORGE_URL/api/v1/repos/$CI_REPO/releases/tags/<tag>`, because
  workflows share no files; as plain text, without the commit hashes) and the hashtags
  `#magnetico #release #BitTorrent #DHT #golang #selfhosted #OpenSource #indexer`. Notes that do not fit are cut after
  a whole entry, followed by `... (the full notes are on the release page)`; notes that cannot be read are left out
  (the step log warns), the release page is always linked.
* **The length limit** is `ANNOUNCE_MAX_CHARS` in the `compose` step, **500** by default: Mastodon's default, and the
  smallest common one. GoToSocial allows 5000 by default; raise it to the instance's own limit for longer notes
  (`internal/repocheck` pins the value: change `TestAnnounceStatus` with it). It is counted so that no instance counts
  more: Mastodon counts a link as 23 characters and the punctuation after it apart, GoToSocial counts the text as
  written, so a link counts as the larger of 23 and its length. The instance refuses a status over its own limit.
* **The request.** `compose` writes the JSON body with jq (`status`, `visibility: public`, `language: en`; jq escapes
  the notes, nothing in them is expanded) to the workspace; `post` sends it. Both images are pinned (`alpine:3.24.4`;
  `curlimages/curl:8.23.0`, which receives the token, by version and digest), and the workflow skips the clone: no
  repository code runs.
* **The token cannot leak** (pinned by `internal/repocheck`, which also runs `post` with a recording fake curl):
  * only `post` receives the secrets (`environment`, `from_secret`), and it installs nothing: its image ships curl
    and a shell;
  * the token never reaches a command line (`ps`, `/proc/<pid>/cmdline`) or curl's environment: the shell copies it,
    unsets the variable, and its `printf` builtin hands `Authorization: Bearer <token>` to curl on stdin (`-H @-`);
  * it goes only to the configured instance, over https: `INSTANCE_BASE_URL` must be `https://host[:port]` with an
    optional trailing slash (no user, path, query or fragment; checked before curl runs), the endpoint is
    `<base>/api/v1/statuses`, curl runs with `--proto =https`, follows no redirect (no `-L`) and reads no curlrc (`-q`);
    a token with characters outside a bearer token's alphabet (a newline that would add a header) is refused;
  * nothing traces or prints it: no `set -x`, no `-v`/`--trace`, clustered (`-sSv`) or not; the log shows only the HTTP
    code, never the token or the header;
  * the instance's response body is never printed or kept, on success or failure (`-o /dev/null`): an answer to an
    authenticated request may echo the request or its credentials, so only the status code reaches the log. To see
    why an instance refused a status, repeat the request by hand. When curl cannot resolve or reach the instance, the
    log shows curl's error instead, which names the instance's host. Woodpecker's masking of secret values in the log
    is a second line of defence only.
* **No double post on a rerun.** The request carries `Idempotency-Key: magnetico-web-<tag>`: Mastodon keeps such keys
  for up to an hour, so a rerun within the hour does not post twice (a later rerun does). GoToSocial does not
  document the header; there it changes nothing.
* **It never fails a release.** The release is already published when `announce` runs. `post` has
  `failure: ignore`: a failed post (instance unreachable, token revoked, a refused setting, any answer other than
  2xx) is shown as failed but the pipeline stays green, and it is not retried: post by hand. `compose` fails only when
  it cannot install `curl` and `jq`, or when `ANNOUNCE_MAX_CHARS` is not a number or cannot hold even the release and
  its link; then `post` does not run and the `announce` workflow is red, the release untouched. Post by hand then too:
  never restart that pipeline, because Woodpecker restarts all its workflows, `release.yaml` included (see *Recovery
  after a partial publication*).
* **The two secrets below must exist before a stable tag is pushed**, available to the `tag` event and without an image
  filter. Woodpecker resolves every `from_secret` when it creates a pipeline: a missing or unavailable secret is a
  blocking error, and the server then creates none of the tag pipeline's workflows, `ci` and `release` included
  (checked against Woodpecker v3.20.1's pipeline builder). A release candidate is not affected: `announce` does not
  match it. To keep announcements off, set `INSTANCE_BASE_URL` to `off` (and `INSTANCE_TOKEN` to any value): `post`
  refuses it before curl runs and is ignored as above.

## Recovery after a partial publication

`release-forgejo` and `release-docker` are independent, so one can succeed while the other fails. A pipeline re-run
**rebuilds** both. To recover, either delete the incomplete artifacts deliberately (the image tag in both registries,
and the Forgejo release for that tag, which GoReleaser will not replace; its behaviour on an existing release is
**not verified** here) and re-run, or cut the next tag (`0.8.0-rc2`): a tag is cheap, an overwritten image is not.
The plugin pushes tags without a check, so never re-run a release for a tag whose image was already used. The only
deliberate way to move a published release tag is the forced rebuild (`rebuild.yaml`), which also keeps the rebuilt
image under its own `-rN` tag.

## Operator configuration (not in the repository)

**Woodpecker server**

* `WOODPECKER_PLUGINS_PRIVILEGED` must include `woodpeckerci/plugin-docker-buildx:6` (the plugin needs a Docker daemon of
  its own). The step does not ask for privilege itself. Without the server setting the plugin step fails, and a local
  `woodpecker-cli lint` reports exactly that finding unless it is given `--plugins-privileged woodpeckerci/plugin-docker-buildx`.
* Keep the repository's *"require approval for pull requests from forks"* (or *all* pull requests) setting on, because
  `ci.yaml` runs pull-request code.
* Agents need outbound access to: the forge, Docker Hub and GHCR, `proxy.golang.org` and `sum.golang.org` (module
  downloads, the Go toolchain download of the GoReleaser step, `govulncheck`), the Alpine mirrors used by the base images,
  and the Fediverse instance of `INSTANCE_BASE_URL` (`announce.yaml`).

**Woodpecker secrets** (repository secrets; none may be available to `pull_request` or `push`):

| Secret | Events | Used by | Content / permission |
|---|---|---|---|
| `DOCKER_LOGIN`, `DOCKER_TOKEN` | `tag`, `manual` | `release-docker`, `rebuild-docker` | Docker Hub user and an access token with **read & write** on `skobkin/magnetico-web` only |
| `GHCR_LOGIN`, `GHCR_TOKEN` | `tag`, `manual` | `release-docker`, `rebuild-docker` | GitHub user and a token with `write:packages` for `ghcr.io/skobkin/magnetico-web`; link the package to the `skobkin/magnetico-web` repository (the image's `org.opencontainers.image.source` label already points there) |
| `GITEA_TOKEN` | `tag` | `release-forgejo` | a Forgejo token that may create and edit releases and upload assets in `skobkin/magnetico-web` (`write:repository`) |
| `INSTANCE_BASE_URL`, `INSTANCE_TOKEN` | `tag` | `post` (`announce.yaml`) | created by the owner **before the first stable tag** (`off` in `INSTANCE_BASE_URL` keeps announcements off): the base URL of the Fediverse instance, `https://host[:port]` only (e.g. `https://gts.skobk.in`), and an access token of the announcing account with the scope `write:statuses` only. Both reach the `post` step only (curl, token on stdin). Stable tags only. A missing secret, or one not available to `tag` or limited to images, stops the whole stable-tag pipeline (no workflow is created, the release included); a wrong value fails the post, never the release |

The registry credentials are available to `manual` for the forced rebuild. `ci.yaml` references no secret
(`internal/repocheck`), so a manual verification run still has none; anyone who can start a manual pipeline can
rebuild, the same people who can push a release tag.

**Cron job.** For the scheduled security check, create a cron job named `security-check` (for example `@weekly`).

**Registries.** Create `skobkin/magnetico-web` on Docker Hub (public) and let the first push create the GHCR package
(then set it public and link it to the repository).

## First release

Push the first release-candidate tag (`0.8.0-rc1`) and watch the pipeline: `ci` first, then `release-forgejo` and
`release-docker`. Check `docker buildx imagetools inspect docker.io/skobkin/magnetico-web:0.8.0-rc1` (and the same on
GHCR: both should show two platforms and the attestations), the Forgejo release page (a **prerelease** with both
archives, `checksums.txt` and the changelog), and run `ci/image-smoke.sh --platform linux/amd64` against the pushed image.

## Native artifacts

`goreleaser release --clean` produces `magnetico-web_<version>_linux_{amd64,arm64}.tar.gz` and `checksums.txt` (SHA-256),
attached to the Forgejo release; each archive holds the `magnetico` executable, `COPYING`, `README.md`, `UPGRADE.md` and
the licence files of the vendored front-end libraries under `licenses/` (the Swagger UI files and `uplot-LICENSE`; the
image carries the same under `/usr/share/licenses/magnetico/`). A missing licence file fails `ci/native-smoke.sh`,
`ci/image-smoke.sh` and `internal/repocheck`. The executables are static (`CGO_ENABLED=0`), built with `-trimpath` and
no build tags, with the version, commit, Go version and platform printed by `magnetico --version` (the same linker
values as the image). **Only Linux amd64 and arm64** are built: the crawler's queue lock has Unix and "other"
implementations, and no behaviour of the UDP crawler, queue locking or the cgroup-based tests has been demonstrated on
any other platform. The licences of the Go module dependencies are not bundled; generating a notice file for them is
an open owner decision.

## Known limitations

* No pipeline has run on Woodpecker; the first real run is the owner's `0.8.0-rc1` tag.
* The container image is not built or run by any workflow before a tag (see above): its smoke test and scan are local.
* The amd64 image is executed by the smoke test; arm64 is built and scanned, **not executed**.
* The skip census allow-list contains two known gaps of the external-PostgreSQL mode (see `testing.md`).
* `-p 3` is a workaround for timing-sensitive tests (issue #53), not a fix.
