package postimport

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
)

const (
	historyQueued   = "queued"
	historyRunning  = "running"
	historyComplete = "complete"
)

var ErrImportsDisabled = errors.New("imports were disabled for this account; enable them in workspace settings before requesting history")

// CheckReadAccess verifies the configured reader and the account's current
// permissions without requesting a token or contacting the provider. The
// caller checks the import choice separately when reading an existing library.
func (s *Service) CheckReadAccess(ctx context.Context, workspaceID, accountID string) (models.SocialAccount, error) {
	if strings.TrimSpace(workspaceID) == "" || strings.TrimSpace(accountID) == "" {
		return models.SocialAccount{}, ErrAccountNotFound
	}
	account, revoked, err := s.loadAccountGrant(ctx, workspaceID, accountID)
	if err != nil {
		return models.SocialAccount{}, err
	}
	if revoked {
		return models.SocialAccount{}, errors.New("reconnect this account before importing posts")
	}
	if s.policy(account.Platform).ReadRequestsPerDay <= 0 {
		return models.SocialAccount{}, errors.New("native reads are disabled by the provider read-cost policy")
	}
	if !s.hasConfiguredProvider(account) {
		return models.SocialAccount{}, errors.New("post import provider is not configured")
	}
	if support := s.support(account); !support.Supported {
		return models.SocialAccount{}, fmt.Errorf("native post imports are not supported for %s: %s", account.Platform, support.UnavailableReason)
	}
	return account, nil
}

func (s *Service) hasConfiguredProvider(account models.SocialAccount) bool {
	key := platform.AccountProviderKey(account.Platform, account.InstanceURL, account.CapabilityState)
	s.providersMu.RLock()
	defer s.providersMu.RUnlock()
	_, configured := s.providers[key]
	return configured
}

// EnableHistory explicitly opts one account into imports with a single pass
// over its provider-visible history. Repeating it cannot reset progress or
// spend the budget again. Ordinary Enable continues to be future-only.
func (s *Service) EnableHistory(ctx context.Context, workspaceID, accountID string) (*models.PostImportState, error) {
	account, err := s.CheckReadAccess(ctx, workspaceID, accountID)
	if err != nil {
		return nil, err
	}
	return s.activate(ctx, account, true)
}

// Finish an existing paginated import with its original window first. Rotate
// the checkpoint ID to fence any in-flight page while preserving the account's
// activation time, consumed budget, and provider-imposed retry deadlines.
func (s *Service) requestHistory(ctx context.Context, state *models.PostImportState, now time.Time) (*models.PostImportState, error) {
	result, err := s.db.NewUpdate().Model((*models.PostImportState)(nil)).
		Set("id = ?", uuid.NewString()).
		Set("history_phase = CASE WHEN cursor = '' THEN ? ELSE ? END", historyRunning, historyQueued).
		Set("status = CASE WHEN status = ? THEN ? ELSE status END", string(platform.NativePostComplete), string(platform.NativePostPartial)).
		Set("next_eligible_at = CASE WHEN failure_code = '' AND cursor = '' AND status IN ('complete', 'partial') THEN NULL ELSE next_eligible_at END").
		Set("updated_at = ?", now).
		Where("id = ? AND workspace_id = ? AND enabled = ? AND history_phase = ''", state.ID, state.WorkspaceID, true).
		Exec(ctx)
	if err := importUpdateResult(result, err); errors.Is(err, errImportChanged) {
		// A concurrent opt-in may have won. Never override a newer disable.
		current, readErr := s.Status(ctx, state.WorkspaceID, state.SocialAccountID)
		if readErr != nil {
			return nil, readErr
		}
		if current.Enabled && current.HistoryPhase != "" {
			return current, nil
		}
		return nil, err
	} else if err != nil {
		return nil, err
	}
	updated, err := s.Status(ctx, state.WorkspaceID, state.SocialAccountID)
	if err != nil {
		return nil, err
	}
	if updated.Enabled && !updated.NextEligibleAt.After(now) {
		if _, err := s.enqueueSync(ctx, updated.WorkspaceID, updated.SocialAccountID, now); err != nil {
			return nil, err
		}
	}
	return updated, nil
}
