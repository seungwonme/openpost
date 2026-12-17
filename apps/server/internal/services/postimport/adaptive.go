package postimport

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/uptrace/bun"
)

const discoveryInterval = 30 * time.Minute

var discoveryProviders = []string{"instagram", "threads", "linkedin", "tiktok", "youtube"}

// SetAdaptiveRefresh is set by the self-hosted worker at startup. It does
// not activate imports or change the operator's explicit provider limits.
func (s *Service) SetAdaptiveRefresh(enabled bool) {
	if enabled {
		s.RequireConfiguredProviders()
	}
	s.adaptiveRefresh.Store(enabled)
}

func (s *Service) discoveryCadence(provider string) time.Duration {
	if s.adaptiveRefresh.Load() && slices.Contains(discoveryProviders, provider) {
		return discoveryInterval
	}
	return routineCadence
}

// The first sweep after opt-in may still see a daily deadline. Only a
// successful, idle checkpoint may advance. Never shorten a retry or resume
// a stored cursor earlier than the previous worker requested.
func (s *Service) dueImports(q *bun.SelectQuery, now time.Time) *bun.SelectQuery {
	q = q.WhereGroup(" AND ", func(q *bun.SelectQuery) *bun.SelectQuery {
		q = q.Where("next_eligible_at IS NULL OR next_eligible_at <= ?", now)
		if s.adaptiveRefresh.Load() {
			q = q.WhereOr(`platform IN (?) AND status = ? AND failure_code = '' AND cursor = ''
				AND cycle_started_at IS NULL AND history_phase NOT IN (?, ?)
				AND last_success_at IS NOT NULL AND last_attempted_at <= ?`,
				bun.List(discoveryProviders), platform.NativePostComplete, historyQueued, historyRunning, now.Add(-discoveryInterval))
		}
		return q
	})
	if !s.adaptiveRefresh.Load() {
		// A worker restarted with the opt-in off may see a short deadline.
		return q.Where("cursor <> '' OR history_phase = ? OR initial_finished_at IS NULL OR last_success_at IS NULL OR last_success_at <= ?", historyRunning, now.Add(-routineCadence))
	}
	return q.Where(`platform NOT IN (?) OR NOT EXISTS (SELECT 1 FROM analytics_sync_states AS a
		WHERE a.workspace_id = ?TableAlias.workspace_id AND a.social_account_id = ?TableAlias.social_account_id
		AND a.status = ? AND a.next_sync_at > ?)`, bun.List(discoveryProviders), platform.AnalyticsStatusRateLimited, now)
}

func (s *Service) discoveryDue(ctx context.Context, state *models.PostImportState, now time.Time) (bool, error) {
	cadence := s.discoveryCadence(state.Platform)
	if state.NextEligibleAt.After(now) {
		if cadence != discoveryInterval {
			return false, nil
		}
		// Reuse the sweep's idle-checkpoint predicate when consuming a job
		// during the transition from daily to half-hourly checks.
		q := s.db.NewSelect().Model(state).Where("id = ? AND enabled = ?", state.ID, true)
		return s.dueImports(q, now).Exists(ctx)
	}
	return state.HistoryPhase == historyRunning || state.Cursor != "" || state.InitialFinishedAt.IsZero() ||
		!state.LastSuccessAt.Add(cadence).After(now), nil
}

// YouTube and LinkedIn cannot restrict their listings to newly published
// posts. Sample the first page between daily passes. Keep the last complete
// scan's watermark so late publications on deeper pages remain discoverable.
func (s *Service) sampleFirstPage(state *models.PostImportState, now time.Time) bool {
	return (state.Platform == "youtube" || state.Platform == "linkedin") &&
		s.discoveryCadence(state.Platform) == discoveryInterval &&
		state.HistoryPhase != historyRunning && state.HistoryPhase != historyQueued &&
		state.Cursor == "" && !state.LastSuccessAt.IsZero() && !state.InitialFinishedAt.IsZero() &&
		state.LastSuccessAt.Add(routineCadence).After(now)
}

// A rate limit reported by another read on this account also applies to
// discovery. Use the persisted deadline even when the job predates it.
func (s *Service) discoveryBlocked(ctx context.Context, account models.SocialAccount, now time.Time) (bool, error) {
	if s.discoveryCadence(account.Platform) != discoveryInterval {
		return false, nil
	}
	return s.db.NewSelect().Model((*models.AnalyticsSyncState)(nil)).
		Where("workspace_id = ? AND social_account_id = ? AND status = ? AND next_sync_at > ?",
			account.WorkspaceID, account.ID, platform.AnalyticsStatusRateLimited, now).Exists(ctx)
}

// The uploads traversal already retrieved videos.list for this page.
// Reuse verified observations without admitting pre-activation videos.
func renewYouTubeInventory(ctx context.Context, tx bun.Tx, account models.SocialAccount, items []platform.NativePostItem, now time.Time) error {
	for _, item := range items {
		video, err := platform.NormalizeNativePostItem(item)
		if err != nil {
			return err
		}
		_, err = tx.NewUpdate().Model((*models.ImportedPost)(nil)).
			Set("title = ?, text = ?, external_url = ?, published_at = ?", video.Title, video.Text, video.ExternalURL, video.PublishedAt).
			Set("last_seen_at = ?, updated_at = ?", now, now).
			Where("workspace_id = ? AND social_account_id = ? AND platform = 'youtube'", account.WorkspaceID, account.ID).
			Where("provider_post_id = ? AND origin = ? AND last_seen_at <= ?", video.ProviderPostID, platform.ImportedPostOriginExternal, now).
			Exec(ctx)
		if err != nil {
			return fmt.Errorf("renew imported YouTube video: %w", err)
		}
	}
	return nil
}
