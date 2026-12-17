package analytics

import (
	"context"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
)

// A provider may return a retry deadline on any read for this account.
// Check it both when enqueuing work and when consuming an older job.
func (s *Service) accountRateLimited(ctx context.Context, account models.SocialAccount, at time.Time) (bool, error) {
	if s.adaptiveProvider(account.Platform) {
		blocked, err := s.db.NewSelect().Model((*models.PostImportState)(nil)).
			Where("workspace_id = ? AND social_account_id = ? AND platform = ? AND status = ? AND next_eligible_at > ?", account.WorkspaceID, account.ID, account.Platform, platform.NativePostRateLimited, at).Exists(ctx)
		if err != nil || blocked {
			return blocked, err
		}
	}
	return s.db.NewSelect().Model((*models.AnalyticsSyncState)(nil)).
		Where("social_account_id = ? AND workspace_id = ? AND status = ? AND next_sync_at > ?", account.ID, account.WorkspaceID, platform.AnalyticsStatusRateLimited, at).Exists(ctx)
}

func (s *Service) readGrantScopes(ctx context.Context, account *models.SocialAccount) error {
	if account.OAuthGrantID == "" {
		return nil
	}
	var grant models.OAuthGrant
	err := s.db.NewSelect().Model(&grant).Column("granted_scopes").
		Where("id = ? AND workspace_id = ? AND provider = ?", account.OAuthGrantID, account.WorkspaceID, account.Platform).
		Where("revoked_at IS NULL AND validation_status = ?", "valid").Scan(ctx)
	if err != nil {
		return platform.NewAnalyticsError(platform.AnalyticsStatusPermissionRequired, "account_grant_unavailable")
	}
	account.GrantedScopes = grant.GrantedScopes
	return nil
}

// Refresh may have narrowed the grant or replaced the connection. Never
// use pre-refresh permission hints to request optional provider data.
func (s *Service) currentReadToken(ctx context.Context, adapter platform.AnalyticsAdapter, account *models.SocialAccount, subject string) (string, error) {
	token, err := s.analyticsAccessToken(ctx, adapter, account.ID)
	if err != nil || !analyticsAdapterUsesProviderToken(adapter) {
		return token, err
	}
	var current models.SocialAccount
	err = s.db.NewSelect().Model(&current).Column("granted_scopes", "capability_state_json", "oauth_grant_id", "account_id", "instance_url").
		Where("id = ? AND workspace_id = ? AND platform = ? AND is_active = ?", account.ID, account.WorkspaceID, account.Platform, true).Scan(ctx)
	if err != nil || current.OAuthGrantID != account.OAuthGrantID || current.AccountID != account.AccountID || current.InstanceURL != account.InstanceURL || current.CapabilityState != account.CapabilityState {
		return "", platform.NewAnalyticsError(platform.AnalyticsStatusPermissionRequired, "account_changed")
	}
	account.GrantedScopes = current.GrantedScopes
	if err := s.readGrantScopes(ctx, account); err != nil {
		return "", err
	}
	support := analyticsSupportForAccount(adapter, *account)
	ok, required := support.Account, support.AccountRequiredScopes
	if subject == subjectRendition {
		ok, required = support.Content, support.ContentRequiredScopes
	}
	if !ok || len(platform.MissingAnalyticsScopes(account.GrantedScopes, required)) != 0 {
		return "", platform.NewAnalyticsError(platform.AnalyticsStatusPermissionRequired, "missing_scope")
	}
	return token, nil
}

// Even an explicit refresh must respect the cost-limited X cadence.
func (s *Service) paidReadDeferred(ctx context.Context, account models.SocialAccount, subject, id string) (bool, error) {
	if account.Platform != "x" {
		return false, nil
	}
	due, err := s.subjectDue(ctx, subject, id, s.now())
	return !due, err
}
