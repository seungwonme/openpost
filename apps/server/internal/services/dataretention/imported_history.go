package dataretention

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/uptrace/bun"
)

// A recent post or sync state can outlive its oldest observations. Scope
// disconnection to the named account and expire snapshots independently.
func purgeImportedAnalytics(ctx context.Context, db bun.IDB, now time.Time, workspaceID, accountID string) error {
	q := db.NewDelete().Table("analytics_imported_history").Where("platform = 'youtube'")
	if workspaceID != "" {
		q = q.Where("workspace_id = ?", workspaceID)
	}
	if accountID != "" {
		q = q.Where("social_account_id = ?", accountID)
	} else {
		q = q.Where("captured_at <= ?", now.Add(-YouTubeCacheAge))
	}
	if _, err := q.Exec(ctx); err != nil {
		return fmt.Errorf("expire YouTube imported observations: %w", err)
	}
	if accountID != "" {
		// The disconnect already removed all latest states for this account.
		return nil
	}
	// Only rows with due reporting intervals need to be read. The ordinary
	// lifetime counts in the same row keep their own observation time.
	const batchSize = 128
	for after := ""; ; {
		var states []models.AnalyticsSyncState
		query := db.NewSelect().Model(&states).
			Column("id", "workspace_id", "social_account_id", "subject_id", "last_success_at", "metrics_json", "metric_metadata_json").
			Where("platform = 'youtube' AND subject_type = 'imported_post' AND imported_period_expires_at <= ?", now).
			Where("id > ?", after).Order("id ASC").Limit(batchSize)
		if workspaceID != "" {
			query = query.Where("workspace_id = ?", workspaceID)
		}
		if err := query.Scan(ctx); err != nil {
			return fmt.Errorf("read expired YouTube reporting periods: %w", err)
		}
		for _, state := range states {
			if err := expireImportedPeriod(ctx, db, state, now); err != nil {
				return err
			}
			after = state.ID
		}
		if len(states) < batchSize {
			return nil
		}
	}
}

func expireImportedPeriod(ctx context.Context, db bun.IDB, state models.AnalyticsSyncState, now time.Time) error {
	var raw map[string]*int64
	var meta map[string]platform.AnalyticsMetricMetadata
	values := platform.AnalyticsValues{}
	kept := map[string]platform.AnalyticsMetricMetadata{}
	if json.Unmarshal([]byte(state.MetricsJSON), &raw) == nil && json.Unmarshal([]byte(state.MetricMetadataJSON), &meta) == nil {
		for _, name := range []string{platform.MetricViews, platform.MetricLikes, platform.MetricComments} {
			v, m := raw[name], meta[name]
			if v != nil && m.Source == "youtube_data_api" && m.PeriodStart == nil && m.PeriodEnd == nil &&
				platform.AnalyticsMetricCompatible(m, platform.AnalyticsMetricUnitCount, platform.AnalyticsMetricAggregationLifetimeTotal) {
				values[name], kept[name] = *v, m
			}
		}
	}
	data, err := json.Marshal(values)
	if err != nil {
		return err
	}
	metadata, err := json.Marshal(kept)
	if err != nil {
		return err
	}
	// Do not race a newer full report or rewrite a different owner's data.
	_, err = db.NewUpdate().Model((*models.AnalyticsSyncState)(nil)).
		Set("metrics_json = ?, metric_metadata_json = ?, imported_period_expires_at = NULL", string(data), string(metadata)).
		Where("id = ? AND workspace_id = ? AND social_account_id = ? AND subject_id = ?", state.ID, state.WorkspaceID, state.SocialAccountID, state.SubjectID).
		Where("platform = 'youtube' AND subject_type = 'imported_post' AND last_success_at = ? AND imported_period_expires_at <= ?", state.LastSuccessAt, now).Exec(ctx)
	if err != nil {
		return fmt.Errorf("expire YouTube imported reporting period: %w", err)
	}
	return nil
}
