package analytics

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/dataretention"
	"github.com/uptrace/bun"
)

const importedOverviewLimit = 500

// ImportedOverview summarizes every eligible post in the selected range.
// Items is a bounded sample in the requested order, independent of OpenPost pagination.
type ImportedOverview struct {
	Total      int               `json:"total"`
	Measured   int               `json:"measured"`
	Visibility MetricSummary     `json:"visibility"`
	Engagement MetricSummary     `json:"engagement"`
	Items      []ImportedContent `json:"items"`
}

// ImportedContent is read-only and cannot become a publication reference.
type ImportedContent struct {
	Growth         *PostGrowth                                 `json:"growth,omitempty"`
	ID             string                                      `json:"id"`
	AccountID      string                                      `json:"account_id"`
	Platform       string                                      `json:"platform"`
	Username       string                                      `json:"username"`
	Title          string                                      `json:"title"`
	Excerpt        string                                      `json:"excerpt"`
	ExternalURL    string                                      `json:"external_url,omitempty"`
	PublishedAt    time.Time                                   `json:"published_at"`
	CollectedAt    *time.Time                                  `json:"collected_at,omitempty"`
	Status         string                                      `json:"status"`
	Metrics        platform.AnalyticsValues                    `json:"metrics"`
	MetricMetadata map[string]platform.AnalyticsMetricMetadata `json:"metric_metadata"`
	Engagement     *int64                                      `json:"engagement,omitempty"`
	Visibility     *ContentVisibility                          `json:"visibility,omitempty"`
}

func (s *Service) importedOverviewAccounts(ctx context.Context, workspaceID string, accounts map[string]models.SocialAccount, selected []string) ([]string, error) {
	var enabled []models.PostImportState
	query := s.db.NewSelect().Model(&enabled).Column("social_account_id", "platform").
		Where("workspace_id = ? AND enabled = ?", workspaceID, true)
	if len(selected) > 0 {
		query.Where("social_account_id IN (?)", bun.List(selected))
	}
	if err := query.Scan(ctx); err != nil {
		return nil, fmt.Errorf("load analytics import choices: %w", err)
	}
	ids := make([]string, 0, len(enabled))
	for _, state := range enabled {
		account, ok := accounts[state.SocialAccountID]
		if !ok || !account.IsActive || account.WorkspaceID != workspaceID || account.Platform != state.Platform {
			continue
		}
		if s.canShowImportedAnalytics(ctx, account) {
			ids = append(ids, account.ID)
		}
	}
	return ids, nil
}

// Stored results require both current grants, just like the operator report.
// Resolving capabilities is local. Never request or refresh a token on this path.
func (s *Service) canShowImportedAnalytics(ctx context.Context, account models.SocialAccount) bool {
	account, adapter, err := s.authorizeReportAccount(ctx, account, ImportedReportRequest{})
	if err != nil {
		return false
	}
	reader, ok := adapter.(platform.NativePostReader)
	if !ok {
		return false
	}
	imports := reader.NativePostSupport()
	if resolver, ok := reader.(platform.AccountNativePostSupportResolver); ok {
		imports = resolver.ResolveAccountNativePostSupport(platform.NativePostAccountContext{AccountID: account.AccountID, GrantedScopes: account.GrantedScopes})
	}
	return imports.Supported && len(platform.MissingAnalyticsScopes(account.GrantedScopes, imports.RequiredScopes)) == 0
}

type importedIdentity struct {
	AccountID  string
	ExternalID string
}

