package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/dataretention"
	"github.com/openpost/backend/internal/services/postimport"
	"github.com/uptrace/bun"
)

const subjectImportedPost = "imported_post"

var errInvalidImportedReport = errors.New("invalid, expired or mismatched imported post report")

// StoreImportedReport replays a single operator report. It checks current
// authorization without refreshing credentials or claiming a provider read.
func (s *Service) StoreImportedReport(ctx context.Context, imports *postimport.Service, workspaceID, accountID string, report ImportedReport) (int, error) {
	if imports == nil || workspaceID == "" || accountID == "" || report.WorkspaceID != workspaceID || report.AccountID != accountID {
		return 0, errInvalidImportedReport
	}
	account, err := imports.CheckReadAccess(ctx, workspaceID, accountID)
	if err != nil {
		return 0, err
	}
	account, _, err = s.authorizeReportAccount(ctx, account, ImportedReportRequest{})
	if err != nil {
		return 0, err
	}
	return s.storeImportedPosts(ctx, account, report, nil)
}

func (s *Service) storeLiveReport(ctx context.Context, account models.SocialAccount, req ImportedReportRequest, report ImportedReport) error {
	if req.accountReport() || req.Retention || len(report.Posts) == 0 || !report.hasUsableStatus() {
		return nil
	}
	_, err := s.storeImportedPosts(ctx, account, report, &req)
	return err
}

func (r ImportedReport) hasUsableStatus() bool {
	return r.Status == platform.AnalyticsStatusOK || r.Status == platform.AnalyticsStatusRateLimited
}

func (r ImportedReport) validForStorage(account models.SocialAccount, now time.Time) bool {
	if !r.hasUsableStatus() || r.WorkspaceID != account.WorkspaceID || r.AccountID != account.ID || r.Platform != account.Platform {
		return false
	}
	if len(r.Breakdowns) != 0 || len(r.Posts) == 0 || len(r.Posts) > MaxImportedReportSize || r.ObservedAt.IsZero() || r.ObservedAt.After(now) {
		return false
	}
	return account.Platform != "youtube" || r.ObservedAt.After(now.Add(-dataretention.YouTubeCacheAge))
}

func (s *Service) storeImportedPosts(ctx context.Context, account models.SocialAccount, report ImportedReport, live *ImportedReportRequest) (int, error) {
	now := s.now().UTC()
	if !report.validForStorage(account, now) {
		return 0, errInvalidImportedReport
	}
	stored := 0
	err := s.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if err := s.checkStorageAccess(ctx, tx, account, report.ObservedAt); err != nil {
			return err
		}
		previous, err := previousImportedMetrics(ctx, tx, account, report.Posts, now)
		if err != nil {
			return err
		}
		batch := importedHistoryBatch{
			previous: previous, fast: live != nil && live.FastMetrics,
			observations: make([]importedObservation, 0, 2*len(report.Posts)),
		}
		seen := make(map[string]bool)
		for _, row := range report.Posts {
			if seen[row.PostID] {
				return errInvalidImportedReport
			}
			seen[row.PostID] = true
			if err := validateStoredPost(ctx, tx, account, row, report.ObservedAt, now); err != nil {
				return err
			}
			if live == nil && row.Status == platform.AnalyticsStatusNotFound {
				continue
			}
			changed, err := batch.storeImportedPost(ctx, tx, account, row, now)
			if err != nil {
				return err
			}
			if changed {
				stored++
			}
		}
		return saveImportedHistory(ctx, tx, batch.observations)
	})
	if err != nil {
		return 0, err
	}
	return stored, nil
}

// Recheck the opt-ins and identity within the same transaction as the writes.
// Never load a token or use the account mirror in place of a canonical grant.
func (s *Service) checkStorageAccess(ctx context.Context, tx bun.Tx, account models.SocialAccount, observed time.Time) error {
	if gate, ok := s.featureGate.(interface {
		IsEffectiveEnabledWithDB(context.Context, bun.IDB, string, string) (bool, error)
	}); ok {
		enabled, err := gate.IsEffectiveEnabledWithDB(ctx, tx, account.ID, "analytics")
		if err != nil || !enabled {
			return errors.New("account analytics is unavailable or disabled")
		}
	}
	q := tx.NewSelect().TableExpr("social_accounts AS a").
		Join("JOIN post_import_states AS p ON p.workspace_id = a.workspace_id AND p.social_account_id = a.id AND p.platform = a.platform").
		Where("a.id = ? AND a.workspace_id = ? AND a.platform = ? AND a.account_id = ?", account.ID, account.WorkspaceID, account.Platform, account.AccountID).
		Where("a.is_active = ? AND a.oauth_grant_id = ? AND a.capability_state_json = ?", true, account.OAuthGrantID, account.CapabilityState).
		Where("p.enabled = ? AND p.import_watermark <= ?", true, observed)
	if account.OAuthGrantID != "" {
		q = q.Join("JOIN oauth_grants AS g ON g.id = a.oauth_grant_id AND g.workspace_id = a.workspace_id AND g.provider = a.platform").
			Where("g.revoked_at IS NULL AND g.validation_status = 'valid' AND g.granted_scopes = ? AND length(g.access_token_encrypted) > 0", account.GrantedScopes)
	} else {
		q = q.Where("a.granted_scopes = ? AND length(a.access_token_encrypted) > 0", account.GrantedScopes)
	}
	ok, err := q.Exists(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("active provider authorization and enabled native imports required")
	}
	return nil
}

