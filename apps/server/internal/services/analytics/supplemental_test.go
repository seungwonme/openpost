package analytics

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/dataretention"
	"github.com/stretchr/testify/require"
)

func supplementalFixture(t *testing.T, provider string) (*Service, models.SocialAccount, *importedSync) {
	t.Helper()
	s, imports, _, account, _ := reportFixture(t, provider)
	account.OAuthGrantID = "grant"
	_, err := s.db.NewInsert().Model(&models.OAuthGrant{
		ID: account.OAuthGrantID, WorkspaceID: account.WorkspaceID, Provider: account.Platform,
		GrantedScopes: account.GrantedScopes, ValidationStatus: "valid", AccessTokenEnc: []byte("fixture"),
	}).Exec(t.Context())
	require.NoError(t, err)
	_, err = s.db.NewUpdate().Model(&account).Column("oauth_grant_id").WherePK().Exec(t.Context())
	require.NoError(t, err)
	s.SetImportedRefresh(imports)
	s.SetSupplementalReports(true, true)
	return s, account, &importedSync{WorkspaceID: account.WorkspaceID, AccountID: account.ID}
}

func supplementalResult(account models.SocialAccount, now time.Time, tables ...platform.BreakdownTable) ImportedReport {
	return ImportedReport{WorkspaceID: account.WorkspaceID, AccountID: account.ID, Platform: account.Platform,
		ObservedAt: now, Status: platform.AnalyticsStatusOK, Breakdowns: tables}
}

