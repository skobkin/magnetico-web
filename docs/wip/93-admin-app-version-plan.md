# Task 93 · Application version in the administrator overview

## Plan

Add an **Application version** row at the top of **Admin → Overview → Status**. Read `buildinfo.Info().Version` in the HTML view model and render it as escaped text. This shows the version used by `magnetico --version`, including `dev` for an unstamped build. The version is available whenever the overview renders, including when statistics are stale or unavailable. [Issue #93](https://git.skobk.in/skobkin/magnetico-web/issues/93)

Use the existing administrator-only HTML route. The change needs no additional database reads or API fields. Document the row in the operator statistics guide.

## Verification

The focused route and rendering tests passed with the default build. The rendering test also passed with a linker-stamped version. The build metadata package tests passed.

```sh
GOCACHE=/tmp/magnetico-web-issue93-gocache go test -count=1 \
  -run '^(TestAdminRoutesAreGetOnlyAndInTheAdminClasses|TestOverviewShowsTheAgreedCrawlerRateAndAuthenticationFigures)$' \
  ./internal/web/admin
GOCACHE=/tmp/magnetico-web-issue93-gocache go test -count=1 -ldflags \
  '-X github.com/skobkin/magnetico-web/internal/buildinfo.Version=0.9.0-rc.93' \
  -run '^TestOverviewShowsTheAgreedCrawlerRateAndAuthenticationFigures$' ./internal/web/admin
GOCACHE=/tmp/magnetico-web-issue93-gocache go test -count=1 ./internal/buildinfo
```

The administrator access and missing-statistics-schema end-to-end tests passed against disposable PostgreSQL 17.

```sh
TMPDIR=/home/herdr/tmp GOCACHE=/home/herdr/tmp/magnetico-web-issue93-gocache \
  MAGNETICO_TEST_POSTGRES_DSN= MAGNETICO_TEST_REQUIRE_POSTGRES=1 \
  go test -count=1 -run '^(TestAdminRoutesRequireAdminOnEveryRoute|TestWebStartsWithoutTheStatsSchemaAndSaysSo)$' \
  -v ./internal/e2e/cli
```