// Older reconnects could leave published receipts on an inactive row.
// Match the provider destination, never the username or the OAuth grant,
// which can both change. Only selected active accounts receive the aliases.
func (s *Service) importReceiptOwners(ctx context.Context, workspaceID string, ids []string, accounts map[string]models.SocialAccount) (map[string][]string, error) {
	type destination struct{ platform, remoteID, instance, adapter string }
	key := func(a models.SocialAccount) destination {
		return destination{a.Platform, a.AccountID, a.InstanceURL, platform.AccountProviderKey(a.Platform, a.InstanceURL, a.CapabilityState)}
	}
	owners := make(map[string][]string, len(ids))
	selected := make(map[destination][]string, len(ids))
	remoteIDs := make([]string, 0, len(ids))
	for _, id := range ids {
		account := accounts[id]
		owners[id] = []string{id}
		if !account.IsActive || account.WorkspaceID != workspaceID || strings.TrimSpace(account.AccountID) == "" {
			continue
		}
		dest := key(account)
		selected[dest] = append(selected[dest], id)
		remoteIDs = append(remoteIDs, dest.remoteID)
		if account.Platform == "youtube" {
			// Use the same workspace-bound identifier as the reconnect flow.
			dest.remoteID = dataretention.RetiredYouTubeIdentity(workspaceID, account.AccountID)
			selected[dest] = append(selected[dest], id)
			remoteIDs = append(remoteIDs, dest.remoteID)
		}
	}
	if len(remoteIDs) == 0 {
		return owners, nil
	}
	var previous []models.SocialAccount
	err := s.db.NewSelect().Model(&previous).Column("id", "platform", "account_id", "instance_url", "capability_state_json").
		Where("workspace_id = ? AND is_active = ? AND account_id IN (?)", workspaceID, false, bun.List(remoteIDs)).Scan(ctx)
	if err != nil {
		return nil, fmt.Errorf("load previous analytics destinations: %w", err)
	}
	for _, old := range previous {
		if current := selected[key(old)]; len(current) > 0 {
			owners[old.ID] = current
		}
	}
	return owners, nil
}

// A provider receipt can finish after the native import. Both the dashboard
// and report pages must exclude it, even outside the selected date range.
func (s *Service) managedImportIdentities(ctx context.Context, workspaceID string, ids []string, accounts map[string]models.SocialAccount) (map[importedIdentity]bool, error) {
	owners, err := s.importReceiptOwners(ctx, workspaceID, ids, accounts)
	if err != nil {
		return nil, err
	}
	receiptIDs := make([]string, 0, len(owners))
	for id := range owners {
		receiptIDs = append(receiptIDs, id)
	}
	var receipts []struct{ AccountID, ExternalID, Platform string }
	err = s.db.NewRaw(`
		SELECT r.social_account_id AS account_id, r.external_id, r.platform FROM renditions r
		JOIN publications p ON p.id = r.publication_id
		WHERE p.workspace_id = ? AND r.social_account_id IN (?) AND r.external_id <> ''
		UNION ALL
		SELECT r.social_account_id, seg.external_id, r.platform FROM rendition_segments seg
		JOIN renditions r ON r.id = seg.rendition_id JOIN publications p ON p.id = r.publication_id
		WHERE p.workspace_id = ? AND r.social_account_id IN (?) AND seg.external_id <> ''
		UNION ALL
		SELECT social_account_id, external_id, provider FROM provider_deliveries
		WHERE workspace_id = ? AND social_account_id IN (?) AND external_id <> ''`,
		workspaceID, bun.List(receiptIDs), workspaceID, bun.List(receiptIDs), workspaceID, bun.List(receiptIDs)).Scan(ctx, &receipts)
	if err != nil {
		return nil, fmt.Errorf("load published analytics identities: %w", err)
	}
	owned := make(map[importedIdentity]bool, len(receipts))
	for _, receipt := range receipts {
		externalID := platform.NativePostPublishedIdentity(receipt.Platform, receipt.ExternalID)
		for _, id := range owners[receipt.AccountID] {
			if accounts[id].Platform == receipt.Platform && externalID != "" {
				owned[importedIdentity{id, externalID}] = true
			}
		}
	}
	return owned, nil
}

