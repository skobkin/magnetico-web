//go:build rc2gen

package webschema

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/skobkin/magnetico-web/internal/pgtest"
	"github.com/skobkin/magnetico-web/internal/schemamig/schemacatalog"
	"github.com/skobkin/magnetico-web/persistence"
)

// TestGenerateRC2Baseline is the one-off generator of the frozen
// magnetico_web baseline (plan §4), run once on a tree whose schema code is
// identical to 0.8.0-rc2 (e73dfb3f). The tracker seed is expanded into literal
// inserts (a fresh schema's trackers table is empty and unmarked, so Init's
// seed step would insert exactly these rows). Never run it again.
func TestGenerateRC2Baseline(t *testing.T) {
	urls, err := seedList()
	if err != nil {
		t.Fatal(err)
	}
	stmts := append(append([]string{}, ddl...),
		fmt.Sprintf(`INSERT INTO magnetico_web.web_version (version) VALUES (%d)`, Version))
	for i, u := range urls {
		stmts = append(stmts, fmt.Sprintf(`INSERT INTO magnetico_web.trackers (url, position) VALUES (%s, %d)`, pgtest.QuoteLiteral(u), i+1))
	}
	marker, _ := json.Marshal(map[string]any{
		"version": 1, "source": "master:config/public_trackers.json", "sha256": SeedSHA256, "count": len(urls),
	})
	stmts = append(stmts, fmt.Sprintf(`INSERT INTO magnetico_web.settings (key, value) VALUES (%s, %s::jsonb)`,
		pgtest.QuoteLiteral(seedMarkerKey), pgtest.QuoteLiteral(string(marker))))
	ctx := context.Background()
	dsn := pgtest.IntegrationCluster(t).TestDatabase(t)
	if err := persistence.InitSchema(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	if _, err := Init(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx)
	digest, err := schemacatalog.Generate(ctx, conn, "migrations", "magnetico_web",
		"0.8.0-rc2 baseline of the magnetico_web schema", stmts)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("RC2 DDL digest magnetico_web %s", digest)
}
