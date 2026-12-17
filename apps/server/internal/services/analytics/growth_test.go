package analytics

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/openpost/backend/internal/jobregistry"
	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/stretchr/testify/require"
)

func TestGrowthProjectionNeedsActualComparableObservations(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	published := now.Add(-10 * 24 * time.Hour)
	var series growthSeries
	for _, sample := range []growthSample{
		{now, "views", "api", 110},
		{now.Add(-38 * time.Minute), "views", "api", 90},
		{now.Add(-52 * time.Minute), "views", "api", 78},
		{now.Add(-55 * time.Minute), "views", "api", 55},
		{now.Add(-time.Hour), "views", "different", 2},
		{now.Add(-24 * time.Hour), "impressions", "api", 24},
		{now.Add(-28 * time.Hour), "views", "api", 12},
		{now.Add(-7 * 24 * time.Hour), "views", "api", 110},
		{published.Add(26 * time.Hour), "views", "api", 23},
		{published.Add(6*time.Hour + 8*time.Minute), "views", "api", 9},
		{published.Add(time.Hour), "views", "api", 0},
	} {
		series.observe(sample, published)
	}
	observed := series.project(now, published)
	require.NotNil(t, observed)
	require.Equal(t, int64(55), *observed.Hour)
	require.InDelta(t, 60, *observed.ViewsPerHour, 0.001, "use actual 55 minute duration")
	require.Nil(t, observed.Day)
	require.Zero(t, *observed.Week)
	require.Zero(t, *observed.FirstHour)
	require.Equal(t, int64(9), *observed.FirstSixHours)
	require.Nil(t, observed.FirstDay)
	stale := series.project(now.Add(13*time.Hour), published)
	require.NotNil(t, stale)
	require.Nil(t, stale.Hour)
	require.Nil(t, stale.Week)
	require.Nil(t, stale.ViewsPerHour)
	require.Zero(t, *stale.FirstHour, "milestones stay valid when a current baseline is unavailable")
}

func TestGrowthProjectionOmitsMissingAndIncompatibleCounters(t *testing.T) {
	for _, test := range []growthHistoryRow{
		{MetricsJSON: `{"views":null}`},
		{MetricsJSON: `{"views":-2}`},
		{MetricsJSON: `{"views":100}`, MetricMetadataJSON: `{"views":{"source":"x","unit":"count","aggregation":"reporting_period_total"}}`},
		{MetricsJSON: `{"views":20}`, MetricMetadataJSON: `{"views":{"source":"x","unit":"milliseconds","aggregation":"lifetime_total"}}`},
		{MetricsJSON: `{"impressions":15}`},
	} {
		_, ok := test.sample("youtube", false)
		require.False(t, ok)
	}
	v := int64(0)
	for _, test := range []growthHistoryRow{
		{VisibilityMetric: "views"},
		{VisibilityMetric: "impressions", Visibility: &v},
		{VisibilityMetric: "unknown", Visibility: &v},
	} {
		_, ok := test.sample("youtube", true)
		require.False(t, ok)
	}
}

func TestGrowthUsesActualDayRateWhenHourlyDataIsMissing(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	published := now.Add(-14 * 24 * time.Hour)
	var series growthSeries
	series.observe(growthSample{now, "impressions", "api", 446}, published)
	series.observe(growthSample{now.Add(-23 * time.Hour), "impressions", "api", 400}, published)
	series.observe(growthSample{now.Add(-7 * 24 * time.Hour), "impressions", "api", 100}, published)
	result := series.project(now, published)
	require.NotNil(t, result)
	require.Equal(t, "impressions", result.VisibilityMetric)
	require.Nil(t, result.Hour)
	require.Equal(t, int64(46), *result.Day)
	require.Equal(t, int64(346), *result.Week)
	require.Equal(t, 2.0, *result.ViewsPerHour)
	require.Nil(t, series.project(now.Add(13*time.Hour), published))
}

func TestImportedGrowthTimingRespectsBackoffAndDisabledRefresh(t *testing.T) {
	s, imports, _, account, _ := reportFixture(t, "threads")
	now := s.now()
	row := importedOverviewRow{
		LastAttemptedAt: now, LastSuccessAt: now,
		ImportStatus: string(platform.NativePostRateLimited), NextEligibleAt: now.Add(2 * time.Hour),
	}
	item := ImportedContent{Platform: account.Platform, PublishedAt: now.Add(-time.Hour)}
	subject := row.growthSubject(item)
	require.Zero(t, s.importedNextSync(subject, growthSeries{}, now))
	s.SetImportedRefresh(imports)
	require.True(t, s.importedNextSync(subject, growthSeries{}, now).Equal(row.NextEligibleAt))
	row.RetryAt = now.Add(3 * time.Hour)
	require.True(t, s.importedNextSync(row.growthSubject(item), growthSeries{}, now).Equal(row.RetryAt))
	row.ReportStatus = string(platform.AnalyticsStatusPermissionRequired)
	require.Zero(t, s.importedNextSync(row.growthSubject(item), growthSeries{}, now))
}

