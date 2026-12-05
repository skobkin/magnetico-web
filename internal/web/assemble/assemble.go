// Package assemble wires the complete web service (routes, middleware,
// services, background tasks) from the resolved options and an open database
// backend. It is the command-assembly boundary of `magnetico web`: the command
// calls it, and so do the in-process tests, which therefore run the production
// wiring without any test-only export.
package assemble

import (
	"context"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/codec"
	"github.com/skobkin/magnetico-web/internal/crawlercred"
	webaccount "github.com/skobkin/magnetico-web/internal/web/account"
	"github.com/skobkin/magnetico-web/internal/web/accounts"
	webadmin "github.com/skobkin/magnetico-web/internal/web/admin"
	admindata "github.com/skobkin/magnetico-web/internal/web/admin/data"
	admindiag "github.com/skobkin/magnetico-web/internal/web/admin/diagnostics"
	adminmanage "github.com/skobkin/magnetico-web/internal/web/admin/manage"
	adminstats "github.com/skobkin/magnetico-web/internal/web/admin/stats"
	webapidocs "github.com/skobkin/magnetico-web/internal/web/apidocs"
	webapiv2 "github.com/skobkin/magnetico-web/internal/web/apiv2"
	webauth "github.com/skobkin/magnetico-web/internal/web/auth"
	webfeed "github.com/skobkin/magnetico-web/internal/web/feed"
	"github.com/skobkin/magnetico-web/internal/web/filecache"
	"github.com/skobkin/magnetico-web/internal/web/fileview"
	webmail "github.com/skobkin/magnetico-web/internal/web/mail"
	"github.com/skobkin/magnetico-web/internal/web/password"
	websearch "github.com/skobkin/magnetico-web/internal/web/search"
	webserver "github.com/skobkin/magnetico-web/internal/web/server"
	webtorrents "github.com/skobkin/magnetico-web/internal/web/torrents"
	"github.com/skobkin/magnetico-web/internal/web/trackercheck"
	webtrackers "github.com/skobkin/magnetico-web/internal/web/trackers"
	webdb "github.com/skobkin/magnetico-web/internal/web/webdb"
	"github.com/skobkin/magnetico-web/opflags"
	"github.com/skobkin/magnetico-web/persistence"
)

// searchOptions are the search settings of o. An options literal that names no
// walk budget keeps the Reader's default.
func searchOptions(o *opflags.WebOptions) []persistence.ReaderOption {
	switch {
	case o.SearchFallbackDisabled:
		return []persistence.ReaderOption{persistence.WithSearchWalkBudget(0)}
	case o.SearchWalkBudget > 0:
		return []persistence.ReaderOption{persistence.WithSearchWalkBudget(o.SearchWalkBudget)}
	}
	return nil
}

// ConnectHook is what each new connection of the database backend runs under
// the settings of o, or nil. Pass it to webdb.Open: without it the search
// fallback (#57) stays off.
func ConnectHook(o *opflags.WebOptions) func(context.Context, *pgx.Conn) error {
	if o.SearchFallbackDisabled {
		return nil
	}
	return persistence.CalibrateSearchWalk
}

// Sources are the live objects a diagnostic build may report on.
type Sources struct {
	FileCache *filecache.Cache
	Backend   *webdb.Backend
}