type importedOverviewRow struct {
	ID, AccountID, Platform, ProviderPostID   string
	Title, Excerpt, ExternalURL               string
	PublishedAt, LastSuccessAt                time.Time
	Status, MetricsJSON, MetricMetadataJSON   string
	ImportWatermark, LastAttemptedAt, RetryAt time.Time
	ImportStatus, ReportStatus                string
	NextEligibleAt                            time.Time
}

func (s *Service) loadImportedOverview(ctx context.Context, workspaceID string, accounts map[string]models.SocialAccount, options OverviewOptions, overview *Overview) (*ImportedOverview, error) {
	ids, err := s.importedOverviewAccounts(ctx, workspaceID, accounts, options.AccountIDs)
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	owned, err := s.managedImportIdentities(ctx, workspaceID, ids, accounts)
	if err != nil {
		return nil, err
	}
	cutoff := overview.GeneratedAt.Add(-dataretention.YouTubeCacheAge)
	query := s.db.NewSelect().TableExpr("imported_posts AS p").
		ColumnExpr("p.id, p.social_account_id AS account_id, p.platform, p.provider_post_id, p.external_url, p.published_at").
		ColumnExpr("substr(p.title, 1, 256) AS title, substr(p.text, 1, 400) AS excerpt").
		ColumnExpr("st.status, st.metrics_json, st.metric_metadata_json, st.last_success_at").
		ColumnExpr("st.last_attempted_at, opt.import_watermark, opt.status AS import_status, opt.next_eligible_at, report.status AS report_status, report.next_sync_at AS retry_at").
		Join("JOIN social_accounts AS a ON a.id = p.social_account_id AND a.workspace_id = p.workspace_id AND a.platform = p.platform AND a.is_active = ?", true).
		Join("JOIN post_import_states AS opt ON opt.social_account_id = p.social_account_id AND opt.workspace_id = p.workspace_id AND opt.platform = p.platform AND opt.enabled = ?", true).
		Join(`LEFT JOIN analytics_sync_states AS report ON report.subject_type = ? AND report.subject_id = p.social_account_id
			AND report.workspace_id = p.workspace_id AND report.social_account_id = p.social_account_id AND report.platform = p.platform`, importedReportSubject).
		Join(`LEFT JOIN analytics_sync_states AS st ON st.subject_type = ? AND st.subject_id = p.id
			AND st.workspace_id = p.workspace_id AND st.social_account_id = p.social_account_id AND st.platform = p.platform
			AND (p.platform <> 'youtube' OR st.last_success_at IS NULL OR st.last_success_at > ?)`, subjectImportedPost, cutoff).
		Where("p.workspace_id = ? AND p.social_account_id IN (?)", workspaceID, bun.List(ids)).
		Where("p.origin = ? AND TRIM(p.provider_post_id) <> '' AND p.published_at < ?", platform.ImportedPostOriginExternal, overview.RangeEnd).
		Where("p.platform <> 'youtube' OR p.last_seen_at > ?", cutoff).
		Where("st.status IS NULL OR st.status <> ?", platform.AnalyticsStatusNotFound)
	if overview.RangeDays != 0 || options.From != "" {
		query.Where("p.published_at >= ?", overview.RangeStart)
	}
	rows, err := query.Rows(ctx)
	if err != nil {
		return nil, fmt.Errorf("read imported analytics: %w", err)
	}
	defer rows.Close()
	var summary ImportedOverview
	var subjects []growthSubject
	for rows.Next() {
		var row importedOverviewRow
		if err := s.db.ScanRow(ctx, rows, &row); err != nil {
			return nil, fmt.Errorf("scan imported analytics: %w", err)
		}
		identity := importedIdentity{row.AccountID, platform.NativePostPublishedIdentity(row.Platform, row.ProviderPostID)}
		if owned[identity] || row.PublishedAt.IsZero() {
			continue
		}
		if row.PublishedAt.Before(overview.RangeStart) {
			overview.RangeStart = row.PublishedAt
		}
		item := row.content(accounts[row.AccountID].AccountUsername)
		subjects = append(subjects, row.growthSubject(item))
		summary.add(item, options.Sort)
	}
	if err := rows.Err(); err != nil || summary.Total == 0 {
		return nil, err
	}
	summary.rank(options.Sort)
	if err := s.loadImportedGrowth(ctx, workspaceID, subjects, summary.Items, overview); err != nil {
		return nil, err
	}
	return &summary, nil
}

