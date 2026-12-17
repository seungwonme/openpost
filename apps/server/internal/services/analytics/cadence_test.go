package analytics

import (
	"fmt"
	"testing"
	"time"

	"github.com/openpost/backend/internal/jobregistry"
	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/stretchr/testify/require"
)

func TestAdaptiveCadenceAndCooldown(t *testing.T) {
	for _, tc := range []struct{ age, want time.Duration }{
		{0, 15 * time.Minute}, {6*time.Hour - time.Second, 15 * time.Minute}, {6 * time.Hour, 30 * time.Minute},
		{24 * time.Hour, time.Hour}, {72 * time.Hour, 3 * time.Hour}, {7 * 24 * time.Hour, 12 * time.Hour}, {30 * 24 * time.Hour, 72 * time.Hour},
	} {
		require.Equal(t, tc.want, postRefreshInterval(tc.age))
		require.Equal(t, tc.want, importedPostDelay(tc.age, false, false, false))
	}
	require.Equal(t, 30*time.Minute, importedPostDelay(45*24*time.Hour, true, false, false))
	require.Equal(t, 15*time.Minute, importedPostDelay(0, true, false, false))
	require.Equal(t, 24*time.Hour, importedPostDelay(time.Hour, false, true, true))
	require.False(t, visibilityJump(10, 30, time.Minute))
	require.False(t, visibilityJump(1000, 900, time.Hour))
	require.False(t, visibilityJump(0, 5000, 5*24*time.Hour))
	require.True(t, visibilityJump(1000, 1350, time.Hour))
}

func TestAdaptivePassAndJobReplay(t *testing.T) {
	ctx := t.Context()
	s, imports, adapter, account, _ := reportFixture(t, "instagram")
	s.SetImportedRefresh(imports)
	start := s.now().UTC().Truncate(time.Microsecond)
	now := start
	s.now = func() time.Time { return now }
	for i := 0; i < 20; i++ {
		id := fmt.Sprintf("extra-%02d", i)
		_, err := s.db.NewInsert().Model(&models.ImportedPost{
			ID: id, WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID, Platform: account.Platform,
			ProviderPostID: "provider-" + id, PublishedAt: start.Add(-90 * 24 * time.Hour), FirstSeenAt: start, LastSeenAt: start, Origin: platform.ImportedPostOriginExternal,
		}).Exec(ctx)
		require.NoError(t, err)
	}
	count, err := s.RefreshWorkspace(ctx, account.WorkspaceID)
	require.NoError(t, err)
	require.Equal(t, 2, count, "one account job plus the independent import job")
	var first string
	for i := 0; i < 3; i++ {
		var jobs []models.Job
		require.NoError(t, s.db.NewSelect().Model(&jobs).Where("type=? AND status=?", JobTypeImportedSync, jobregistry.StatusPending).Scan(ctx))
		require.Len(t, jobs, 1)
		job := jobs[0]
		if i == 0 {
			first = job.Payload
		}
		_, err = s.db.NewUpdate().Model(&job).Set("status=?", jobregistry.StatusProcessing).WherePK().Exec(ctx)
		require.NoError(t, err)
		now = job.RunAt.Add(time.Second)
		require.NoError(t, s.HandleJob(ctx, job.Type, job.Payload))
		_, err = s.db.NewUpdate().Model(&job).Set("status=?", jobregistry.StatusCompleted).WherePK().Exec(ctx)
		require.NoError(t, err)
		require.Len(t, adapter.received, min(23, 10*(i+1)))
		q, err := s.enqueueImportedJobs(ctx, []models.SocialAccount{account}, true, now)
		require.NoError(t, err)
		require.Zero(t, q)
	}
	require.NoError(t, s.HandleJob(ctx, JobTypeImportedSync, first))
	seen := map[string]bool{}
	require.Len(t, adapter.received, 23)
	for _, r := range adapter.received {
		require.Len(t, r.ExternalIDs, 1)
		require.False(t, seen[r.ExternalIDs[0]])
		seen[r.ExternalIDs[0]] = true
	}
	now = now.Add(time.Hour)
	require.True(t, runImportJob(t, s, account, false))
	require.Len(t, adapter.received, 26, "only the three 2-day-old posts are due")
}

func TestAdaptiveRevalidatesBeforeProviderIO(t *testing.T) {
	for _, reason := range []string{"disconnect", "reactivation", "rate", "disabled", "revoked_feature"} {
		t.Run(reason, func(t *testing.T) {
			s, imports, adapter, account, _ := reportFixture(t, "threads")
			s.SetImportedRefresh(imports)
			ctx := t.Context()
			queued, err := s.enqueueImportedJobs(ctx, []models.SocialAccount{account}, false, s.now())
			require.NoError(t, err)
			require.Equal(t, 1, queued)
			var job models.Job
			require.NoError(t, s.db.NewSelect().Model(&job).Where("type=?", JobTypeImportedSync).Scan(ctx))
			switch reason {
			case "disconnect":
				_, err = s.db.NewUpdate().Model(&account).Set("is_active=?", false).WherePK().Exec(ctx)
			case "reactivation":
				_, err = s.db.NewUpdate().Model((*models.PostImportState)(nil)).Set("id=?", "other").Where("social_account_id=?", account.ID).Exec(ctx)
			case "rate":
				_, err = s.db.NewUpdate().Model((*models.PostImportState)(nil)).Set("status=?, next_eligible_at=?", platform.NativePostRateLimited, s.now().Add(time.Hour)).Where("social_account_id=?", account.ID).Exec(ctx)
			case "disabled":
				s.SetImportedRefresh(nil)
			case "revoked_feature":
				s.SetFeatureGate(nil)
			}
			require.NoError(t, err)
			require.NoError(t, s.HandleJob(ctx, job.Type, job.Payload))
			require.Empty(t, adapter.received)
		})
	}
}

