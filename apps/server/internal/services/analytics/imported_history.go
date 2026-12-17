package analytics

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/dataretention"
	"github.com/uptrace/bun"
)

const importedHistoryAge = 90 * 24 * time.Hour

type importedHistoryBatch struct {
	previous     map[string]priorImportedMetrics
	observations []importedObservation
	fast         bool
}

type importedObservation struct {
	bun.BaseModel                          `bun:"table:analytics_imported_history"`
	WorkspaceID, SocialAccountID, Platform string
	ImportedPostID                         string
	CapturedAt                             time.Time
	Visibility                             *int64
	VisibilityMetric                       string
	Engagement                             *int64
	EngagementBasis                        string
}

// Deltas require the same measured components on both observations. A
// provider's authoritative total takes precedence over individual counts.
func importedEngagementBasis(values platform.AnalyticsValues) string {
	keys := make([]string, 0, len(engagementMetricNames))
	for _, name := range engagementProjectionMetricNames(values) {
		if _, measured := values[name]; measured {
			keys = append(keys, name)
		}
	}
	slices.Sort(keys)
	return strings.Join(keys, ",")
}

func (s *Service) pruneImportedHistory(ctx context.Context, now time.Time) error {
	// YouTube uses the shorter cutoff in dataretention.PurgeYouTube.
	_, err := s.db.NewDelete().Model((*importedObservation)(nil)).
		Where("platform <> 'youtube' AND captured_at <= ?", now.Add(-importedHistoryAge)).Exec(ctx)
	if err != nil {
		return fmt.Errorf("expire imported analytics observations: %w", err)
	}
	return nil
}

type priorImportedMetrics struct {
	SubjectID                       string
	LastSuccessAt                   time.Time
	MetricsJSON, MetricMetadataJSON string
	ImportedPeriodExpiresAt         time.Time
}

// Fetch the previous page in one query before replacing its latest states.
// This also preserves the first pre-upgrade baseline at its real timestamp.
func previousImportedMetrics(ctx context.Context, tx bun.Tx, account models.SocialAccount, posts []ImportedPostMetrics, now time.Time) (map[string]priorImportedMetrics, error) {
	ids := make([]string, 0, len(posts))
	for _, row := range posts {
		ids = append(ids, stateID(subjectImportedPost, row.PostID))
	}
	var previous []priorImportedMetrics
	err := tx.NewSelect().TableExpr("analytics_sync_states AS st").
		ColumnExpr("st.subject_id, st.last_success_at, st.metrics_json, st.metric_metadata_json, st.imported_period_expires_at").
		Join("JOIN post_import_states AS opt ON opt.social_account_id = st.social_account_id AND opt.workspace_id = st.workspace_id AND opt.platform = st.platform").
		Where("st.workspace_id = ? AND st.social_account_id = ? AND st.platform = ?", account.WorkspaceID, account.ID, account.Platform).
		Where("st.id IN (?) AND st.subject_type = ? AND st.status = ?", bun.List(ids), subjectImportedPost, platform.AnalyticsStatusOK).
		Where("opt.enabled = ? AND st.last_success_at >= opt.import_watermark AND st.last_success_at > ?", true, importedHistoryCutoff(account.Platform, now)).Scan(ctx, &previous)
	if err != nil {
		return nil, fmt.Errorf("read prior imported observations: %w", err)
	}
	results := make(map[string]priorImportedMetrics, len(previous))
	for _, p := range previous {
		results[p.SubjectID] = p
	}
	return results, nil
}

func importedHistoryCutoff(provider string, now time.Time) time.Time {
	if provider == "youtube" {
		return now.Add(-dataretention.YouTubeCacheAge)
	}
	return now.Add(-importedHistoryAge)
}