func addGrowthObservations(t *testing.T, s *Service, account models.SocialAccount, id string, samples map[time.Duration]int64) {
	t.Helper()
	for age, value := range samples {
		_, err := s.db.NewInsert().Model(&importedObservation{WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID,
			Platform: account.Platform, ImportedPostID: id, CapturedAt: s.now().Add(-age), Visibility: &value, VisibilityMetric: "views"}).Exec(t.Context())
		require.NoError(t, err)
	}
}

func TestGrowthOverviewCombinesAuthorizedPopulationsBeforePagination(t *testing.T) {
	ctx := t.Context()
	s, imports, adapter, account, req := reportFixture(t, "threads")
	s.SetImportedRefresh(imports)
	now := s.now().Truncate(time.Second)
	s.now = func() time.Time { return now }
	const age = 8 * 24 * time.Hour
	_, err := s.db.NewUpdate().Model((*models.PostImportState)(nil)).Set("import_watermark = ?", now.Add(-age)).Where("social_account_id = ?", account.ID).Exec(ctx)
	require.NoError(t, err)
	_, err = s.db.NewUpdate().Model((*models.ImportedPost)(nil)).Set("published_at = ?", now.Add(-age)).Where("social_account_id = ?", account.ID).Exec(ctx)
	require.NoError(t, err)
	importedOverviewMeasurement(t, s, account, "a", `{"views":360}`)
	importedOverviewMeasurement(t, s, account, "b", `{"views":7}`)
	addGrowthObservations(t, s, account, "a", map[time.Duration]int64{
		0: 360, time.Hour: 300, 24 * time.Hour: 120, 7 * 24 * time.Hour: 50, age - 6*time.Hour: 17, age - time.Hour: 0,
	})
	addGrowthObservations(t, s, account, "b", map[time.Duration]int64{0: 7, time.Hour: 10})
	// This provider post is already represented by its published rendition.
	addGrowthObservations(t, s, account, "c", map[time.Duration]int64{0: 9999, time.Hour: 0})

	for _, id := range []string{"c", "d"} {
		pub := seedAnalyticsPublication(t, s.db, account.WorkspaceID, "pub-"+id, now.Add(-age+time.Hour))
		r := models.Rendition{ID: "managed-" + id, PublicationID: pub.ID, SocialAccountID: account.ID, Platform: account.Platform,
			Status: models.RenditionStatusPublished, ExternalID: "remote-" + id, ExternalURL: "javascript:bad"}
		_, err = s.db.NewInsert().Model(&r).Exec(ctx)
		require.NoError(t, err)
		samples := map[time.Duration]int64{0: 0, time.Hour: 0}
		if id == "c" {
			samples = map[time.Duration]int64{0: 600, time.Hour: 510, 24 * time.Hour: 200, 7 * 24 * time.Hour: 125, age - time.Hour: 15, age - 6*time.Hour: 63}
		}
		for offset, value := range samples {
			snapshot := models.AnalyticsRenditionSnapshot{ID: fmt.Sprintf("%s-%d", id, offset), WorkspaceID: account.WorkspaceID,
				PublicationID: pub.ID, RenditionID: r.ID, SocialAccountID: account.ID, Platform: account.Platform,
				MetricsJSON: fmt.Sprintf(`{"views":%d}`, value), CapturedAt: now.Add(-offset)}
			_, err = s.db.NewInsert().Model(&snapshot).Exec(ctx)
			require.NoError(t, err)
		}
		_, err = s.db.NewInsert().Model(&models.AnalyticsSyncState{
			ID: stateID(subjectRendition, r.ID), SubjectType: subjectRendition, SubjectID: r.ID,
			WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID, Platform: account.Platform,
			Status: "ok", MetricsJSON: `{"views":8888}`, LastSuccessAt: now, NextSyncAt: now.Add(20 * time.Minute),
		}).Exec(ctx)
		require.NoError(t, err)
	}
	options := OverviewOptions{Limit: 1, Sort: "newest"}
	dashboard, err := s.OverviewWithOptions(ctx, req.WorkspaceID, 30, options)
	require.NoError(t, err)
	require.NotNil(t, dashboard.Growth)
	require.Len(t, dashboard.Content, 1)
	require.NotNil(t, dashboard.Content[0].Growth)
	require.Equal(t, 2, dashboard.Imported.Total)
	require.Equal(t, 2, dashboard.ContentTotal)
	growth := dashboard.Growth
	require.Equal(t, MetricSummary{Measured: 2, Value: 90}, growth.Managed.Hour)
	require.Equal(t, MetricSummary{Measured: 2, Value: 57}, growth.Imported.Hour)
	require.Equal(t, MetricSummary{Measured: 4, Value: 147}, growth.All.Hour)
	require.Equal(t, MetricSummary{Measured: 2, Value: 640}, growth.All.Day)
	require.Equal(t, MetricSummary{Measured: 2, Value: 785}, growth.All.Week)
	require.Len(t, growth.All.Rising, 2)
	require.Equal(t, "managed-c", growth.All.Rising[0].ID)
	require.Equal(t, 90.0, growth.All.Rising[0].ViewsPerHour)
	require.Empty(t, growth.All.Rising[0].ExternalURL)
	require.Equal(t, "a", growth.All.Rising[1].ID)
	require.Equal(t, "private text", growth.All.Rising[1].Title)
	require.Zero(t, *growth.Imported.Rising[0].FirstHour)
	require.Equal(t, int64(17), *growth.Imported.Rising[0].FirstSixHours)
	require.Equal(t, int64(50), *growth.Imported.Rising[0].FirstDay)
	require.Equal(t, int64(125), *growth.Managed.Rising[0].FirstDay)
	require.Equal(t, int64(-3), *dashboard.Imported.Items[1].Growth.Hour)
	require.Equal(t, now, *growth.All.LastCollectedAt)
	require.Equal(t, now.Add(20*time.Minute), *growth.All.NextSyncAt)
	require.Equal(t, now.Add(12*time.Hour), *growth.Imported.NextSyncAt)
	require.NotEmpty(t, dashboard.ContentNextCursor)
	options.Cursor = dashboard.ContentNextCursor
	next, err := s.OverviewWithOptions(ctx, req.WorkspaceID, 30, options)
	require.NoError(t, err)
	require.Nil(t, next.Growth)
	require.Nil(t, next.Imported)
	require.NotNil(t, next.Content[0].Growth)
	for _, filter := range []OverviewOptions{{AccountID: "other"}, {From: "2026-08-31", To: "2026-09-01"}} {
		filtered, err := s.OverviewWithOptions(ctx, req.WorkspaceID, 30, filter)
		require.NoError(t, err)
		require.Zero(t, filtered.Growth.All.Hour.Measured)
		require.Empty(t, filtered.Growth.All.Rising)
	}
	_, err = s.db.NewUpdate().Model((*models.PostImportState)(nil)).Set("enabled = ?", false).Where("social_account_id = ?", account.ID).Exec(ctx)
	require.NoError(t, err)
	disabled, err := s.Overview(ctx, req.WorkspaceID, 30)
	require.NoError(t, err)
	require.Nil(t, disabled.Imported)
	require.Equal(t, disabled.Growth.Managed, disabled.Growth.All)
	require.Empty(t, adapter.received)
}

