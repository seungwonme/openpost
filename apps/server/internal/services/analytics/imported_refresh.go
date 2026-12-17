package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"time"

	"github.com/openpost/backend/internal/jobregistry"
	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/postimport"
	"github.com/uptrace/bun"
)

// Scheduled jobs contain identifiers and a fixed cutoff, never credentials.
// A page that is replayed after a worker crash skips already attempted posts.
type importedSync struct {
	WorkspaceID  string    `json:"workspace_id"`
	AccountID    string    `json:"account_id"`
	ActivationID string    `json:"activation_id"`
	Started      time.Time `json:"started"`
	Manual       bool      `json:"manual,omitempty"`
	Page         int       `json:"page,omitempty"`
}

const (
	automaticPages = 2
	manualPages    = 50
	manualCooldown = 15 * time.Minute
)

// Two alternating keys allow a continuation to be committed while the
// current page is still leased. Admission checks both keys.
func (task importedSync) dedupeKey() string { return task.AccountID + ":" + strconv.Itoa(task.Page%2) }

func (s *Service) SetImportedRefresh(imports *postimport.Service) { s.importedRefresh = imports }

func (s *Service) enqueueImportedJobs(ctx context.Context, accounts []models.SocialAccount, manual bool, now time.Time) (int, error) {
	queued := 0
	for _, account := range accounts {
		if !s.adaptiveProvider(account.Platform) {
			continue
		}
		task := importedSync{WorkspaceID: account.WorkspaceID, AccountID: account.ID, Started: now.UTC().Truncate(time.Microsecond), Manual: manual}
		ok, err := s.readyImportedSync(ctx, &task, now)
		if err != nil {
			return queued, err
		}
		if !ok {
			continue
		}
		active, err := task.active(ctx, s.db)
		if err != nil {
			return queued, err
		}
		if active {
			continue
		}
		posts, _, err := s.scheduledPosts(ctx, account, task, now)
		if err != nil {
			return queued, err
		}
		if len(posts) == 0 {
			continue
		}
		inserted, err := s.queueImportPage(ctx, task, now)
		if err != nil {
			return queued, err
		}
		if inserted {
			queued++
		}
	}
	return queued, nil
}

func (s *Service) queueImportPage(ctx context.Context, task importedSync, at time.Time) (bool, error) {
	payload, err := json.Marshal(task)
	if err != nil {
		return false, err
	}
	return s.enqueue(ctx, task.WorkspaceID, JobTypeImportedSync, string(payload), at)
}

func (s *Service) readyImportedSync(ctx context.Context, task *importedSync, at time.Time) (bool, error) {
	if s.importedRefresh == nil {
		return false, nil
	}
	req := ImportedReportRequest{WorkspaceID: task.WorkspaceID, AccountID: task.AccountID, Limit: MaxImportedReportSize}
	account, _, err := s.reportAccount(ctx, s.importedRefresh, req)
	if err != nil || !s.adaptiveProvider(account.Platform) {
		return false, nil
	}
	state, err := s.importedRefresh.Status(ctx, task.WorkspaceID, task.AccountID)
	if err != nil || !state.Enabled || state.Status == string(platform.NativePostPermissionRequired) || state.Status == string(platform.NativePostUnsupported) {
		return false, nil
	}
	if task.ActivationID != "" && task.ActivationID != state.ID {
		return false, nil
	}
	task.ActivationID = state.ID
	if blocked, err := s.accountRateLimited(ctx, account, at); blocked || err != nil {
		return false, err
	}
	return s.importReadsAllowed(ctx, account.ID, at)
}

func (s *Service) importReadsAllowed(ctx context.Context, accountID string, at time.Time) (bool, error) {
	for _, subject := range []string{subjectAccount, importedReportSubject} {
		last, err := s.loadState(ctx, subject, accountID)
		if err != nil {
			return false, err
		}
		if last == nil {
			continue
		}
		// Some grants allow video reads independently of profile analytics.
		// reportAccount has already checked the grant for content reads.
		if subject == subjectAccount && localAnalyticsGate(last) {
			continue
		}
		if last.Status == string(platform.AnalyticsStatusPermissionRequired) || last.Status == string(platform.AnalyticsStatusUnsupported) {
			return false, nil
		}
		if last.Status != string(platform.AnalyticsStatusOK) && last.NextSyncAt.After(at) {
			return false, nil
		}
	}
	return true, nil
}