func (row importedOverviewRow) content(username string) ImportedContent {
	item := ImportedContent{
		ID: row.ID, AccountID: row.AccountID, Platform: row.Platform, Username: username,
		Title: strings.TrimSpace(row.Title), Excerpt: strings.TrimSpace(row.Excerpt),
		PublishedAt: row.PublishedAt, Status: row.Status,
		Metrics: platform.AnalyticsValues{}, MetricMetadata: map[string]platform.AnalyticsMetricMetadata{},
	}
	if item.Status == "" {
		item.Status = string(platform.AnalyticsStatusPending)
	}
	if platform.IsSafeContentURL(row.ExternalURL) {
		item.ExternalURL = row.ExternalURL
	}
	if row.LastSuccessAt.IsZero() {
		return item
	}
	item.CollectedAt = &row.LastSuccessAt
	item.Metrics, item.MetricMetadata = decodeAnalyticsMetrics(row.MetricsJSON, row.MetricMetadataJSON, platform.AnalyticsMetricSubjectContent, row.Platform)
	if len(item.Metrics) == 0 {
		item.Metrics = platform.AnalyticsValues{}
		item.MetricMetadata = map[string]platform.AnalyticsMetricMetadata{}
		if item.Status == string(platform.AnalyticsStatusOK) {
			item.Status = "unavailable"
		}
		return item
	}
	item.Visibility = projectedVisibility(ContentOverview{Platform: item.Platform, Metrics: item.Metrics, MetricMetadata: item.MetricMetadata})
	compatible := compatibleContentValues(item.Metrics, item.MetricMetadata)
	if platform.HasEngagementMetric(compatible) {
		value := platform.EngagementTotal(compatible)
		item.Engagement = &value
	}
	return item
}

func (summary *ImportedOverview) add(item ImportedContent, order string) {
	summary.Total++
	if len(item.Metrics) > 0 {
		summary.Measured++
	}
	addVisibility(&summary.Visibility, item.Visibility)
	if item.Engagement != nil {
		summary.Engagement.Value += *item.Engagement
		summary.Engagement.Measured++
	}
	summary.Items = append(summary.Items, item)
	// Bound memory while still ranking and summarizing the complete range.
	if len(summary.Items) == 2*importedOverviewLimit {
		summary.rank(order)
	}
}

func (summary *ImportedOverview) rank(order string) {
	slices.SortFunc(summary.Items, func(a, b ImportedContent) int {
		left, leftOK := a.rankValue(order)
		right, rightOK := b.rankValue(order)
		if leftOK != rightOK {
			if leftOK {
				return -1
			}
			return 1
		}
		if left != right {
			return cmp.Compare(right, left)
		}
		if !a.PublishedAt.Equal(b.PublishedAt) {
			return b.PublishedAt.Compare(a.PublishedAt)
		}
		return cmp.Compare(a.ID, b.ID)
	})
	if len(summary.Items) > importedOverviewLimit {
		clear(summary.Items[importedOverviewLimit:])
		summary.Items = summary.Items[:importedOverviewLimit]
	}
}

func (item ImportedContent) rankValue(order string) (int64, bool) {
	switch order {
	case "newest":
		return 0, true
	case "views":
		return compatibleCountMetricValue(item.Metrics, item.MetricMetadata, platform.MetricViews, platform.AnalyticsMetricAggregationLifetimeTotal)
	case "visibility":
		if item.Visibility != nil {
			return item.Visibility.Value, true
		}
	default:
		if item.Engagement != nil {
			return *item.Engagement, true
		}
	}
	return 0, false
}
