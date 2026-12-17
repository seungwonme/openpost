package analytics

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/openpost/backend/internal/jobregistry"
	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/dataretention"
	"github.com/stretchr/testify/require"
)

func importedOverviewMeasurement(t *testing.T, s *Service, account models.SocialAccount, id, metrics string) {
	t.Helper()
	_, err := s.db.NewInsert().Model(&models.AnalyticsSyncState{
		ID: stateID(subjectImportedPost, id), SubjectType: subjectImportedPost, SubjectID: id,
		WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID, Platform: account.Platform,
		Status: string(platform.AnalyticsStatusOK), LastSuccessAt: s.now().Truncate(time.Second),
		MetricsJSON: metrics,
	}).Exec(t.Context())
	require.NoError(t, err)
}

func TestImportedOverviewKeepsPublishedTotalsSeparate(t *testing.T) {
	s, _, adapter, account, req := reportFixture(t, "threads")
	ctx := t.Context()
	importedOverviewMeasurement(t, s, account, "a", `{"likes":0,"views":0}`)
	importedOverviewMeasurement(t, s, account, "b", `{"likes":8,"comments":2,"views":12}`)
	_, err := s.db.NewUpdate().Model((*models.ImportedPost)(nil)).Set("title = ?", "Native post").Set("external_url = ?", "javascript:bad").Where("id = ?", "a").Exec(ctx)
	require.NoError(t, err)
	_, err = s.db.NewUpdate().Model((*models.ImportedPost)(nil)).Set("external_url = ?", "https://www.threads.com/example").Where("id = ?", "b").Exec(ctx)
	require.NoError(t, err)

	overview, err := s.Overview(ctx, req.WorkspaceID, 30)
	require.NoError(t, err)
	require.Zero(t, overview.ContentTotal)
	require.Zero(t, overview.PublicationTotal)
	require.Zero(t, overview.Summary.Published)
	require.Empty(t, overview.Content)
	require.Empty(t, overview.Highlights)
	require.Empty(t, overview.Publications)
	require.Zero(t, overview.Summary.Engagement.Measured)
	require.Zero(t, overview.LastSyncedAt)
	require.NotNil(t, overview.Imported)
	result := overview.Imported
	require.Equal(t, 3, result.Total)
	require.Equal(t, 2, result.Measured)
	require.Equal(t, MetricSummary{Measured: 2, Value: 10}, result.Engagement)
	require.Equal(t, MetricSummary{Measured: 2, Value: 12}, result.Visibility)
	require.Len(t, result.Items, 3)
	best, zero, missing := result.Items[0], result.Items[1], result.Items[2]
	require.Equal(t, "b", best.ID)
	require.Equal(t, account.ID, best.AccountID)
	require.Equal(t, account.AccountUsername, best.Username)
	require.Equal(t, "https://www.threads.com/example", best.ExternalURL)
	require.Equal(t, "private text", best.Excerpt)
	require.Equal(t, "views", best.Visibility.Metric)
	require.Equal(t, "a", zero.ID)
	require.Equal(t, "Native post", zero.Title)
	require.Empty(t, zero.ExternalURL)
	require.NotNil(t, zero.Engagement)
	require.Zero(t, *zero.Engagement)
	require.Zero(t, zero.Visibility.Value)
	require.True(t, zero.CollectedAt.Equal(s.now().Truncate(time.Second)))
	require.Equal(t, "c", missing.ID)
	require.Equal(t, "pending", missing.Status)
	require.Nil(t, missing.CollectedAt)
	require.Nil(t, missing.Engagement)
	require.Nil(t, missing.Visibility)
	raw, err := json.Marshal(missing)
	require.NoError(t, err)
	require.Contains(t, string(raw), `"metrics":{}`)
	require.NotContains(t, string(raw), "engagement")
	require.NotContains(t, string(raw), "reference")
	require.Empty(t, adapter.received)
	require.Zero(t, adapter.accountCalls)
}

