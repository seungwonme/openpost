package analytics

import (
	"net/http"
	"testing"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/dataretention"
	"github.com/stretchr/testify/require"
)

func storedReportFixture(t *testing.T, s *Service, account models.SocialAccount, ids ...string) ImportedReport {
	t.Helper()
	r := ImportedReport{WorkspaceID: account.WorkspaceID, AccountID: account.ID, Platform: account.Platform, ObservedAt: s.now(), Status: platform.AnalyticsStatusOK}
	for _, id := range ids {
		var post models.ImportedPost
		require.NoError(t, s.db.NewSelect().Model(&post).Where("id = ?", id).Scan(t.Context()))
		source := account.Platform
		if source == "youtube" {
			source = "youtube_data_api"
		}
		r.Posts = append(r.Posts, ImportedPostMetrics{
			PostID: id, ProviderPostID: post.ProviderPostID, PublishedAt: post.PublishedAt, ObservedAt: r.ObservedAt, Status: platform.AnalyticsStatusOK,
			Metrics: platform.AnalyticsValues{"views": 0}, MetricMetadata: map[string]platform.AnalyticsMetricMetadata{
				"views": {Source: source, Unit: platform.AnalyticsMetricUnitCount, Aggregation: platform.AnalyticsMetricAggregationLifetimeTotal},
			},
		})
	}
	return r
}

func TestStoreImportedReportHonorsObservationTimeWithoutRetrying(t *testing.T) {
	s, imports, adapter, account, req := reportFixture(t, "threads")
	ctx := t.Context()
	s.tokenSource = refreshScopeToken(func() { t.Fatal("local replay cannot request a token") })
	earlier := storedReportFixture(t, s, account, "a")
	now := s.now().Add(30 * time.Minute)
	s.now = func() time.Time { return now }
	report := storedReportFixture(t, s, account, "a", "b")
	report.Status = platform.AnalyticsStatusRateLimited
	report.Posts[1].Status = platform.AnalyticsStatusNotFound
	report.Posts[1].Metrics = nil
	report.Posts[1].MetricMetadata = nil
	require.NoError(t, s.reserveReport(ctx, account, now))
	require.NoError(t, s.finishReport(ctx, &report, &platform.HTTPError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Hour}))
	lease, err := s.loadState(ctx, importedReportSubject, account.ID)
	require.NoError(t, err)
	require.NotNil(t, lease)
	report.Posts[0].Metrics["followers"] = 16
	report.Posts[0].Metrics["private"] = 17
	report.Posts[0].MetricMetadata["private"] = platform.AnalyticsMetricMetadata{Source: "never store me"}
	stored, err := s.StoreImportedReport(ctx, imports, req.WorkspaceID, req.AccountID, report)
	require.NoError(t, err)
	require.Equal(t, 1, stored)
	earlier.Posts[0].Metrics["views"] = 99
	for _, r := range []ImportedReport{report, earlier} {
		stored, err = s.StoreImportedReport(ctx, imports, req.WorkspaceID, req.AccountID, r)
		require.NoError(t, err)
		require.Zero(t, stored)
	}
	state, err := s.loadState(ctx, subjectImportedPost, "a")
	require.NoError(t, err)
	require.NotNil(t, state)
	require.Equal(t, "imported_post:a", state.ID)
	require.Equal(t, account.ID, state.SocialAccountID)
	require.Equal(t, account.WorkspaceID, state.WorkspaceID)
	require.Equal(t, account.Platform, state.Platform)
	require.Equal(t, "ok", state.Status)
	require.JSONEq(t, `{"views":0}`, state.MetricsJSON)
	require.JSONEq(t, `{"views":{"unit":"count","aggregation":"lifetime_total","source":"threads"}}`, state.MetricMetadataJSON)
	require.True(t, state.LastSuccessAt.Equal(now.Truncate(time.Microsecond)))
	after, err := s.loadState(ctx, importedReportSubject, account.ID)
	require.NoError(t, err)
	require.Equal(t, lease, after)
	require.Empty(t, adapter.received)
}

