package postimport

import (
	"context"
	"testing"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/dataretention"
	"github.com/stretchr/testify/require"
)

func TestAdaptiveRefreshOnlyChangesSelectedDefaultBudgets(t *testing.T) {
	s := NewService(nil, nil)
	s.policies["instagram"] = Policy{ReadRequestsPerDay: 7, PageSize: 15}
	s.policies["threads"] = Policy{ReadRequestsPerDay: 0}
	require.Equal(t, 10, s.policy("youtube").ReadRequestsPerDay)
	s.SetAdaptiveRefresh(true)
	for provider, budget := range map[string]int{
		"youtube": 192, "linkedin": 64, "tiktok": 64, "instagram": 7, "threads": 0, "bluesky": 10, "x": 0,
	} {
		require.Equal(t, budget, s.policy(provider).ReadRequestsPerDay, provider)
	}
	require.Equal(t, 15, s.policy("instagram").PageSize)
	s.SetAdaptiveRefresh(false)
	require.Equal(t, 10, s.policy("youtube").ReadRequestsPerDay)
	require.Equal(t, 7, s.policy("instagram").ReadRequestsPerDay)
}

func TestAdaptiveDiscoveryAdvancesOnlyHealthyEnabledImports(t *testing.T) {
	ctx := t.Context()
	db := newPostImportTestDB(t)
	account := seedPostImportAccount(t, db, "threads", "profile", "")
	start := time.Date(2026, 11, 5, 2, 0, 0, 0, time.UTC)
	now := start
	s := NewService(db, &stubTokenSource{token: "token"})
	s.now = func() time.Time { return now }
	var calls int
	s.SetProvider("threads", &nativeReaderFixture{read: func(context.Context, platform.NativePostRequest) (platform.NativePostPage, error) {
		calls++
		if calls == 3 {
			return platform.NativePostPage{}, platform.NewNativePostError(platform.NativePostRateLimited, "limit", 4*time.Hour)
		}
		return platform.NativePostPage{Coverage: platform.NativePostComplete}, nil
	}})
	_, err := s.Enable(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	sync := func() {
		t.Helper()
		require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
		_, err := db.NewUpdate().Model((*models.Job)(nil)).Set("status = 'completed'").Where("type = ?", JobTypeSync).Exec(ctx)
		require.NoError(t, err)
	}
	due := func(want int) {
		t.Helper()
		count, err := s.EnqueueDue(ctx)
		require.NoError(t, err)
		require.Equal(t, want, count)
	}
	sync()
	require.True(t, start.Add(24*time.Hour).Equal(loadImportState(t, db, account.ID).NextEligibleAt))
	now = start.Add(29 * time.Minute)
	s.SetAdaptiveRefresh(true)
	due(0)
	now = start.Add(30 * time.Minute)
	due(1)
	due(0)
	sync()
	require.Equal(t, 2, calls)
	require.True(t, start.Add(time.Hour).Equal(loadImportState(t, db, account.ID).NextEligibleAt))
	now = start.Add(time.Hour)
	due(1)
	sync()
	now = now.Add(31 * time.Minute)
	due(0)
	sync()
	state := loadImportState(t, db, account.ID)
	require.Equal(t, "rate_limited", state.Status)
	require.True(t, start.Add(5*time.Hour).Equal(state.NextEligibleAt))
	require.Equal(t, 3, calls)
	require.NoError(t, s.Disable(ctx, account.WorkspaceID, account.ID))
	now = start.Add(6 * time.Hour)
	due(0)
	sync()
	require.Equal(t, 3, calls)
}

func TestAdaptiveDiscoveryHonorsAnalyticsLimitAndExplicitBudget(t *testing.T) {
	ctx := t.Context()
	db := newPostImportTestDB(t)
	account := seedPostImportAccount(t, db, "linkedin", "owner", "")
	now := time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)
	tokens := &stubTokenSource{token: "token"}
	s := NewService(db, tokens)
	s.SetAdaptiveRefresh(true)
	s.now = func() time.Time { return now }
	s.policies["linkedin"] = Policy{ReadRequestsPerDay: 1, PageSize: 10}
	var cursors []string
	s.SetProvider("linkedin", &nativeReaderFixture{read: func(_ context.Context, req platform.NativePostRequest) (platform.NativePostPage, error) {
		require.Equal(t, 10, req.PageSize)
		require.Equal(t, 1, loadImportState(t, db, account.ID).ReadBudgetUsed)
		cursors = append(cursors, req.Cursor)
		if req.Cursor == "" {
			return platform.NativePostPage{Coverage: platform.NativePostPartial, NextCursor: "10"}, nil
		}
		return platform.NativePostPage{Coverage: platform.NativePostComplete}, nil
	}})
	_, err := s.EnableHistory(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	_, err = db.NewInsert().Model(&models.AnalyticsSyncState{
		ID: "blocked", SubjectType: "account", SubjectID: account.ID, WorkspaceID: account.WorkspaceID,
		SocialAccountID: account.ID, Platform: account.Platform, Status: "rate_limited", NextSyncAt: now.Add(2 * time.Hour),
	}).Exec(ctx)
	require.NoError(t, err)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	require.Zero(t, tokens.calls.Load())
	_, err = db.NewUpdate().Model((*models.Job)(nil)).Set("status = 'completed'").Where("type = ?", JobTypeSync).Exec(ctx)
	require.NoError(t, err)
	queued, err := s.EnqueueDue(ctx)
	require.NoError(t, err)
	require.Zero(t, queued)
	now = now.Add(2 * time.Hour)
	queued, err = s.EnqueueDue(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, queued)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	state := loadImportState(t, db, account.ID)
	require.Equal(t, "cost_limited", state.Status)
	require.Equal(t, "10", state.Cursor)
	require.Equal(t, "running", state.HistoryPhase)
	now = now.Add(time.Hour)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	require.Equal(t, []string{""}, cursors)
	now = time.Date(2026, 11, 22, 0, 0, 0, 0, time.UTC)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	require.Equal(t, []string{"", "10"}, cursors)
	state = loadImportState(t, db, account.ID)
	require.Equal(t, "complete", state.HistoryPhase)
	require.Equal(t, "complete", state.Status)
}

type uploadReader struct{ *nativeReaderFixture }

func (uploadReader) NativePostReadCost(req platform.NativePostRequest) int {
	if req.Cursor != "" {
		return 2
	}
	return 3
}

func TestAdaptiveYouTubeChecksLatestWithoutLosingFullScanOrRenewingUnseenVideos(t *testing.T) {
	ctx := t.Context()
	db := newPostImportTestDB(t)
	account := seedPostImportAccount(t, db, "youtube", "channel", "")
	start := time.Date(2026, 11, 5, 2, 0, 0, 0, time.UTC)
	now := start
	s := NewService(db, &stubTokenSource{token: "token"})
	s.now = func() time.Time { return now }
	s.SetAdaptiveRefresh(true)
	s.maxPages = 1
	old := nativePostItem("known", "before", "2020-11-05T12:00:00Z")
	unseen := nativePostItem("gone", "not confirmed", "2020-11-04T12:00:00Z")
	fresh := nativePostItem("known", "corrected", "2020-11-06T12:00:00Z")
	fresh.Title, fresh.ExternalURL = "Renamed", "https://www.youtube.com/watch?v=known"
	var reads []platform.NativePostRequest
	s.SetProvider("youtube", uploadReader{&nativeReaderFixture{read: func(_ context.Context, req platform.NativePostRequest) (platform.NativePostPage, error) {
		reads = append(reads, req)
		switch len(reads) {
		case 1:
			return platform.NativePostPage{Coverage: platform.NativePostComplete, Items: []platform.NativePostItem{old, unseen}}, nil
		case 2, 3:
			return platform.NativePostPage{Coverage: platform.NativePostPartial, NextCursor: "tail", Items: []platform.NativePostItem{nativePostItem("new", "discovered", "2026-11-05T02:20:00Z")}}, nil
		default:
			return platform.NativePostPage{Coverage: platform.NativePostComplete, Revalidated: []platform.NativePostItem{fresh, nativePostItem("not-imported", "older", "2020-10-01T12:00:00Z")}}, nil
		}
	}}})
	_, err := s.EnableHistory(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	sync := func() {
		t.Helper()
		require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	}
	sync()
	now = start.Add(30 * time.Minute)
	sync()
	require.Len(t, reads, 2)
	require.Equal(t, 3, countImported(t, db, account.ID))
	state := loadImportState(t, db, account.ID)
	require.True(t, state.LastSuccessAt.Equal(start))
	require.Equal(t, 6, state.ReadBudgetUsed)

	now = start.Add(21 * 24 * time.Hour)
	sync()
	state = loadImportState(t, db, account.ID)
	require.Equal(t, "tail", state.Cursor)
	require.True(t, state.LastSuccessAt.Equal(start))
	now = now.Add(30 * time.Minute)
	sync()
	require.Len(t, reads, 4)
	require.Equal(t, "tail", reads[3].Cursor)
	require.Equal(t, 5, loadImportState(t, db, account.ID).ReadBudgetUsed)
	observed := now
	now = start.Add(dataretention.YouTubeCacheAge + time.Hour)
	posts, err := s.ListImported(ctx, account.WorkspaceID, account.ID, 20)
	require.NoError(t, err)
	require.Len(t, posts, 2)
	require.Equal(t, "new", posts[0].ProviderPostID)
	video := posts[1]
	require.Equal(t, "known", video.ProviderPostID)
	require.Equal(t, fresh.Title, video.Title)
	require.Equal(t, fresh.Text, video.Text)
	require.Equal(t, fresh.ExternalURL, video.ExternalURL)
	require.True(t, fresh.PublishedAt.Equal(video.PublishedAt))
	require.True(t, start.Equal(video.FirstSeenAt))
	require.True(t, observed.Equal(video.LastSeenAt))
}

func TestAdaptiveRenewalRollsBackOnDisable(t *testing.T) {
	ctx := t.Context()
	db := newPostImportTestDB(t)
	account := seedPostImportAccount(t, db, "youtube", "channel", "")
	start := time.Date(2026, 10, 1, 3, 0, 0, 0, time.UTC)
	now := start
	s := NewService(db, &stubTokenSource{token: "token"})
	s.now = func() time.Time { return now }
	s.SetAdaptiveRefresh(true)
	video := nativePostItem("existing", "initial", "2022-11-05T12:00:00Z")
	calls := 0
	s.SetProvider("youtube", &nativeReaderFixture{read: func(context.Context, platform.NativePostRequest) (platform.NativePostPage, error) {
		calls++
		if calls == 1 {
			return platform.NativePostPage{Coverage: platform.NativePostComplete, Items: []platform.NativePostItem{video}}, nil
		}
		require.NoError(t, s.Disable(ctx, account.WorkspaceID, account.ID))
		video.Text = "stale worker"
		return platform.NativePostPage{Coverage: platform.NativePostComplete, Revalidated: []platform.NativePostItem{video}}, nil
	}})
	_, err := s.EnableHistory(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	now = now.Add(21 * 24 * time.Hour)
	require.NoError(t, s.SyncAccount(ctx, account.WorkspaceID, account.ID))
	require.Equal(t, 2, calls)
	posts, err := s.ListImported(ctx, account.WorkspaceID, account.ID, 10)
	require.NoError(t, err)
	require.Len(t, posts, 1)
	require.True(t, start.Equal(posts[0].LastSeenAt))
	require.Equal(t, "initial", posts[0].Text)
	require.False(t, loadImportState(t, db, account.ID).Enabled)
}