func TestImportedOverviewFiltersByGrantAndEffectiveChoice(t *testing.T) {
	s, _, _, account, req := reportFixture(t, "threads")
	ctx := t.Context()
	grant := &models.OAuthGrant{ID: "current", WorkspaceID: account.WorkspaceID, Provider: account.Platform,
		GrantedScopes: "read_insights read_posts", AccessTokenEnc: []byte("enc"), ValidationStatus: "valid"}
	_, err := s.db.NewInsert().Model(grant).Exec(ctx)
	require.NoError(t, err)
	_, err = s.db.NewUpdate().Model(&account).Set("oauth_grant_id = ?", grant.ID).Set("granted_scopes = ''").WherePK().Exec(ctx)
	require.NoError(t, err)
	check := func(visible bool) {
		t.Helper()
		overview, err := s.Overview(ctx, req.WorkspaceID, 30)
		require.NoError(t, err)
		require.Equal(t, visible, overview.Imported != nil)
	}
	check(true)
	s.SetFeatureGate(nil)
	check(false)
	s.SetFeatureGate(alwaysEnabledGate{})
	for _, scopes := range []string{"read_insights", "read_posts", ""} {
		_, err = s.db.NewUpdate().Model(grant).Set("granted_scopes = ?", scopes).WherePK().Exec(ctx)
		require.NoError(t, err)
		check(false)
	}
	_, err = s.db.NewUpdate().Model(grant).Set("granted_scopes = ?", grant.GrantedScopes).Set("revoked_at = ?", s.now()).WherePK().Exec(ctx)
	require.NoError(t, err)
	check(false)
	_, err = s.db.NewUpdate().Model(grant).Set("revoked_at = NULL").WherePK().Exec(ctx)
	require.NoError(t, err)
	check(true)
	_, err = s.db.NewUpdate().Model((*models.PostImportState)(nil)).Set("enabled = ?", false).Where("social_account_id = ?", account.ID).Exec(ctx)
	require.NoError(t, err)
	check(false)
	_, err = s.db.NewUpdate().Model((*models.PostImportState)(nil)).Set("enabled = ?", true).Where("social_account_id = ?", account.ID).Exec(ctx)
	require.NoError(t, err)
	_, err = s.db.NewUpdate().Model(&account).Set("is_active = ?", false).WherePK().Exec(ctx)
	require.NoError(t, err)
	check(false)
}

func TestImportedOverviewKeepsEmptyProviderResultsDistinctFromPendingAndZero(t *testing.T) {
	s, imports, adapter, account, _ := reportFixture(t, "threads")
	report := storedReportFixture(t, s, account, "a", "b")
	report.Posts[0].Metrics = nil
	report.Posts[0].MetricMetadata = nil
	_, err := s.StoreImportedReport(t.Context(), imports, account.WorkspaceID, account.ID, report)
	require.NoError(t, err)
	overview, err := s.OverviewWithOptions(t.Context(), account.WorkspaceID, 30, OverviewOptions{Sort: "views"})
	require.NoError(t, err)
	require.NotNil(t, overview.Imported)
	require.Equal(t, 3, overview.Imported.Total)
	require.Equal(t, 1, overview.Imported.Measured)
	require.Equal(t, MetricSummary{Measured: 1}, overview.Imported.Visibility)
	require.Zero(t, overview.Imported.Engagement.Measured)
	require.Len(t, overview.Imported.Items, 3)
	zero, unavailable, pending := overview.Imported.Items[0], overview.Imported.Items[1], overview.Imported.Items[2]
	require.Equal(t, "b", zero.ID)
	require.Equal(t, "ok", zero.Status)
	require.NotNil(t, zero.Visibility)
	require.Zero(t, zero.Visibility.Value)
	require.Equal(t, "a", unavailable.ID)
	require.Equal(t, "unavailable", unavailable.Status)
	require.NotNil(t, unavailable.CollectedAt)
	require.Empty(t, unavailable.Metrics)
	require.Nil(t, unavailable.Visibility)
	require.Nil(t, unavailable.Engagement)
	require.Equal(t, "pending", pending.Status)
	require.Nil(t, pending.CollectedAt)
	require.Empty(t, adapter.received)
}

func TestImportedOverviewUsesOnlyLifetimeMetricsForRankingAndTotals(t *testing.T) {
	row := importedOverviewRow{
		Platform: "instagram", LastSuccessAt: time.Unix(1777000000, 0),
		MetricsJSON: `{"likes":7,"engagements":9,"views":2400,"report_views":250}`,
		MetricMetadataJSON: `{
			"likes":{"source":"instagram","unit":"count","aggregation":"lifetime_total"},
			"engagements":{"source":"instagram","unit":"count","aggregation":"lifetime_total"},
			"views":{"source":"instagram","unit":"milliseconds","aggregation":"lifetime_total"},
			"report_views":{"source":"instagram","unit":"count","aggregation":"reporting_period_total"}
		}`,
	}
	item := row.content("person")
	require.NotNil(t, item.Engagement)
	require.Equal(t, int64(9), *item.Engagement)
	require.Nil(t, item.Visibility)
	_, measured := item.rankValue("views")
	require.False(t, measured)
	require.Equal(t, int64(250), item.Metrics["report_views"])
	row.LastSuccessAt = time.Time{}
	item = row.content("person")
	require.Nil(t, item.Engagement)
	require.Empty(t, item.Metrics)
}

