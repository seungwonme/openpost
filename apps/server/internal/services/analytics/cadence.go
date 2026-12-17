package analytics

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
)

// Only explicitly opted-in, unmetered import providers use this schedule.
// Keep X and every unlisted provider on the original read-cost policy.
var adaptiveProviders = []string{"instagram", "threads", "tiktok", "youtube", "linkedin"}

func (s *Service) adaptiveProvider(provider string) bool {
	return s.importedRefresh != nil && slices.Contains(adaptiveProviders, provider)
}

func postRefreshInterval(age time.Duration) time.Duration {
	switch {
	case age < 6*time.Hour:
		return 15 * time.Minute
	case age < 24*time.Hour:
		return 30 * time.Minute
	case age < 3*24*time.Hour:
		return time.Hour
	case age < 7*24*time.Hour:
		return 3 * time.Hour
	case age < 30*24*time.Hour:
		return 12 * time.Hour
	default:
		return 72 * time.Hour
	}
}

func (s *Service) accountInterval(provider string) time.Duration {
	if s.adaptiveProvider(provider) {
		return time.Hour
	}
	return accountCadence
}

func (s *Service) renditionInterval(provider string, age time.Duration) time.Duration {
	if s.adaptiveProvider(provider) {
		return postRefreshInterval(age)
	}
	return providerContentCadence(provider, age)
}

// Upgrade successful old checkpoints without resetting failures, provider
// restrictions or existing early deadlines. Never auto-retry a missing object.
func (s *Service) collectionDue(ctx context.Context, account models.SocialAccount, subject, id string, published, now time.Time, force bool) (bool, error) {
	if !s.adaptiveProvider(account.Platform) {
		if force {
			return true, nil
		}
		if subject == subjectRendition && s.renditionInterval(account.Platform, now.Sub(published)) == 0 {
			return false, nil
		}
		return s.subjectDue(ctx, subject, id, now)
	}
	state, err := s.loadState(ctx, subject, id)
	if err != nil {
		return false, err
	}
	if state == nil {
		return true, nil
	}
	if state.Status != string(platform.AnalyticsStatusOK) {
		return retryCollection(state, now, force)
	}
	if force {
		return true, nil
	}
	interval := s.accountInterval(account.Platform)
	if subject == subjectRendition {
		interval = s.renditionInterval(account.Platform, now.Sub(published))
	}
	return !state.LastSuccessAt.Add(interval).After(now) || (!state.NextSyncAt.IsZero() && !state.NextSyncAt.After(now)), nil
}

// Require at least 100 new observations and either 10% growth or 100/hour.
// A stale baseline, a counter reset or a change in unit cannot trigger a burst.
func visibilityJump(before, after int64, elapsed time.Duration) bool {
	if before < 0 || after <= before || elapsed <= 0 || elapsed > 4*24*time.Hour {
		return false
	}
	change := float64(after - before)
	return change >= 100 && (change >= float64(before)/10 || change >= 100*elapsed.Hours())
}

func isVisibilitySurge(state *models.AnalyticsSyncState, values platform.AnalyticsValues, meta map[string]platform.AnalyticsMetricMetadata, now time.Time) bool {
	if state == nil {
		return false
	}
	previous, metadata := decodeAnalyticsMetrics(state.MetricsJSON, state.MetricMetadataJSON, platform.AnalyticsMetricSubjectContent, state.Platform)
	prior := projectedVisibility(ContentOverview{Platform: state.Platform, Metrics: previous, MetricMetadata: metadata})
	latest := projectedVisibility(ContentOverview{Platform: state.Platform, Metrics: values, MetricMetadata: meta})
	return prior != nil && latest != nil && prior.Metric == latest.Metric && visibilityJump(prior.Value, latest.Value, now.Sub(state.LastSuccessAt))
}

// The caller already checked the current local feature, adapter and scope
// gates. Recover stale configuration states without clearing remote refusals.
func localAnalyticsGate(state *models.AnalyticsSyncState) bool {
	switch state.ErrorCode {
	case "feature_disabled", "provider_readiness_blocked", "missing_scope", "analytics_not_supported", "account_analytics_not_supported", "content_analytics_not_supported", "tiktok_display_api_disabled":
		return state.Status == string(platform.AnalyticsStatusPermissionRequired) || state.Status == string(platform.AnalyticsStatusUnsupported)
	}
	return false
}

func retryCollection(state *models.AnalyticsSyncState, now time.Time, force bool) (bool, error) {
	if localAnalyticsGate(state) {
		return true, nil
	}
	if state.NextSyncAt.After(now) {
		return false, nil
	}
	switch platform.AnalyticsStatus(state.Status) {
	case platform.AnalyticsStatusUnsupported, platform.AnalyticsStatusNotFound:
		return force && state.ErrorCode != "instagram_story_expired" && state.ErrorCode != "missing_external_id" && state.ErrorCode != "tiktok_private_receipt", nil
	case platform.AnalyticsStatusPermissionRequired:
		return force, nil
	}
	return true, nil
}

