package analytics

import (
	"time"

	"github.com/openpost/backend/internal/platform"
)

// Imported reports are operator input. Keep only fields a content adapter
// actually emits. Account totals, revenue and ad statistics stay private.
func importedMeasurements(provider string, row ImportedPostMetrics) (platform.AnalyticsMeasurements, error) {
	measurements := make(platform.AnalyticsMeasurements)
	for key, value := range row.Metrics {
		expected, keep := importedMetricContract(provider, key)
		if !keep {
			continue
		}
		meta, ok := row.MetricMetadata[key]
		if !ok || value < 0 || (key == "skip_rate" && value > 10000) || !validImportedMetadata(meta, expected, row) {
			return nil, errInvalidImportedReport
		}
		measurements[key] = platform.AnalyticsMeasurement{Value: value, AnalyticsMetricMetadata: meta}
	}
	return measurements, nil
}

func importedMetricContract(provider, key string) (platform.AnalyticsMetricMetadata, bool) {
	if provider == "youtube" {
		return importedYouTubeMetric(key)
	}
	meta := platform.AnalyticsMetricMetadata{Source: provider, Unit: platform.AnalyticsMetricUnitCount, Aggregation: platform.AnalyticsMetricAggregationLifetimeTotal}
	switch provider {
	case "threads":
		switch key {
		case platform.MetricViews, platform.MetricLikes, platform.MetricComments, platform.MetricReposts, platform.MetricQuotes, platform.MetricShares:
			return meta, true
		}
	case "tiktok":
		switch key {
		case platform.MetricViews, platform.MetricLikes, platform.MetricComments, platform.MetricShares:
			return meta, true
		}
	case "linkedin":
		switch key {
		case platform.MetricImpressions, platform.MetricReach, platform.MetricLikes, platform.MetricComments, platform.MetricReposts, platform.MetricShares, platform.MetricSaves, platform.MetricClicks:
			return meta, true
		}
	case "instagram":
		switch key {
		case platform.MetricViews, platform.MetricReach, platform.MetricLikes, platform.MetricComments, platform.MetricShares, platform.MetricSaves, platform.MetricReposts, platform.MetricEngagements, platform.MetricClicks, "profile_visits", "follows":
			return meta, true
		case platform.MetricEstimatedWatchTime:
			meta.Unit = platform.AnalyticsMetricUnitMilliseconds
			return meta, true
		case platform.MetricAverageViewDuration:
			meta.Unit, meta.Aggregation = platform.AnalyticsMetricUnitMilliseconds, platform.AnalyticsMetricAggregationCurrentSnapshot
			return meta, true
		case "skip_rate":
			meta.Unit, meta.Aggregation = platform.AnalyticsMetricUnitBasisPoints, platform.AnalyticsMetricAggregationCurrentSnapshot
			return meta, true
		}
	}
	return meta, false
}

func importedYouTubeMetric(key string) (platform.AnalyticsMetricMetadata, bool) {
	meta := platform.AnalyticsMetricMetadata{Source: "youtube_analytics_api", Unit: platform.AnalyticsMetricUnitCount, Aggregation: platform.AnalyticsMetricAggregationReportingPeriodTotal}
	switch key {
	case platform.MetricViews, platform.MetricLikes, platform.MetricComments:
		meta.Source, meta.Aggregation = "youtube_data_api", platform.AnalyticsMetricAggregationLifetimeTotal
	case platform.MetricReportViews, platform.MetricReportLikes, platform.MetricReportShares, platform.MetricReportComments, platform.MetricSubscribersGained, platform.MetricSubscribersLost:
		// Counts from the Analytics API have a reporting period.
	case platform.MetricEstimatedWatchTime:
		meta.Unit = platform.AnalyticsMetricUnitMilliseconds
	case platform.MetricAverageViewDuration:
		meta.Unit, meta.Aggregation = platform.AnalyticsMetricUnitMilliseconds, platform.AnalyticsMetricAggregationReportingPeriodAverage
	case platform.MetricAverageViewPercentage:
		meta.Unit, meta.Aggregation = platform.AnalyticsMetricUnitBasisPoints, platform.AnalyticsMetricAggregationReportingPeriodAverage
	default:
		return meta, false
	}
	return meta, true
}

func validImportedMetadata(meta, expected platform.AnalyticsMetricMetadata, row ImportedPostMetrics) bool {
	if meta.Source != expected.Source || meta.Unit != expected.Unit || meta.Aggregation != expected.Aggregation || meta.Scale != nil {
		return false
	}
	if expected.Source != "youtube_analytics_api" {
		return meta.PeriodStart == nil && meta.PeriodEnd == nil
	}
	// The video report starts at midnight Pacific on the publication date
	// and caps the last partial reporting day at the original observation.
	zone, err := time.LoadLocation("America/Los_Angeles")
	if err != nil || meta.PeriodStart == nil || meta.PeriodEnd == nil {
		return false
	}
	y, m, d := row.PublishedAt.In(zone).Date()
	start := time.Date(y, m, d, 0, 0, 0, 0, zone)
	return meta.PeriodStart.Equal(start) && meta.PeriodEnd.Equal(row.ObservedAt)
}
