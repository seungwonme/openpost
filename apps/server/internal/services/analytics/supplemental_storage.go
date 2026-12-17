package analytics

import (
	"context"
	"errors"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/uptrace/bun"
)

var errSupplementalChanged = errors.New("supplemental report access or reservation changed")

func (s *Service) validateSupplemental(ctx context.Context, tx bun.Tx, account models.SocialAccount, slot supplementalSlot) error {
	if account.OAuthGrantID == "" || slot.OAuthGrantID != account.OAuthGrantID || slot.SocialAccountID != account.ID ||
		slot.WorkspaceID != account.WorkspaceID || slot.ProviderAccountID != account.AccountID ||
		slot.Platform != account.Platform || slot.GrantedScopes != account.GrantedScopes {
		return errSupplementalChanged
	}
	if err := s.checkStorageAccess(ctx, tx, account, slot.LastAttemptedAt); err != nil {
		return err
	}
	valid, err := tx.NewSelect().TableExpr("post_import_states p").
		Join("JOIN oauth_grants g ON g.workspace_id = p.workspace_id AND g.provider = p.platform").
		Where("p.id = ? AND p.workspace_id = ? AND p.social_account_id = ? AND p.platform = ? AND p.enabled = TRUE",
			slot.ActivationID, slot.WorkspaceID, slot.SocialAccountID, slot.Platform).
		Where("g.id = ? AND (g.consented_at IS NULL OR g.consented_at <= ?)", slot.OAuthGrantID, slot.LastAttemptedAt).
		Exists(ctx)
	if err != nil {
		return err
	}
	if !valid {
		return errSupplementalChanged
	}
	return nil
}

// An overlapping worker cannot claim the same kind. Preserve a previous
// observation and its original expiry until fresh data replaces it.
func (s *Service) claimSupplemental(ctx context.Context, account models.SocialAccount, slot supplementalSlot) (bool, error) {
	var claimed bool
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := s.validateSupplemental(ctx, tx, account, slot); err != nil {
			return err
		}
		result, err := tx.NewInsert().Model(&slot).On("CONFLICT (workspace_id, social_account_id, kind) DO UPDATE").
			Set("status = EXCLUDED.status, last_attempted_at = EXCLUDED.last_attempted_at, next_sync_at = EXCLUDED.next_sync_at").
			Where("?TableAlias.oauth_grant_id = EXCLUDED.oauth_grant_id AND ?TableAlias.activation_id = EXCLUDED.activation_id").
			Where("?TableAlias.provider_account_id = EXCLUDED.provider_account_id AND ?TableAlias.granted_scopes = EXCLUDED.granted_scopes").
			Where("?TableAlias.next_sync_at <= EXCLUDED.last_attempted_at").
			Where("?TableAlias.status IN ('ok', 'no_data', 'rate_limited', 'failed')").
			Exec(ctx)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		claimed = count == 1
		return err
	})
	return claimed, err
}

func (s *Service) saveSupplemental(ctx context.Context, account models.SocialAccount, slot supplementalSlot, report ImportedReport) error {
	return s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := s.validateSupplemental(ctx, tx, account, slot); err != nil {
			return err
		}
		q := tx.NewUpdate().Model(&slot).WherePK().
			Where("platform = ? AND oauth_grant_id = ? AND activation_id = ? AND last_attempted_at = ? AND status = 'pending'",
				slot.Platform, slot.OAuthGrantID, slot.ActivationID, slot.LastAttemptedAt).
			Set("status = ?, next_sync_at = ?", slot.Status, slot.NextSyncAt)
		if !slot.ObservedAt.IsZero() {
			if slot.Kind == supplementalRetention {
				if err := validateStoredPost(ctx, tx, account, report.Posts[0], report.ObservedAt, s.now().UTC()); err != nil {
					return err
				}
				q.Set("imported_post_id = ?", slot.ImportedPostID)
			}
			q.Set("observed_at = ?, tables_json = ?", slot.ObservedAt.Truncate(time.Microsecond), slot.TablesJSON)
		}
		res, err := q.Exec(ctx)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return errSupplementalChanged
		}
		return nil
	})
}
