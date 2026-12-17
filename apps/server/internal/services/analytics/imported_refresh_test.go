package analytics

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/stretchr/testify/require"
)

// Run an admitted page once, keeping the real queue identity until it completes.
func runImportJob(t *testing.T, s *Service, account models.SocialAccount, manual bool) bool {
	t.Helper()
	ctx := t.Context()
	if s.importedRefresh == nil {
		return false
	}
	n, err := s.enqueueImportedJobs(ctx, []models.SocialAccount{account}, manual, s.now())
	require.NoError(t, err)
	if n == 0 {
		return false
	}
	require.Equal(t, 1, n)
	again, err := s.enqueueImportedJobs(ctx, []models.SocialAccount{account}, manual, s.now())
	require.NoError(t, err)
	require.Zero(t, again)
	var job models.Job
	require.NoError(t, s.db.NewSelect().Model(&job).Where("type = ? AND status = ?", JobTypeImportedSync, "pending").Scan(ctx))
	require.NoError(t, s.HandleJob(ctx, job.Type, job.Payload))
	_, err = s.db.NewUpdate().Model(&job).Set("status = ?", "completed").WherePK().Exec(ctx)
	require.NoError(t, err)
	return true
}
func TestImportedRefreshIndependentOfAccountAndNewBeforeStale(t *testing.T) {
	s, imports, adapter, account, _ := reportFixture(t, "threads")
	ctx := t.Context()
	start := s.now()
	now := start
	s.now = func() time.Time { return now }
	for _, id := range []string{"d", "e"} {
		_, err := s.db.NewInsert().Model(&models.ImportedPost{
			ID: id, WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID, Platform: account.Platform,
			ProviderPostID: "remote-" + id, Origin: platform.ImportedPostOriginExternal, Text: "test",
			PublishedAt: now.Add(-time.Hour), FirstSeenAt: now, LastSeenAt: now,
		}).Exec(ctx)
		require.NoError(t, err)
	}
	require.NoError(t, s.syncAccount(ctx, account.ID))
	require.Empty(t, adapter.received, "no opt-in from the operator")
	require.False(t, runImportJob(t, s, account, false))
	s.SetImportedRefresh(imports)
	require.NoError(t, s.syncAccount(ctx, account.ID))
	require.Empty(t, adapter.received, "account collection no longer drives post reads")
	require.True(t, runImportJob(t, s, account, false))
	require.Len(t, adapter.received, 5)
	require.Equal(t, []string{"remote-e"}, adapter.received[0].ExternalIDs)
	now = start.Add(15*time.Minute - time.Second)
	require.False(t, runImportJob(t, s, account, false))
	now = start.Add(15 * time.Minute)
	require.True(t, runImportJob(t, s, account, false))
	require.Len(t, adapter.received, 7)
	require.Equal(t, []string{"remote-e"}, adapter.received[5].ExternalIDs)
	now = start.Add(time.Hour)
	require.True(t, runImportJob(t, s, account, false))
	require.Len(t, adapter.received, 12)
}

func TestImportedRefreshHonorsAccountAndImportGates(t *testing.T) {
	for _, mode := range []string{"x", "disabled", "analytics-disabled", "old-youtube", "account-failed", "missing-scope", "rate-limited", "permission"} {
		t.Run(mode, func(t *testing.T) {
			provider := "youtube"
			if mode == "x" {
				provider = mode
			}
			s, imports, adapter, account, _ := reportFixture(t, provider)
			s.SetImportedRefresh(imports)
			ctx := t.Context()
			switch mode {
			case "disabled":
				require.NoError(t, imports.Disable(ctx, account.WorkspaceID, account.ID))
			case "analytics-disabled":
				s.SetFeatureGate(nil)
			case "old-youtube":
				start := s.now()
				s.now = func() time.Time { return start.Add(23 * 24 * time.Hour) }
			case "account-failed":
				adapter.accountErr = errors.New("account read failed")
			case "missing-scope":
				adapter.support.ContentRequiredScopes = []string{"not_granted"}
			case "rate-limited", "permission":
				status := platform.NativePostPermissionRequired
				if mode == "rate-limited" {
					status = platform.NativePostRateLimited
				}
				_, err := s.db.NewUpdate().Model((*models.PostImportState)(nil)).
					Set("status = ?, next_eligible_at = ?", status, s.now().Add(time.Hour)).
					Where("social_account_id = ?", account.ID).Exec(ctx)
				require.NoError(t, err)
			}
			require.NoError(t, s.syncAccount(ctx, account.ID))
			require.Empty(t, adapter.received)
			require.False(t, runImportJob(t, s, account, false))
		})
	}
}

