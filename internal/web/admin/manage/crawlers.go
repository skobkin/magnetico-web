package manage

import (
	"context"

	"github.com/skobkin/magnetico-web/internal/crawlercred"
	"github.com/skobkin/magnetico-web/internal/web/admin/access"
)

// AddCrawler registers a crawler. The caller shows the token once.
func (m *Manager) AddCrawler(ctx context.Context, p access.Principal, name string) (c crawlercred.Created, err error) {
	// The target is the new id, which exists only after the change.
	err = m.actNew(ctx, p, "crawler.add", func() (string, error) {
		var e error
		c, e = m.cfg.Crawlers.Add(ctx, name)
		return c.ID, e
	})
	return c, err
}

// RotateCrawlerToken replaces the crawler's credential. The caller shows the
// new token once.
func (m *Manager) RotateCrawlerToken(ctx context.Context, p access.Principal, crawler string) (c crawlercred.Created, err error) {
	err = m.act(ctx, p, "crawler.token-rotate", crawler, func() (e error) {
		c, e = m.cfg.Crawlers.RotateTokenByID(ctx, crawler)
		return e
	})
	return c, err
}

// SetCrawlerEnabled disables or enables the crawler.
func (m *Manager) SetCrawlerEnabled(ctx context.Context, p access.Principal, crawler string, enabled bool) error {
	action := "crawler.disable"
	if enabled {
		action = "crawler.enable"
	}
	return m.act(ctx, p, action, crawler, func() error { return m.cfg.Crawlers.SetEnabledByID(ctx, crawler, enabled) })
}
