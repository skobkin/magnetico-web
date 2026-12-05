package data

import (
	"context"

	"github.com/skobkin/magnetico-web/internal/web/admin/access"
)

// The column privileges each change of the crawler registry needs
// (docs/web-deployment.md §4).
var (
	crawlerAddColumns    = []string{"crawler_id", "name", "token_hash"}
	crawlerChangeColumns = []string{"token_hash", "token_rotated_at", "enabled", "disabled_at"}
)

// CrawlerWrites reports whether the database role may register crawlers and
// whether it may change them. It reads privileges only; call it when the
// registry exists and can be read.
func (s *Store) CrawlerWrites(ctx context.Context, p access.Principal) (add, change bool, err error) {
	if err := p.Check(); err != nil {
		return false, false, err
	}
	all := func(privilege string, columns []string) (bool, error) {
		for _, c := range columns {
			var ok bool
			if err := s.db.QueryRow(ctx, `SELECT has_column_privilege(current_user, 'magnetico_ingest.crawlers', $1, $2)`, c, privilege).Scan(&ok); err != nil || !ok {
				return false, err
			}
		}
		return true, nil
	}
	if add, err = all("INSERT", crawlerAddColumns); err != nil {
		return false, false, err
	}
	change, err = all("UPDATE", crawlerChangeColumns)
	return add, change, err
}

// TrackerWrites reports whether the database role may change the public
// tracker list.
func (s *Store) TrackerWrites(ctx context.Context, p access.Principal) (bool, error) {
	if err := p.Check(); err != nil {
		return false, err
	}
	var ok bool
	err := s.db.QueryRow(ctx, `SELECT has_table_privilege(current_user, 'magnetico_web.trackers', 'INSERT')
       AND has_table_privilege(current_user, 'magnetico_web.trackers', 'UPDATE')
       AND has_table_privilege(current_user, 'magnetico_web.trackers', 'DELETE')`).Scan(&ok)
	return ok, err
}