// Web builds the complete web service: every route the production binary
// serves, over backend and the resolved options. It is the single place the
// pieces are wired together; `magnetico web` and the in-process tests both call
// it, so tests exercise exactly the router that runs in production. On error the
// caller closes backend; Web itself never exits the process.
//
// diag, when not nil, receives the live objects a diagnostic build may report
// on (see Sources). Normal builds pass nil.
func Web(o *opflags.WebOptions, backend *webdb.Backend, logger *slog.Logger, diag func(Sources)) (*webserver.Server, error) {
	srv, err := webserver.New(webserver.Config{
		Listen:          o.Listen,
		PublicURL:       o.PublicBaseURL,
		TrustedProxies:  o.TrustedProxyPrefixes,
		RequestTimeout:  o.RequestTimeout,
		SearchTimeout:   o.SearchTimeout,
		ShutdownTimeout: o.ShutdownTimeout,
		SiteTitle:       o.SiteTitle,
		Logger:          logger,
	}, backend)
	if err != nil {
		return nil, err
	}
	// Authentication (W3): sessions, CSRF, login/logout, rate limits and the
	// purger. password.Default is prepared by a startup hook before the
	// listener opens.
	accountStore := accounts.New(backend.Pool())
	authSvc, err := webauth.Install(srv, webauth.Config{
		Store:    accountStore,
		Verifier: password.Default,
		Lifetimes: accounts.SessionLifetimes{
			Idle: o.SessionIdleTimeout, Absolute: o.SessionAbsoluteLifetime, Remember: o.SessionRememberLifetime,
		},
		DevMode:      o.DevMode,
		RecoveryLink: o.SMTPConfigured(),
		// The exact root is the lightweight search landing page: no torrent
		// query runs until the user searches or asks for the latest torrents.
		RootHandler: webtorrents.Landing(srv),
	})
	if err != nil {
		return nil, err
	}

	// Optional email (W6): a strict-TLS sender behind a bounded in-process queue
	// whose workers are server background tasks. Without SMTP the queue is nil
	// and every email-dependent control is unavailable.
	var mailQueue *webmail.Queue
	if o.SMTPConfigured() {
		sender, err := webmail.NewSender(webmail.Config{
			Host: o.SMTPHost, Port: o.SMTPPort, Security: o.SMTPSecurity,
			Username: o.SMTPUsername, Password: o.SMTPPassword, From: o.SMTPFrom,
		})
		if err != nil {
			return nil, err
		}
		mailQueue = webmail.NewQueue(sender, logger, webmail.Options{})
		srv.AddBackground(mailQueue.Run)
		srv.OnDrained(func(ctx context.Context) error {
			if n := mailQueue.Drain(ctx); n != 0 {
				return fmt.Errorf("mail queue abandoned %d jobs", n)
			}
			st := mailQueue.Stats()
			logger.Info("mail queue stopped", "sent", st.Sent, "failed", st.Failed, "expired", st.Expired, "rejected", st.Rejected)
			return nil
		})
	}
	if _, err := webaccount.Install(srv, webaccount.Config{
		Store: accountStore, Passwords: password.Default, Auth: authSvc, Mail: mailQueue,
		PublicBase: o.PublicBaseURL, InviteQuota: o.InviteQuota, RSSV1Disabled: o.RSSV1Disabled,
	}); err != nil {
		return nil, err
	}

	// Search, details and the file browser (W4). The file-index cache owns the
	// only request-detached work; it is stopped after requests drain and
	// before the database closes.
	reader := persistence.NewReader(backend.Pool(), codec.DefaultLimits(), searchOptions(o)...)
	searchSvc, err := websearch.New(reader, websearch.Config{Concurrency: o.SearchConcurrency})
	if err != nil {
		return nil, err
	}
	fileCache, err := filecache.New(reader, filecache.Config{Logger: logger})
	if err != nil {
		return nil, err
	}
	srv.OnDrained(func(ctx context.Context) error {
		err := fileCache.Close(ctx)
		st := fileCache.Stats()
		logger.Info("file index cache stopped", "hits", st.Hits, "misses", st.Misses, "coalesced", st.Coalesced,
			"builds", st.Builds, "build_errors", st.BuildErrors, "abandoned", st.Abandoned, "evictions", st.Evictions, "expired", st.Expired,
			"replaced", st.Replaced, "oversize", st.Oversize, "retries", st.Retries, "entries", st.Entries, "bytes", st.Bytes)
		return err
	})
	if diag != nil {
		diag(Sources{FileCache: fileCache, Backend: backend})
	}
	viewSvc, err := fileview.New(fileCache, reader, fileview.Config{Logger: logger})
	if err != nil {
		return nil, err
	}
	// Public tracker list (W7): loaded before the listener opens (startup fails
	// when it cannot be read), refreshed in the background, shared by the
	// pages, the API, the feeds and the public /magnet short link.
	trackerCache := webtrackers.New(webtrackers.NewReader(backend.Pool()), o.TrackerCacheTTL, logger)
	srv.OnStartup(trackerCache.Load)
	srv.AddBackground(trackerCache.Run)
	webtrackers.Install(srv, trackerCache)
	// Tracker availability check (#74): optional (on by default), scheduled in
	// the background and never during startup; the results are shown on the
	// administrator trackers page.
	// An administrator can also ask for a check (#94); turning the check off
	// means this service does not reach trackers at all.
	var manualChecks adminmanage.Checker // stays a nil interface when off
	if o.TrackerCheckOn {
		srv.AddBackground(trackercheck.NewJob(backend.Pool(), o.TrackerCheckInterval, logger).Run)
		manual := trackercheck.NewManual(backend.Pool(), logger)
		srv.AddBackground(manual.Run)
		manualChecks = manual
	}

	if _, err := webtorrents.Install(srv, webtorrents.Deps{
		Search: searchSvc, Details: reader, View: viewSvc, Trackers: trackerCache, PublicBase: o.PublicBaseURL,
	}); err != nil {
		return nil, err
	}

	// RSS feeds (W7): the deprecated v1 compatibility feed (unless
	// MAGNETICO_WEB_RSS_V1_ENABLED=false) and the v2 feed, each with its own
	// fixed credential policy, over RSS tokens only.
	if _, err := webfeed.Install(srv, webfeed.Config{
		Auth: accountStore, Rows: reader, Trackers: trackerCache, PublicBase: o.PublicBaseURL,
		DisableV1: o.RSSV1Disabled,
	}); err != nil {
		return nil, err
	}

	// Public REST API v2 (W7): bearer API tokens only, over the same search,
	// details and file-view services as the pages.
	if _, err := webapiv2.Install(srv, webapiv2.Config{
		Auth: accountStore, Search: searchSvc, Details: reader, View: viewSvc, Trackers: trackerCache,
	}); err != nil {
		return nil, err
	}

	// Administrator section: the ingestion statistics dashboard, listings and
	// management (#94). The ingest and statistics schemas are optional: the web
	// service starts without them and the pages say what is missing. The overview
	// also runs the diagnostics of the instance (#100).
	webadmin.Install(srv, adminstats.NewService(backend.Pool()), admindata.New(backend.Pool()),
		webadmin.TrackerCheck{Enabled: o.TrackerCheckOn, Interval: o.TrackerCheckInterval},
		admindiag.New(admindiag.SMTPUnconfigured(o.SMTPConfigured())),
		webadmin.Actions{
			Manager: adminmanage.New(adminmanage.Config{
				Accounts: accountStore, Crawlers: crawlercred.New(backend.Pool()), Logger: logger,
				Trackers: webtrackers.NewEditor(backend.Pool()), TrackersChanged: trackerCache.Invalidate, Checks: manualChecks,
			}),
			PublicBase: o.PublicBaseURL,
		})

	// Public API documentation (W7): landing page, the vendored interactive
	// renderer and the embedded OpenAPI documents.
	webapidocs.Install(srv)
	return srv, nil
}
