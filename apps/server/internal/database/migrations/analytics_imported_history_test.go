package migrations

import (
	"testing"
	"testing/fstest"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
)

func TestImportedAnalyticsHistoryUpgrade(t *testing.T) {
	testImportedAnalyticsHistory(t, newMigrationsTestDB(t))
}

func TestImportedAnalyticsHistoryUpgradePostgres(t *testing.T) {
	testImportedAnalyticsHistory(t, newPostgresMigrationTestDB(t))
}

func testImportedAnalyticsHistory(t *testing.T, db *bun.DB) {
	t.Helper()
	ctx := t.Context()
	before := fstest.MapFS{}
	chain, err := loadMigrations(db, migrationFiles)
	require.NoError(t, err)
	for _, m := range chain {
		if m.version >= 9008 {
			break
		}
		src, err := migrationFiles.ReadFile(m.name)
		require.NoError(t, err)
		before[m.name] = &fstest.MapFile{Data: src}
	}
	require.NoError(t, runMigrations(db, before))
	now := time.Date(2026, 12, 16, 12, 0, 0, 123456000, time.UTC)
	for _, record := range []any{
		&models.Workspace{ID: "w", Name: "History"},
		&models.SocialAccount{ID: "a", WorkspaceID: "w", Platform: "threads", AccountID: "channel", AccessTokenEnc: []byte("fixture")},
		&models.ImportedPost{ID: "p", WorkspaceID: "w", SocialAccountID: "a", Platform: "threads", ProviderPostID: "remote", PublishedAt: now.Add(-time.Hour), FirstSeenAt: now, LastSeenAt: now},
		&models.AnalyticsSyncState{ID: "imported_post:p", WorkspaceID: "w", SocialAccountID: "a", Platform: "threads", SubjectType: "imported_post", SubjectID: "p", Status: "ok", LastSuccessAt: now, MetricsJSON: `{"views":7}`},
	} {
		_, err := db.NewInsert().Model(record).Exec(ctx)
		require.NoError(t, err)
	}
	require.NoError(t, RunMigrations(db))
	require.NoError(t, RunMigrations(db))
	var saved string
	require.NoError(t, db.QueryRowContext(ctx, "SELECT metrics_json FROM analytics_sync_states WHERE id='imported_post:p' AND imported_period_expires_at IS NULL").Scan(&saved))
	require.JSONEq(t, `{"views":7}`, saved)
	count := func(want int) {
		t.Helper()
		n, err := db.NewSelect().Table("analytics_imported_history").Count(ctx)
		require.NoError(t, err)
		require.Equal(t, want, n)
	}
	count(0)
	const insert = `INSERT INTO analytics_imported_history(workspace_id,social_account_id,platform,imported_post_id,captured_at,visibility,visibility_metric) VALUES('w','a',?,'p',?,?,?)`
	_, err = db.ExecContext(ctx, insert, "threads", now, 0, "views")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, insert, "threads", now, 99, "views")
	require.Error(t, err, "duplicate instant")
	_, err = db.ExecContext(ctx, insert, "youtube", now.Add(time.Hour), 1, "views")
	require.Error(t, err, "provider identity must match both owners")
	_, err = db.ExecContext(ctx, insert, "threads", now.Add(time.Hour), nil, "views")
	require.Error(t, err, "a missing counter is distinct from zero")
	_, err = db.ExecContext(ctx, insert, "threads", now.Add(time.Hour), 1, "impressions")
	require.NoError(t, err)
	count(2)
	_, err = db.ExecContext(ctx, "DELETE FROM imported_posts WHERE id='p'")
	require.NoError(t, err)
	count(0)
	_, err = db.ExecContext(ctx, `INSERT INTO imported_posts(id,workspace_id,social_account_id,platform,provider_post_id,published_at,first_seen_at,last_seen_at) VALUES ('p','w','a','threads','remote',?,?,?)`, now, now, now)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, insert, "threads", now, 1, "views")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "UPDATE social_accounts SET is_active = ? WHERE id='a'", false)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "DELETE FROM social_accounts WHERE id='a'")
	require.NoError(t, err)
	count(0)
}