func TestGrowthIncludesImportsOutsideTheVisibleCap(t *testing.T) {
	s, _, _, account, req := reportFixture(t, "threads")
	now := s.now().Truncate(time.Second)
	s.now = func() time.Time { return now }
	posts := make([]models.ImportedPost, 0, importedOverviewLimit)
	for n := range importedOverviewLimit {
		id := fmt.Sprintf("recent-%03d", n)
		posts = append(posts, models.ImportedPost{ID: id, WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID, Platform: account.Platform, ProviderPostID: id,
			Origin: platform.ImportedPostOriginExternal, PublishedAt: now.Add(-time.Hour), FirstSeenAt: now, LastSeenAt: now})
	}
	_, err := s.db.NewInsert().Model(&posts).Exec(t.Context())
	require.NoError(t, err)
	addGrowthObservations(t, s, account, "a", map[time.Duration]int64{0: 100, 55 * time.Minute: 45})
	result, err := s.OverviewWithOptions(t.Context(), req.WorkspaceID, 7, OverviewOptions{Sort: "newest"})
	require.NoError(t, err)
	require.Equal(t, importedOverviewLimit+3, result.Imported.Total)
	require.Len(t, result.Imported.Items, importedOverviewLimit)
	for _, item := range result.Imported.Items {
		require.NotEqual(t, "a", item.ID)
	}
	require.Equal(t, MetricSummary{Value: 55, Measured: 1}, result.Growth.All.Hour)
	require.Len(t, result.Growth.Imported.Rising, 1)
	require.Equal(t, "a", result.Growth.Imported.Rising[0].ID)
	require.Nil(t, result.Growth.Imported.NextSyncAt)
}