// SetSupplementalReports is an independent self-hosted opt-in. Reach is
// read-only and requires an existing operator-created reporting job.
func (s *Service) SetSupplementalReports(enabled, reach bool) {
	s.supplementalEnabled = enabled
	s.supplementalReach = enabled && reach
}

// Keep hourly profile reads independent of the larger reporting-period
// query. The period on a carried counter never changes. A fresh grant or a
// missing snapshot always takes the full path and does not borrow old data.
func (s *Service) measureAccount(ctx context.Context, adapter platform.AnalyticsAdapter, token string, account models.SocialAccount, request platform.AccountAnalyticsRequest) (platform.AnalyticsValues, map[string]platform.AnalyticsMetricMetadata, error) {
	period, metadata := s.reusableReport(ctx, adapter, account, request.ReportingPeriodEnd)
	if len(period) == 0 {
		return fetchAccountMeasurements(ctx, adapter, token, request, account.Platform)
	}
	request.ReportingPeriodStart = time.Time{}
	request.ReportingPeriodEnd = time.Time{}
	request.ProfileOnly = true
	values, current, err := fetchAccountMeasurements(ctx, adapter, token, request, account.Platform)
	if err != nil || len(values) == 0 || current == nil {
		return values, current, err
	}
	for key, value := range period {
		if _, exists := values[key]; !exists {
			values[key] = value
			current[key] = metadata[key]
		}
	}
	return values, current, nil
}

func (s *Service) reusableReport(ctx context.Context, adapter platform.AnalyticsAdapter, account models.SocialAccount, now time.Time) (platform.AnalyticsValues, map[string]platform.AnalyticsMetricMetadata) {
	if !s.adaptiveProvider(account.Platform) {
		return nil, nil
	}
	var interval time.Duration
	switch a := adapter.(type) {
	case *platform.InstagramAdapter:
		if len(platform.MissingAnalyticsScopes(account.GrantedScopes, a.AnalyticsSupport().ContentRequiredScopes)) > 0 {
			return nil, nil
		}
		interval = 6 * time.Hour
	case *platform.ThreadsAdapter:
		interval = 6 * time.Hour
	case *platform.YouTubeAdapter:
		interval = 24 * time.Hour
	default:
		return nil, nil
	}
	old, err := s.loadState(ctx, subjectAccount, account.ID)
	if err != nil || old == nil || old.Status != string(platform.AnalyticsStatusOK) || !s.sameReportGrant(ctx, account, old.LastSuccessAt) || old.LastSuccessAt.Before(now.UTC().Truncate(interval)) {
		return nil, nil
	}
	values, meta := decodeAnalyticsMetrics(old.MetricsJSON, old.MetricMetadataJSON, platform.AnalyticsMetricSubjectAccount, account.Platform)
	for key := range values {
		field := meta[key]
		// Do not duplicate financial reports or extend their retention period.
		if field.Unit == platform.AnalyticsMetricUnitUSDMicros {
			return nil, nil
		}
		if !currentReportField(field, now, interval) {
			delete(values, key)
		}
	}
	return values, meta
}

func currentReportField(field platform.AnalyticsMetricMetadata, now time.Time, interval time.Duration) bool {
	if field.PeriodStart == nil || field.PeriodEnd == nil || field.PeriodEnd.After(now) || field.PeriodEnd.Before(now.Add(-interval)) {
		return false
	}
	return field.Aggregation == platform.AnalyticsMetricAggregationReportingPeriodAverage || field.Aggregation == platform.AnalyticsMetricAggregationReportingPeriodTotal
}

func (s *Service) sameReportGrant(ctx context.Context, account models.SocialAccount, at time.Time) bool {
	if account.OAuthGrantID == "" || at.Before(account.CreatedAt) {
		return false
	}
	ok, err := s.db.NewSelect().Model((*models.OAuthGrant)(nil)).
		Where("id = ? AND provider = ? AND workspace_id = ? AND granted_scopes = ?", account.OAuthGrantID, account.Platform, account.WorkspaceID, account.GrantedScopes).
		Where("updated_at <= ? AND validation_status = 'valid' AND revoked_at IS NULL", at).Exists(ctx)
	return err == nil && ok
}

// TikTok can acknowledge a private upload with a publish receipt instead
// of a queryable numeric video ID. Preserve the receipt without polling it.
func privateTikTokUpload(rendition models.Rendition, ids []string) bool {
	if rendition.Platform != "tiktok" || len(ids) != 1 {
		return false
	}
	var opts struct {
		Privacy string `json:"privacy_level"`
	}
	if json.Unmarshal([]byte(rendition.SettingsJSON), &opts) != nil || opts.Privacy != "SELF_ONLY" {
		return false
	}
	return strings.IndexFunc(ids[0], func(r rune) bool { return r < '0' || r > '9' }) >= 0
}