func TestAdaptiveVisibilityJumpUsesTwoRealObservations(t *testing.T) {
	ctx := t.Context()
	s, imports, _, account, _ := reportFixture(t, "threads")
	s.SetImportedRefresh(imports)
	now := s.now().UTC().Truncate(time.Microsecond)
	for i, views := range []int64{1000, 1500} {
		_, err := s.db.ExecContext(ctx, "INSERT INTO analytics_imported_history (workspace_id,social_account_id,platform,imported_post_id,captured_at,visibility_metric,visibility) VALUES (?,?,?,?,?,?,?)", account.WorkspaceID, account.ID, account.Platform, "a", now.Add(time.Duration(i-1)*time.Hour), "views", views)
		require.NoError(t, err)
	}
	hot, err := s.acceleratingImports(ctx, account, now)
	require.NoError(t, err)
	require.Equal(t, map[string]bool{"a": true}, hot)
	hot, err = s.acceleratingImports(ctx, account, now.Add(25*time.Hour))
	require.NoError(t, err)
	require.Empty(t, hot)
}

func TestAdaptiveAccountDoesNotBackOffWhenUnchanged(t *testing.T) {
	ctx := t.Context()
	s, imports, _, account, _ := reportFixture(t, "threads")
	require.Equal(t, accountCadence, s.accountInterval("threads"))
	s.SetImportedRefresh(imports)
	require.Equal(t, accountCadence, s.accountInterval("x"))
	require.Zero(t, s.renditionInterval("x", 31*24*time.Hour))
	start := s.now().Truncate(time.Microsecond)
	for i := 0; i < 4; i++ {
		now := start.Add(time.Duration(i) * time.Hour)
		s.now = func() time.Time { return now }
		require.NoError(t, s.recordAccountSuccess(ctx, account, platform.AnalyticsValues{"followers": 4}, nil))
		state, err := s.loadState(ctx, subjectAccount, account.ID)
		require.NoError(t, err)
		require.Equal(t, time.Hour, state.NextSyncAt.Sub(now))
	}
}

func TestAdaptiveLocalLimitsAndRecovery(t *testing.T) {
	now := time.Now().UTC()
	state := &models.AnalyticsSyncState{Status: string(platform.AnalyticsStatusPermissionRequired), NextSyncAt: now.Add(time.Hour), ErrorCode: "feature_disabled"}
	allowed, err := retryCollection(state, now, false)
	require.NoError(t, err)
	require.True(t, allowed)
	state.ErrorCode = "provider_refused"
	allowed, err = retryCollection(state, now, true)
	require.NoError(t, err)
	require.False(t, allowed)
	state.Status = string(platform.AnalyticsStatusRateLimited)
	allowed, err = retryCollection(state, now, true)
	require.NoError(t, err)
	require.False(t, allowed)
	candidates := func() []dueImport {
		return []dueImport{{row: reportCandidate{ID: "old", LastAttemptedAt: now.Add(-48 * time.Hour)}}, {row: reportCandidate{ID: "new"}}, {row: reportCandidate{ID: "rising", LastAttemptedAt: now.Add(-time.Hour)}, hot: true}}
	}
	require.Len(t, budgetedImports(candidates(), 59, 80, false), 3)
	require.Len(t, budgetedImports(candidates(), 60, 80, false), 2)
	require.Len(t, budgetedImports(candidates(), 60, 80, true), 3)
	require.Len(t, budgetedImports(candidates(), 79, 80, true), 1)
	require.Empty(t, budgetedImports(candidates(), 80, 80, true))
	require.True(t, privateTikTokUpload(models.Rendition{Platform: "tiktok", SettingsJSON: `{"privacy_level":"SELF_ONLY"}`}, []string{"post-receipt"}))
	require.False(t, privateTikTokUpload(models.Rendition{Platform: "tiktok", SettingsJSON: `{"privacy_level":"SELF_ONLY"}`}, []string{"12345"}))
}

func TestFirstEmptyResponseDoesNotPollEverySweep(t *testing.T) {
	s, imports, _, account, _ := reportFixture(t, "threads")
	s.SetImportedRefresh(imports)
	ctx := t.Context()
	at := s.now().Truncate(time.Microsecond)
	for _, id := range []string{"a", "b", "c"} {
		_, err := s.db.NewInsert().Model(&models.AnalyticsSyncState{
			ID: stateID(subjectImportedPost, id), SubjectID: id, SubjectType: subjectImportedPost, WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID, Platform: account.Platform,
			Status: "ok", LastAttemptedAt: at, LastSuccessAt: at, MetricsJSON: "{}", MetricMetadataJSON: "{}",
		}).Exec(ctx)
		require.NoError(t, err)
	}
	next := at.Add(2 * time.Hour)
	page, _, err := s.scheduledPosts(ctx, account, importedSync{Started: next}, next)
	require.NoError(t, err)
	require.Empty(t, page)
	next = at.Add(24 * time.Hour)
	page, _, err = s.scheduledPosts(ctx, account, importedSync{Started: next}, next)
	require.NoError(t, err)
	require.Len(t, page, 3)
}