func TestImportedRefreshSkipsFreshNeighborsAndRespectsExistingClaim(t *testing.T) {
	s, imports, adapter, account, req := reportFixture(t, "threads")
	ctx := t.Context()
	// Populate only the middle row through the ordinary operator report.
	req.After, req.Limit = "c", 1
	_, err := s.ImportedReport(ctx, imports, req)
	require.NoError(t, err)
	require.Len(t, adapter.received, 1)
	require.Equal(t, []string{"remote-b"}, adapter.received[0].ExternalIDs)
	s.SetImportedRefresh(imports)
	require.True(t, runImportJob(t, s, account, false))
	require.Len(t, adapter.received, 3, "a fresh neighbor must not consume the page or prevent later reads")
	require.Equal(t, []string{"remote-c"}, adapter.received[1].ExternalIDs)
	require.Equal(t, []string{"remote-a"}, adapter.received[2].ExternalIDs)
	require.False(t, runImportJob(t, s, account, true), "manual refresh also respects fresh observations")
	at := s.now().UTC().Truncate(time.Microsecond)
	require.NoError(t, s.reserveReport(ctx, account, at))
	now := at.Add(time.Minute)
	s.now = func() time.Time { return now }
	require.False(t, runImportJob(t, s, account, false), "an active provider lease must prevent another request")
}

func TestImportedReportsAndRefreshSkipLaterManagedReceipts(t *testing.T) {
	s, imports, adapter, account, req := reportFixture(t, "tiktok")
	ctx := t.Context()
	s.SetImportedRefresh(imports)
	_, err := s.db.NewUpdate().Model((*models.ImportedPost)(nil)).
		Set("provider_post_id = ?", "7300000000000000001").Where("id = ?", "b").Exec(ctx)
	require.NoError(t, err)
	// The middle row acquired a managed TikTok receipt after import. Another
	// account has a receipt matching the oldest post, which remains eligible.
	for _, row := range []struct{ accountID, externalID string }{
		{account.ID, "https://www.tiktok.com/@owner/video/7300000000000000001"},
		{"another", "remote-a"},
	} {
		pub := seedAnalyticsPublication(t, s.db, account.WorkspaceID, "pub-"+row.accountID, s.now())
		_, err := s.db.NewInsert().Model(&models.Rendition{
			ID: "rend-" + row.accountID, PublicationID: pub.ID, SocialAccountID: row.accountID,
			Platform: account.Platform, Status: models.RenditionStatusPublished, ExternalID: row.externalID,
		}).Exec(ctx)
		require.NoError(t, err)
	}
	req.After = "b"
	_, err = s.ImportedReport(ctx, imports, req)
	require.ErrorContains(t, err, "cursor")
	require.Empty(t, adapter.received)
	req.After, req.Limit = "", 1
	report, err := s.ImportedReport(ctx, imports, req)
	require.NoError(t, err)
	require.Equal(t, "c", report.NextAfter)
	require.True(t, runImportJob(t, s, account, false))
	require.Len(t, adapter.received, 2)
	require.Equal(t, []string{"remote-c"}, adapter.received[0].ExternalIDs)
	require.Equal(t, []string{"remote-a"}, adapter.received[1].ExternalIDs)
}

func TestImportedRefreshDoesNotClaimBudgetForManagedPosts(t *testing.T) {
	s, imports, adapter, account, req := reportFixture(t, "instagram")
	ctx := t.Context()
	s.SetImportedRefresh(imports)
	for _, id := range []string{"a", "b", "c"} {
		pub := seedAnalyticsPublication(t, s.db, account.WorkspaceID, "pub-"+id, s.now())
		_, err := s.db.NewInsert().Model(&models.Rendition{
			ID: "rend-" + id, PublicationID: pub.ID, SocialAccountID: account.ID, Platform: account.Platform,
			Status: models.RenditionStatusPublished, ExternalID: "remote-" + id,
		}).Exec(ctx)
		require.NoError(t, err)
	}
	require.NoError(t, s.syncAccount(ctx, account.ID))
	require.False(t, runImportJob(t, s, account, false))
	report, err := s.ImportedReport(ctx, imports, req)
	require.NoError(t, err)
	require.Empty(t, report.Posts)
	require.Empty(t, report.NextAfter)
	require.Empty(t, adapter.received)
}

func TestImportedRefreshStopsOnFirstFailureAndKeepsAccountSuccess(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusTooManyRequests} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			s, imports, adapter, account, _ := reportFixture(t, "instagram")
			s.SetImportedRefresh(imports)
			adapter.account = platform.AnalyticsValues{platform.MetricFollowers: 4}
			adapter.onRead = func() error {
				return &platform.HTTPError{StatusCode: status, RetryAfter: 36 * time.Hour}
			}
			ctx := t.Context()
			require.NoError(t, s.syncAccount(ctx, account.ID))
			require.True(t, runImportJob(t, s, account, false))
			require.Len(t, adapter.received, 1)
			stored, err := s.loadState(ctx, subjectAccount, account.ID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			require.Equal(t, string(platform.AnalyticsStatusOK), stored.Status)
			require.JSONEq(t, `{"followers":4}`, stored.MetricsJSON)
			start := s.now()
			s.now = func() time.Time { return start.Add(25 * time.Hour) }
			require.NoError(t, s.syncAccount(ctx, account.ID))
			require.False(t, runImportJob(t, s, account, true))
			require.Len(t, adapter.received, 1, "provider refusal still applies")
		})
	}
}