func TestImportedOverviewRejectsForeignStatesAndExpiredYouTube(t *testing.T) {
	s, _, _, account, req := reportFixture(t, "youtube")
	ctx := t.Context()
	other := account
	other.WorkspaceID = "other"
	importedOverviewMeasurement(t, s, other, "a", `{"views":100}`)
	other = account
	other.ID = "other-account"
	other.AccountID = "other-channel"
	other.Slug = "other-slug"
	_, err := s.db.NewInsert().Model(&other).Exec(ctx)
	require.NoError(t, err)
	importedOverviewMeasurement(t, s, other, "b", `{"likes":999}`)
	other = account
	other.Platform = "threads"
	importedOverviewMeasurement(t, s, other, "c", `{"shares":999}`)
	_, err = s.db.NewUpdate().Model((*models.ImportedPost)(nil)).Set("last_seen_at = ?", s.now().Add(-dataretention.YouTubeCacheAge)).Where("id = ?", "c").Exec(ctx)
	require.NoError(t, err)
	overview, err := s.Overview(ctx, req.WorkspaceID, 30)
	require.NoError(t, err)
	require.NotNil(t, overview.Imported)
	require.Equal(t, 2, overview.Imported.Total)
	require.Zero(t, overview.Imported.Measured)
	for _, post := range overview.Imported.Items {
		require.Empty(t, post.Metrics)
		require.Nil(t, post.CollectedAt)
	}
	overview, err = s.OverviewWithOptions(ctx, req.WorkspaceID, 30, OverviewOptions{AccountIDs: []string{"other-account"}})
	require.NoError(t, err)
	require.Nil(t, overview.Imported)
}

func TestImportedOverviewRangesDuplicatesAndPagination(t *testing.T) {
	s, _, _, account, req := reportFixture(t, "instagram")
	ctx := t.Context()
	old := s.now().AddDate(-2, 0, 0).Truncate(time.Second)
	_, err := s.db.NewUpdate().Model((*models.ImportedPost)(nil)).Set("published_at = ?", old).Where("id = ?", "c").Exec(ctx)
	require.NoError(t, err)
	for _, id := range []string{"a", "other"} {
		pub := seedAnalyticsPublication(t, s.db, req.WorkspaceID, "pub-"+id, s.now())
		_, err = s.db.NewInsert().Model(&models.Rendition{ID: "rend-" + id, PublicationID: pub.ID, SocialAccountID: account.ID, Platform: account.Platform, Status: models.RenditionStatusPublished, ExternalID: "remote-" + id}).Exec(ctx)
		require.NoError(t, err)
	}
	options := OverviewOptions{Limit: 1, Sort: "newest"}
	first, err := s.OverviewWithOptions(ctx, req.WorkspaceID, 0, options)
	require.NoError(t, err)
	require.Equal(t, 2, first.ContentTotal)
	require.NotEmpty(t, first.ContentNextCursor)
	require.NotNil(t, first.Imported)
	require.Equal(t, 2, first.Imported.Total)
	require.Equal(t, "b", first.Imported.Items[0].ID)
	require.Equal(t, "c", first.Imported.Items[1].ID)
	require.True(t, old.Equal(first.RangeStart))
	options.Cursor = first.ContentNextCursor
	next, err := s.OverviewWithOptions(ctx, req.WorkspaceID, 0, options)
	require.NoError(t, err)
	require.Nil(t, next.Imported)
	require.Len(t, next.Content, 1)
	recent, err := s.Overview(ctx, req.WorkspaceID, 365)
	require.NoError(t, err)
	require.Equal(t, 1, recent.Imported.Total)
	custom, err := s.OverviewWithOptions(ctx, req.WorkspaceID, 0, OverviewOptions{From: old.Format(time.DateOnly), To: old.Format(time.DateOnly)})
	require.NoError(t, err)
	require.Equal(t, 1, custom.Imported.Total)
	require.Equal(t, "c", custom.Imported.Items[0].ID)
}

