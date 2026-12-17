package analytics

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/openpost/backend/internal/jobregistry"
	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/dataretention"
)

const growthBatchSize = 250

// Each lookup comes from the already authorized, date-filtered population.
// The history joins also require the workspace, account, provider and post.
type growthLookup struct {
	ItemIndex                                     int
	SubjectID, AccountID, Platform, PublicationID string
	AvailableFrom, MilestoneEnd                   time.Time
}

type growthHistoryRow struct {
	ItemIndex                       int
	CapturedAt                      time.Time
	Visibility                      *int64
	VisibilityMetric                string
	MetricsJSON, MetricMetadataJSON string
}

func (s *Service) loadManagedGrowth(ctx context.Context, workspaceID string, content []ContentOverview, now time.Time, overview *GrowthOverview) error {
	subjects := make([]growthSubject, 0, len(content))
	for i := range content {
		post := &content[i]
		subjects = append(subjects, growthSubject{
			id: post.RenditionID, accountID: post.AccountID, platform: post.Platform, publicationID: post.PublicationID,
			username: post.Username, title: growthTitle(post.Title, post.Excerpt), externalURL: post.ExternalURL,
			published: post.PublishedAt, collected: post.CollectedAt, next: post.NextSyncAt,
		})
	}
	return s.collectGrowth(ctx, workspaceID, now, subjects, overview, false, func(i int, detail *PostGrowth) {
		content[i].Growth = detail
	})
}

func (s *Service) loadImportedGrowth(ctx context.Context, workspaceID string, subjects []growthSubject, items []ImportedContent, dashboard *Overview) error {
	// New or overdue posts can run on the next scheduled sweep. Ignoring
	// them would incorrectly report the next cold post's deadline.
	if s.importedRefresh != nil && len(subjects) > 0 {
		var sweep models.Job
		err := s.db.NewSelect().Model(&sweep).Column("run_at").
			Where("type=? AND status=? AND run_at>?", JobTypeSweep, jobregistry.StatusPending, dashboard.GeneratedAt).
			Order("run_at ASC").Limit(1).Scan(ctx)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read next analytics sweep: %w", err)
		}
		for i := range subjects {
			if sweep.RunAt.After(subjects[i].next) {
				subjects[i].next = sweep.RunAt.UTC()
			}
		}
	}
	visible := make(map[string]*ImportedContent, len(items))
	for i := range items {
		visible[items[i].ID] = &items[i]
	}
	return s.collectGrowth(ctx, workspaceID, dashboard.GeneratedAt, subjects, dashboard.Growth, true, func(i int, detail *PostGrowth) {
		if post := visible[subjects[i].id]; post != nil {
			post.Growth = detail
		}
	})
}

func (s *Service) collectGrowth(ctx context.Context, workspaceID string, now time.Time, subjects []growthSubject, overview *GrowthOverview, imported bool, attach func(int, *PostGrowth)) error {
	offset := 0
	for batch := range slices.Chunk(subjects, growthBatchSize) {
		series, err := s.readGrowthBatch(ctx, workspaceID, now, batch, imported)
		if err != nil {
			return err
		}
		for i, subject := range batch {
			if imported {
				subject.next = s.importedNextSync(subject, series[i], now)
			}
			if latest := series[i].latest.at; latest.After(subject.collected) || subject.collected.After(now) {
				subject.collected = latest
			}
			detail := series[i].project(now, subject.published)
			if overview != nil {
				if imported {
					overview.Imported.add(subject, detail, now)
				} else {
					overview.Managed.add(subject, detail, now)
				}
				overview.All.add(subject, detail, now)
			}
			attach(offset+i, detail)
		}
		offset += len(batch)
	}
	return nil
}

func (s *Service) importedNextSync(subject growthSubject, history growthSeries, now time.Time) time.Time {
	if !s.adaptiveProvider(subject.platform) || subject.importBlocked || subject.attempted.After(now) {
		return time.Time{}
	}
	if subject.attempted.IsZero() {
		return subject.next
	}
	delay := importedPostDelay(now.Sub(subject.published), history.rising(now), false, subject.unavailable || subject.attempted.After(subject.collected))
	next := subject.attempted.Add(delay)
	if subject.next.After(next) {
		return subject.next
	}
	return next
}

