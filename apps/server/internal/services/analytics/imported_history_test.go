package analytics

import (
	"testing"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/dataretention"
	"github.com/stretchr/testify/require"
)

func importedObservations(t *testing.T, s *Service, id string) []importedObservation {
	t.Helper()
	var history []importedObservation
	require.NoError(t, s.db.NewSelect().Model(&history).Where("imported_post_id = ?", id).Order("captured_at ASC").Scan(t.Context()))
	return history
}

func TestImportedHistoryIncludesBaselineAndUnchangedRead(t *testing.T) {
	s, imports, _, account, req := reportFixture(t, "threads")
	now := s.now()
	start := now.Truncate(time.Microsecond)
	s.now = func() time.Time { return now }
	store := func(v int64) int {
		t.Helper()
		r := storedReportFixture(t, s, account, "a")
		row := &r.Posts[0]
		row.Metrics["views"] = v
		for _, name := range []string{"likes", "comments"} {
			row.Metrics[name] = 0
			row.MetricMetadata[name] = row.MetricMetadata["views"]
		}
		n, err := s.StoreImportedReport(t.Context(), imports, req.WorkspaceID, req.AccountID, r)
		require.NoError(t, err)
		return n
	}
	require.Equal(t, 1, store(0))
	// Simulate the last pre-upgrade success with no history yet.
	_, err := s.db.NewDelete().Model((*importedObservation)(nil)).Where("imported_post_id = ?", "a").Exec(t.Context())
	require.NoError(t, err)
	now = now.Add(30 * time.Minute)
	require.Equal(t, 1, store(25))
	require.Zero(t, store(29), "a duplicate instant cannot replace the observation")
	now = now.Add(30 * time.Minute)
	require.Equal(t, 1, store(25), "a fresh unchanged reading is still an observation")
	history := importedObservations(t, s, "a")
	require.Len(t, history, 3)
	for i, want := range []int64{0, 25, 25} {
		item := history[i]
		require.Equal(t, account.WorkspaceID, item.WorkspaceID)
		require.Equal(t, account.ID, item.SocialAccountID)
		require.Equal(t, account.Platform, item.Platform)
		require.True(t, item.CapturedAt.Equal(start.Add(time.Duration(i)*30*time.Minute)))
		require.Equal(t, "views", item.VisibilityMetric)
		require.Equal(t, &want, item.Visibility)
		require.Equal(t, "comments,likes", item.EngagementBasis)
		require.NotNil(t, item.Engagement)
		require.Zero(t, *item.Engagement)
	}
	require.NoError(t, s.pruneImportedHistory(t.Context(), start.Add(importedHistoryAge)))
	require.Len(t, importedObservations(t, s, "a"), 2)
	require.NoError(t, s.pruneImportedHistory(t.Context(), now.Add(importedHistoryAge)))
	require.Empty(t, importedObservations(t, s, "a"))
}

func TestImportedHistoryRecordsOnlyMeasuredLifetimeCounters(t *testing.T) {
	s, imports, _, account, req := reportFixture(t, "instagram")
	ctx := t.Context()
	r := storedReportFixture(t, s, account, "a", "b", "c")
	row := &r.Posts[0]
	count := row.MetricMetadata["views"]
	row.Metrics = platform.AnalyticsValues{"likes": 3, "engagements": 7}
	row.MetricMetadata = map[string]platform.AnalyticsMetricMetadata{"likes": count, "engagements": count}
	r.Posts[1].Metrics, r.Posts[1].MetricMetadata = nil, nil
	r.Posts[2].Metrics = platform.AnalyticsValues{"average_view_duration": 45}
	r.Posts[2].MetricMetadata = map[string]platform.AnalyticsMetricMetadata{"average_view_duration": {Source: "instagram", Unit: platform.AnalyticsMetricUnitMilliseconds, Aggregation: platform.AnalyticsMetricAggregationCurrentSnapshot}}
	_, err := s.StoreImportedReport(ctx, imports, req.WorkspaceID, req.AccountID, r)
	require.NoError(t, err)
	history := importedObservations(t, s, "a")
	require.Len(t, history, 1)
	require.Nil(t, history[0].Visibility)
	require.Empty(t, history[0].VisibilityMetric)
	require.Equal(t, "engagements", history[0].EngagementBasis)
	require.NotNil(t, history[0].Engagement)
	require.Equal(t, int64(7), *history[0].Engagement)
	require.Empty(t, importedObservations(t, s, "b"))
	require.Empty(t, importedObservations(t, s, "c"))
}

