package analytics

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/dataretention"
	"github.com/openpost/backend/internal/services/postimport"
	"github.com/uptrace/bun"
)

// MaxImportedReportSize limits one explicit operator read to ten posts.
const MaxImportedReportSize = 10
const importedReportSubject = "imported_report"

// SupportsImportedReport limits operator reads and historical opt-in to
// providers that can measure a post from its imported provider ID.
func SupportsImportedReport(provider string) bool {
	switch provider {
	case "youtube", "instagram", "threads", "linkedin", "tiktok":
		return true
	default:
		return false
	}
}

type ImportedReportRequest struct {
	WorkspaceID        string
	AccountID          string
	After              string
	Limit              int
	AccountInsights    bool
	Retention          bool
	ThumbnailReach     bool
	CreateReachJob     bool
	FastMetrics        bool // Scheduled lifetime counters only. Operator reports retain their full detail.
	scheduled          *importedSync
	requiredActivation string
}

func (r ImportedReportRequest) accountReport() bool {
	return r.AccountInsights || r.ThumbnailReach || r.CreateReachJob
}

func (r ImportedReportRequest) valid(imports *postimport.Service) bool {
	if r.WorkspaceID == "" || r.AccountID == "" || r.Limit < 1 || r.Limit > MaxImportedReportSize {
		return false
	}
	modes := 0
	for _, enabled := range []bool{r.AccountInsights, r.ThumbnailReach, r.CreateReachJob, r.Retention} {
		if enabled {
			modes++
		}
	}
	if modes > 1 {
		return false
	}
	if r.accountReport() {
		return r.After == ""
	}
	return imports != nil && (!r.Retention || r.Limit == 1)
}

type ImportedReport struct {
	WorkspaceID string                     `json:"workspace_id"`
	AccountID   string                     `json:"account_id"`
	Platform    string                     `json:"platform"`
	ObservedAt  time.Time                  `json:"observed_at"`
	Status      platform.AnalyticsStatus   `json:"status"`
	ErrorCode   string                     `json:"error_code,omitempty"`
	RetryAt     time.Time                  `json:"retry_at,omitzero"`
	NextAfter   string                     `json:"next_after,omitempty"`
	Posts       []ImportedPostMetrics      `json:"posts,omitempty"`
	Breakdowns  platform.AccountBreakdowns `json:"breakdowns,omitempty"`
}

type ImportedPostMetrics struct {
	PostID         string                                      `json:"post_id"`
	ProviderPostID string                                      `json:"provider_post_id"`
	PublishedAt    time.Time                                   `json:"published_at"`
	ObservedAt     time.Time                                   `json:"observed_at"`
	Status         platform.AnalyticsStatus                    `json:"status"`
	Metrics        platform.AnalyticsValues                    `json:"metrics,omitempty"`
	MetricMetadata map[string]platform.AnalyticsMetricMetadata `json:"metric_metadata,omitempty"`
}