func (s *Service) handleImportedSync(ctx context.Context, payload string) error {
	var task importedSync
	if json.Unmarshal([]byte(payload), &task) != nil || !task.valid() {
		return errors.New("invalid imported analytics job")
	}
	now := s.now().UTC()
	if task.Started.After(now.Add(time.Minute)) || now.Sub(task.Started) > 2*time.Hour {
		return nil
	}
	ok, err := s.readyImportedSync(ctx, &task, now)
	if err != nil || !ok {
		return err
	}
	req := ImportedReportRequest{WorkspaceID: task.WorkspaceID, AccountID: task.AccountID, Limit: MaxImportedReportSize, scheduled: &task}
	report, err := s.ImportedReport(ctx, s.importedRefresh, req)
	if err != nil {
		return err
	}
	if report.Status != platform.AnalyticsStatusOK || report.NextAfter == "" {
		return nil
	}
	task.Page++
	if task.Page >= manualPages || (!task.Manual && task.Page >= automaticPages) {
		return nil
	}
	_, err = s.queueImportPage(ctx, task, s.now().UTC().Add(3*time.Second))
	return err
}

// Compare two actual, recent observations of the same counter. Do not infer
// growth from a provider switching between views and impressions.
func (s *Service) acceleratingImports(ctx context.Context, account models.SocialAccount, at time.Time) (map[string]bool, error) {
	var pairs []struct {
		ID                   string
		Observed, PreviousAt time.Time
		Metric, PriorMetric  string
		Current, Prior       int64
	}
	err := s.db.NewRaw(`
  SELECT imported_post_id AS id,captured_at AS observed, previous_at,visibility_metric AS metric,prior_metric,visibility AS current,prior
  FROM (SELECT imported_post_id, captured_at,visibility_metric,visibility,
    ROW_NUMBER() OVER w AS seq, LEAD(captured_at) OVER w AS previous_at,
    LEAD(visibility) OVER w AS prior, LEAD(visibility_metric) OVER w AS prior_metric
    FROM analytics_imported_history
    WHERE workspace_id = ? AND social_account_id = ? AND platform = ? AND captured_at >= ? AND captured_at <= ? AND visibility IS NOT NULL
    WINDOW w AS (PARTITION BY imported_post_id ORDER BY captured_at DESC)) recent
  WHERE seq=1 AND prior IS NOT NULL AND captured_at>=?`, account.WorkspaceID, account.ID, account.Platform, at.Add(-5*24*time.Hour), at, at.Add(-24*time.Hour)).Scan(ctx, &pairs)
	if err != nil {
		return nil, fmt.Errorf("inspect recent imported growth: %w", err)
	}
	rising := map[string]bool{}
	for _, p := range pairs {
		if p.Metric != "" && p.Metric == p.PriorMetric && visibilityJump(p.Prior, p.Current, p.Observed.Sub(p.PreviousAt)) {
			rising[p.ID] = true
		}
	}
	return rising, nil
}

type dueImport struct {
	row reportCandidate
	due time.Time
	hot bool
}

func (s *Service) scheduledPosts(ctx context.Context, account models.SocialAccount, task importedSync, now time.Time) ([]models.ImportedPost, bool, error) {
	rising, err := s.acceleratingImports(ctx, account, now)
	if err != nil {
		return nil, false, err
	}
	var candidates []dueImport
	err = s.walkReportPosts(ctx, account, now, "", func(p reportCandidate) bool {
		if !p.LastAttemptedAt.Before(task.Started) {
			return true
		}
		age := task.Started.Sub(p.PublishedAt)
		if age < 0 {
			return true
		}
		hot := rising[p.ID] || age < 24*time.Hour
		delay := importedPostDelay(age, rising[p.ID], task.Manual, p.Empty || p.LastAttemptedAt.After(p.LastSuccessAt))
		due := p.LastAttemptedAt.Add(delay)
		if !p.LastAttemptedAt.IsZero() && due.After(task.Started) {
			return true
		}
		candidates = append(candidates, dueImport{p, due, hot})
		return true
	})
	if err != nil {
		return nil, false, err
	}
	orderDueImports(candidates, task.Started)
	selected, err := s.withinRefreshBudget(ctx, account, candidates, now, task.Manual)
	if err != nil {
		return nil, false, err
	}
	return refreshPage(account.Platform, task, selected, now)
}

