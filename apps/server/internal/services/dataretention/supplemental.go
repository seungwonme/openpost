package dataretention

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/uptrace/bun"
)

// PurgeSupplemental removes all private snapshots on account disconnect.
// A sweep also retires snapshots if a grant, account or opt-in changed. Both
// supported providers use the stricter YouTube lifetime, measured from fetch.
func PurgeSupplemental(ctx context.Context, db bun.IDB, now time.Time, workspaceID, accountID string) error {
	q := db.NewDelete().Table("analytics_supplemental")
	if workspaceID != "" {
		q.Where("workspace_id = ?", workspaceID)
	}
	if accountID != "" {
		if workspaceID == "" {
			return errors.New("supplemental disconnect requires a workspace")
		}
		q.Where("social_account_id = ?", accountID)
	} else {
		q.Where(`COALESCE(observed_at, last_attempted_at) <= ? OR NOT EXISTS (
			SELECT 1 FROM social_accounts a
			JOIN oauth_grants g ON g.id = a.oauth_grant_id AND g.workspace_id = a.workspace_id AND g.provider = a.platform
			JOIN post_import_states p ON p.social_account_id = a.id AND p.workspace_id = a.workspace_id AND p.platform = a.platform
			WHERE a.id = analytics_supplemental.social_account_id AND a.workspace_id = analytics_supplemental.workspace_id
			  AND a.platform = analytics_supplemental.platform AND a.account_id = analytics_supplemental.provider_account_id
			  AND a.is_active = TRUE AND p.enabled = TRUE AND p.id = analytics_supplemental.activation_id
			  AND p.import_watermark <= analytics_supplemental.last_attempted_at
			  AND g.id = analytics_supplemental.oauth_grant_id AND g.granted_scopes = analytics_supplemental.granted_scopes
			  AND g.validation_status = 'valid' AND g.revoked_at IS NULL AND length(g.access_token_encrypted) > 0
			  AND (g.consented_at IS NULL OR g.consented_at <= analytics_supplemental.last_attempted_at)
			  AND NOT EXISTS (SELECT 1 FROM account_features f WHERE f.social_account_id = a.id
			   AND f.workspace_id = a.workspace_id AND f.feature = 'analytics' AND f.enabled = FALSE)
		)`, now.Add(-YouTubeCacheAge))
	}
	if _, err := q.Exec(ctx); err != nil {
		return fmt.Errorf("expire supplemental reports: %w", err)
	}
	return nil
}
