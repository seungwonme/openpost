package analytics

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/uptrace/bun"
)

const (
	supplementalDemographics = "demographics"
	supplementalTraffic      = "traffic"
	supplementalRetention    = "retention"
	supplementalThumbnails   = "reach"
)

// These are private operator snapshots, separate from dashboard totals,
// analytics_sync_states, publication metrics and imported post history.
type supplementalSlot struct {
	bun.BaseModel     `bun:"table:analytics_supplemental"`
	WorkspaceID       string `bun:",pk"`
	SocialAccountID   string `bun:",pk"`
	Kind              string `bun:",pk"`
	Platform          string
	OAuthGrantID      string `bun:"oauth_grant_id"`
	GrantedScopes     string
	ProviderAccountID string
	ActivationID      string
	Status            string
	LastAttemptedAt   time.Time
	NextSyncAt        time.Time
	ObservedAt        time.Time `bun:",nullzero"`
	ImportedPostID    string    `bun:",nullzero"`
	TablesJSON        string    `bun:"tables_json"`
}

type supplementalRead func(context.Context, ImportedReportRequest) (ImportedReport, error)

// Only the explicitly configured self-hosted account worker calls this after
// saving the primary observations. Do not retry an optional read in this job.
func (s *Service) refreshSupplemental(ctx context.Context, account models.SocialAccount) {
	if !s.supplementalEnabled || !s.adaptiveProvider(account.Platform) || account.OAuthGrantID == "" {
		return
	}
	var kinds []string
	switch s.analyticsAdapter(account).(type) {
	case *platform.InstagramAdapter:
		kinds = []string{supplementalDemographics}
	case *platform.YouTubeAdapter:
		kinds = []string{supplementalTraffic, supplementalRetention}
		if s.supplementalReach {
			kinds = append(kinds, supplementalThumbnails)
		}
	default:
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	task := importedSync{WorkspaceID: account.WorkspaceID, AccountID: account.ID}
	for _, kind := range kinds {
		if !s.runSupplemental(ctx, account, &task, kind, func(ctx context.Context, req ImportedReportRequest) (ImportedReport, error) {
			return s.ImportedReport(ctx, s.importedRefresh, req)
		}) {
			return
		}
	}
}

func (s *Service) runSupplemental(ctx context.Context, account models.SocialAccount, task *importedSync, kind string, read supplementalRead) bool {
	if !s.supplementalEnabled || task.WorkspaceID != account.WorkspaceID || task.AccountID != account.ID {
		return false
	}
	now := s.now().UTC().Truncate(time.Microsecond)
	ok, err := s.readyImportedSync(ctx, task, now)
	if err != nil || !ok || account.OAuthGrantID == "" {
		return false
	}
	// The shared lease also records ambiguous, failed and refused reads. Only
	// the ordinary reporting paths may recover or clear that reservation.
	if mirror, err := s.loadState(ctx, importedReportSubject, account.ID); err != nil || mirror != nil {
		return false
	}
	req := ImportedReportRequest{
		WorkspaceID: account.WorkspaceID, AccountID: account.ID, Limit: 1,
		requiredActivation: task.ActivationID,
	}
	interval := 12 * time.Hour
	switch kind {
	case supplementalDemographics:
		req.AccountInsights = true
		interval = 24 * time.Hour
	case supplementalTraffic:
		req.AccountInsights = true
	case supplementalRetention:
		req.Retention = true
	case supplementalThumbnails:
		if !s.supplementalReach {
			return true
		}
		req.ThumbnailReach = true
		interval = 24 * time.Hour
	default:
		return false
	}
	if err := s.checkReportAccount(ctx, s.importedRefresh, req, account); err != nil {
		return false
	}
	slot := supplementalSlot{
		WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID, Platform: account.Platform,
		ProviderAccountID: account.AccountID, OAuthGrantID: account.OAuthGrantID, GrantedScopes: account.GrantedScopes,
		ActivationID: task.ActivationID, Kind: kind, Status: "pending", TablesJSON: "[]",
		LastAttemptedAt: now, NextSyncAt: now.Add(interval),
	}
	return s.collectSupplemental(ctx, account, slot, req, read)
}

func validSupplementalID(id string) bool {
	return supplementalID.MatchString(id) && !strings.EqualFold(id, "MINE")
}

func (s *Service) collectSupplemental(ctx context.Context, account models.SocialAccount, slot supplementalSlot, req ImportedReportRequest, read supplementalRead) bool {
	if account.Platform == "youtube" && !validSupplementalID(account.AccountID) {
		return false
	}
	var target reportCandidate
	if req.Retention {
		var err error
		req.After, target, err = s.retentionTarget(ctx, account, slot)
		if err != nil || target.ID == "" || !validSupplementalID(target.ProviderPostID) {
			return err == nil
		}
	}
	claimed, err := s.claimSupplemental(ctx, account, slot)
	if err != nil || !claimed {
		return err == nil
	}
	report, err := read(ctx, req)
	if err != nil || !slot.validObservation(report, s.now()) {
		// Preserve the pending claim on ambiguous outcomes, including loss of
		// access during token refresh. Do not infer a successful observation.
		return false
	}
	if s.checkReportAccount(ctx, s.importedRefresh, req, account) != nil {
		return false
	}
	slot.applyReport(target, report)
	if err := s.saveSupplemental(ctx, account, slot, report); err != nil {
		return false
	}
	return slot.Status == "ok" || slot.Status == "no_data"
}

func (slot supplementalSlot) validObservation(report ImportedReport, now time.Time) bool {
	return report.WorkspaceID == slot.WorkspaceID && report.AccountID == slot.SocialAccountID && report.Platform == slot.Platform &&
		!report.ObservedAt.Before(slot.LastAttemptedAt) && !report.ObservedAt.After(now)
}

func (slot *supplementalSlot) applyReport(target reportCandidate, report ImportedReport) {
	slot.Status = string(report.Status)
	if report.Status == platform.AnalyticsStatusOK {
		slot.TablesJSON, slot.Status = normalizeSupplemental(*slot, target, report)
		if slot.Status == "ok" || (slot.Kind == supplementalRetention && slot.Status == "no_data") {
			slot.ObservedAt = report.ObservedAt.UTC().Truncate(time.Microsecond)
			slot.ImportedPostID = target.ID
		}
	}
	if report.RetryAt.After(slot.NextSyncAt) {
		slot.NextSyncAt = report.RetryAt
	}
}

// Rotate over at most six recent public uploads in the same validated order
// as ImportedReport. A disappearing or changed target cannot be stored.
func (s *Service) retentionTarget(ctx context.Context, account models.SocialAccount, slot supplementalSlot) (string, reportCandidate, error) {
	var last supplementalSlot
	err := s.db.NewSelect().Model(&last).Column("imported_post_id", "next_sync_at").
		Where("workspace_id = ? AND social_account_id = ? AND kind = ?", account.WorkspaceID, account.ID, slot.Kind).
		Where("oauth_grant_id = ? AND activation_id = ?", account.OAuthGrantID, slot.ActivationID).Scan(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", reportCandidate{}, err
	}
	if last.NextSyncAt.After(slot.LastAttemptedAt) {
		return "", reportCandidate{}, nil
	}
	var first, chosen reportCandidate
	var previous string
	count := 0
	err = s.walkReportPosts(ctx, account, slot.LastAttemptedAt, "", func(post reportCandidate) bool {
		if post.PublishedAt.Before(slot.LastAttemptedAt.Add(-7 * 24 * time.Hour)) {
			return false
		}
		if first.ID == "" {
			first = post
		}
		if previous == last.ImportedPostID {
			chosen = post
			return false
		}
		count++
		previous = post.ID
		return count < 6
	})
	if chosen.ID == "" {
		return "", first, err
	}
	return previous, chosen, err
}