func validateStoredPost(ctx context.Context, tx bun.Tx, account models.SocialAccount, row ImportedPostMetrics, started, now time.Time) error {
	if row.PostID == "" || row.ProviderPostID == "" || row.PublishedAt.IsZero() || !row.PublishedAt.Before(started) {
		return errInvalidImportedReport
	}
	// The envelope is timestamped at the start of the bounded read. Each
	// post has its own later observation, not the time we receive stdin.
	if row.ObservedAt.Before(started) || row.ObservedAt.After(started.Add(2*time.Minute)) || row.ObservedAt.After(now) {
		return errInvalidImportedReport
	}
	if row.Status != platform.AnalyticsStatusOK && row.Status != platform.AnalyticsStatusNotFound {
		return errInvalidImportedReport
	}
	var post models.ImportedPost
	q := tx.NewSelect().Model(&post).Column("id", "provider_post_id", "published_at", "first_seen_at").Where("id = ?", row.PostID)
	if err := visibleReportPosts(q, account, now).Scan(ctx); err != nil {
		return errInvalidImportedReport
	}
	if row.PostID != post.ID || row.ProviderPostID != post.ProviderPostID || !row.PublishedAt.Equal(post.PublishedAt) || post.FirstSeenAt.After(started) {
		return errInvalidImportedReport
	}
	return nil
}

func (batch *importedHistoryBatch) storeImportedPost(ctx context.Context, tx bun.Tx, account models.SocialAccount, row ImportedPostMetrics, now time.Time) (bool, error) {
	at := row.ObservedAt.UTC().Truncate(time.Microsecond)
	state := &models.AnalyticsSyncState{
		ID: stateID(subjectImportedPost, row.PostID), SubjectType: subjectImportedPost, SubjectID: row.PostID,
		WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID, Platform: account.Platform,
		Status: string(row.Status), LastAttemptedAt: at, CreatedAt: now, UpdatedAt: now, MetricsJSON: "{}", MetricMetadataJSON: "{}",
	}
	if row.Status != platform.AnalyticsStatusOK {
		return upsertImportedState(ctx, tx, state, nil)
	}
	metrics, err := importedMeasurements(account.Platform, row)
	if err != nil {
		return false, err
	}
	// Empty counters are a real provider result. A report containing
	// only excluded fields cannot claim a successful observation.
	if len(metrics) == 0 && (len(row.Metrics) != 0 || len(row.MetricMetadata) != 0) {
		return false, nil
	}
	values, meta, err := metrics.ValuesAndMetadata(account.Platform)
	if err != nil {
		return false, errInvalidImportedReport
	}
	prior := batch.previous[row.PostID]
	oldValues, oldMeta := prior.decode(account.Platform)
	var expires *time.Time
	if batch.fast && account.Platform == "youtube" && len(values) > 0 {
		expires = prior.keepYouTubePeriod(row, oldValues, oldMeta, values, meta, now)
	}
	if err := setImportedMetrics(state, values, meta); err != nil {
		return false, err
	}
	changed, err := upsertImportedState(ctx, tx, state, expires)
	if err == nil && changed && len(values) > 0 && at.After(importedHistoryCutoff(account.Platform, now)) {
		batch.observations = appendImportedObservation(batch.observations, account, row.PostID, prior.LastSuccessAt, oldValues, oldMeta)
		batch.observations = appendImportedObservation(batch.observations, account, row.PostID, at, values, meta)
	}
	return changed, err
}

func setImportedMetrics(state *models.AnalyticsSyncState, values platform.AnalyticsValues, meta map[string]platform.AnalyticsMetricMetadata) error {
	encoded, err := json.Marshal(values)
	if err != nil {
		return err
	}
	state.MetricsJSON = string(encoded)
	state.LastSuccessAt = state.LastAttemptedAt
	state.MetricMetadataJSON, err = encodeMetricMetadata(meta)
	return err
}

func upsertImportedState(ctx context.Context, tx bun.Tx, state *models.AnalyticsSyncState, expires *time.Time) (bool, error) {
	// A later not_found advances only the attempt clock. Keep any previous
	// success. An older replay or duplicate must never move either clock.
	q := tx.NewInsert().Model(state).On("CONFLICT (id) DO UPDATE").
		Set("last_attempted_at = EXCLUDED.last_attempted_at, updated_at = EXCLUDED.updated_at").
		Where("?TableAlias.workspace_id = EXCLUDED.workspace_id AND ?TableAlias.social_account_id = EXCLUDED.social_account_id AND ?TableAlias.platform = EXCLUDED.platform").
		Where("?TableAlias.subject_type = EXCLUDED.subject_type AND ?TableAlias.subject_id = EXCLUDED.subject_id").
		Where("(?TableAlias.last_attempted_at IS NULL OR ?TableAlias.last_attempted_at < EXCLUDED.last_attempted_at)").
		Where("(?TableAlias.last_success_at IS NULL OR ?TableAlias.last_success_at < EXCLUDED.last_attempted_at)")
	if state.Status == string(platform.AnalyticsStatusOK) {
		q = q.Set("status = EXCLUDED.status")
		if state.MetricsJSON == "{}" {
			// A successful empty read distinguishes unavailable from pending,
			// without renewing or erasing previously measured values.
			q = q.Set("last_success_at = CASE WHEN ?TableAlias.metrics_json = '{}' THEN EXCLUDED.last_success_at ELSE ?TableAlias.last_success_at END")
		} else {
			q = q.Set("metrics_json = EXCLUDED.metrics_json, metric_metadata_json = EXCLUDED.metric_metadata_json, last_success_at = EXCLUDED.last_success_at").
				Set("imported_period_expires_at = ?", expires)
		}
	}
	res, err := q.Exec(ctx)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
