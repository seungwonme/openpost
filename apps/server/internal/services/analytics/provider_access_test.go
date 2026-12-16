package analytics

import (
	"context"
	"testing"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/stretchr/testify/require"
)

type refreshScopeToken func()

func (refresh refreshScopeToken) GetValidAccessToken(context.Context, string) (string, error) {
	refresh()
	return "token", nil
}

type recordingAccountAdapter struct {
	fakeAnalyticsAdapter
	reads [][]string
}

func (a *recordingAccountAdapter) FetchAccountAnalytics(_ context.Context, _ string, req platform.AccountAnalyticsRequest) (platform.AnalyticsValues, error) {
	a.reads = append(a.reads, req.GrantedScopes)
	return platform.AnalyticsValues{platform.MetricFollowers: 42}, nil
}

func TestWorkerUsesGrantAfterRefresh(t *testing.T) {
	ctx := t.Context()
	db := newAnalyticsTestDB(t)
	account := seedAnalyticsAccount(t, db, "analytics revenue")
	grant := &models.OAuthGrant{ID: "grant", WorkspaceID: account.WorkspaceID, Provider: account.Platform, AccessTokenEnc: []byte("encrypted"), GrantedScopes: account.GrantedScopes, ValidationStatus: "valid"}
	_, err := db.NewInsert().Model(grant).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewUpdate().Model(&account).Set("oauth_grant_id = ?", grant.ID).WherePK().Exec(ctx)
	require.NoError(t, err)
	next := "analytics"
	s := NewService(db, refreshScopeToken(func() {
		_, err := db.NewUpdate().Model(grant).Set("granted_scopes = ?", next).WherePK().Exec(ctx)
		require.NoError(t, err)
	}))
	adapter := &recordingAccountAdapter{}
	adapter.support = platform.AnalyticsSupport{Account: true, AccountRequiredScopes: []string{"analytics"}}
	s.SetProvider(account.Platform, adapter)
	s.SetFeatureGate(alwaysEnabledGate{})
	require.NoError(t, s.syncAccount(ctx, account.ID))
	require.Equal(t, [][]string{{"analytics"}}, adapter.reads)
	next = ""
	require.NoError(t, s.syncAccount(ctx, account.ID))
	require.Len(t, adapter.reads, 1)
	state, err := s.loadState(ctx, subjectAccount, account.ID)
	require.NoError(t, err)
	require.NotNil(t, state)
	require.Equal(t, "missing_scope", state.ErrorCode)
	require.JSONEq(t, `{"followers":42}`, state.MetricsJSON)
}

func TestTikTokAnalyticsDistinguishesDisplayConfigMissingScopeAndOptOut(t *testing.T) {
	for _, tc := range []struct {
		name    string
		display bool
		scopes  string
		want    string
	}{
		{"installation", false, "user.info.stats video.list", "tiktok_display_api_disabled"},
		{"missing grant", true, "user.info.basic", "missing_scope"},
		{"opted out with partial grant", true, "video.list", "feature_disabled"},
		{"choice", true, "user.info.stats video.list", "feature_disabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := newAnalyticsTestDB(t)
			account := seedAnalyticsAccount(t, db, tc.scopes)
			account.Platform = "tiktok"
			_, err := db.NewUpdate().Model(&account).Column("platform").WherePK().Exec(t.Context())
			require.NoError(t, err)
			srv := NewService(db, nil)
			caps := platform.TikTokDefaultScopeCapabilities()
			if !tc.display {
				caps = platform.TikTokMinimalScopeCapabilities()
			}
			srv.SetProvider("tiktok", platform.NewTikTokAdapterWithCapabilities("client", "secret", "", caps))
			// The effective gate can reject all three cases. None may issue a network request.
			inserted, err := srv.enqueueAccountJob(t.Context(), account, true, time.Now())
			require.NoError(t, err)
			require.False(t, inserted)
			for _, run := range []bool{false, true} {
				if run {
					require.NoError(t, srv.syncAccount(t.Context(), account.ID))
				}
				state, err := srv.loadState(t.Context(), subjectAccount, account.ID)
				require.NoError(t, err)
				require.NotNil(t, state)
				require.Equal(t, tc.want, state.ErrorCode)
			}
		})
	}
}

func TestImportedReportBackoffAppliesToForcedAndQueuedAnalytics(t *testing.T) {
	ctx := t.Context()
	db := newAnalyticsTestDB(t)
	account := seedAnalyticsAccount(t, db, "")
	now := time.Date(2026, 7, 26, 10, 0, 0, 0, time.UTC)
	pub := seedAnalyticsPublication(t, db, account.WorkspaceID, "publication", now)
	r := models.Rendition{ID: "rendition", PublicationID: pub.ID, SocialAccountID: account.ID, Platform: "test", TargetKey: "test", Status: models.RenditionStatusPublished, ExternalID: "external", CreatedAt: now, UpdatedAt: now}
	_, err := db.NewInsert().Model(&r).Exec(ctx)
	require.NoError(t, err)
	adapter := &fakeAnalyticsAdapter{support: platform.AnalyticsSupport{Account: true, Content: true}, account: platform.AnalyticsValues{"followers": 3}, content: platform.AnalyticsValues{"likes": 1}}
	s := NewService(db, staticTokenSource{})
	s.SetProvider("test", adapter)
	s.SetFeatureGate(alwaysEnabledGate{})
	s.now = func() time.Time { return now }
	require.NoError(t, s.reserveReport(ctx, account, now))
	report := &ImportedReport{AccountID: account.ID, ObservedAt: now}
	require.NoError(t, s.finishReport(ctx, report, &platform.AnalyticsError{Status: platform.AnalyticsStatusRateLimited, RetryAfter: 2 * time.Hour}))
	now = now.Add(time.Hour)
	for _, force := range []bool{false, true} {
		queued, err := s.enqueueAccountJob(ctx, account, force, now)
		require.NoError(t, err)
		require.False(t, queued)
		queued, err = s.enqueueRenditionJob(ctx, r, account, force, now)
		require.NoError(t, err)
		require.False(t, queued)
	}
	require.NoError(t, s.syncAccount(ctx, account.ID))
	require.NoError(t, s.syncRendition(ctx, r.ID))
	require.Zero(t, adapter.accountCalls)
	require.Zero(t, adapter.contentCalls)
	now = now.Add(time.Hour)
	require.NoError(t, s.syncAccount(ctx, account.ID))
	require.NoError(t, s.syncRendition(ctx, r.ID))
	require.Equal(t, 1, adapter.accountCalls)
	require.Equal(t, 1, adapter.contentCalls)
}