func TestImportedOverviewSummaryPrecedesPageLimit(t *testing.T) {
	var summary ImportedOverview
	for n := 0; n < 2*importedOverviewLimit+1; n++ {
		value := int64(n)
		summary.add(ImportedContent{ID: fmt.Sprint(n), Engagement: &value, Metrics: platform.AnalyticsValues{"likes": value}}, "engagement")
	}
	summary.rank("engagement")
	require.Len(t, summary.Items, importedOverviewLimit)
	require.Equal(t, 2*importedOverviewLimit+1, summary.Measured)
	require.Equal(t, summary.Measured, summary.Total)
	require.Equal(t, int64(2*importedOverviewLimit), *summary.Items[0].Engagement)
	require.Equal(t, int64(summary.Total*(summary.Total-1)/2), summary.Engagement.Value)
}

func TestOverviewPendingSyncsAreDueAndWorkspaceScoped(t *testing.T) {
	s, _, _, account, req := reportFixture(t, "threads")
	ctx := t.Context()
	pub := seedAnalyticsPublication(t, s.db, req.WorkspaceID, "pub", s.now())
	_, err := s.db.NewInsert().Model(&models.Rendition{ID: "owned", PublicationID: pub.ID, SocialAccountID: account.ID, Platform: account.Platform, Status: models.RenditionStatusPublished}).Exec(ctx)
	require.NoError(t, err)
	for i, job := range []struct {
		kind, status, payload string
		delay                 time.Duration
	}{
		{JobTypeAccountSync, jobregistry.StatusPending, `{"account_id":"account-1"}`, 0},
		{JobTypeRenditionSync, jobregistry.StatusProcessing, `{"rendition_id":"owned"}`, time.Hour},
		{JobTypeAccountSync, jobregistry.StatusPending, `{"account_id":"other"}`, 0},
		{JobTypeRenditionSync, jobregistry.StatusProcessing, `{"rendition_id":"foreign"}`, 0},
		{JobTypeAccountSync, jobregistry.StatusPending, `{"account_id": "account-1"}`, time.Hour},
		{JobTypeAccountSync, jobregistry.StatusPending, `malformed`, 0},
		{JobTypeAccountSync, "completed", `{"account_id":"account-1"}`, 0},
		{JobTypeSweep, jobregistry.StatusPending, `{}`, 0},
	} {
		_, err = s.db.NewInsert().Model(&models.Job{ID: fmt.Sprintf("job-%d", i), Type: job.kind, Status: job.status, Payload: job.payload, RunAt: s.now().Add(job.delay)}).Exec(ctx)
		require.NoError(t, err)
	}
	overview, err := s.Overview(ctx, account.WorkspaceID, 30)
	require.NoError(t, err)
	require.Equal(t, 2, overview.PendingSyncs)
}

func TestThreadsRepostExcludedBeforeTotalsAndReportPaging(t *testing.T) {
	ctx := t.Context()
	s, imports, adapter, account, req := reportFixture(t, "threads")
	importedOverviewMeasurement(t, s, account, "c", `{"views":42}`)
	_, err := s.db.NewUpdate().Model((*models.ImportedPost)(nil)).
		Set("origin = ?", platform.ImportedPostOriginRepost).Where("id = ?", "c").Exec(ctx)
	require.NoError(t, err)
	overview, err := s.Overview(ctx, req.WorkspaceID, 30)
	require.NoError(t, err)
	require.NotNil(t, overview.Imported)
	require.Equal(t, 2, overview.Imported.Total)
	require.Zero(t, overview.Imported.Measured)
	eligible, _, err := s.scheduledPosts(ctx, account, importedSync{Started: s.now()}, s.now())
	require.NoError(t, err)
	require.Len(t, eligible, 2)
	report, err := s.ImportedReport(ctx, imports, req)
	require.NoError(t, err)
	require.Empty(t, report.NextAfter)
	require.Len(t, adapter.received, 2)
	for _, read := range adapter.received {
		require.NotContains(t, read.ExternalIDs, "remote-c")
	}
}

func seedPreviousImportReceipt(t *testing.T, s *Service, previous models.SocialAccount) models.Rendition {
	t.Helper()
	previous.ID, previous.Slug = "before-reconnect", "earlier"
	_, err := s.db.NewInsert().Model(&previous).Value("is_active", "?", false).Exec(t.Context())
	require.NoError(t, err)
	pub := seedAnalyticsPublication(t, s.db, previous.WorkspaceID, "published-before-reconnect", s.now())
	r := models.Rendition{
		ID: "old-rendition", PublicationID: pub.ID, SocialAccountID: previous.ID, Platform: previous.Platform,
		TargetKey: previous.Platform, Status: models.RenditionStatusPublished, ExternalID: "remote-a",
	}
	_, err = s.db.NewInsert().Model(&r).Exec(t.Context())
	require.NoError(t, err)
	return r
}

