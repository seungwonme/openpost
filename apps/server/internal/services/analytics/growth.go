package analytics

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/openpost/backend/internal/platform"
)

// GrowthOverview follows the same filtered populations as the dashboard counts.
type GrowthOverview struct {
	All      GrowthSummary `json:"all"`
	Managed  GrowthSummary `json:"managed"`
	Imported GrowthSummary `json:"imported"`
}

// GrowthSummary counts comparable visibility observations separately for each window.
type GrowthSummary struct {
	Hour            MetricSummary `json:"hour"`
	Day             MetricSummary `json:"day"`
	Week            MetricSummary `json:"week"`
	Rising          []GrowthPost  `json:"rising"`
	LastCollectedAt *time.Time    `json:"last_collected_at,omitempty"`
	NextSyncAt      *time.Time    `json:"next_sync_at,omitempty"`
}

// GrowthChanges keeps signed changes separate from cumulative post-age milestones.
type GrowthChanges struct {
	VisibilityMetric string `json:"visibility_metric" enum:"views,impressions"`
	Hour             *int64 `json:"hour,omitempty"`
	Day              *int64 `json:"day,omitempty"`
	Week             *int64 `json:"week,omitempty"`
	FirstHour        *int64 `json:"first_hour,omitempty"`
	FirstSixHours    *int64 `json:"first_six_hours,omitempty"`
	FirstDay         *int64 `json:"first_day,omitempty"`
}

// PostGrowth can have milestones before a comparable rate becomes available.
type PostGrowth struct {
	GrowthChanges
	ViewsPerHour *float64 `json:"views_per_hour,omitempty"`
}

// GrowthPost carries one measured positive rate for the selected post population.
type GrowthPost struct {
	GrowthChanges
	ID           string  `json:"id"`
	Username     string  `json:"username"`
	Platform     string  `json:"platform"`
	Title        string  `json:"title"`
	ExternalURL  string  `json:"external_url,omitempty"`
	ViewsPerHour float64 `json:"views_per_hour"`
}

type growthSubject struct {
	importBlocked                          bool
	unavailable                            bool
	id, accountID, platform, publicationID string
	username, title, externalURL           string
	published, activated, collected, next  time.Time
	attempted                              time.Time
}

type growthSample struct {
	at             time.Time
	metric, source string
	value          int64
}

type growthWindow struct{ age, tolerance time.Duration }

var growthWindows = [...]growthWindow{
	{time.Hour, 15 * time.Minute},
	{24 * time.Hour, 2 * time.Hour},
	{7 * 24 * time.Hour, 12 * time.Hour},
}

var growthMilestones = [...]growthWindow{
	{time.Hour, 15 * time.Minute},
	{6 * time.Hour, 30 * time.Minute},
	{24 * time.Hour, time.Hour},
}

// Samples arrive newest first. Keep at most one real observation near each
// target per post, including genuine zeros. Never extrapolate to publication.
type growthSeries struct {
	latest     growthSample
	previous   growthSample
	baselines  [len(growthWindows)]growthSample
	milestones [len(growthMilestones)]growthSample
}

func (series *growthSeries) observe(sample growthSample, published time.Time) {
	if series.latest.at.IsZero() {
		series.latest = sample
	} else if series.previous.at.IsZero() {
		series.previous = sample
	}
	if sample.metric != series.latest.metric || sample.source != series.latest.source {
		return
	}
	for i, w := range growthWindows {
		series.baselines[i].consider(sample, series.latest.at.Add(-w.age), w.tolerance)
	}
	for i, w := range growthMilestones {
		series.milestones[i].consider(sample, published.Add(w.age), w.tolerance)
	}
}

func (series growthSeries) rising(now time.Time) bool {
	a, b := series.previous, series.latest
	return !a.at.IsZero() && b.metric == a.metric && b.source == a.source && now.Sub(b.at) <= 24*time.Hour &&
		visibilityJump(a.value, b.value, b.at.Sub(a.at))
}