func TestImportedHistoryRollsBackLatestOnHistoryFailure(t *testing.T) {
	s, imports, _, account, req := reportFixture(t, "threads")
	ctx := t.Context()
	_, err := s.db.ExecContext(ctx, `CREATE TRIGGER reject_observation BEFORE INSERT ON analytics_imported_history
		WHEN NEW.imported_post_id='b' BEGIN SELECT RAISE(ABORT, 'observation rejected'); END`)
	require.NoError(t, err)
	n, err := s.StoreImportedReport(ctx, imports, req.WorkspaceID, req.AccountID, storedReportFixture(t, s, account, "a", "b"))
	require.ErrorContains(t, err, "observation rejected")
	require.Zero(t, n)
	require.Empty(t, importedObservations(t, s, "a"))
	state, err := s.loadState(ctx, subjectImportedPost, "a")
	require.NoError(t, err)
	require.Nil(t, state)
}

func TestImportedHistoryYouTubeFastReadsDoNotExtendPeriodOrObservationExpiry(t *testing.T) {
	s, imports, _, account, req := reportFixture(t, "youtube")
	ctx := t.Context()
	now := s.now()
	s.now = func() time.Time { return now }
	full := storedReportFixture(t, s, account, "a")
	start := time.Date(2026, 8, 30, 7, 0, 0, 0, time.UTC)
	end := now
	full.Posts[0].Metrics["report_views"] = 72
	full.Posts[0].MetricMetadata["report_views"] = platform.AnalyticsMetricMetadata{
		Unit: platform.AnalyticsMetricUnitCount, Aggregation: platform.AnalyticsMetricAggregationReportingPeriodTotal,
		Source: "youtube_analytics_api", PeriodStart: &start, PeriodEnd: &end,
	}
	_, err := s.StoreImportedReport(ctx, imports, req.WorkspaceID, req.AccountID, full)
	require.NoError(t, err)
	deadline := end.Truncate(time.Microsecond).Add(dataretention.YouTubeCacheAge)
	req.FastMetrics = true
	for _, days := range []int{1, 21} {
		now = end.AddDate(0, 0, days)
		_, err = s.db.NewUpdate().Model((*models.ImportedPost)(nil)).Set("last_seen_at = ?", now).Where("id = ?", "a").Exec(ctx)
		require.NoError(t, err)
		r := storedReportFixture(t, s, account, "a")
		r.Posts[0].Metrics["views"] = 100
		require.NoError(t, s.storeLiveReport(ctx, account, req, r))
		var due time.Time
		require.NoError(t, s.db.QueryRowContext(ctx, "SELECT imported_period_expires_at FROM analytics_sync_states WHERE id='imported_post:a'").Scan(&due))
		require.True(t, due.Equal(deadline))
		state, err := s.loadState(ctx, subjectImportedPost, "a")
		require.NoError(t, err)
		require.NotNil(t, state)
		require.JSONEq(t, `{"views":100,"report_views":72}`, state.MetricsJSON)
		require.True(t, state.LastSuccessAt.Equal(now.Truncate(time.Microsecond)))
		require.Contains(t, state.MetricMetadataJSON, end.Format(time.RFC3339Nano))
	}
	require.NoError(t, dataretention.PurgeYouTube(ctx, s.db, deadline.Add(-time.Microsecond), req.WorkspaceID, ""))
	require.Len(t, importedObservations(t, s, "a"), 3)
	require.NoError(t, dataretention.PurgeYouTube(ctx, s.db, deadline, req.WorkspaceID, ""))
	history := importedObservations(t, s, "a")
	require.Len(t, history, 2)
	for _, item := range history {
		require.NotNil(t, item.Visibility)
		require.Equal(t, int64(100), *item.Visibility)
		require.Nil(t, item.Engagement)
	}
	state, err := s.loadState(ctx, subjectImportedPost, "a")
	require.NoError(t, err)
	require.NotNil(t, state)
	require.JSONEq(t, `{"views":100}`, state.MetricsJSON)
	require.NotContains(t, state.MetricMetadataJSON, "report_views")
	require.NoError(t, dataretention.PurgeYouTube(ctx, s.db, deadline, req.WorkspaceID, "another-account"))
	require.Len(t, importedObservations(t, s, "a"), 2)
	require.NoError(t, dataretention.PurgeYouTube(ctx, s.db, deadline, req.WorkspaceID, req.AccountID))
	require.Empty(t, importedObservations(t, s, "a"))
}
