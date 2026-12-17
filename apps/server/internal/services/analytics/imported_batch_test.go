package analytics

import (
	"context"
	"testing"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/stretchr/testify/require"
)

type importedBatchAdapter struct {
	*reportAdapter
	calls []platform.ContentAnalyticsRequest
	err   error
}

func (a *importedBatchAdapter) FetchContentAnalyticsBatch(_ context.Context, token string, input platform.ContentAnalyticsRequest) (map[string]platform.AnalyticsMeasurements, error) {
	if token != "token" {
		panic("batch must use the authorized token")
	}
	a.calls = append(a.calls, input)
	if a.err != nil {
		return nil, a.err
	}
	metadata := platform.AnalyticsMetricMetadata{Unit: "count", Aggregation: "lifetime_total", Source: "tiktok"}
	return map[string]platform.AnalyticsMeasurements{
		"remote-a": {"views": {Value: 17, AnalyticsMetricMetadata: metadata}},
		"remote-c": {"likes": {Value: 0, AnalyticsMetricMetadata: metadata}},
	}, nil
}

func TestImportedBatchMapsResultsAndPreservesOperatorMode(t *testing.T) {
	s, imports, standard, account, req := reportFixture(t, "tiktok")
	ctx := t.Context()
	batch := &importedBatchAdapter{reportAdapter: standard}
	s.SetProvider(account.Platform, batch)
	imports.SetProvider(account.Platform, batch)
	req.FastMetrics = true
	req.Limit = 3
	report, err := s.ImportedReport(ctx, imports, req)
	require.NoError(t, err)
	require.Empty(t, standard.received)
	require.Len(t, batch.calls, 1)
	require.Equal(t, account.AccountID, batch.calls[0].AccountID)
	require.Equal(t, []string{"read_posts", "read_insights"}, batch.calls[0].GrantedScopes)
	require.Equal(t, []string{"remote-c", "remote-b", "remote-a"}, batch.calls[0].ExternalIDs)
	require.Equal(t, platform.AnalyticsStatusOK, report.Status)
	require.Empty(t, report.NextAfter)
	require.Len(t, report.Posts, 3)
	for i, id := range []string{"c", "b", "a"} {
		post := report.Posts[i]
		require.Equal(t, id, post.PostID)
		require.Equal(t, "remote-"+id, post.ProviderPostID)
		require.Equal(t, s.now(), post.ObservedAt)
		require.Equal(t, s.now().Add(-48*time.Hour).Truncate(time.Microsecond), post.PublishedAt.UTC())
		state, err := s.loadState(ctx, subjectImportedPost, id)
		require.NoError(t, err)
		require.NotNil(t, state)
		require.Equal(t, string(post.Status), state.Status)
	}
	require.Equal(t, platform.AnalyticsValues{"likes": 0}, report.Posts[0].Metrics)
	require.Equal(t, "tiktok", report.Posts[0].MetricMetadata["likes"].Source)
	require.Equal(t, platform.AnalyticsStatusNotFound, report.Posts[1].Status)
	require.Empty(t, report.Posts[1].Metrics)
	require.Equal(t, platform.AnalyticsValues{"views": 17}, report.Posts[2].Metrics)
	req.FastMetrics = false
	req.Limit = 2
	manual, err := s.ImportedReport(ctx, imports, req)
	require.NoError(t, err)
	require.Len(t, batch.calls, 1)
	require.Len(t, standard.received, 2)
	require.Equal(t, []string{"remote-c"}, standard.received[0].ExternalIDs)
	require.Equal(t, []string{"remote-a"}, standard.received[1].ExternalIDs)
	require.Empty(t, manual.NextAfter, "the missing video is excluded from the next report")
}