func (row importedOverviewRow) growthSubject(item ImportedContent) growthSubject {
	subject := growthSubject{
		id: item.ID, accountID: item.AccountID, platform: item.Platform,
		username: item.Username, title: growthTitle(item.Title, item.Excerpt), externalURL: item.ExternalURL,
		published: item.PublishedAt, collected: row.LastSuccessAt, activated: row.ImportWatermark, unavailable: item.Status == "unavailable",
	}
	if row.ImportStatus == string(platform.NativePostPermissionRequired) || row.ImportStatus == string(platform.NativePostUnsupported) ||
		row.ReportStatus == string(platform.AnalyticsStatusPermissionRequired) || row.ReportStatus == string(platform.AnalyticsStatusUnsupported) {
		subject.importBlocked = true
		return subject
	}
	subject.attempted = row.LastAttemptedAt
	if subject.attempted.IsZero() {
		subject.attempted = subject.collected
	}
	subject.next = row.RetryAt
	if row.ImportStatus == string(platform.NativePostRateLimited) && row.NextEligibleAt.After(subject.next) {
		subject.next = row.NextEligibleAt
	}
	return subject
}

func (best *growthSample) consider(candidate growthSample, target time.Time, tolerance time.Duration) {
	distance := candidate.at.Sub(target).Abs()
	if distance <= tolerance && (best.at.IsZero() || distance < best.at.Sub(target).Abs()) {
		*best = candidate
	}
}

func (series growthSeries) project(now, published time.Time) *PostGrowth {
	latest := series.latest
	if latest.at.IsZero() || latest.at.After(now) {
		return nil
	}
	detail := &PostGrowth{GrowthChanges: GrowthChanges{VisibilityMetric: latest.metric}}
	deltas := [...]**int64{&detail.Hour, &detail.Day, &detail.Week}
	for i, w := range growthWindows {
		base := series.baselines[i]
		if base.at.IsZero() || now.Sub(latest.at) > w.tolerance || now.Sub(published) < w.age {
			continue
		}
		change := latest.value - base.value
		*deltas[i] = &change
		// Prefer the shortest comparable interval. Its actual length need
		// not equal its label because collections may be delayed.
		if detail.ViewsPerHour == nil {
			rate := float64(change) / latest.at.Sub(base.at).Hours()
			detail.ViewsPerHour = &rate
		}
	}
	milestones := [...]**int64{&detail.FirstHour, &detail.FirstSixHours, &detail.FirstDay}
	available := detail.ViewsPerHour != nil
	for i, w := range growthMilestones {
		sample := series.milestones[i]
		if !sample.at.IsZero() && now.Sub(published) >= w.age {
			*milestones[i] = &sample.value
			available = true
		}
	}
	if !available {
		return nil
	}
	return detail
}

func newGrowthOverview() *GrowthOverview {
	return &GrowthOverview{
		All:      GrowthSummary{Rising: []GrowthPost{}},
		Managed:  GrowthSummary{Rising: []GrowthPost{}},
		Imported: GrowthSummary{Rising: []GrowthPost{}},
	}
}

func addGrowthDelta(summary *MetricSummary, delta *int64) {
	if delta != nil {
		summary.Measured++
		summary.Value += *delta
	}
}

func (summary *GrowthSummary) add(subject growthSubject, detail *PostGrowth, now time.Time) {
	if !subject.collected.IsZero() && !subject.collected.After(now) && (summary.LastCollectedAt == nil || subject.collected.After(*summary.LastCollectedAt)) {
		at := subject.collected.UTC()
		summary.LastCollectedAt = &at
	}
	if subject.next.After(now) && (summary.NextSyncAt == nil || subject.next.Before(*summary.NextSyncAt)) {
		at := subject.next.UTC()
		summary.NextSyncAt = &at
	}
	if detail == nil {
		return
	}
	addGrowthDelta(&summary.Hour, detail.Hour)
	addGrowthDelta(&summary.Day, detail.Day)
	addGrowthDelta(&summary.Week, detail.Week)
	if detail.ViewsPerHour == nil || *detail.ViewsPerHour <= 0 {
		return
	}
	post := GrowthPost{
		GrowthChanges: detail.GrowthChanges, ViewsPerHour: *detail.ViewsPerHour,
		ID: subject.id, Username: subject.username, Platform: subject.platform, Title: subject.title,
	}
	if platform.IsSafeContentURL(subject.externalURL) {
		post.ExternalURL = subject.externalURL
	}
	summary.Rising = append(summary.Rising, post)
	slices.SortFunc(summary.Rising, func(a, b GrowthPost) int {
		return cmp.Or(cmp.Compare(b.ViewsPerHour, a.ViewsPerHour), cmp.Compare(a.ID, b.ID))
	})
	if len(summary.Rising) > 5 {
		summary.Rising = summary.Rising[:5]
	}
}

func growthTitle(title, excerpt string) string {
	text := firstNonEmptyAnalyticsText(title, excerpt)
	count := 0
	for at := range text {
		if count == 120 {
			return strings.Clone(text[:at])
		}
		count++
	}
	return text
}
