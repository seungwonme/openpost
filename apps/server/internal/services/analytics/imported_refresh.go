package analytics

import (
	"context"
	"log"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/postimport"
)

const subjectImportedRefresh = "imported_refresh"

// SetImportedRefresh enables the operator-selected follow-up on account jobs.
// No background reads are scheduled by the dashboard or by a new Service.
func (s *Service) SetImportedRefresh(imports *postimport.Service) {
	s.importedRefresh = imports
}

func (s *Service) refreshImportedPosts(ctx context.Context, account models.SocialAccount) {
	if s.importedRefresh == nil || !SupportsImportedReport(account.Platform) {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	now := s.now().UTC().Truncate(time.Microsecond)
	req := ImportedReportRequest{WorkspaceID: account.WorkspaceID, AccountID: account.ID, Limit: 3}
	if s.checkReportAccount(ctx, s.importedRefresh, req, account) != nil {
		return
	}
	state, err := s.importedRefresh.Status(ctx, account.WorkspaceID, account.ID)
	if err != nil || !state.Enabled || state.Status == string(platform.NativePostPermissionRequired) ||
		state.Status == string(platform.NativePostUnsupported) {
		return
	}
	// A denied report stays blocked until an explicit successful report clears
	// the refusal. The ordinary account job never tries to repair authorization.
	last, err := s.loadState(ctx, importedReportSubject, account.ID)
	if err != nil || last != nil && (last.Status == string(platform.AnalyticsStatusPermissionRequired) || last.NextSyncAt.After(now)) {
		return
	}
	req.After, req.Limit, err = s.importedRefreshPage(ctx, account, now)
	if err != nil || req.Limit == 0 {
		return
	}
	if !s.claimImportedRefresh(ctx, account, now) {
		return
	}
	// ImportedReport revalidates the cursor, feature and grant, and owns the
	// shared provider lease and retry deadline. Never follow its next cursor.
	report, err := s.ImportedReport(ctx, s.importedRefresh, req)
	s.finishImportedRefresh(ctx, account, now, report, err)
}

// Compute the cursor in the exact visible order used by reportPage, before
// filtering for due posts. Prefer new rows, then rotate the oldest readings.
// Shorten the page if a recently measured neighbor would be read again.
func (s *Service) importedRefreshPage(ctx context.Context, account models.SocialAccount, now time.Time) (string, int, error) {
	cutoff := now.Add(-accountCadence)
	var after, previous string
	var oldest time.Time
	var limit int
	var extending bool
	err := s.walkReportPosts(ctx, account, now, "", func(p reportCandidate) bool {
		switch {
		case p.LastAttemptedAt.After(cutoff):
			extending = false
		case limit == 0 || p.LastAttemptedAt.Before(oldest):
			after, oldest, limit, extending = previous, p.LastAttemptedAt, 1, true
		case extending && limit < 3:
			limit++
		}
		previous = p.ID
		// The first unmeasured candidate wins. Stop once its page is full
		// or a fresh neighbor closes it. Otherwise keep looking for older data.
		return limit == 0 || !oldest.IsZero() || (extending && limit < 3)
	})
	return after, limit, err
}

// Charge one rolling 24-hour slot before any provider call. The claim survives
// a worker crash, overlapping account jobs, and a manual workspace refresh.
func (s *Service) claimImportedRefresh(ctx context.Context, account models.SocialAccount, at time.Time) bool {
	state := &models.AnalyticsSyncState{
		ID: stateID(subjectImportedRefresh, account.ID), SubjectType: subjectImportedRefresh,
		SubjectID: account.ID, WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID, Platform: account.Platform,
		Status: string(platform.AnalyticsStatusPending), MetricsJSON: "{}", MetricMetadataJSON: "{}",
		LastAttemptedAt: at, NextSyncAt: at.Add(accountCadence), CreatedAt: at, UpdatedAt: at,
	}
	result, err := s.db.NewInsert().Model(state).On("CONFLICT (id) DO UPDATE").
		Set("status = EXCLUDED.status, last_attempted_at = EXCLUDED.last_attempted_at, next_sync_at = EXCLUDED.next_sync_at, updated_at = EXCLUDED.updated_at").
		Where("?TableAlias.last_attempted_at <= ?", at.Add(-accountCadence)).Exec(ctx)
	if err != nil {
		log.Print("[Analytics] could not reserve imported post refresh")
		return false
	}
	count, err := result.RowsAffected()
	return err == nil && count == 1
}

func (s *Service) finishImportedRefresh(ctx context.Context, account models.SocialAccount, at time.Time, report ImportedReport, cause error) {
	status := report.Status
	if cause != nil {
		status = platform.AnalyticsStatusFailed
	}
	next := at.Add(accountCadence)
	if status == platform.AnalyticsStatusRateLimited {
		// The report's actual Retry-After applies to the account. The separate
		// last_attempted_at guard still caps automatic refreshes at one per day.
		next = report.RetryAt
	}
	q := s.db.NewUpdate().Model((*models.AnalyticsSyncState)(nil)).
		Set("status = ?, next_sync_at = ?, updated_at = ?", status, next, s.now().UTC()).
		Where("id = ? AND last_attempted_at = ?", stateID(subjectImportedRefresh, account.ID), at)
	if status == platform.AnalyticsStatusOK {
		q = q.Set("last_success_at = ?", at)
	}
	if _, err := q.Exec(ctx); err != nil {
		log.Print("[Analytics] could not finalize imported post refresh")
	}
}