func TestStoreImportedReportRejectsMismatchesAtomically(t *testing.T) {
	s, imports, _, account, req := reportFixture(t, "threads")
	ctx := t.Context()
	for name, change := range map[string]func(*ImportedReport){
		"workspace":        func(r *ImportedReport) { r.WorkspaceID = "other" },
		"account":          func(r *ImportedReport) { r.AccountID = "other" },
		"platform":         func(r *ImportedReport) { r.Platform = "instagram" },
		"other post":       func(r *ImportedReport) { r.Posts[1].PostID = "c" },
		"duplicate":        func(r *ImportedReport) { r.Posts[1] = r.Posts[0] },
		"bad provider":     func(r *ImportedReport) { r.Posts[1].ProviderPostID = "different" },
		"publication":      func(r *ImportedReport) { r.Posts[1].PublishedAt = r.Posts[1].PublishedAt.Add(time.Second) },
		"future report":    func(r *ImportedReport) { r.ObservedAt = s.now().Add(time.Hour) },
		"future row":       func(r *ImportedReport) { r.Posts[1].ObservedAt = s.now().Add(time.Second) },
		"before report":    func(r *ImportedReport) { r.Posts[1].ObservedAt = s.now().Add(-time.Minute) },
		"negative":         func(r *ImportedReport) { r.Posts[1].Metrics["views"] = -1 },
		"breakdowns":       func(r *ImportedReport) { r.Breakdowns = platform.AccountBreakdowns{{Name: "country"}} },
		"missing metadata": func(r *ImportedReport) { r.Posts[1].MetricMetadata = nil },
		"invalid source": func(r *ImportedReport) {
			m := r.Posts[1].MetricMetadata["views"]
			m.Source = "forged"
			r.Posts[1].MetricMetadata["views"] = m
		},
		"wrong units": func(r *ImportedReport) {
			m := r.Posts[1].MetricMetadata["views"]
			m.Unit = platform.AnalyticsMetricUnitUSDMicros
			r.Posts[1].MetricMetadata["views"] = m
		},
		"unauthorized": func(r *ImportedReport) { r.Status = platform.AnalyticsStatusPermissionRequired },
	} {
		t.Run(name, func(t *testing.T) {
			r := storedReportFixture(t, s, account, "a", "b")
			change(&r)
			n, err := s.StoreImportedReport(ctx, imports, req.WorkspaceID, req.AccountID, r)
			require.ErrorIs(t, err, errInvalidImportedReport)
			require.Zero(t, n)
			count, err := s.db.NewSelect().Model((*models.AnalyticsSyncState)(nil)).Count(ctx)
			require.NoError(t, err)
			require.Zero(t, count)
		})
	}
	r := storedReportFixture(t, s, account, "a")
	_, err := s.db.NewUpdate().Model((*models.ImportedPost)(nil)).Set("workspace_id = ?", "different").Where("id = ?", "a").Exec(ctx)
	require.NoError(t, err)
	_, err = s.StoreImportedReport(ctx, imports, req.WorkspaceID, req.AccountID, r)
	require.ErrorIs(t, err, errInvalidImportedReport)
}

func TestStoreImportedReportChecksCurrentPermission(t *testing.T) {
	s, imports, _, account, req := reportFixture(t, "threads")
	ctx := t.Context()
	r := storedReportFixture(t, s, account, "b")
	blocked := func() {
		t.Helper()
		stored, err := s.StoreImportedReport(ctx, imports, req.WorkspaceID, req.AccountID, r)
		require.Error(t, err)
		require.Zero(t, stored)
	}
	s.SetFeatureGate(nil)
	blocked()
	s.SetFeatureGate(alwaysEnabledGate{})
	grant := &models.OAuthGrant{ID: "grant", WorkspaceID: req.WorkspaceID, Provider: account.Platform, AccessTokenEnc: []byte("encrypted"), GrantedScopes: "read_posts", ValidationStatus: "valid"}
	_, err := s.db.NewInsert().Model(grant).Exec(ctx)
	require.NoError(t, err)
	_, err = s.db.NewUpdate().Model(&account).Set("oauth_grant_id = ?", grant.ID).WherePK().Exec(ctx)
	require.NoError(t, err)
	blocked()
	_, err = s.db.NewUpdate().Model(grant).Set("granted_scopes = ?", account.GrantedScopes).Set("revoked_at = ?", s.now()).WherePK().Exec(ctx)
	require.NoError(t, err)
	blocked()
	_, err = s.db.NewUpdate().Model(grant).Set("revoked_at = NULL").Set("validation_status = 'invalid'").WherePK().Exec(ctx)
	require.NoError(t, err)
	blocked()
	_, err = s.db.NewUpdate().Model(grant).Set("validation_status = 'valid'").WherePK().Exec(ctx)
	require.NoError(t, err)
	_, err = s.db.NewUpdate().Model((*models.PostImportState)(nil)).Set("enabled = ?", false).Where("social_account_id = ?", req.AccountID).Exec(ctx)
	require.NoError(t, err)
	blocked()
	_, err = s.db.NewUpdate().Model((*models.PostImportState)(nil)).Set("enabled = ?", true).Where("social_account_id = ?", req.AccountID).Exec(ctx)
	require.NoError(t, err)
	stored, err := s.StoreImportedReport(ctx, imports, req.WorkspaceID, req.AccountID, r)
	require.NoError(t, err)
	require.Equal(t, 1, stored)
	_, err = s.db.NewUpdate().Model(&account).Set("is_active = ?", false).WherePK().Exec(ctx)
	require.NoError(t, err)
	blocked()
}

