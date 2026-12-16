package postimport

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/openpost/backend/internal/database/migrations"
	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/dataretention"
	"github.com/stretchr/testify/require"
)

func TestHistoryMigrationPreservesExistingOptInAndCheckpoint(t *testing.T) {
	ctx := t.Context()
	db := newPostImportTestDB(t)
	account := seedPostImportAccount(t, db, "instagram", "owner", "")
	now := time.Now().UTC().Truncate(time.Microsecond)
	prev := models.PostImportState{
		ID: "before", WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID,
		Platform: account.Platform, Enabled: true, Cursor: "previous-page", ImportWatermark: now,
		ReadBudgetStart: now, ReadBudgetUsed: 3, CreatedAt: now, UpdatedAt: now,
	}
	_, err := db.NewInsert().Model(&prev).Exec(ctx)
	require.NoError(t, err)
	// Recreate the previous schema in this test's private database.
	_, err = db.ExecContext(ctx, "ALTER TABLE post_import_states DROP COLUMN history_phase")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "DELETE FROM schema_migrations WHERE version = 9007")
	require.NoError(t, err)
	require.NoError(t, migrations.RunMigrations(db))
	require.NoError(t, migrations.RunMigrations(db))
	after := loadImportState(t, db, account.ID)
	require.Empty(t, after.HistoryPhase)
	require.True(t, after.Enabled)
	require.True(t, now.Equal(after.ImportWatermark))
	require.Equal(t, prev.Cursor, after.Cursor)
	require.Equal(t, prev.ReadBudgetUsed, after.ReadBudgetUsed)
}