func (s *Service) readGrowthBatch(ctx context.Context, workspaceID string, now time.Time, subjects []growthSubject, imported bool) ([]growthSeries, error) {
	targets := make([]growthLookup, 0, len(subjects))
	for i, subject := range subjects {
		start := subject.published
		if subject.activated.After(start) {
			start = subject.activated
		}
		targets = append(targets, growthLookup{ItemIndex: i, SubjectID: subject.id, AccountID: subject.accountID,
			Platform: subject.platform, PublicationID: subject.publicationID, AvailableFrom: start,
			MilestoneEnd: subject.published.Add(25 * time.Hour)})
	}
	query := s.db.NewSelect().With("targets", s.db.NewValues(&targets)).TableExpr("targets AS g").
		ColumnExpr("g.item_index, h.captured_at").
		Where("h.workspace_id = ? AND h.social_account_id = g.account_id AND h.platform = g.platform", workspaceID).
		Where("h.captured_at >= g.available_from AND h.captured_at <= ?", now).
		Where("h.platform <> 'youtube' OR h.captured_at > ?", now.Add(-dataretention.YouTubeCacheAge)).
		OrderExpr("g.item_index, h.captured_at DESC")
	if imported {
		query.Join("JOIN analytics_imported_history AS h ON h.imported_post_id = g.subject_id").
			ColumnExpr("h.visibility, h.visibility_metric").
			Where("h.visibility IS NOT NULL AND h.captured_at > ?", now.Add(-importedHistoryAge))
	} else {
		query.Join("JOIN analytics_rendition_snapshots AS h ON h.rendition_id = g.subject_id AND h.publication_id = g.publication_id").
			ColumnExpr("h.metrics_json, h.metric_metadata_json").OrderExpr("h.id DESC")
	}
	// Include both the comparison windows and the first day of each post.
	// The scheduler checks the latest pair over five days for an accelerated read.
	recent := now.Add(-28 * time.Hour)
	if imported && s.importedRefresh != nil {
		recent = now.Add(-5 * 24 * time.Hour)
	}
	query.Where(`h.captured_at <= g.milestone_end OR h.captured_at >= ?
		OR h.captured_at BETWEEN ? AND ?`, recent,
		now.Add(-8*24*time.Hour), now.Add(-7*24*time.Hour+12*time.Hour))
	rows, err := query.Rows(ctx)
	if err != nil {
		return nil, fmt.Errorf("read analytics growth: %w", err)
	}
	defer rows.Close()
	series := make([]growthSeries, len(subjects))
	for rows.Next() {
		var row growthHistoryRow
		if err := s.db.ScanRow(ctx, rows, &row); err != nil {
			return nil, fmt.Errorf("scan analytics growth: %w", err)
		}
		subject := subjects[row.ItemIndex]
		if sample, ok := row.sample(subject.platform, imported); ok {
			series[row.ItemIndex].observe(sample, subject.published)
		}
	}
	return series, rows.Err()
}

func (row growthHistoryRow) sample(provider string, imported bool) (growthSample, bool) {
	if imported {
		valid := row.VisibilityMetric == platform.MetricViews || provider != "youtube" && row.VisibilityMetric == platform.MetricImpressions
		if !valid || row.Visibility == nil || *row.Visibility < 0 {
			return growthSample{}, false
		}
		return growthSample{at: row.CapturedAt, metric: row.VisibilityMetric, source: provider, value: *row.Visibility}, true
	}
	return row.managedSample(provider)
}

func (row growthHistoryRow) managedSample(provider string) (growthSample, bool) {
	// Older snapshots may contain null. An absent observation must not be
	// decoded into the integer zero used by a genuine first observation.
	var counts struct{ Views, Impressions *int64 }
	if json.Unmarshal([]byte(row.MetricsJSON), &counts) != nil {
		return growthSample{}, false
	}
	values := platform.AnalyticsValues{}
	if counts.Views != nil {
		values[platform.MetricViews] = *counts.Views
	}
	if counts.Impressions != nil {
		values[platform.MetricImpressions] = *counts.Impressions
	}
	metadata := map[string]platform.AnalyticsMetricMetadata{}
	if row.MetricMetadataJSON == "" || row.MetricMetadataJSON == "{}" {
		metadata = legacyMetricMetadata(values, platform.AnalyticsMetricSubjectContent, provider)
	} else if json.Unmarshal([]byte(row.MetricMetadataJSON), &metadata) != nil {
		return growthSample{}, false
	}
	v := projectedVisibility(ContentOverview{Platform: provider, Metrics: values, MetricMetadata: metadata})
	if v == nil || v.Value < 0 {
		return growthSample{}, false
	}
	meta := metadata[v.Metric]
	if meta.Source == "" || meta.PeriodStart != nil || meta.PeriodEnd != nil || meta.Scale != nil && *meta.Scale != 1 {
		return growthSample{}, false
	}
	return growthSample{at: row.CapturedAt, metric: v.Metric, source: meta.Source, value: v.Value}, true
}