func refreshPage(provider string, task importedSync, candidates []dueImport, now time.Time) ([]models.ImportedPost, bool, error) {
	posts := make([]models.ImportedPost, 0, MaxImportedReportSize+1)
	fast := provider == "tiktok" || provider == "youtube" && !task.Manual
	for _, c := range candidates[:min(len(candidates), MaxImportedReportSize+1)] {
		p := c.row
		if len(posts) < MaxImportedReportSize && provider == "youtube" && (p.LastSuccessAt.IsZero() || now.Sub(p.LastSuccessAt) >= 12*time.Hour || crossedReportingBoundary(p.LastSuccessAt, now)) {
			fast = false
		}
		posts = append(posts, models.ImportedPost{ID: p.ID, ProviderPostID: p.ProviderPostID, PublishedAt: p.PublishedAt, ExternalURL: p.ExternalURL})
	}
	return posts, fast, nil
}

// Fetch detailed YouTube reports at the first due read in each UTC half-day.
func crossedReportingBoundary(old, now time.Time) bool {
	return old.UTC().Truncate(12 * time.Hour).Before(now.UTC().Truncate(12 * time.Hour))
}

func importedPostDelay(age time.Duration, rising, manual, unsuccessful bool) time.Duration {
	delay := postRefreshInterval(age)
	if rising {
		delay = min(delay, 30*time.Minute)
	}
	if manual {
		delay = manualCooldown
	}
	// An empty response can preserve a previous value. Do not repeat that
	// lookup on every sweep just because the original post is new.
	if unsuccessful {
		delay = max(delay, 24*time.Hour)
	}
	return delay
}

func (task importedSync) valid() bool {
	return task.AccountID != "" && task.WorkspaceID != "" && task.ActivationID != "" && !task.Started.IsZero() && task.Page >= 0 && task.Page < manualPages && (task.Manual || task.Page < automaticPages)
}

func orderDueImports(candidates []dueImport, started time.Time) {
	// A stable partition keeps fresh posts responsive. Long overdue records
	// join that tier to prevent starvation when an account posts continuously.
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := candidates[i], candidates[j]
		urgent := func(c dueImport) bool {
			return c.hot || c.row.LastAttemptedAt.IsZero() || started.Sub(c.due) > 3*time.Hour
		}
		if urgent(a) != urgent(b) {
			return urgent(a)
		}
		if a.row.LastAttemptedAt.IsZero() != b.row.LastAttemptedAt.IsZero() {
			return a.row.LastAttemptedAt.IsZero()
		}
		if a.row.LastAttemptedAt.IsZero() {
			return false
		}
		return a.due.Before(b.due)
	})
}

func (task importedSync) active(ctx context.Context, db bun.IDB) (bool, error) {
	return db.NewSelect().Model((*models.Job)(nil)).
		Where("type = ? AND scope_id = ? AND dedupe_key IN (?, ?) AND status IN (?, ?)", JobTypeImportedSync, task.WorkspaceID, task.AccountID+":0", task.AccountID+":1", jobregistry.StatusPending, jobregistry.StatusProcessing).Exists(ctx)
}

// Use observed post reads as a local pressure signal. This is deliberately
// distinct from a provider quota: a video batch can be one API call, whereas
// one Instagram post may require several calls. Always respect Retry-After.
func (s *Service) withinRefreshBudget(ctx context.Context, account models.SocialAccount, items []dueImport, now time.Time, manual bool) ([]dueImport, error) {
	if len(items) == 0 {
		return nil, nil
	}
	limit := 80
	if account.Platform == "youtube" || account.Platform == "tiktok" {
		limit = 240
	}
	since := now.Add(-time.Hour)
	used, err := s.db.NewSelect().Table("analytics_imported_history").
		Where("workspace_id=? AND social_account_id=? AND platform=? AND captured_at>?", account.WorkspaceID, account.ID, account.Platform, since).Count(ctx)
	if err != nil {
		return nil, err
	}
	misses, err := s.db.NewSelect().Model((*models.AnalyticsSyncState)(nil)).
		Where("workspace_id=? AND social_account_id=? AND platform=? AND subject_type=?", account.WorkspaceID, account.ID, account.Platform, subjectImportedPost).
		Where("last_attempted_at>? AND (last_success_at IS NULL OR last_attempted_at>last_success_at OR metrics_json='{}')", since).Count(ctx)
	if err != nil {
		return nil, err
	}
	return budgetedImports(items, used+misses, limit, manual), nil
}

func budgetedImports(items []dueImport, used, limit int, manual bool) []dueImport {
	available := limit - used
	if available <= 0 {
		return nil
	}
	// At high utilization keep headroom for the first reading of new posts,
	// or for rapidly growing posts.
	if !manual && used*4 >= limit*3 {
		prioritized := items[:0]
		for _, item := range items {
			if item.hot || item.row.LastAttemptedAt.IsZero() {
				prioritized = append(prioritized, item)
			}
		}
		items = prioritized
	}
	return items[:min(available, len(items))]
}