func (p priorImportedMetrics) decode(provider string) (platform.AnalyticsValues, map[string]platform.AnalyticsMetricMetadata) {
	// Null and malformed historical fields must never become measured zeroes.
	var raw map[string]*int64
	var metadata map[string]platform.AnalyticsMetricMetadata
	if p.LastSuccessAt.IsZero() || json.Unmarshal([]byte(p.MetricsJSON), &raw) != nil {
		return nil, nil
	}
	legacy := p.MetricMetadataJSON == "" || p.MetricMetadataJSON == "{}"
	if legacy {
		metadata = make(map[string]platform.AnalyticsMetricMetadata)
	} else if json.Unmarshal([]byte(p.MetricMetadataJSON), &metadata) != nil {
		return nil, nil
	}
	values := make(platform.AnalyticsValues, len(raw))
	for key, value := range raw {
		expected, ok := importedMetricContract(provider, key)
		if !ok || value == nil || *value < 0 {
			continue
		}
		if legacy && platform.AnalyticsMetricCompatible(expected, platform.AnalyticsMetricUnitCount, platform.AnalyticsMetricAggregationLifetimeTotal) {
			metadata[key] = expected
		}
		if expected.Source != "youtube_analytics_api" && !validImportedMetadata(metadata[key], expected, ImportedPostMetrics{}) {
			continue
		}
		values[key] = *value
	}
	return values, metadata
}

// A scheduled YouTube statistics read has no reporting period. Carry forward
// only a single validated interval. The oldest deadline always wins.
func (p priorImportedMetrics) keepYouTubePeriod(row ImportedPostMetrics, old platform.AnalyticsValues, oldMeta map[string]platform.AnalyticsMetricMetadata, values platform.AnalyticsValues, meta map[string]platform.AnalyticsMetricMetadata, now time.Time) *time.Time {
	for _, field := range meta {
		if field.Source != "youtube_data_api" {
			return nil
		}
	}
	var end time.Time
	period := make(platform.AnalyticsValues)
	for key, value := range old {
		expected, ok := importedYouTubeMetric(key)
		if !ok || expected.Source != "youtube_analytics_api" {
			continue
		}
		m := oldMeta[key]
		if m.PeriodEnd == nil || !m.PeriodEnd.After(row.PublishedAt) || (!end.IsZero() && !m.PeriodEnd.Equal(end)) {
			return nil
		}
		end = m.PeriodEnd.UTC()
		input := ImportedPostMetrics{PublishedAt: row.PublishedAt, ObservedAt: end}
		if !validImportedMetadata(m, expected, input) {
			return nil
		}
		period[key] = value
	}
	expires := p.periodDeadline(end, now)
	if expires == nil {
		return nil
	}
	for key, value := range period {
		values[key] = value
		meta[key] = oldMeta[key]
	}
	return expires
}

func (p priorImportedMetrics) periodDeadline(end, now time.Time) *time.Time {
	if end.IsZero() || end.Truncate(time.Microsecond).After(p.LastSuccessAt) {
		return nil
	}
	expires := end.Truncate(time.Microsecond).Add(dataretention.YouTubeCacheAge)
	if !p.ImportedPeriodExpiresAt.IsZero() && p.ImportedPeriodExpiresAt.Before(expires) {
		expires = p.ImportedPeriodExpiresAt
	}
	if !expires.After(now) {
		return nil
	}
	return &expires
}

func appendImportedObservation(history []importedObservation, account models.SocialAccount, postID string, at time.Time, values platform.AnalyticsValues, metadata map[string]platform.AnalyticsMetricMetadata) []importedObservation {
	observation := importedObservation{
		WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID, Platform: account.Platform,
		ImportedPostID: postID, CapturedAt: at.UTC().Truncate(time.Microsecond),
	}
	if v := projectedVisibility(ContentOverview{Platform: account.Platform, Metrics: values, MetricMetadata: metadata}); v != nil {
		observation.Visibility, observation.VisibilityMetric = &v.Value, v.Metric
	}
	counts := compatibleContentValues(values, metadata)
	if platform.HasEngagementMetric(counts) {
		engagement := platform.EngagementTotal(counts)
		observation.Engagement = &engagement
		observation.EngagementBasis = importedEngagementBasis(counts)
	}
	if observation.Visibility == nil && observation.Engagement == nil {
		return history
	}
	return append(history, observation)
}

func saveImportedHistory(ctx context.Context, tx bun.Tx, history []importedObservation) error {
	if len(history) == 0 {
		return nil
	}
	_, err := tx.NewInsert().Model(&history).On("CONFLICT (imported_post_id, captured_at) DO NOTHING").Exec(ctx)
	if err != nil {
		return fmt.Errorf("store imported observations: %w", err)
	}
	return nil
}