func TestImportedOverviewReconnectedChannelExcludesAllReceiptTypes(t *testing.T) {
	ctx := t.Context()
	s, imports, adapter, account, req := reportFixture(t, "threads")
	previous := account
	previous.AccountUsername = "former-name"
	r := seedPreviousImportReceipt(t, s, previous)
	_, err := s.db.NewInsert().Model(&models.RenditionSegment{
		ID: "old-segment", RenditionID: r.ID, PublicationSegmentID: "segment", ExternalID: "remote-b", Status: models.RenditionStatusPublished,
	}).Exec(ctx)
	require.NoError(t, err)
	_, err = s.db.NewInsert().Model(&models.ProviderWriteAttempt{
		ID: "attempt", OperationID: "send", AttemptNumber: 1, WorkspaceID: account.WorkspaceID, SocialAccountID: r.SocialAccountID,
		TargetKey: r.TargetKey, Provider: r.Platform, Operation: "publish", PayloadFingerprint: "sha256:fixture", Status: "accepted", SubmissionState: "accepted", RetrySafety: "never",
	}).Exec(ctx)
	require.NoError(t, err)
	_, err = s.db.NewInsert().Model(&models.ProviderDelivery{
		ID: "old-delivery", WorkspaceID: account.WorkspaceID, PublicationID: r.PublicationID, RenditionID: r.ID,
		SocialAccountID: r.SocialAccountID, TargetKey: r.TargetKey, Provider: r.Platform, State: "live",
		CurrentAttemptID: "attempt", CurrentAttemptNumber: 1, CurrentAttemptCreatedAt: s.now(), ExternalID: "remote-c",
	}).Exec(ctx)
	require.NoError(t, err)
	importedOverviewMeasurement(t, s, account, "a", `{"views":20}`)
	overview, err := s.Overview(ctx, req.WorkspaceID, 30)
	require.NoError(t, err)
	require.Equal(t, 1, overview.Summary.Published)
	require.Nil(t, overview.Imported, "all three provider ids belong to the prior connection")
	eligible, _, err := s.scheduledPosts(ctx, account, importedSync{Started: s.now()}, s.now())
	require.NoError(t, err)
	require.Empty(t, eligible)
	report, err := s.ImportedReport(ctx, imports, req)
	require.NoError(t, err)
	require.Empty(t, report.Posts)
	require.Empty(t, adapter.received)
}

func TestImportedOverviewReconnectedChannelRequiresSameDestination(t *testing.T) {
	for name, change := range map[string]func(*models.SocialAccount){
		"same username different owner": func(a *models.SocialAccount) { a.AccountID = "other-owner" },
		"missing provider id":           func(a *models.SocialAccount) { a.AccountID = "" },
		"other platform":                func(a *models.SocialAccount) { a.Platform = "threads" },
		"other instance":                func(a *models.SocialAccount) { a.InstanceURL = "https://different.example" },
		"other login mode":              func(a *models.SocialAccount) { a.CapabilityState = `{"connection_type":"instagram_login"}` },
		"other workspace":               func(a *models.SocialAccount) { a.WorkspaceID = "another" },
	} {
		t.Run(name, func(t *testing.T) {
			s, _, _, account, req := reportFixture(t, "instagram")
			previous := account
			change(&previous)
			seedPreviousImportReceipt(t, s, previous)
			overview, err := s.Overview(t.Context(), req.WorkspaceID, 30)
			require.NoError(t, err)
			require.NotNil(t, overview.Imported)
			require.Equal(t, 3, overview.Imported.Total)
			posts, err := s.reportPage(t.Context(), req, account, s.now())
			require.NoError(t, err)
			require.Len(t, posts, 3)
		})
	}
}

func TestImportedOverviewReconnectedYouTubeRecognizesRetiredDestination(t *testing.T) {
	s, _, _, account, req := reportFixture(t, "youtube")
	previous := account
	previous.AccountID = dataretention.RetiredYouTubeIdentity(account.WorkspaceID, account.AccountID)
	seedPreviousImportReceipt(t, s, previous)
	overview, err := s.Overview(t.Context(), req.WorkspaceID, 30)
	require.NoError(t, err)
	require.NotNil(t, overview.Imported)
	require.Equal(t, 2, overview.Imported.Total)
	posts, err := s.reportPage(t.Context(), req, account, s.now())
	require.NoError(t, err)
	require.Len(t, posts, 2)
	require.Equal(t, []string{"c", "b"}, []string{posts[0].ID, posts[1].ID})
}
