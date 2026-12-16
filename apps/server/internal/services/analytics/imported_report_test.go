package analytics

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/dataretention"
	"github.com/openpost/backend/internal/services/postimport"
	"github.com/stretchr/testify/require"
)

type reportAdapter struct {
	fakeAnalyticsAdapter
	received []platform.ContentAnalyticsRequest
	onRead   func() error
}

func (*reportAdapter) NativePostSupport() platform.NativePostSupport {
	return platform.NativePostSupport{Supported: true, RequiredScopes: []string{"read_posts"}}
}

func (*reportAdapter) ListNativePosts(context.Context, string, platform.NativePostRequest) (platform.NativePostPage, error) {
	panic("reports may only measure imported posts")
}

func (a *reportAdapter) FetchContentAnalytics(_ context.Context, token string, req platform.ContentAnalyticsRequest) (platform.AnalyticsValues, error) {
	if token != "token" {
		panic("missing access token")
	}
	a.received = append(a.received, req)
	if a.onRead != nil {
		if err := a.onRead(); err != nil {
			return nil, err
		}
	}
	return platform.AnalyticsValues{platform.MetricViews: 0, platform.MetricLikes: 2}, nil
}

func reportFixture(t *testing.T, provider string) (*Service, *postimport.Service, *reportAdapter, models.SocialAccount, ImportedReportRequest) {
	t.Helper()
	db := newAnalyticsTestDB(t)
	account := seedAnalyticsAccount(t, db, "read_posts read_insights")
	account.Platform = provider
	_, err := db.NewUpdate().Model(&account).Column("platform").WherePK().Exec(t.Context())
	require.NoError(t, err)
	now := time.Date(2026, 9, 1, 12, 0, 0, 123456789, time.UTC)
	state := &models.PostImportState{
		ID: "opt-in", WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID, Platform: provider,
		Enabled: true, Status: string(platform.NativePostComplete), ImportWatermark: now.Add(-time.Hour),
	}
	_, err = db.NewInsert().Model(state).Exec(t.Context())
	require.NoError(t, err)
	for _, id := range []string{"a", "b", "c"} {
		_, err := db.NewInsert().Model(&models.ImportedPost{
			ID: id, WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID, Platform: provider, ProviderPostID: "remote-" + id,
			Origin: platform.ImportedPostOriginExternal, Text: "private text", PublishedAt: now.Add(-48 * time.Hour),
			FirstSeenAt: now, LastSeenAt: now,
		}).Exec(t.Context())
		require.NoError(t, err)
	}
	adapter := &reportAdapter{}
	adapter.support = platform.AnalyticsSupport{Content: true, Account: true, ContentRequiredScopes: []string{"read_insights"}, AccountRequiredScopes: []string{"read_insights"}}
	s := NewService(db, staticTokenSource{})
	s.SetProvider(provider, adapter)
	s.SetFeatureGate(alwaysEnabledGate{})
	s.now = func() time.Time { return now }
	imports := postimport.NewService(db, staticTokenSource{})
	imports.SetProvider(provider, adapter)
	return s, imports, adapter, account, ImportedReportRequest{WorkspaceID: account.WorkspaceID, AccountID: account.ID, Limit: 2}
}

func TestImportedReportPagesPreserveMeasurementsWithoutPublishing(t *testing.T) {
	s, imports, adapter, account, req := reportFixture(t, "threads")
	ctx := t.Context()
	report, err := s.ImportedReport(ctx, imports, req)
	require.NoError(t, err)
	require.Equal(t, platform.AnalyticsStatusOK, report.Status)
	require.Equal(t, "b", report.NextAfter)
	require.Len(t, report.Posts, 2)
	require.Equal(t, "remote-c", report.Posts[0].ProviderPostID)
	require.Len(t, adapter.received, 2)
	read := adapter.received[0]
	require.Equal(t, account.AccountID, read.AccountID)
	require.Equal(t, []string{"remote-c"}, read.ExternalIDs)
	require.Equal(t, []string{"read_posts", "read_insights"}, read.GrantedScopes)
	require.True(t, read.ReportingPeriodStart.Equal(report.Posts[0].PublishedAt))
	require.True(t, read.ReportingPeriodEnd.Equal(s.now()))
	require.Equal(t, platform.AnalyticsValues{platform.MetricViews: 0, platform.MetricLikes: 2}, report.Posts[0].Metrics)
	require.Equal(t, platform.AnalyticsMetricUnitCount, report.Posts[0].MetricMetadata[platform.MetricViews].Unit)
	raw, err := json.Marshal(report)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "private text")
	require.NotContains(t, string(raw), "token")

	req.After = report.NextAfter
	last, err := s.ImportedReport(ctx, imports, req)
	require.NoError(t, err)
	require.Len(t, last.Posts, 1)
	require.Equal(t, "a", last.Posts[0].PostID)
	require.Empty(t, last.NextAfter)
	req.After = "foreign"
	_, err = s.ImportedReport(ctx, imports, req)
	require.ErrorContains(t, err, "cursor")
	require.Len(t, adapter.received, 3)
	count, err := s.db.NewSelect().Model((*models.AnalyticsSyncState)(nil)).Where("subject_type = ?", "imported_post").Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, count, "each imported post has a dashboard measurement")
	for _, model := range []any{(*models.Publication)(nil), (*models.Rendition)(nil), (*models.AnalyticsAccountSnapshot)(nil), (*models.AnalyticsRenditionSnapshot)(nil)} {
		count, err := s.db.NewSelect().Model(model).Count(ctx)
		require.NoError(t, err)
		require.Zero(t, count)
	}
}