func TestHistoryOptInImportsOnceThenReturnsToIncrementalReads(t *testing.T) {
	ctx := t.Context()
	db := newPostImportTestDB(t)
	account := seedPostImportAccount(t, db, "youtube", "channel", "")
	tokens := &stubTokenSource{token: "token"}
	s := NewService(db, tokens)
	start := time.Date(2026, 9, 15, 9, 0, 0, 0, time.UTC)
	now := start
	s.now = func() time.Time { return now }
	old := nativePostItem("old-video", "old post", "2018-08-01T12:00:00Z")
	own := nativePostItem("our-video", "OpenPost", "2020-03-01T12:00:00Z")
	_, err := db.NewInsert().Model(&models.Rendition{
		ID: "output", PublicationID: "publication", SocialAccountID: account.ID, Platform: account.Platform,
		Profile: "video", TargetKey: "target", Status: "published", ExternalID: own.ProviderPostID,
	}).Exec(ctx)
	require.NoError(t, err)
	var windows []time.Time
	s.SetProvider(account.Platform, &nativeReaderFixture{read: func(_ context.Context, req platform.NativePostRequest) (platform.NativePostPage, error) {
		windows = append(windows, req.PublishedAfter)
		return platform.NativePostPage{Coverage: platform.NativePostComplete, Items: []platform.NativePostItem{own, old, old, {ProviderPostID: "no-time"}}}, nil
	}})

	state, err := s.EnableHistory(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	require.Equal(t, historyRunning, state.HistoryPhase)
	require.True(t, state.ImportWatermark.Equal(start))
	require.Zero(t, tokens.calls.Load())
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	posts, err := s.ListImported(ctx, account.WorkspaceID, account.ID, 10)
	require.NoError(t, err)
	require.Len(t, posts, 1)
	require.Equal(t, old.ProviderPostID, posts[0].ProviderPostID)
	require.True(t, start.Equal(posts[0].LastSeenAt))
	for _, table := range []string{"publications", "workflow_runs", "analytics_rendition_snapshots"} {
		count, err := db.NewSelect().Table(table).Count(ctx)
		require.NoError(t, err)
		require.Zero(t, count, table)
	}
	state, err = s.EnableHistory(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	require.Equal(t, historyComplete, state.HistoryPhase)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	require.Len(t, windows, 1)
	require.True(t, windows[0].IsZero())
	now = start.Add(25 * time.Hour)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	require.Len(t, windows, 2)
	require.True(t, windows[1].Equal(start), "return to the original activation floor")
	now = start.Add(dataretention.YouTubeCacheAge)
	posts, err = s.ListImported(ctx, account.WorkspaceID, account.ID, 10)
	require.NoError(t, err)
	require.Empty(t, posts, "the age limit applies to last observation, even on an opted-in account")
}

func TestHistoryRequestFinishesOutstandingCursorAndRespectsBudget(t *testing.T) {
	ctx := t.Context()
	db := newPostImportTestDB(t)
	account := seedPostImportAccount(t, db, "instagram", "owner", "")
	s := NewService(db, &stubTokenSource{token: "token"})
	start := time.Date(2026, 10, 5, 8, 0, 0, 0, time.UTC)
	now := start
	s.now = func() time.Time { return now }
	s.maxPages = 1
	s.policies[account.Platform] = Policy{ReadRequestsPerDay: 2, PageSize: 10}
	var reads []platform.NativePostRequest
	s.SetProvider(account.Platform, &nativeReaderFixture{read: func(_ context.Context, req platform.NativePostRequest) (platform.NativePostPage, error) {
		reads = append(reads, req)
		if req.Cursor == "" {
			return platform.NativePostPage{NextCursor: "older", Coverage: platform.NativePostPartial}, nil
		}
		return platform.NativePostPage{Coverage: platform.NativePostComplete, Items: []platform.NativePostItem{
			nativePostItem("old-photo", "old", "2020-07-02T06:00:00Z"),
		}}, nil
	}})
	_, err := s.Enable(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	state, err := s.EnableHistory(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	require.Equal(t, historyQueued, state.HistoryPhase)
	require.Equal(t, "older", state.Cursor)
	require.Equal(t, 1, state.ReadBudgetUsed)
	require.True(t, state.CycleStartedAt.Equal(start))
	now = now.Add(25 * time.Hour)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	require.Equal(t, "older", reads[1].Cursor)
	require.True(t, reads[1].PublishedAfter.Equal(start))
	require.Zero(t, countImported(t, db, account.ID))
	require.Equal(t, historyRunning, loadImportState(t, db, account.ID).HistoryPhase)
	s.maxPages = 5
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	state, err = s.EnableHistory(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	require.Equal(t, historyRunning, state.HistoryPhase)
	require.Equal(t, string(platform.NativePostCostLimited), state.Status)
	require.Equal(t, 2, state.ReadBudgetUsed)
	require.Equal(t, "older", state.Cursor)
	require.True(t, state.NextEligibleAt.Equal(nextUTCDay(now)))
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	require.Len(t, reads, 3)
	require.True(t, reads[2].PublishedAfter.IsZero())
	now = nextUTCDay(now)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	require.Len(t, reads, 4)
	require.Equal(t, "older", reads[3].Cursor)
	require.True(t, reads[3].PublishedAfter.IsZero())
	require.Equal(t, 1, countImported(t, db, account.ID))
	require.Equal(t, historyComplete, loadImportState(t, db, account.ID).HistoryPhase)
}

func TestHistoryUpgradePreservesCooldownAndFencesEarlierRequests(t *testing.T) {
	ctx := t.Context()
	db := newPostImportTestDB(t)
	account := seedPostImportAccount(t, db, "instagram", "owner", "")
	s := NewService(db, &stubTokenSource{token: "token"})
	now := time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	reader := &nativeReaderFixture{read: func(context.Context, platform.NativePostRequest) (platform.NativePostPage, error) {
		return platform.NativePostPage{}, platform.NewNativePostError(platform.NativePostRateLimited, "limited", 2*time.Hour)
	}}
	s.SetProvider(account.Platform, reader)
	_, err := s.Enable(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	before := loadImportState(t, db, account.ID)
	after, err := s.EnableHistory(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	require.NotEqual(t, before.ID, after.ID)
	require.Equal(t, before.NextEligibleAt, after.NextEligibleAt)
	require.Equal(t, before.ReadBudgetUsed, after.ReadBudgetUsed)
	require.ErrorIs(t, s.saveState(ctx, &before), errImportChanged)
	now = now.Add(2 * time.Hour)
	reader.read = func(ctx context.Context, input platform.NativePostRequest) (platform.NativePostPage, error) {
		require.True(t, input.PublishedAfter.IsZero())
		require.NoError(t, s.Disable(ctx, account.WorkspaceID, account.ID))
		_, err := s.Enable(ctx, account.WorkspaceID, account.ID)
		require.NoError(t, err)
		return platform.NativePostPage{Items: []platform.NativePostItem{nativePostItem("retired", "retired", "2020-01-02T00:00:00Z")}}, nil
	}
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	restarted := loadImportState(t, db, account.ID)
	require.Empty(t, restarted.HistoryPhase)
	require.Equal(t, 2, restarted.ReadBudgetUsed)
	require.True(t, restarted.ImportWatermark.Equal(now))
	require.Zero(t, countImported(t, db, account.ID))
}

func TestHistoryStartsImmediatelyAfterHealthyFutureOnlyCycle(t *testing.T) {
	ctx := t.Context()
	db := newPostImportTestDB(t)
	account := seedPostImportAccount(t, db, "instagram", "owner", "")
	s := NewService(db, &stubTokenSource{token: "token"})
	start := time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)
	now := start
	s.now = func() time.Time { return now }
	reader := &nativeReaderFixture{pages: map[string]platform.NativePostPage{
		"": {Coverage: platform.NativePostComplete, Items: []platform.NativePostItem{nativePostItem("old", "before activation", "2020-01-02T00:00:00Z")}},
	}}
	s.SetProvider(account.Platform, reader)
	_, err := s.Enable(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	require.Zero(t, countImported(t, db, account.ID))
	now = start.Add(15 * time.Minute)
	after, err := s.EnableHistory(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	require.True(t, after.ImportWatermark.Equal(start))
	require.True(t, after.LastSuccessAt.Equal(start))
	require.Equal(t, 1, after.ReadBudgetUsed)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	require.Equal(t, 1, countImported(t, db, account.ID))
	require.Equal(t, historyComplete, loadImportState(t, db, account.ID).HistoryPhase)
}

func TestHistoryRequiresConfiguredAccountAndValidAuthorization(t *testing.T) {
	ctx := t.Context()
	db := newPostImportTestDB(t)
	tokens := &stubTokenSource{token: "token"}
	s := NewService(db, tokens)
	account := seedPostImportAccount(t, db, "tiktok", "owner", "")
	_, err := s.EnableHistory(ctx, account.WorkspaceID, account.ID)
	require.ErrorContains(t, err, "not configured")
	s.SetProvider(account.Platform, platform.NewTikTokAdapter("", "", ""))
	for _, workspaceID := range []string{"", "wrong-workspace"} {
		_, err := s.EnableHistory(ctx, workspaceID, account.ID)
		require.ErrorIs(t, err, ErrAccountNotFound)
	}
	grant := &models.OAuthGrant{ID: "grant-1", WorkspaceID: account.WorkspaceID, Provider: account.Platform, AccessTokenEnc: []byte("encrypted"), GrantedScopes: "video.publish"}
	_, err = db.NewInsert().Model(grant).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewUpdate().Model(&account).Set("oauth_grant_id = ?", grant.ID).Set("granted_scopes = ?", "video.list").WherePK().Exec(ctx)
	require.NoError(t, err)
	_, err = s.EnableHistory(ctx, account.WorkspaceID, account.ID)
	require.ErrorContains(t, err, "video.list")
	_, err = db.NewUpdate().Model(grant).Set("granted_scopes = ?", "video.list").WherePK().Exec(ctx)
	require.NoError(t, err)
	_, err = s.EnableHistory(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	_, err = db.NewUpdate().Model(grant).Set("revoked_at = ?", time.Now().UTC()).WherePK().Exec(ctx)
	require.NoError(t, err)
	_, err = s.CheckReadAccess(ctx, account.WorkspaceID, account.ID)
	require.Error(t, err)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	require.Equal(t, "grant_revoked", loadImportState(t, db, account.ID).FailureCode)
	require.Zero(t, tokens.calls.Load())
	x := seedPostImportAccount(t, db, "x", "owner", "")
	s.SetProvider("x", &nativeReaderFixture{})
	_, err = s.EnableHistory(ctx, x.WorkspaceID, x.ID)
	require.Error(t, err)
	_, err = s.Status(ctx, x.WorkspaceID, x.ID)
	require.ErrorIs(t, err, sql.ErrNoRows)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = s.EnableHistory(cancelled, account.WorkspaceID, account.ID)
	require.ErrorIs(t, err, context.Canceled)
}

func TestHistoryFinalPageAndSuccessCommitTogether(t *testing.T) {
	ctx := t.Context()
	db := newPostImportTestDB(t)
	account := seedPostImportAccount(t, db, "instagram", "owner", "")
	s := NewService(db, &stubTokenSource{token: "token"})
	s.maxPages = 1
	now := time.Date(2026, 12, 12, 4, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	s.SetProvider(account.Platform, &nativeReaderFixture{pages: map[string]platform.NativePostPage{
		"":     {NextCursor: "last", Coverage: platform.NativePostPartial},
		"last": {Coverage: platform.NativePostComplete, Items: []platform.NativePostItem{nativePostItem("last-post", "old", "2020-01-01T00:00:00Z")}},
	}})
	_, err := s.EnableHistory(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	_, err = db.ExecContext(ctx, `CREATE TRIGGER fail_history_close BEFORE UPDATE ON post_import_states
		WHEN NEW.history_phase = 'complete' BEGIN SELECT RAISE(ABORT, 'checkpoint failure'); END`)
	require.NoError(t, err)
	require.ErrorContains(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID), "checkpoint failure")
	failed := loadImportState(t, db, account.ID)
	require.Equal(t, "last", failed.Cursor)
	require.Equal(t, historyRunning, failed.HistoryPhase)
	require.True(t, failed.LastSuccessAt.IsZero())
	require.Equal(t, 2, failed.ReadBudgetUsed)
	require.Zero(t, countImported(t, db, account.ID))
	_, err = db.ExecContext(ctx, "DROP TRIGGER fail_history_close")
	require.NoError(t, err)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	finished := loadImportState(t, db, account.ID)
	require.Equal(t, historyComplete, finished.HistoryPhase)
	require.Empty(t, finished.Cursor)
	require.True(t, finished.LastSuccessAt.Equal(now))
	require.Equal(t, 1, finished.InitialItemsSeen)
	require.Equal(t, 1, countImported(t, db, account.ID))
}

func TestHistoryRespectsDisabledChoiceAndRetryAfter(t *testing.T) {
	ctx := t.Context()
	db := newPostImportTestDB(t)
	account := seedPostImportAccount(t, db, "instagram", "owner", "")
	tokens := &stubTokenSource{token: "token"}
	s := NewService(db, tokens)
	now := time.Date(2026, 10, 5, 9, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	s.SetProvider(account.Platform, &nativeReaderFixture{read: func(context.Context, platform.NativePostRequest) (platform.NativePostPage, error) {
		return platform.NativePostPage{}, platform.NewNativePostError(platform.NativePostRateLimited, "limited", 3*time.Hour)
	}})
	_, err := s.EnableHistory(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	retryAt := now.Add(3 * time.Hour)
	require.NoError(t, s.Disable(ctx, account.WorkspaceID, account.ID))
	_, err = s.EnableHistory(ctx, account.WorkspaceID, account.ID)
	require.ErrorIs(t, err, ErrImportsDisabled)
	stopped := loadImportState(t, db, account.ID)
	require.False(t, stopped.Enabled)
	require.Empty(t, stopped.HistoryPhase)
	require.True(t, stopped.NextEligibleAt.Equal(retryAt))
	now = now.Add(time.Minute)
	resumed, err := s.Enable(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	require.Empty(t, resumed.HistoryPhase)
	require.True(t, resumed.NextEligibleAt.Equal(retryAt))
	upgraded, err := s.EnableHistory(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	require.Equal(t, string(platform.NativePostRateLimited), upgraded.Status)
	require.True(t, upgraded.NextEligibleAt.Equal(retryAt))
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	require.EqualValues(t, 1, tokens.calls.Load())
	now = retryAt
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	require.EqualValues(t, 2, tokens.calls.Load())
}

func TestExpiredYouTubeHistoryNeverRestartsAtPageOne(t *testing.T) {
	for _, path := range []string{"sweep", "worker"} {
		t.Run(path, func(t *testing.T) {
			ctx := t.Context()
			db := newPostImportTestDB(t)
			account := seedPostImportAccount(t, db, "youtube", "channel", "")
			tokens := &stubTokenSource{token: "token"}
			s := NewService(db, tokens)
			now := time.Date(2026, 9, 15, 9, 0, 0, 0, time.UTC)
			s.now = func() time.Time { return now }
			s.maxPages = 1
			reader := &nativeReaderFixture{pages: map[string]platform.NativePostPage{
				"": {NextCursor: "expired", Coverage: platform.NativePostPartial},
			}}
			s.SetProvider(account.Platform, reader)
			started, err := s.EnableHistory(ctx, account.WorkspaceID, account.ID)
			require.NoError(t, err)
			require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
			now = now.Add(dataretention.YouTubeCacheAge)
			if path == "sweep" {
				require.NoError(t, dataretention.PurgeYouTube(ctx, db, now, account.WorkspaceID, ""))
			} else {
				require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
			}
			expired := loadImportState(t, db, account.ID)
			require.Equal(t, "expired", expired.HistoryPhase)
			require.Empty(t, expired.Cursor)
			require.NotEqual(t, started.ID, expired.ID)
			require.EqualValues(t, 1, tokens.calls.Load())
			reader.read = func(_ context.Context, req platform.NativePostRequest) (platform.NativePostPage, error) {
				require.True(t, req.PublishedAfter.Equal(started.ImportWatermark))
				require.Empty(t, req.Cursor)
				return platform.NativePostPage{Coverage: platform.NativePostComplete}, nil
			}
			require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
			require.EqualValues(t, 2, tokens.calls.Load())
		})
	}
}

func TestEmptyConfiguredProviderRegistryCannotFallBack(t *testing.T) {
	ctx := t.Context()
	db := newPostImportTestDB(t)
	account := seedPostImportAccount(t, db, "bluesky", "owner", "")
	s := NewService(db, &stubTokenSource{token: "token"})
	s.RequireConfiguredProviders()
	_, err := s.Enable(ctx, account.WorkspaceID, account.ID)
	require.ErrorContains(t, err, "not configured")
	s.SetProvider(account.Platform, &nativeReaderFixture{})
	s.RequireConfiguredProviders()
	_, err = s.Enable(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
}

type refreshDuringImport func()

func (refresh refreshDuringImport) GetValidAccessToken(context.Context, string) (string, error) {
	refresh()
	return "rotated", nil
}

type scopedImportReader struct{ *nativeReaderFixture }

func (scopedImportReader) NativePostSupport() platform.NativePostSupport {
	return platform.NativePostSupport{Supported: true, RequiredScopes: []string{"video.list"}}
}

func TestHistoryRechecksAuthorizationAfterRefreshAndBeforeEachPage(t *testing.T) {
	for _, test := range []struct {
		name, change, code string
		afterFirstPage     bool
	}{
		{"narrowed grant", "UPDATE oauth_grants SET granted_scopes = 'video.publish'", "grant_unavailable", false},
		{"revoked grant", "UPDATE oauth_grants SET revoked_at = CURRENT_TIMESTAMP", "grant_unavailable", false},
		{"invalid grant", "UPDATE oauth_grants SET validation_status = 'refresh_failed'", "grant_unavailable", false},
		{"new provider identity", "UPDATE social_accounts SET account_id = 'different'", "account_changed", false},
		{"disabled account", "UPDATE social_accounts SET is_active = FALSE", "", false},
		{"disabled import", "UPDATE post_import_states SET enabled = FALSE", "", false},
		{"narrowed during paging", "UPDATE oauth_grants SET granted_scopes = 'video.publish'", "grant_unavailable", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			db := newPostImportTestDB(t)
			account := seedPostImportAccount(t, db, "tiktok", "owner", "")
			grant := &models.OAuthGrant{ID: "grant", WorkspaceID: account.WorkspaceID, Provider: account.Platform, AccessTokenEnc: []byte("fixture"), GrantedScopes: "video.list video.publish"}
			_, err := db.NewInsert().Model(grant).Exec(ctx)
			require.NoError(t, err)
			// The legacy mirror stays authorized even if the canonical grant changes.
			_, err = db.NewUpdate().Model(&account).Set("oauth_grant_id = ?", grant.ID).Set("granted_scopes = ?", grant.GrantedScopes).WherePK().Exec(ctx)
			require.NoError(t, err)
			change := func() {
				_, err := db.ExecContext(ctx, test.change)
				require.NoError(t, err)
			}
			refreshed := false
			s := NewService(db, refreshDuringImport(func() {
				refreshed = true
				if !test.afterFirstPage {
					change()
				}
			}))
			reads := 0
			s.SetProvider(account.Platform, scopedImportReader{&nativeReaderFixture{read: func(context.Context, platform.NativePostRequest) (platform.NativePostPage, error) {
				reads++
				require.True(t, test.afterFirstPage && reads == 1, "must stop before a provider read under stale authorization")
				change()
				return platform.NativePostPage{NextCursor: "page-two"}, nil
			}}})
			_, err = s.EnableHistory(ctx, account.WorkspaceID, account.ID)
			require.NoError(t, err)
			require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
			require.True(t, refreshed)
			state := loadImportState(t, db, account.ID)
			require.Equal(t, test.code, state.FailureCode)
			require.Equal(t, reads, state.ReadBudgetUsed)
			if test.afterFirstPage {
				require.Equal(t, 1, reads)
				require.Equal(t, "page-two", state.Cursor)
			} else {
				require.Zero(t, reads)
			}
			require.Zero(t, countImported(t, db, account.ID))
		})
	}
}

func TestRecheckThreadsRepostsUsesExistingWorkerAndKeepsRecords(t *testing.T) {
	ctx := t.Context()
	db := newPostImportTestDB(t)
	account := seedPostImportAccount(t, db, "threads", "owner", "")
	s := NewService(db, &stubTokenSource{token: "token"})
	now := time.Date(2026, 10, 7, 5, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }
	image := nativePostItem("image", "", "2026-10-02T06:00:00Z")
	facade := nativePostItem("share", "", "2026-10-03T06:00:00Z")
	reader := &nativeReaderFixture{pages: map[string]platform.NativePostPage{
		"": {Items: []platform.NativePostItem{image, facade}, Coverage: platform.NativePostComplete},
	}}
	s.SetProvider(account.Platform, reader)
	recheck := func() (*models.PostImportState, error) {
		return s.RecheckThreadsReposts(ctx, account.WorkspaceID, account.ID)
	}
	_, err := recheck()
	require.Error(t, err, "cannot activate a new account")
	_, err = s.EnableHistory(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	before := loadImportState(t, db, account.ID)
	require.Equal(t, historyComplete, before.HistoryPhase)
	_, err = recheck()
	require.Error(t, err, "a pending import must finish first")
	_, err = db.ExecContext(ctx, "UPDATE jobs SET status = 'completed' WHERE type = ? AND dedupe_key = ?", JobTypeSync, account.ID)
	require.NoError(t, err)
	_, err = db.NewInsert().Model(&models.ImportedPost{
		ID: "other", WorkspaceID: account.WorkspaceID, SocialAccountID: "another-account", Platform: "threads",
		ProviderPostID: facade.ProviderPostID, PublishedAt: facade.PublishedAt,
		Origin: platform.ImportedPostOriginExternal, FirstSeenAt: now, LastSeenAt: now,
	}).Exec(ctx)
	require.NoError(t, err)
	now = now.Add(time.Minute)
	reader.pages = map[string]platform.NativePostPage{
		"":     {RepostIDs: []string{"share", "new-share"}, NextCursor: "more", Coverage: platform.NativePostPartial},
		"more": {Items: []platform.NativePostItem{image}, Coverage: platform.NativePostComplete},
	}
	state, err := recheck()
	require.NoError(t, err)
	require.NotEqual(t, before.ID, state.ID)
	require.Equal(t, historyRunning, state.HistoryPhase)
	require.Equal(t, before.ReadBudgetUsed, state.ReadBudgetUsed)
	require.True(t, before.ImportWatermark.Equal(state.ImportWatermark))
	_, err = recheck()
	require.Error(t, err)
	require.ErrorIs(t, s.commitPage(ctx, account, &before, reader.pages[""], now), errImportChanged)
	visible, err := s.ListImported(ctx, account.WorkspaceID, account.ID, 10)
	require.NoError(t, err)
	require.Len(t, visible, 2, "stale page must roll back reclassification")
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	after := loadImportState(t, db, account.ID)
	require.Equal(t, historyComplete, after.HistoryPhase)
	require.Equal(t, before.ReadBudgetUsed+2, after.ReadBudgetUsed)
	require.Equal(t, 2, countImported(t, db, account.ID))
	visible, cursor, err := s.ListImportedPage(ctx, account.WorkspaceID, account.ID, "", 1)
	require.NoError(t, err)
	require.Empty(t, cursor)
	require.Len(t, visible, 1)
	require.Equal(t, image.ProviderPostID, visible[0].ProviderPostID)
	other, err := s.ListImported(ctx, account.WorkspaceID, "another-account", 10)
	require.NoError(t, err)
	require.Len(t, other, 1)
	require.NoError(t, s.Disable(ctx, account.WorkspaceID, account.ID))
	_, err = recheck()
	require.ErrorIs(t, err, ErrImportsDisabled)
}
