package analytics

import (
	"context"
	"strings"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/postimport"
	"github.com/uptrace/bun"
)

// TikTok returns only post IDs and counts. Check the OAuth subject locally
// rather than requesting an additional profile scope or making another call.
// A legacy credential is owned directly by the selected social account.
func (s *Service) checkBatchPosts(ctx context.Context, account models.SocialAccount, posts []models.ImportedPost, at time.Time) error {
	if account.Platform == "tiktok" && account.OAuthGrantID != "" {
		ok, err := s.db.NewSelect().Model((*models.OAuthGrant)(nil)).
			Where("id = ? AND workspace_id = ? AND provider = ? AND provider_subject = ?", account.OAuthGrantID, account.WorkspaceID, account.Platform, account.AccountID).
			Where("revoked_at IS NULL AND validation_status = 'valid'").Exists(ctx)
		if err != nil {
			return err
		}
		if !ok {
			return platform.NewAnalyticsError(platform.AnalyticsStatusPermissionRequired, "account_changed")
		}
	}
	ids := make([]string, len(posts))
	for i, post := range posts {
		ids[i] = post.ID
	}
	var rows []models.ImportedPost
	q := s.db.NewSelect().Model(&rows).Column("id", "provider_post_id", "published_at").Where("id IN (?)", bun.List(ids))
	if err := visibleReportPosts(q, account, at).Scan(ctx); err != nil {
		return err
	}
	current := make(map[string]models.ImportedPost, len(rows))
	for _, row := range rows {
		current[row.ID] = row
	}
	for _, post := range posts {
		row, ok := current[post.ID]
		if !ok || post.ProviderPostID != row.ProviderPostID || !post.PublishedAt.Equal(row.PublishedAt) {
			return platform.NewAnalyticsError(platform.AnalyticsStatusPermissionRequired, "account_changed")
		}
		delete(current, post.ID)
	}
	return nil
}

func (s *Service) measureImportedBatch(ctx context.Context, imports *postimport.Service, req ImportedReportRequest, account models.SocialAccount, adapter platform.BatchContentAnalyticsAdapter, token string, posts []models.ImportedPost, report *ImportedReport) error {
	if len(posts) == 0 || req.Limit < 1 {
		return nil
	}
	if err := s.checkReportAccount(ctx, imports, req, account); err != nil {
		return err
	}
	selected := posts[:min(req.Limit, len(posts))]
	at := s.now().UTC()
	if err := s.checkBatchPosts(ctx, account, selected, at); err != nil {
		return err
	}
	ids := make([]string, len(selected))
	for i, post := range selected {
		ids[i] = post.ProviderPostID
	}
	batch, err := adapter.FetchContentAnalyticsBatch(ctx, token, platform.ContentAnalyticsRequest{
		AccountID: account.AccountID, ExternalIDs: ids, GrantedScopes: strings.Fields(account.GrantedScopes),
	})
	if err != nil {
		return err
	}
	// Only commit a page to the report after validating every returned row.
	// Preserve the caller's cursor order, regardless of provider response order.
	rows := make([]ImportedPostMetrics, len(selected))
	for i, post := range selected {
		row := ImportedPostMetrics{PostID: post.ID, ProviderPostID: post.ProviderPostID, PublishedAt: post.PublishedAt, ObservedAt: at, Status: platform.AnalyticsStatusNotFound}
		if measurements, ok := batch[post.ProviderPostID]; ok {
			row.Metrics, row.MetricMetadata, err = measurements.ValuesAndMetadata(account.Platform)
			if err != nil {
				return err
			}
			row.Status = platform.AnalyticsStatusOK
		}
		rows[i] = row
	}
	report.Posts = append(report.Posts, rows...)
	report.NextAfter = ""
	if len(posts) > req.Limit {
		report.NextAfter = selected[len(selected)-1].ID
	}
	return nil
}
