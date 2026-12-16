package platform

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"time"
)

// Use complete report dates. YouTube's reporting days are Pacific calendar
// days, not the server's local days. The end date in a query is inclusive.
func youtubeBreakdowns(ctx context.Context, token, channel string, start, end time.Time) (AccountBreakdowns, error) {
	first, last, err := youtubeReportingDays(start, end, false)
	if err != nil {
		return nil, err
	}
	from := first.Format(time.DateOnly)
	to := last.Format(time.DateOnly)
	const views = "views,engagedViews,estimatedMinutesWatched"
	results := AccountBreakdowns{}
	for _, spec := range []struct{ dimension, metrics string }{
		{"day", views + ",likes,comments,shares,subscribersGained,subscribersLost"},
		{"insightTrafficSourceType", views},
		{"country", views},
		{"subscribedStatus", views},
		{"ageGroup,gender", "viewerPercentage"},
	} {
		query := url.Values{"ids": {"channel==" + channel}, "startDate": {from}, "endDate": {to}, "dimensions": {spec.dimension}, "metrics": {spec.metrics}}
		body, err := getYouTubeAnalytics(ctx, token, youtubeAnalyticsAPIBaseURL+"/reports?"+query.Encode())
		if err != nil {
			return results, err
		}
		table, err := decodeYouTubeBreakdown(body, spec.dimension, spec.metrics)
		if err != nil {
			return results, err
		}
		table.Start, table.End = from, to
		results = append(results, table)
	}
	return results, nil
}

// FetchVideoRetention reads one imported video. Keep the time axis and
// segment statistics together, outside of the additive post metrics.
func FetchVideoRetention(ctx context.Context, adapter AnalyticsAdapter, token string, input ContentAnalyticsRequest) (AccountBreakdowns, error) {
	y, ok := adapter.(*YouTubeAdapter)
	if !ok || len(input.ExternalIDs) != 1 || !validYouTubeReportChannel(input.AccountID) || !validYouTubeReportChannel(input.ExternalIDs[0]) {
		return nil, NewAnalyticsError(AnalyticsStatusUnsupported, "single_youtube_video_required")
	}
	granted := strings.Join(input.GrantedScopes, " ")
	support := y.AnalyticsSupportForAccount(AnalyticsAccountContext{AccountID: input.AccountID, GrantedScopes: granted})
	if token == "" || len(MissingAnalyticsScopes(granted, support.ContentRequiredScopes)) != 0 {
		return nil, NewAnalyticsError(AnalyticsStatusPermissionRequired, "missing_scope")
	}
	first, last, err := youtubeReportingDays(input.PublishedAt, input.ReportingPeriodEnd, true)
	if err != nil {
		return nil, err
	}
	const dimension = "elapsedVideoTimeRatio"
	const metrics = "audienceWatchRatio,relativeRetentionPerformance,startedWatching,stoppedWatching,totalSegmentImpressions"
	query := url.Values{
		"ids": {"channel==" + input.AccountID}, "filters": {"video==" + input.ExternalIDs[0]},
		"startDate": {first.Format(time.DateOnly)}, "endDate": {last.Format(time.DateOnly)},
		"dimensions": {dimension}, "metrics": {metrics},
	}
	body, err := getYouTubeAnalytics(ctx, token, youtubeAnalyticsAPIBaseURL+"/reports?"+query.Encode())
	if err != nil {
		return nil, err
	}
	table, err := decodeYouTubeBreakdown(body, dimension, metrics)
	if err != nil {
		return nil, err
	}
	table.Start, table.End = query.Get("startDate"), query.Get("endDate")
	return AccountBreakdowns{table}, nil
}

// Require precisely the requested schema, but allow the provider to reorder
// columns. Omitted or redacted measurements are never converted to zero.
func decodeYouTubeBreakdown(body []byte, dimensions, metrics string) (BreakdownTable, error) {
	var report youtubeAnalyticsReportResponse
	var empty BreakdownTable
	invalid := NewAnalyticsError(AnalyticsStatusFailed, "invalid_youtube_breakdown")
	columns := strings.Split(dimensions+","+metrics, ",")
	if json.Unmarshal(body, &report) != nil || len(report.ColumnHeaders) != len(columns) {
		return empty, invalid
	}
	offsets := make(map[string]int, len(columns))
	for pos, col := range report.ColumnHeaders {
		offsets[col.Name] = pos
	}
	for _, key := range columns {
		if _, ok := offsets[key]; !ok {
			return empty, invalid
		}
	}
	table := BreakdownTable{Name: dimensions, Period: "youtube_calendar_days", Columns: columns, Rows: make([][]any, 0, len(report.Rows))}
	dims := strings.Count(dimensions, ",") + 1
	for _, record := range report.Rows {
		if len(record) != len(columns) {
			return empty, invalid
		}
		row := make([]any, len(columns))
		for i, key := range columns {
			value, ok := youtubeBreakdownValue(record[offsets[key]], key, i < dims)
			if !ok {
				return empty, invalid
			}
			row[i] = value
		}
		table.Rows = append(table.Rows, row)
	}
	return table, nil
}

func youtubeBreakdownValue(raw json.RawMessage, key string, dimension bool) (any, bool) {
	if string(raw) == "null" {
		return nil, !dimension
	}
	if dimension && key != "elapsedVideoTimeRatio" {
		var label string
		if json.Unmarshal(raw, &label) != nil {
			return nil, false
		}
		return label, true
	}
	var amount json.Number
	if json.Unmarshal(raw, &amount) != nil {
		return nil, false
	}
	if key == "elapsedVideoTimeRatio" {
		ratio, err := amount.Float64()
		if err != nil || ratio < 0 || ratio > 1 {
			return nil, false
		}
	}
	return amount, true
}