func TestImportedReportStopsAtRateLimitAndResumes(t *testing.T) {
	s, imports, adapter, _, req := reportFixture(t, "threads")
	ctx := t.Context()
	adapter.onRead = func() error {
		if len(adapter.received) == 1 {
			return &platform.HTTPError{StatusCode: http.StatusNotFound}
		}
		return &platform.HTTPError{StatusCode: http.StatusTooManyRequests, Code: "private response", RetryAfter: 2 * time.Hour}
	}
	report, err := s.ImportedReport(ctx, imports, req)
	require.NoError(t, err)
	require.Equal(t, platform.AnalyticsStatusRateLimited, report.Status)
	require.Equal(t, s.now().Add(2*time.Hour), report.RetryAt)
	require.NotContains(t, report.ErrorCode, "private")
	require.Equal(t, "c", report.NextAfter)
	require.Len(t, report.Posts, 1)
	require.Equal(t, platform.AnalyticsStatusNotFound, report.Posts[0].Status)
	req.After = report.NextAfter
	now := s.now().Add(time.Hour)
	s.now = func() time.Time { return now }
	_, err = s.ImportedReport(ctx, imports, req)
	require.ErrorContains(t, err, "rate limited")
	require.Len(t, adapter.received, 2)
	now = now.Add(time.Hour)
	adapter.onRead = nil
	retry, err := s.ImportedReport(ctx, imports, req)
	require.NoError(t, err)
	require.Len(t, retry.Posts, 2)
	require.Equal(t, "b", retry.Posts[0].PostID)
}

func TestImportedReportLeaseAndFailedPagePreserveCursor(t *testing.T) {
	ctx := t.Context()
	s, imports, adapter, account, req := reportFixture(t, "instagram")
	req.After = "c"
	require.NoError(t, s.reserveReport(ctx, account, s.now()))
	_, err := s.ImportedReport(ctx, imports, req)
	require.ErrorContains(t, err, "busy")
	require.Empty(t, adapter.received)
	now := s.now().Add(4 * time.Minute)
	s.now = func() time.Time { return now }
	adapter.onRead = func() error {
		return &platform.HTTPError{StatusCode: http.StatusForbidden}
	}
	report, err := s.ImportedReport(ctx, imports, req)
	require.NoError(t, err)
	require.Equal(t, platform.AnalyticsStatusPermissionRequired, report.Status)
	require.Equal(t, req.After, report.NextAfter)
	require.True(t, report.RetryAt.After(now))
	require.Empty(t, report.Posts)
	_, err = s.ImportedReport(ctx, imports, req)
	require.ErrorContains(t, err, "waiting for retry")
	require.Len(t, adapter.received, 1)
}

func TestImportedOutputProfileRequiresCanonicalInstagramReel(t *testing.T) {
	const reel = "https://www.instagram.com/reel/example/"
	require.Equal(t, "instagram.reel", importedOutputProfile("instagram", reel))
	require.Empty(t, importedOutputProfile("threads", reel))
	for _, invalid := range []string{"https://example.com/reel/sample/", "https://www.instagram.com/p/example/", "https://instagram.com/reel/", "https://instagram.com@example.com/reel/sample/"} {
		require.Empty(t, importedOutputProfile("instagram", invalid))
	}
}

func TestImportedReportRequiresActiveOptInAndMatchingScopes(t *testing.T) {
	ctx := t.Context()
	s, imports, adapter, account, req := reportFixture(t, "threads")
	bad := req
	bad.WorkspaceID = "other"
	_, err := s.ImportedReport(ctx, imports, bad)
	require.Error(t, err)
	s.SetFeatureGate(nil)
	_, err = s.ImportedReport(ctx, imports, req)
	require.Error(t, err)
	s.SetFeatureGate(alwaysEnabledGate{})
	grant := &models.OAuthGrant{ID: "grant", WorkspaceID: account.WorkspaceID, Provider: account.Platform, AccessTokenEnc: []byte("enc"), GrantedScopes: "read_posts", ValidationStatus: "valid"}
	_, err = s.db.NewInsert().Model(grant).Exec(ctx)
	require.NoError(t, err)
	_, err = s.db.NewUpdate().Model(&account).Set("oauth_grant_id = ?", grant.ID).WherePK().Exec(ctx)
	require.NoError(t, err)
	_, err = s.ImportedReport(ctx, imports, req)
	require.ErrorContains(t, err, "authorization")
	_, err = s.db.NewUpdate().Model(grant).Set("granted_scopes = ?", account.GrantedScopes).Set("revoked_at = ?", s.now()).WherePK().Exec(ctx)
	require.NoError(t, err)
	_, err = s.ImportedReport(ctx, imports, req)
	require.Error(t, err)
	_, err = s.db.NewUpdate().Model(grant).Set("revoked_at = NULL").WherePK().Exec(ctx)
	require.NoError(t, err)
	adapter.onRead = func() error {
		_, err := s.db.NewUpdate().Model((*models.PostImportState)(nil)).Set("enabled = ?", false).Where("social_account_id = ?", account.ID).Exec(ctx)
		require.NoError(t, err)
		return nil
	}
	report, err := s.ImportedReport(ctx, imports, req)
	require.Error(t, err)
	require.Empty(t, report.Posts)
	require.Len(t, adapter.received, 1)
}