func TestGrowthCountsOnlyTheCurrentWorkspaceImportContinuation(t *testing.T) {
	s, _, _, account, req := reportFixture(t, "threads")
	for _, id := range []string{account.ID, "unrelated"} {
		body, err := json.Marshal(map[string]string{"account_id": id})
		require.NoError(t, err)
		_, err = s.db.NewInsert().Model(&models.Job{ID: id, ScopeID: account.WorkspaceID, Type: jobregistry.TypeAnalyticsImported, Status: jobregistry.StatusPending, Payload: string(body), RunAt: s.now().Add(time.Minute)}).Exec(t.Context())
		require.NoError(t, err)
	}
	result, err := s.Overview(t.Context(), req.WorkspaceID, 30)
	require.NoError(t, err)
	require.Equal(t, 1, result.PendingSyncs)
}

func TestGrowthHistoryRespectsRetentionActivationAndFutureSamples(t *testing.T) {
	for _, tc := range []struct {
		provider  string
		retention time.Duration
	}{
		{"threads", 90 * 24 * time.Hour},
		{"youtube", 22 * 24 * time.Hour},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			s, _, _, account, req := reportFixture(t, tc.provider)
			now := s.now().Truncate(time.Second)
			s.now = func() time.Time { return now }
			age := tc.retention + time.Hour
			addGrowthObservations(t, s, account, "a", map[time.Duration]int64{
				-time.Hour: 1_000_000, 0: 400, time.Hour: 380, 24 * time.Hour: 160, age - 6*time.Hour: 30, tc.retention: 10,
			})
			subject := growthSubject{id: "a", accountID: account.ID, platform: account.Platform, published: now.Add(-age)}
			read := func() *PostGrowth {
				t.Helper()
				series, err := s.readGrowthBatch(t.Context(), req.WorkspaceID, now, []growthSubject{subject}, true)
				require.NoError(t, err)
				return series[0].project(now, subject.published)
			}
			detail := read()
			require.NotNil(t, detail)
			require.Equal(t, int64(20), *detail.Hour)
			require.Equal(t, int64(240), *detail.Day)
			require.Nil(t, detail.FirstHour, "sample exactly at the expiry boundary must stay hidden")
			require.Equal(t, int64(30), *detail.FirstSixHours)
			subject.activated = now.Add(-30 * time.Minute)
			require.Nil(t, read(), "no baseline may predate reactivation")
			subject.activated = time.Time{}
			subject.accountID = "foreign"
			require.Nil(t, read())
		})
	}
}

func TestGrowthRanksOnlyTheFiveFastestPositiveRates(t *testing.T) {
	now := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	summary := GrowthSummary{}
	for _, n := range []int{4, 7, 2, 3, 8, -9, 1, 0, 6, 5} {
		rate := float64(n)
		subject := growthSubject{id: fmt.Sprint(n), next: now.Add(-time.Minute)}
		summary.add(subject, &PostGrowth{ViewsPerHour: &rate}, now)
	}
	require.Len(t, summary.Rising, 5)
	for i, item := range summary.Rising {
		require.Equal(t, float64(8-i), item.ViewsPerHour)
	}
	require.Nil(t, summary.NextSyncAt)
	require.Nil(t, summary.LastCollectedAt)
}

func TestImportedNextCollectionIncludesPendingFirstRead(t *testing.T) {
	ctx := t.Context()
	s, imports, _, account, req := reportFixture(t, "threads")
	s.SetImportedRefresh(imports)
	now := s.now().UTC().Truncate(time.Microsecond)
	s.now = func() time.Time { return now }
	next := now.Add(4 * time.Minute)
	require.NoError(t, s.ScheduleSweep(ctx, next))
	importedOverviewMeasurement(t, s, account, "a", `{"views":100}`)
	overview, err := s.Overview(ctx, req.WorkspaceID, 30)
	require.NoError(t, err)
	require.NotNil(t, overview.Growth)
	require.Equal(t, &next, overview.Growth.Imported.NextSyncAt)
	require.Equal(t, &next, overview.Growth.All.NextSyncAt)
	retry := now.Add(3 * time.Hour)
	_, err = s.db.NewUpdate().Model((*models.PostImportState)(nil)).
		Set("status=?, next_eligible_at=?", platform.NativePostRateLimited, retry).
		Where("social_account_id=?", account.ID).Exec(ctx)
	require.NoError(t, err)
	blocked, err := s.Overview(ctx, req.WorkspaceID, 30)
	require.NoError(t, err)
	require.Equal(t, &retry, blocked.Growth.Imported.NextSyncAt)
}