func TestImportedBatchRejectsChangedOwnerAndStalePost(t *testing.T) {
	s, imports, standard, account, req := reportFixture(t, "tiktok")
	ctx := t.Context()
	batch := &importedBatchAdapter{reportAdapter: standard}
	s.SetProvider(account.Platform, batch)
	imports.SetProvider(account.Platform, batch)
	req.FastMetrics = true
	grant := &models.OAuthGrant{ID: "g", WorkspaceID: account.WorkspaceID, Provider: account.Platform, ProviderSubject: "different-owner", AccessTokenEnc: []byte("encrypted"), GrantedScopes: account.GrantedScopes, ValidationStatus: "valid"}
	_, err := s.db.NewInsert().Model(grant).Exec(ctx)
	require.NoError(t, err)
	account.OAuthGrantID = grant.ID
	_, err = s.db.NewUpdate().Model(&account).Column("oauth_grant_id").WherePK().Exec(ctx)
	require.NoError(t, err)
	posts, err := s.reportPage(ctx, req, account, s.now())
	require.NoError(t, err)
	require.Len(t, posts, 3)
	var report ImportedReport
	measure := func() error {
		return s.measureReportPage(ctx, imports, req, account, batch, "token", posts, &report)
	}
	require.ErrorContains(t, measure(), "account_changed")
	_, err = s.db.NewUpdate().Model(grant).Set("provider_subject = ?", account.AccountID).WherePK().Exec(ctx)
	require.NoError(t, err)
	posts[0].ProviderPostID = "foreign"
	require.ErrorContains(t, measure(), "account_changed")
	posts[0].ProviderPostID = "remote-c"
	require.Empty(t, batch.calls)
	require.Empty(t, report.Posts)
	require.NoError(t, measure())
	require.Len(t, batch.calls, 1)
	require.Equal(t, []string{"remote-c", "remote-b"}, batch.calls[0].ExternalIDs)
	require.Len(t, report.Posts, 2)
	require.Equal(t, "b", report.NextAfter)
}

func TestImportedBatchRateLimitNeverFallsBackToSingleReads(t *testing.T) {
	s, imports, standard, account, req := reportFixture(t, "youtube")
	ctx := t.Context()
	batch := &importedBatchAdapter{reportAdapter: standard, err: &platform.AnalyticsError{Status: platform.AnalyticsStatusRateLimited, RetryAfter: 2 * time.Hour}}
	s.SetProvider(account.Platform, batch)
	imports.SetProvider(account.Platform, batch)
	req.FastMetrics = true
	req.After = "c"
	report, err := s.ImportedReport(ctx, imports, req)
	require.NoError(t, err)
	require.Equal(t, platform.AnalyticsStatusRateLimited, report.Status)
	require.True(t, report.RetryAt.Equal(s.now().Add(2*time.Hour)))
	require.Equal(t, "c", report.NextAfter)
	require.Empty(t, report.Posts)
	req.FastMetrics = false
	_, err = s.ImportedReport(ctx, imports, req)
	require.ErrorContains(t, err, "rate limited")
	require.Len(t, batch.calls, 1)
	require.Empty(t, standard.received)
}

func TestImportedBatchFallbackForOrdinaryAdapter(t *testing.T) {
	s, imports, standard, _, req := reportFixture(t, "threads")
	req.FastMetrics = true
	report, err := s.ImportedReport(t.Context(), imports, req)
	require.NoError(t, err)
	require.Len(t, standard.received, 2)
	require.Len(t, report.Posts, 2)
	require.Equal(t, "b", report.NextAfter)
}

func TestImportedBatchScheduledTikTokReadsOnce(t *testing.T) {
	s, imports, standard, account, _ := reportFixture(t, "tiktok")
	batch := &importedBatchAdapter{reportAdapter: standard}
	s.SetProvider(account.Platform, batch)
	imports.SetProvider(account.Platform, batch)
	s.SetImportedRefresh(imports)
	require.True(t, runImportJob(t, s, account, false))
	require.Empty(t, standard.received)
	require.Len(t, batch.calls, 1)
	require.Equal(t, []string{"remote-c", "remote-b", "remote-a"}, batch.calls[0].ExternalIDs)
	require.False(t, runImportJob(t, s, account, false))
	require.Len(t, batch.calls, 1)
}