// ImportedReport stores eligible post measurements separately from published
// renditions. Account breakdowns and retention curves stay in the response.
func (s *Service) ImportedReport(ctx context.Context, imports *postimport.Service, req ImportedReportRequest) (ImportedReport, error) {
	var report ImportedReport
	if !req.valid(imports) {
		return report, errors.New("invalid imported analytics request")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	account, adapter, err := s.reportAccount(ctx, imports, req)
	if err != nil {
		return report, err
	}
	now := s.now().UTC()
	report = ImportedReport{WorkspaceID: account.WorkspaceID, AccountID: account.ID, Platform: account.Platform, ObservedAt: now, Status: platform.AnalyticsStatusOK}
	posts, err := s.reservePage(ctx, &req, account, &report)
	if err != nil || (len(posts) == 0 && !req.accountReport()) {
		return report, err
	}
	report.NextAfter = req.After
	// Only the normal token manager may refresh a grant. A provider failure
	// stops this page and is converted to a safe, persisted retry boundary.
	token, err := s.analyticsAccessToken(ctx, adapter, account.ID)
	switch {
	case err != nil || strings.TrimSpace(token) == "":
		err = platform.NewAnalyticsError(platform.AnalyticsStatusPermissionRequired, "account_token_unavailable")
	case req.accountReport():
		if err = s.checkReportAccount(ctx, imports, req, account); err == nil {
			input := platform.AccountAnalyticsRequest{
				AccountID: account.AccountID, GrantedScopes: strings.Fields(account.GrantedScopes), CapabilityState: analyticsCapabilityState(account.CapabilityState),
				ReportingPeriodStart: now.AddDate(0, 0, -30), ReportingPeriodEnd: now,
			}
			if req.AccountInsights {
				report.Breakdowns, err = platform.FetchAccountBreakdowns(ctx, adapter, token, input)
			} else {
				report.Breakdowns, err = platform.FetchYouTubeReach(ctx, adapter, token, input, req.CreateReachJob)
			}
		}
	default:
		err = s.measureReportPage(ctx, imports, req, account, adapter, token, posts, &report)
	}
	return s.settlePage(ctx, imports, req, account, report, err)
}

// Keep the lease until the attempt clock is stored. On a storage failure
// leave its short crash deadline intact rather than immediately re-reading.
func (s *Service) settlePage(ctx context.Context, imports *postimport.Service, req ImportedReportRequest, account models.SocialAccount, report ImportedReport, cause error) (ImportedReport, error) {
	settle, cancelSettle := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelSettle()
	if cause != nil {
		if err := s.finishReport(settle, &report, cause); err != nil {
			return ImportedReport{}, err
		}
	}
	if err := s.checkReportAccount(settle, imports, req, account); err != nil {
		return ImportedReport{}, err
	}
	if err := s.storeLiveReport(settle, account, req, report); err != nil {
		return ImportedReport{}, err
	}
	if cause == nil {
		if err := s.finishReport(settle, &report, nil); err != nil {
			return ImportedReport{}, err
		}
	}
	return report, nil
}

func (s *Service) loadReportAccount(ctx context.Context, imports *postimport.Service, req ImportedReportRequest) (models.SocialAccount, error) {
	if req.accountReport() {
		var account models.SocialAccount
		if err := s.db.NewSelect().Model(&account).ExcludeColumn("access_token_encrypted", "refresh_token_encrypted").
			Where("workspace_id = ? AND id = ? AND is_active = ?", req.WorkspaceID, req.AccountID, true).Scan(ctx); err != nil {
			return account, errors.New("account is unavailable in this workspace")
		}
		if account.Platform != "youtube" && !req.AccountInsights {
			return account, errors.New("thumbnail reports require YouTube")
		}
		if account.Platform != "youtube" && account.Platform != "instagram" {
			return account, errors.New("account breakdowns require YouTube or Instagram")
		}
		return account, nil
	}
	account, err := imports.CheckReadAccess(ctx, req.WorkspaceID, req.AccountID)
	if err != nil {
		return account, err
	}
	state, err := imports.Status(ctx, req.WorkspaceID, req.AccountID)
	if err != nil || !state.Enabled || state.Platform != account.Platform {
		return account, errors.New("native imports must be enabled for this account")
	}
	if req.scheduled != nil && state.ID != req.scheduled.ActivationID {
		return account, errors.New("native post activation changed")
	}
	if state.Status == string(platform.NativePostRateLimited) && state.NextEligibleAt.After(s.now()) {
		return account, errors.New("native post reads are rate limited")
	}
	return account, nil
}

func (s *Service) reportAccount(ctx context.Context, imports *postimport.Service, req ImportedReportRequest) (models.SocialAccount, platform.AnalyticsAdapter, error) {
	account, err := s.loadReportAccount(ctx, imports, req)
	if err != nil {
		return account, nil, err
	}
	if req.requiredActivation != "" {
		if imports == nil {
			return account, nil, errors.New("missing import service")
		}
		state, err := imports.Status(ctx, req.WorkspaceID, req.AccountID)
		if err != nil || state.ID != req.requiredActivation || !state.Enabled || state.Platform != account.Platform {
			return account, nil, errors.New("native post activation changed")
		}
	}
	return s.authorizeReportAccount(ctx, account, req)
}

func (s *Service) authorizeReportAccount(ctx context.Context, account models.SocialAccount, req ImportedReportRequest) (models.SocialAccount, platform.AnalyticsAdapter, error) {
	if !SupportsImportedReport(account.Platform) || strings.TrimSpace(account.AccountID) == "" {
		return account, nil, errors.New("provider account does not support imported analytics")
	}
	if req.Retention && account.Platform != "youtube" {
		return account, nil, errors.New("retention requires a YouTube account")
	}
	if err := s.readGrantScopes(ctx, &account); err != nil {
		return account, nil, errors.New("active provider authorization required")
	}
	if !s.isAnalyticsEnabled(ctx, account.ID) || !s.isProviderOperationEnabled(ctx, account) {
		return account, nil, errors.New("account analytics is unavailable or disabled")
	}
	adapter := s.analyticsAdapter(account)
	if adapter == nil {
		return account, nil, errors.New("analytics adapter unavailable")
	}
	support := analyticsSupportForAccount(adapter, account)
	supported, required := support.Content, support.ContentRequiredScopes
	// Instagram's basic profile read needs no insight grant. Its audience
	// reports require the same insight scope as per-post measurements.
	if req.accountReport() && account.Platform != "instagram" {
		supported, required = support.Account, support.AccountRequiredScopes
	}
	if !supported || len(platform.MissingAnalyticsScopes(account.GrantedScopes, required)) != 0 {
		return account, nil, errors.New("provider analytics authorization required")
	}
	return account, adapter, nil
}

// A refresh or reconnect can change scopes or identity while a page is in
// flight. Recheck before the next provider read and before returning results.
func (s *Service) checkReportAccount(ctx context.Context, imports *postimport.Service, req ImportedReportRequest, account models.SocialAccount) error {
	current, _, err := s.reportAccount(ctx, imports, req)
	if err != nil || current.Platform != account.Platform || current.OAuthGrantID != account.OAuthGrantID ||
		current.AccountID != account.AccountID || current.GrantedScopes != account.GrantedScopes || current.CapabilityState != account.CapabilityState {
		return platform.NewAnalyticsError(platform.AnalyticsStatusPermissionRequired, "account_changed")
	}
	return nil
}

// Filter stale YouTube records here without deleting unrelated data.
func visibleReportPosts(q *bun.SelectQuery, account models.SocialAccount, now time.Time) *bun.SelectQuery {
	q = q.Where("?TableAlias.workspace_id = ? AND ?TableAlias.social_account_id = ? AND ?TableAlias.platform = ?", account.WorkspaceID, account.ID, account.Platform).
		Where("?TableAlias.origin = ? AND TRIM(?TableAlias.provider_post_id) <> '' AND ?TableAlias.published_at < ?", platform.ImportedPostOriginExternal, now)
	if account.Platform == "youtube" {
		q = q.Where("?TableAlias.last_seen_at > ?", now.Add(-dataretention.YouTubeCacheAge))
	}
	return q
}

type reportCandidate struct {
	Empty                                       bool
	ID, ProviderPostID, ExternalURL             string
	PublishedAt, LastAttemptedAt, LastSuccessAt time.Time
}

// A delivery can resolve after import. Apply the dashboard's normalized
// identities before counting page slots, even for provider URL aliases.
// Stream in keyset order so an arbitrary number of owned rows can be skipped.
func (s *Service) walkReportPosts(ctx context.Context, account models.SocialAccount, now time.Time, after string, visit func(reportCandidate) bool) error {
	owned, err := s.managedImportIdentities(ctx, account.WorkspaceID, []string{account.ID}, map[string]models.SocialAccount{account.ID: account})
	if err != nil {
		return err
	}
	managed := func(id string) bool {
		return owned[importedIdentity{account.ID, platform.NativePostPublishedIdentity(account.Platform, id)}]
	}
	q := visibleReportPosts(s.db.NewSelect().Model((*models.ImportedPost)(nil)), account, now).
		Column("id", "provider_post_id", "published_at", "external_url").
		ColumnExpr("m.last_attempted_at, m.last_success_at, CASE WHEN m.last_success_at IS NOT NULL AND m.metrics_json = '{}' THEN TRUE ELSE FALSE END AS empty").
		Join(`LEFT JOIN analytics_sync_states AS m ON m.subject_type = ? AND m.subject_id = ?TableAlias.id
			AND m.workspace_id = ?TableAlias.workspace_id AND m.social_account_id = ?TableAlias.social_account_id
			AND m.platform = ?TableAlias.platform`, subjectImportedPost).
		Where("m.status IS NULL OR m.status <> ?", platform.AnalyticsStatusNotFound)
	if after != "" {
		var cursor models.ImportedPost
		seek := visibleReportPosts(s.db.NewSelect().Model(&cursor).Column("id", "provider_post_id", "published_at"), account, now)
		if err := seek.Where("id = ?", after).Scan(ctx); err != nil || managed(cursor.ProviderPostID) || cursor.PublishedAt.IsZero() {
			return errors.New("invalid or expired imported post cursor")
		}
		q = q.Where("(?TableAlias.published_at < ? OR (?TableAlias.published_at = ? AND ?TableAlias.id < ?))", cursor.PublishedAt, cursor.PublishedAt, cursor.ID)
	}
	rows, err := q.OrderExpr("?TableAlias.published_at DESC, ?TableAlias.id DESC").Rows(ctx)
	if err != nil {
		return fmt.Errorf("read imported post page: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var row reportCandidate
		if err := s.db.ScanRow(ctx, rows, &row); err != nil {
			return fmt.Errorf("scan imported post page: %w", err)
		}
		if !row.PublishedAt.IsZero() && !managed(row.ProviderPostID) && !visit(row) {
			break
		}
	}
	return rows.Err()
}

func (s *Service) reportPage(ctx context.Context, req ImportedReportRequest, account models.SocialAccount, now time.Time) ([]models.ImportedPost, error) {
	posts := make([]models.ImportedPost, 0, req.Limit+1)
	err := s.walkReportPosts(ctx, account, now, req.After, func(p reportCandidate) bool {
		posts = append(posts, models.ImportedPost{ID: p.ID, ProviderPostID: p.ProviderPostID, PublishedAt: p.PublishedAt, ExternalURL: p.ExternalURL})
		return len(posts) <= req.Limit
	})
	return posts, err
}

// A canonical Reel permalink supplies the media type even when Instagram
// Login cannot request media_product_type. Never fetch the permalink itself.
func importedOutputProfile(provider, permalink string) string {
	if provider == "instagram" {
		u, err := url.Parse(permalink)
		if err == nil && u.Scheme == "https" && u.User == nil && (u.Host == "www.instagram.com" || u.Host == "instagram.com") &&
			strings.HasPrefix(u.Path, "/reel/") && len(u.Path) > len("/reel/") {
			return "instagram.reel"
		}
	}
	return ""
}

func (s *Service) measureReportPage(ctx context.Context, imports *postimport.Service, req ImportedReportRequest, account models.SocialAccount, adapter platform.AnalyticsAdapter, token string, posts []models.ImportedPost, report *ImportedReport) error {
	if batch, ok := adapter.(platform.BatchContentAnalyticsAdapter); req.FastMetrics && !req.Retention && ok {
		return s.measureImportedBatch(ctx, imports, req, account, batch, token, posts, report)
	}
	for _, post := range posts[:min(req.Limit, len(posts))] {
		if err := s.checkReportAccount(ctx, imports, req, account); err != nil {
			return err
		}
		at := s.now().UTC()
		input := platform.ContentAnalyticsRequest{
			AccountID: account.AccountID, ExternalIDs: []string{post.ProviderPostID}, GrantedScopes: strings.Fields(account.GrantedScopes),
			OutputProfile: importedOutputProfile(account.Platform, post.ExternalURL),
			PublishedAt:   post.PublishedAt, ReportingPeriodStart: post.PublishedAt, ReportingPeriodEnd: at,
		}
		row := ImportedPostMetrics{PostID: post.ID, ProviderPostID: post.ProviderPostID, PublishedAt: post.PublishedAt, ObservedAt: at, Status: platform.AnalyticsStatusOK}
		var err error
		if req.Retention {
			report.Breakdowns, err = platform.FetchVideoRetention(ctx, adapter, token, input)
		} else {
			row.Metrics, row.MetricMetadata, err = fetchContentMeasurements(ctx, adapter, token, input, account.Platform)
		}
		if err != nil {
			row.Metrics, row.MetricMetadata = nil, nil
			row.Status, _, _ = classifyAnalyticsError(err)
			if row.Status != platform.AnalyticsStatusNotFound {
				return err
			}
		}
		report.Posts = append(report.Posts, row)
		report.NextAfter = post.ID
	}
	if len(posts) <= req.Limit {
		report.NextAfter = ""
	}
	return nil
}

// Reserve a single in-flight report per account before provider I/O, retaining
// only retry metadata. Imported measurements never enter rendition storage.
func (s *Service) reserveReport(ctx context.Context, account models.SocialAccount, at time.Time) error {
	blocked, err := s.accountRateLimited(ctx, account, at)
	if err != nil {
		return err
	}
	if blocked {
		return errors.New("account analytics is rate limited")
	}
	state := &models.AnalyticsSyncState{
		ID: stateID(importedReportSubject, account.ID), SubjectType: importedReportSubject, SubjectID: account.ID, WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID, Platform: account.Platform,
		Status: string(platform.AnalyticsStatusPending), MetricsJSON: "{}", MetricMetadataJSON: "{}", LastAttemptedAt: at, NextSyncAt: at.Add(3 * time.Minute), CreatedAt: at, UpdatedAt: at,
	}
	result, err := s.db.NewInsert().Model(state).On("CONFLICT (id) DO UPDATE").
		Set("status = EXCLUDED.status, next_sync_at = EXCLUDED.next_sync_at, last_attempted_at = EXCLUDED.last_attempted_at, updated_at = EXCLUDED.updated_at").
		Where("?TableAlias.next_sync_at <= EXCLUDED.last_attempted_at").Exec(ctx)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n != 1 {
		return errors.New("account report busy or waiting for retry")
	}
	return nil
}

func (s *Service) finishReport(ctx context.Context, report *ImportedReport, cause error) error {
	id := stateID(importedReportSubject, report.AccountID)
	if cause == nil {
		_, err := s.db.NewDelete().Model((*models.AnalyticsSyncState)(nil)).Where("id = ? AND last_attempted_at = ?", id, report.ObservedAt).Exec(ctx)
		return err
	}
	status, code, retry := classifyAnalyticsError(cause)
	report.Status, report.ErrorCode = status, string(status)
	switch code {
	case "account_token_unavailable", "account_changed", "missing_scope":
		report.ErrorCode = code
	default:
		if status == platform.AnalyticsStatusFailed {
			report.ErrorCode = "provider_request_failed"
		}
	}
	if status == platform.AnalyticsStatusRateLimited {
		retry = max(retry, sweepInterval)
	} else {
		retry = max(retry, time.Hour)
	}
	now := s.now().UTC()
	report.RetryAt = now.Add(retry)
	_, err := s.db.NewUpdate().Model((*models.AnalyticsSyncState)(nil)).Set("status = ?", status).
		Set("next_sync_at = ?", report.RetryAt).Set("updated_at = ?", now).Where("id = ? AND last_attempted_at = ?", id, report.ObservedAt).Exec(ctx)
	return err
}

func (s *Service) reservePage(ctx context.Context, req *ImportedReportRequest, account models.SocialAccount, report *ImportedReport) ([]models.ImportedPost, error) {
	now := report.ObservedAt
	// Validate operator cursors before admission. For background work the
	// eligibility decision must use the last committed attempts under lease.
	var posts []models.ImportedPost
	var err error
	if req.scheduled == nil && !req.accountReport() {
		posts, err = s.reportPage(ctx, *req, account, now)
		if err != nil || len(posts) == 0 {
			return posts, err
		}
	}
	if err = s.reserveReport(ctx, account, now); err != nil {
		return nil, err
	}
	if req.scheduled != nil {
		posts, req.FastMetrics, err = s.scheduledPosts(ctx, account, *req.scheduled, now)
		if err != nil || len(posts) == 0 {
			return nil, errors.Join(err, s.finishReport(ctx, report, nil))
		}
	}
	return posts, nil
}