func TestSupplementalTrafficAndExpiry(t *testing.T) {
	ctx := t.Context()
	s, a, task := supplementalFixture(t, "youtube")
	now := s.now()
	s.now = func() time.Time { return now }
	calls := 0
	read := func(_ context.Context, req ImportedReportRequest) (ImportedReport, error) {
		calls++
		require.True(t, req.AccountInsights)
		require.Equal(t, "opt-in", req.requiredActivation)
		require.False(t, req.CreateReachJob)
		return supplementalResult(a, now, platform.BreakdownTable{
			Name: "insightTrafficSourceType", Period: "youtube_calendar_days", Start: "2026-08-02", End: "2026-08-31",
			Columns: []string{"insightTrafficSourceType", "views", "engagedViews", "estimatedMinutesWatched"},
			Rows:    [][]any{{"YT_SEARCH", json.Number("0"), nil, json.Number("4.2")}},
		}, platform.BreakdownTable{Name: "country", Rows: [][]any{{"excluded"}}}), nil
	}
	require.True(t, s.runSupplemental(ctx, a, task, supplementalTraffic, read))
	now = now.Add(11 * time.Hour)
	require.True(t, s.runSupplemental(ctx, a, task, supplementalTraffic, read))
	require.Equal(t, 1, calls)
	now = now.Add(time.Hour)
	require.True(t, s.runSupplemental(ctx, a, task, supplementalTraffic, read))
	require.Equal(t, 2, calls)
	var slot supplementalSlot
	require.NoError(t, s.db.NewSelect().Model(&slot).Scan(ctx))
	require.Equal(t, "ok", slot.Status)
	require.Contains(t, slot.TablesJSON, `"YT_SEARCH",0,null,4.2`)
	require.NotContains(t, slot.TablesJSON, "excluded")
	require.Equal(t, a.OAuthGrantID, slot.OAuthGrantID)
	for _, table := range []string{"analytics_sync_states", "analytics_account_snapshots", "analytics_rendition_snapshots", "publications"} {
		n, err := s.db.NewSelect().Table(table).Count(ctx)
		require.NoError(t, err)
		require.Zero(t, n)
	}
	require.NoError(t, dataretention.PurgeSupplemental(ctx, s.db, now, "other", a.ID))
	require.NoError(t, dataretention.PurgeSupplemental(ctx, s.db, now.Add(dataretention.YouTubeCacheAge-time.Second), "", ""))
	require.NoError(t, s.db.NewSelect().Model(&slot).Scan(ctx))
	require.NoError(t, dataretention.PurgeYouTube(ctx, s.db, now.Add(dataretention.YouTubeCacheAge), a.WorkspaceID, ""))
	n, err := s.db.NewSelect().Model(&slot).Count(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestSupplementalRetentionRotation(t *testing.T) {
	ctx := t.Context()
	s, a, task := supplementalFixture(t, "youtube")
	now := s.now()
	s.now = func() time.Time { return now }
	var seen []string
	read := func(ctx context.Context, req ImportedReportRequest) (ImportedReport, error) {
		require.True(t, req.Retention)
		require.Equal(t, "opt-in", req.requiredActivation)
		require.Equal(t, 1, req.Limit)
		posts, err := s.reportPage(ctx, req, a, now)
		require.NoError(t, err)
		post := posts[0]
		seen = append(seen, post.ID)
		table := platform.BreakdownTable{Name: "elapsedVideoTimeRatio", Period: "youtube_calendar_days", Start: "2026-08-30", End: "2026-09-01",
			Columns: []string{"elapsedVideoTimeRatio", "audienceWatchRatio", "relativeRetentionPerformance", "startedWatching", "stoppedWatching", "totalSegmentImpressions"},
			Rows:    [][]any{{json.Number("0.1"), json.Number("0.5"), nil, nil, nil, nil}}}
		if len(seen) == 2 {
			table.Rows = nil
		}
		report := supplementalResult(a, now, table)
		report.Posts = []ImportedPostMetrics{{PostID: post.ID, ProviderPostID: post.ProviderPostID, PublishedAt: post.PublishedAt, ObservedAt: now, Status: platform.AnalyticsStatusOK}}
		return report, nil
	}
	for _, id := range []string{"c", "b", "a", "c"} {
		require.True(t, s.runSupplemental(ctx, a, task, supplementalRetention, read))
		require.True(t, s.runSupplemental(ctx, a, task, supplementalRetention, read))
		var slot supplementalSlot
		require.NoError(t, s.db.NewSelect().Model(&slot).Scan(ctx))
		require.Equal(t, id, slot.ImportedPostID)
		if id == "b" {
			require.Equal(t, "[]", slot.TablesJSON)
		}
		now = now.Add(12 * time.Hour)
	}
	now = now.Add(6 * 24 * time.Hour)
	require.True(t, s.runSupplemental(ctx, a, task, supplementalRetention, read))
	require.Equal(t, []string{"c", "b", "a", "c"}, seen)
}

func TestSupplementalReachOptInAndDailyReports(t *testing.T) {
	ctx := t.Context()
	s, a, task := supplementalFixture(t, "youtube")
	now := s.now()
	s.now = func() time.Time { return now }
	calls := 0
	read := func(_ context.Context, req ImportedReportRequest) (ImportedReport, error) {
		calls++
		require.True(t, req.ThumbnailReach)
		require.Equal(t, "opt-in", req.requiredActivation)
		require.False(t, req.CreateReachJob || req.Retention || req.AccountInsights)
		table := platform.BreakdownTable{Name: "channel_reach_basic_a1", Period: "youtube_calendar_days",
			Columns: []string{"date", "channel_id", "video_id", "video_thumbnail_impressions", "video_thumbnail_impressions_ctr"}}
		if calls == 1 {
			table.Unavailable = "no_reach_report"
		} else {
			table.Start, table.End = "2026-08-31", "2026-08-31"
			table.Rows = [][]any{{table.Start, a.AccountID, "example", int64(0), nil}}
		}
		return supplementalResult(a, now, table), nil
	}
	s.SetSupplementalReports(true, false)
	require.True(t, s.runSupplemental(ctx, a, task, supplementalThumbnails, read))
	require.Zero(t, calls)
	s.SetSupplementalReports(true, true)
	require.True(t, s.runSupplemental(ctx, a, task, supplementalThumbnails, read))
	var slot supplementalSlot
	require.NoError(t, s.db.NewSelect().Model(&slot).Scan(ctx))
	require.True(t, slot.ObservedAt.IsZero())
	require.Equal(t, "[]", slot.TablesJSON)
	now = now.Add(23 * time.Hour)
	require.True(t, s.runSupplemental(ctx, a, task, supplementalThumbnails, read))
	require.Equal(t, 1, calls)
	now = now.Add(time.Hour)
	require.True(t, s.runSupplemental(ctx, a, task, supplementalThumbnails, read))
	require.Equal(t, 2, calls)
	require.NoError(t, s.db.NewSelect().Model(&slot).Scan(ctx))
	require.Contains(t, slot.TablesJSON, `"example",0,null`)
	require.NoError(t, dataretention.PurgeYouTube(ctx, s.db, now, a.WorkspaceID, a.ID))
	n, err := s.db.NewSelect().Model(&slot).Count(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestSupplementalAuthorizationAndIsolation(t *testing.T) {
	ctx := t.Context()
	s, a, task := supplementalFixture(t, "instagram")
	valid := platform.BreakdownTable{Name: "follower_demographics", Period: "this_month", Columns: []string{"country", "value"}, Rows: [][]any{{"KR", int64(3)}}}
	foreign := a
	foreign.WorkspaceID = "other"
	require.False(t, s.runSupplemental(ctx, foreign, task, supplementalDemographics, nil))
	s.SetSupplementalReports(false, true)
	require.False(t, s.runSupplemental(ctx, a, task, supplementalDemographics, nil))
	s.SetSupplementalReports(true, false)
	require.True(t, s.runSupplemental(ctx, a, task, supplementalDemographics, func(_ context.Context, req ImportedReportRequest) (ImportedReport, error) {
		require.True(t, req.AccountInsights)
		return supplementalResult(a, s.now(), valid, platform.BreakdownTable{Name: "reach", Rows: [][]any{{"hidden"}}}), nil
	}))
	var slot supplementalSlot
	require.NoError(t, s.db.NewSelect().Model(&slot).Scan(ctx))
	require.Contains(t, slot.TablesJSON, `"KR",3`)
	require.NotContains(t, slot.TablesJSON, "hidden")
	require.Equal(t, 24*time.Hour, slot.NextSyncAt.Sub(slot.LastAttemptedAt))
	valid.Rows = [][]any{{"https://malformed.example", int64(8)}}
	_, status := normalizeSupplemental(slot, reportCandidate{}, supplementalResult(a, s.now(), valid))
	require.Equal(t, "invalid", status)
	at := s.now().Add(24 * time.Hour)
	s.now = func() time.Time { return at }
	require.False(t, s.runSupplemental(ctx, a, task, supplementalDemographics, func(ctx context.Context, _ ImportedReportRequest) (ImportedReport, error) {
		_, err := s.db.NewUpdate().Model((*models.OAuthGrant)(nil)).Set("granted_scopes = ?", "read_posts").Where("id = ?", a.OAuthGrantID).Exec(ctx)
		require.NoError(t, err)
		return supplementalResult(a, s.now(), valid), nil
	}))
	require.NoError(t, dataretention.PurgeSupplemental(ctx, s.db, at, a.WorkspaceID, ""))
	n, err := s.db.NewSelect().Model(&slot).Count(ctx)
	require.NoError(t, err)
	require.Zero(t, n)
}

func TestSupplementalPreservesSharedReportRefusals(t *testing.T) {
	for _, status := range []string{"pending", "failed", "permission_required", "rate_limited", "unknown"} {
		t.Run(status, func(t *testing.T) {
			ctx := t.Context()
			s, a, task := supplementalFixture(t, "youtube")
			require.NoError(t, s.reserveReport(ctx, a, s.now().Add(-time.Hour)))
			_, err := s.db.NewUpdate().Model((*models.AnalyticsSyncState)(nil)).Set("status = ?", status).Where("subject_type = ?", importedReportSubject).Exec(ctx)
			require.NoError(t, err)
			require.False(t, s.runSupplemental(ctx, a, task, supplementalTraffic, nil))
			last, err := s.loadState(ctx, importedReportSubject, a.ID)
			require.NoError(t, err)
			require.Equal(t, status, last.Status)
			n, err := s.db.NewSelect().Model((*supplementalSlot)(nil)).Count(ctx)
			require.NoError(t, err)
			require.Zero(t, n)
		})
	}
}

func TestSupplementalAccountReadRequiresSameActivation(t *testing.T) {
	ctx := t.Context()
	s, account, _ := supplementalFixture(t, "youtube")
	req := ImportedReportRequest{WorkspaceID: account.WorkspaceID, AccountID: account.ID, Limit: 1, AccountInsights: true, requiredActivation: "opt-in"}
	require.NoError(t, s.checkReportAccount(ctx, s.importedRefresh, req, account))
	_, err := s.db.NewUpdate().Model((*models.PostImportState)(nil)).Set("enabled = FALSE").Where("id = ?", "opt-in").Exec(ctx)
	require.NoError(t, err)
	require.Error(t, s.checkReportAccount(ctx, s.importedRefresh, req, account))
	_, err = s.db.NewUpdate().Model((*models.PostImportState)(nil)).Set("enabled = TRUE, id = ?", "re-enabled").Where("id = ?", "opt-in").Exec(ctx)
	require.NoError(t, err)
	require.Error(t, s.checkReportAccount(ctx, s.importedRefresh, req, account))
	req.requiredActivation = ""
	require.NoError(t, s.checkReportAccount(ctx, nil, req, account), "explicit account reports remain independent of native imports")
}