func TestImportedReportAvoidsStaleYouTubeAndXReads(t *testing.T) {
	ctx := t.Context()
	s, imports, adapter, account, req := reportFixture(t, "youtube")
	_, err := s.db.NewUpdate().Model((*models.ImportedPost)(nil)).Set("last_seen_at = ?", s.now().Add(-dataretention.YouTubeCacheAge)).Where("social_account_id = ?", account.ID).Exec(ctx)
	require.NoError(t, err)
	report, err := s.ImportedReport(ctx, imports, req)
	require.NoError(t, err)
	require.Empty(t, report.Posts)
	require.Empty(t, adapter.received)
	count, err := s.db.NewSelect().Model((*models.ImportedPost)(nil)).Count(ctx)
	require.NoError(t, err)
	require.Equal(t, 3, count)
	s, imports, adapter, _, req = reportFixture(t, "x")
	for _, insights := range []bool{false, true} {
		req.AccountInsights = insights
		_, err := s.ImportedReport(ctx, imports, req)
		require.Error(t, err)
	}
	require.Empty(t, adapter.received)
}

func TestImportedAccountInsightsAreSeparateFromPostImport(t *testing.T) {
	s, _, adapter, account, req := reportFixture(t, "youtube")
	_, err := s.db.NewDelete().Model((*models.PostImportState)(nil)).Where("social_account_id = ?", account.ID).Exec(t.Context())
	require.NoError(t, err)
	req.AccountInsights = true
	s.SetFeatureGate(nil)
	_, err = s.ImportedReport(t.Context(), nil, req)
	require.Error(t, err)
	s.SetFeatureGate(alwaysEnabledGate{})
	report, err := s.ImportedReport(t.Context(), nil, req)
	require.NoError(t, err)
	// A custom adapter has no breakdown contract. Reaching the platform
	// boundary proves account reads need no native-post import opt-in.
	require.Equal(t, platform.AnalyticsStatusUnsupported, report.Status)
	require.Empty(t, adapter.received)
}

func TestInstagramInsightsCheckGrantBeforeTokenAndReservation(t *testing.T) {
	s, _, _, account, req := reportFixture(t, "instagram")
	s.SetProvider("instagram", platform.NewInstagramAdapter("", "", ""))
	s.tokenSource = refreshScopeToken(func() { t.Fatal("must reject before token refresh") })
	req.AccountInsights = true
	_, err := s.ImportedReport(t.Context(), nil, req)
	require.ErrorContains(t, err, "provider analytics authorization required")
	state, err := s.loadState(t.Context(), importedReportSubject, account.ID)
	require.NoError(t, err)
	require.Nil(t, state)
}

func TestImportedRetentionRequiresOneYouTubeVideo(t *testing.T) {
	s, imports, adapter, _, req := reportFixture(t, "youtube")
	req.Retention = true
	_, err := s.ImportedReport(t.Context(), imports, req)
	require.ErrorContains(t, err, "invalid imported analytics request")
	req.Limit = 1
	req.AccountInsights = true
	_, err = s.ImportedReport(t.Context(), imports, req)
	require.ErrorContains(t, err, "invalid imported analytics request")
	require.Empty(t, adapter.received)
}

func TestYouTubeReachRejectsOtherAccountsAndMixedModesBeforeToken(t *testing.T) {
	s, _, _, account, req := reportFixture(t, "instagram")
	s.tokenSource = refreshScopeToken(func() { t.Fatal("unexpected access token request") })
	for _, create := range []bool{false, true} {
		req.CreateReachJob = create
		req.ThumbnailReach = !create
		_, err := s.ImportedReport(t.Context(), nil, req)
		require.ErrorContains(t, err, "thumbnail reports require YouTube")
	}
	req.ThumbnailReach = true
	_, err := s.ImportedReport(t.Context(), nil, req)
	require.ErrorContains(t, err, "invalid imported analytics request")
	state, err := s.loadState(t.Context(), importedReportSubject, account.ID)
	require.NoError(t, err)
	require.Nil(t, state)
}