func TestStoreImportedReportYouTubePeriodPrivacyAndExpiry(t *testing.T) {
	s, imports, _, account, req := reportFixture(t, "youtube")
	ctx := t.Context()
	report := storedReportFixture(t, s, account, "a")
	row := &report.Posts[0]
	start := time.Date(2026, 8, 30, 7, 0, 0, 0, time.UTC)
	end := row.ObservedAt
	meta := platform.AnalyticsMetricMetadata{Source: "youtube_analytics_api", Unit: platform.AnalyticsMetricUnitCount, Aggregation: platform.AnalyticsMetricAggregationReportingPeriodTotal, PeriodStart: &start, PeriodEnd: &end}
	row.Metrics["report_views"] = 5
	row.MetricMetadata["report_views"] = meta
	for _, name := range []string{platform.MetricEstimatedRevenue, platform.MetricAdImpressions, platform.MetricMonetizedPlaybacks, platform.MetricCPM} {
		row.Metrics[name] = 123
		row.MetricMetadata[name] = meta
	}
	store := func() (int, error) {
		return s.StoreImportedReport(ctx, imports, req.WorkspaceID, req.AccountID, report)
	}
	start = start.Add(time.Second)
	_, err := store()
	require.ErrorIs(t, err, errInvalidImportedReport)
	start = start.Add(-time.Second)
	end = end.Add(time.Second)
	_, err = store()
	require.ErrorIs(t, err, errInvalidImportedReport)
	end = row.ObservedAt
	stored, err := store()
	require.NoError(t, err)
	require.Equal(t, 1, stored)
	state, err := s.loadState(ctx, subjectImportedPost, "a")
	require.NoError(t, err)
	require.NotNil(t, state)
	require.JSONEq(t, `{"views":0,"report_views":5}`, state.MetricsJSON)
	require.NotContains(t, state.MetricMetadataJSON, "revenue")
	require.NotContains(t, state.MetricMetadataJSON, "ad_impressions")
	later := s.now().Add(dataretention.YouTubeCacheAge)
	s.now = func() time.Time { return later }
	require.NoError(t, dataretention.PurgeYouTube(ctx, s.db, later, req.WorkspaceID, ""))
	state, err = s.loadState(ctx, subjectImportedPost, "a")
	require.NoError(t, err)
	require.Nil(t, state)
	_, err = store()
	require.ErrorIs(t, err, errInvalidImportedReport)
}

func TestLiveImportedReportKeepsLastSuccessOnMissingPost(t *testing.T) {
	s, imports, adapter, _, req := reportFixture(t, "threads")
	ctx := t.Context()
	req.Limit = 1
	_, err := s.ImportedReport(ctx, imports, req)
	require.NoError(t, err)
	first := s.now()
	later := first.Add(time.Hour)
	s.now = func() time.Time { return later }
	adapter.onRead = func() error { return &platform.HTTPError{StatusCode: http.StatusNotFound} }
	req.Limit = 2
	_, err = s.ImportedReport(ctx, imports, req)
	require.NoError(t, err)
	previous, err := s.loadState(ctx, subjectImportedPost, "c")
	require.NoError(t, err)
	require.NotNil(t, previous)
	require.Equal(t, "ok", previous.Status)
	require.True(t, previous.LastSuccessAt.Equal(first.Truncate(time.Microsecond)))
	require.True(t, previous.LastAttemptedAt.Equal(later.Truncate(time.Microsecond)))
	require.JSONEq(t, `{"views":0,"likes":2}`, previous.MetricsJSON)
	missing, err := s.loadState(ctx, subjectImportedPost, "b")
	require.NoError(t, err)
	require.NotNil(t, missing)
	require.Equal(t, "not_found", missing.Status)
	require.True(t, missing.LastSuccessAt.IsZero())
	require.JSONEq(t, "{}", missing.MetricsJSON)
}

func TestStoreImportedReportEmptyObservationsDoNotEraseValues(t *testing.T) {
	s, imports, _, account, req := reportFixture(t, "threads")
	ctx := t.Context()
	first := s.now()
	original := storedReportFixture(t, s, account, "a")
	original.Posts[0].Metrics["views"] = 28
	n, err := s.StoreImportedReport(ctx, imports, req.WorkspaceID, req.AccountID, original)
	require.NoError(t, err)
	require.Equal(t, 1, n)
	now := first.Add(time.Hour)
	s.now = func() time.Time { return now }
	page := storedReportFixture(t, s, account, "a", "b", "c")
	for i := range page.Posts {
		page.Posts[i].Metrics = nil
		page.Posts[i].MetricMetadata = nil
	}
	page.Posts[2].Metrics = platform.AnalyticsValues{"unrecognized": 99}
	n, err = s.StoreImportedReport(ctx, imports, req.WorkspaceID, req.AccountID, page)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	a, err := s.loadState(ctx, subjectImportedPost, "a")
	require.NoError(t, err)
	require.NotNil(t, a)
	require.JSONEq(t, `{"views":28}`, a.MetricsJSON)
	require.True(t, a.LastSuccessAt.Equal(first.Truncate(time.Microsecond)))
	require.True(t, a.LastAttemptedAt.Equal(now.Truncate(time.Microsecond)))
	b, err := s.loadState(ctx, subjectImportedPost, "b")
	require.NoError(t, err)
	require.NotNil(t, b)
	require.Equal(t, "ok", b.Status)
	require.JSONEq(t, "{}", b.MetricsJSON)
	require.JSONEq(t, "{}", b.MetricMetadataJSON)
	require.True(t, b.LastSuccessAt.Equal(now.Truncate(time.Microsecond)))
	c, err := s.loadState(ctx, subjectImportedPost, "c")
	require.NoError(t, err)
	require.Nil(t, c)
}
