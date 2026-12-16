package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const tiktokVideoQueryURL = "https://open.tiktokapis.com/v2/video/query/?fields=id,like_count,comment_count,share_count,view_count"

func (t *TikTokAdapter) AnalyticsSupport() AnalyticsSupport {
	if !t.capabilities.Analytics {
		return AnalyticsSupport{
			Account:            false,
			Content:            false,
			AccountUnavailable: "TikTok analytics need the Display API scopes (user.info.stats for account totals, video.list for video metrics). This installation requests publishing scopes only.",
			ContentUnavailable: "TikTok analytics need the Display API scopes (user.info.stats for account totals, video.list for video metrics). This installation requests publishing scopes only.",
		}
	}
	return AnalyticsSupport{
		Account:               true,
		Content:               true,
		AccountRequiredScopes: []string{tiktokScopeUserInfoStats},
		ContentRequiredScopes: []string{tiktokScopeVideoList},
	}
}

func (t *TikTokAdapter) FetchAccountAnalytics(ctx context.Context, accessToken string, _ AccountAnalyticsRequest) (AnalyticsValues, error) {
	endpoint := "https://open.tiktokapis.com/v2/user/info/?fields=open_id,follower_count,following_count,likes_count,video_count"
	body, err := DoRequest(ctx, http.MethodGet, endpoint, nil, map[string]string{
		headerAuthorization: bearerPrefix + accessToken,
	})
	if err != nil {
		return nil, fmt.Errorf("tiktok account analytics: %w", err)
	}
	var response struct {
		Data struct {
			User struct {
				FollowerCount  *int64 `json:"follower_count"`
				FollowingCount *int64 `json:"following_count"`
				LikesCount     *int64 `json:"likes_count"`
				VideoCount     *int64 `json:"video_count"`
			} `json:"user"`
		} `json:"data"`
		Error tiktokAPIError `json:"error"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("decoding tiktok account analytics: %w", err)
	}
	if response.Error.Code != "" && response.Error.Code != "ok" {
		return nil, tiktokAnalyticsError(response.Error.Code)
	}
	values := AnalyticsValues{}
	addOptionalMetric(values, MetricFollowers, response.Data.User.FollowerCount)
	addOptionalMetric(values, MetricFollowing, response.Data.User.FollowingCount)
	addOptionalMetric(values, MetricLikes, response.Data.User.LikesCount)
	addOptionalMetric(values, MetricPosts, response.Data.User.VideoCount)
	return values, nil
}

func (t *TikTokAdapter) FetchContentAnalytics(ctx context.Context, accessToken string, input ContentAnalyticsRequest) (AnalyticsValues, error) {
	ids := uniqueNonEmpty(input.ExternalIDs)
	if len(ids) == 0 {
		return nil, NewAnalyticsError(AnalyticsStatusNotFound, "missing_external_id")
	}
	total := AnalyticsValues{}
	found := 0
	for start := 0; start < len(ids); start += 20 {
		end := min(start+20, len(ids))
		body, err := DoJSON(ctx, http.MethodPost, tiktokVideoQueryURL, map[string]any{
			"filters": map[string]any{"video_ids": ids[start:end]},
		}, map[string]string{
			headerAuthorization: bearerPrefix + accessToken,
		})
		if err != nil {
			return nil, fmt.Errorf("tiktok content analytics: %w", err)
		}
		var response struct {
			Data struct {
				Videos []struct {
					LikeCount    *int64 `json:"like_count"`
					CommentCount *int64 `json:"comment_count"`
					ShareCount   *int64 `json:"share_count"`
					ViewCount    *int64 `json:"view_count"`
				} `json:"videos"`
			} `json:"data"`
			Error tiktokAPIError `json:"error"`
		}
		if err := json.Unmarshal(body, &response); err != nil {
			return nil, fmt.Errorf("decoding tiktok content analytics: %w", err)
		}
		if response.Error.Code != "" && response.Error.Code != "ok" {
			return nil, tiktokAnalyticsError(response.Error.Code)
		}
		found += len(response.Data.Videos)
		for _, video := range response.Data.Videos {
			addOptionalMetric(total, MetricLikes, video.LikeCount)
			addOptionalMetric(total, MetricComments, video.CommentCount)
			addOptionalMetric(total, MetricShares, video.ShareCount)
			addOptionalMetric(total, MetricViews, video.ViewCount)
		}
	}
	if found == 0 {
		return nil, NewAnalyticsError(AnalyticsStatusNotFound, "content_not_found")
	}
	return total, nil
}

func tiktokAnalyticsError(code string) error {
	normalized := strings.ToLower(strings.TrimSpace(code))
	status := AnalyticsStatusFailed
	switch {
	case strings.Contains(normalized, "scope"),
		strings.Contains(normalized, "access_token"),
		strings.Contains(normalized, "permission"):
		status = AnalyticsStatusPermissionRequired
	case strings.Contains(normalized, "rate"),
		strings.Contains(normalized, "too_many"):
		status = AnalyticsStatusRateLimited
	case strings.Contains(normalized, "not_found"):
		status = AnalyticsStatusNotFound
	}
	return NewAnalyticsError(status, code)
}

const (
	youtubeAnalyticsAPIBaseURL   = "https://youtubeanalytics.googleapis.com/v2"
	youtubeAnalyticsReadScope    = "https://www.googleapis.com/auth/yt-analytics.readonly"
	youtubeMonetaryReadScope     = "https://www.googleapis.com/auth/yt-analytics-monetary.readonly"
	youtubeAnalyticsMetricSource = "youtube_analytics_api"
)

// Keep the provider request and the accepted response columns together.
// Each query only decodes the fields in its own metric list.
type youtubeReportMetric struct {
	name, key   string
	unit        AnalyticsMetricUnit
	multiplier  float64
	aggregation AnalyticsMetricAggregation
}

var youtubeAnalyticsReportMetrics = []youtubeReportMetric{
	{"views", MetricReportViews, AnalyticsMetricUnitCount, 1, AnalyticsMetricAggregationReportingPeriodTotal},
	{"estimatedMinutesWatched", MetricEstimatedWatchTime, AnalyticsMetricUnitMilliseconds, 60_000, AnalyticsMetricAggregationReportingPeriodTotal},
	{"averageViewDuration", MetricAverageViewDuration, AnalyticsMetricUnitMilliseconds, 1_000, AnalyticsMetricAggregationReportingPeriodAverage},
	{"averageViewPercentage", MetricAverageViewPercentage, AnalyticsMetricUnitBasisPoints, 100, AnalyticsMetricAggregationReportingPeriodAverage},
	{"subscribersGained", MetricSubscribersGained, AnalyticsMetricUnitCount, 1, AnalyticsMetricAggregationReportingPeriodTotal},
	{"subscribersLost", MetricSubscribersLost, AnalyticsMetricUnitCount, 1, AnalyticsMetricAggregationReportingPeriodTotal},
	{"likes", MetricReportLikes, AnalyticsMetricUnitCount, 1, AnalyticsMetricAggregationReportingPeriodTotal},
	{"comments", MetricReportComments, AnalyticsMetricUnitCount, 1, AnalyticsMetricAggregationReportingPeriodTotal},
	{"shares", MetricReportShares, AnalyticsMetricUnitCount, 1, AnalyticsMetricAggregationReportingPeriodTotal},
}

var youtubeMonetaryReportMetrics = []youtubeReportMetric{
	{"estimatedRevenue", MetricEstimatedRevenue, AnalyticsMetricUnitUSDMicros, 1_000_000, AnalyticsMetricAggregationReportingPeriodTotal},
	{"estimatedAdRevenue", MetricEstimatedAdRevenue, AnalyticsMetricUnitUSDMicros, 1_000_000, AnalyticsMetricAggregationReportingPeriodTotal},
	{"estimatedRedPartnerRevenue", MetricEstimatedPremiumRevenue, AnalyticsMetricUnitUSDMicros, 1_000_000, AnalyticsMetricAggregationReportingPeriodTotal},
	{"grossRevenue", MetricGrossAdRevenue, AnalyticsMetricUnitUSDMicros, 1_000_000, AnalyticsMetricAggregationReportingPeriodTotal},
	{"monetizedPlaybacks", MetricMonetizedPlaybacks, AnalyticsMetricUnitCount, 1, AnalyticsMetricAggregationReportingPeriodTotal},
	{"adImpressions", MetricAdImpressions, AnalyticsMetricUnitCount, 1, AnalyticsMetricAggregationReportingPeriodTotal},
	{"cpm", MetricCPM, AnalyticsMetricUnitUSDMicros, 1_000_000, AnalyticsMetricAggregationReportingPeriodAverage},
	{"playbackBasedCpm", MetricPlaybackBasedCPM, AnalyticsMetricUnitUSDMicros, 1_000_000, AnalyticsMetricAggregationReportingPeriodAverage},
}

func (y *YouTubeAdapter) AnalyticsSupport() AnalyticsSupport {
	return AnalyticsSupport{
		Account:               true,
		Content:               true,
		AccountRequiredScopes: []string{youtubeAnalyticsReadScope},
		ContentRequiredScopes: []string{youtubeAnalyticsReadScope},
	}
}

// Google also permits activity reports with the monetary scope alone.
// Accept that grant without requiring it from any other channel.
func (y *YouTubeAdapter) AnalyticsSupportForAccount(input AnalyticsAccountContext) AnalyticsSupport {
	support := y.AnalyticsSupport()
	if y.monetaryAnalytics && len(MissingAnalyticsScopes(input.GrantedScopes, support.AccountRequiredScopes)) > 0 &&
		len(MissingAnalyticsScopes(input.GrantedScopes, []string{youtubeMonetaryReadScope})) == 0 {
		support.AccountRequiredScopes = []string{youtubeMonetaryReadScope}
		support.ContentRequiredScopes = []string{youtubeMonetaryReadScope}
	}
	return support
}

var youtubeReportID = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func validYouTubeReportChannel(id string) bool {
	return youtubeReportID.MatchString(id) && !strings.EqualFold(id, "MINE")
}

func (y *YouTubeAdapter) FetchAccountAnalytics(ctx context.Context, accessToken string, input AccountAnalyticsRequest) (AnalyticsValues, error) {
	if !validYouTubeReportChannel(input.AccountID) {
		return nil, NewAnalyticsError(AnalyticsStatusPermissionRequired, "missing_channel_id")
	}
	query := url.Values{
		"part": {"statistics"},
		"id":   {input.AccountID},
	}
	body, err := getYouTubeAnalytics(ctx, accessToken, youtubeAPIBaseURL+"/channels?"+query.Encode())
	if err != nil {
		return nil, fmt.Errorf("youtube account analytics: %w", err)
	}
	var response struct {
		Items []struct {
			ID         string `json:"id"`
			Statistics struct {
				SubscriberCount string `json:"subscriberCount"`
				VideoCount      string `json:"videoCount"`
				ViewCount       string `json:"viewCount"`
			} `json:"statistics"`
		} `json:"items"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("decoding youtube account analytics: %w", err)
	}
	if len(response.Items) == 0 {
		return nil, NewAnalyticsError(AnalyticsStatusNotFound, "channel_not_found")
	}
	if len(response.Items) != 1 || response.Items[0].ID != input.AccountID {
		return nil, NewAnalyticsError(AnalyticsStatusPermissionRequired, "channel_mismatch")
	}
	values := AnalyticsValues{}
	addStringMetric(values, MetricFollowers, response.Items[0].Statistics.SubscriberCount)
	addStringMetric(values, MetricPosts, response.Items[0].Statistics.VideoCount)
	addStringMetric(values, MetricViews, response.Items[0].Statistics.ViewCount)
	return values, nil
}

func (y *YouTubeAdapter) FetchContentAnalytics(ctx context.Context, accessToken string, input ContentAnalyticsRequest) (AnalyticsValues, error) {
	if !validYouTubeReportChannel(input.AccountID) {
		return nil, NewAnalyticsError(AnalyticsStatusPermissionRequired, "missing_channel_id")
	}
	ids := uniqueNonEmpty(input.ExternalIDs)
	if len(ids) == 0 {
		return nil, NewAnalyticsError(AnalyticsStatusNotFound, "missing_external_id")
	}
	for _, id := range ids {
		if !youtubeReportID.MatchString(id) {
			return nil, NewAnalyticsError(AnalyticsStatusFailed, "invalid_video_id")
		}
	}
	total := AnalyticsValues{}
	found := 0
	for start := 0; start < len(ids); start += 50 {
		end := min(start+50, len(ids))
		query := url.Values{
			"part":   {"snippet,statistics"},
			"id":     {strings.Join(ids[start:end], ",")},
			"fields": {"items(id,snippet(channelId),statistics(viewCount,likeCount,commentCount))"},
		}
		body, err := getYouTubeAnalytics(ctx, accessToken, youtubeAPIBaseURL+"/videos?"+query.Encode())
		if err != nil {
			return nil, fmt.Errorf("youtube content analytics: %w", err)
		}
		var response struct {
			Items []struct {
				ID      string `json:"id"`
				Snippet struct {
					ChannelID string `json:"channelId"`
				} `json:"snippet"`
				Statistics struct {
					ViewCount    string `json:"viewCount"`
					LikeCount    string `json:"likeCount"`
					CommentCount string `json:"commentCount"`
				} `json:"statistics"`
			} `json:"items"`
		}
		if err := json.Unmarshal(body, &response); err != nil {
			return nil, fmt.Errorf("decoding youtube content analytics: %w", err)
		}
		found += len(response.Items)
		for _, video := range response.Items {
			if video.Snippet.ChannelID != input.AccountID || !slices.Contains(ids[start:end], video.ID) {
				return nil, NewAnalyticsError(AnalyticsStatusPermissionRequired, "channel_mismatch")
			}
			addStringMetric(total, MetricViews, video.Statistics.ViewCount)
			addStringMetric(total, MetricLikes, video.Statistics.LikeCount)
			addStringMetric(total, MetricComments, video.Statistics.CommentCount)
		}
	}
	if found == 0 {
		return nil, NewAnalyticsError(AnalyticsStatusNotFound, "content_not_found")
	}
	return total, nil
}

func (y *YouTubeAdapter) FetchAccountAnalyticsMeasurements(ctx context.Context, accessToken string, input AccountAnalyticsRequest) (AnalyticsMeasurements, error) {
	lifetime, err := y.FetchAccountAnalytics(ctx, accessToken, input)
	if err != nil {
		return nil, err
	}
	measurements := youtubeLifetimeMeasurements(lifetime, AnalyticsMetricSubjectAccount)
	report, err := y.fetchYouTubeAnalyticsReport(ctx, accessToken, input.AccountID, input.ReportingPeriodStart, input.ReportingPeriodEnd, nil, input.GrantedScopes)
	if err != nil {
		return nil, err
	}
	addAnalyticsMeasurements(measurements, report)
	return measurements, nil
}

func (y *YouTubeAdapter) FetchContentAnalyticsMeasurements(ctx context.Context, accessToken string, input ContentAnalyticsRequest) (AnalyticsMeasurements, error) {
	lifetime, err := y.FetchContentAnalytics(ctx, accessToken, input)
	if err != nil {
		return nil, err
	}
	measurements := youtubeLifetimeMeasurements(lifetime, AnalyticsMetricSubjectContent)
	start := input.PublishedAt
	if start.IsZero() {
		start = input.ReportingPeriodStart
	}
	report, err := y.fetchYouTubeAnalyticsReport(ctx, accessToken, input.AccountID, start, input.ReportingPeriodEnd, uniqueNonEmpty(input.ExternalIDs), input.GrantedScopes)
	if err != nil {
		return nil, err
	}
	addAnalyticsMeasurements(measurements, report)
	return measurements, nil
}

func youtubeLifetimeMeasurements(values AnalyticsValues, subject string) AnalyticsMeasurements {
	measurements := make(AnalyticsMeasurements, len(values))
	for metric, value := range values {
		aggregation := AnalyticsMetricAggregationLifetimeTotal
		if subject == AnalyticsMetricSubjectAccount && (metric == MetricFollowers || metric == MetricPosts) {
			aggregation = AnalyticsMetricAggregationCurrentSnapshot
		}
		measurements[metric] = AnalyticsMeasurement{
			Value: value,
			AnalyticsMetricMetadata: AnalyticsMetricMetadata{
				Unit:        AnalyticsMetricUnitCount,
				Aggregation: aggregation,
				Source:      youtubeDataAPIMetricSource,
			},
		}
	}
	return measurements
}

func addAnalyticsMeasurements(target, source AnalyticsMeasurements) {
	for metric, measurement := range source {
		target[metric] = measurement
	}
}

// YouTube report dates are inclusive Pacific calendar days. Account callers
// request a rolling interval (normally 30 days), ending before today's partial
// day. Video reports include both the publication day and the observation day.
func youtubeReportingDays(start, end time.Time, video bool) (time.Time, time.Time, error) {
	if start.IsZero() || end.IsZero() || !start.Before(end) {
		return time.Time{}, time.Time{}, NewAnalyticsError(AnalyticsStatusFailed, "invalid_reporting_period")
	}
	zone, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	midnight := func(at time.Time) time.Time {
		year, month, day := at.In(zone).Date()
		return time.Date(year, month, day, 0, 0, 0, 0, zone)
	}
	today := midnight(end)
	if video {
		return midnight(start), today, nil
	}
	// Count days before subtracting in local time. A change of daylight
	// saving time can make 30 calendar days span 719 or 721 hours.
	days := int(end.Sub(start).Round(24*time.Hour) / (24 * time.Hour))
	if days < 1 {
		return time.Time{}, time.Time{}, NewAnalyticsError(AnalyticsStatusFailed, "no_complete_reporting_day")
	}
	return today.AddDate(0, 0, -days), today.AddDate(0, 0, -1), nil
}

func (y *YouTubeAdapter) fetchYouTubeAnalyticsReport(
	ctx context.Context,
	accessToken, channelID string,
	start, end time.Time,
	videoIDs, grantedScopes []string,
) (AnalyticsMeasurements, error) {
	first, last, err := youtubeReportingDays(start, end, len(videoIDs) > 0)
	if err != nil {
		return nil, err
	}
	query := url.Values{
		"ids":       {"channel==" + channelID},
		"startDate": {first.Format(time.DateOnly)},
		"endDate":   {last.Format(time.DateOnly)},
	}
	// Persist the requested interval as instants, capping a partial video day
	// at the observation time. The end of a complete day is exclusive.
	start = first.UTC()
	end = end.UTC()
	if len(videoIDs) > 0 {
		query.Set("filters", "video=="+strings.Join(videoIDs, ","))
	} else {
		end = last.AddDate(0, 0, 1).UTC()
	}
	metrics, err := queryYouTubeAnalytics(ctx, accessToken, query, youtubeAnalyticsReportMetrics, start, end)
	if err != nil || !y.monetaryAnalytics || len(MissingAnalyticsScopes(strings.Join(grantedScopes, " "), []string{youtubeMonetaryReadScope})) != 0 {
		return metrics, err
	}

	// A valid grant alone does not establish YouTube Partner Program eligibility.
	// Keep ordinary measurements intact if the extra report is unavailable.
	query.Set("currency", "USD")
	revenue, err := queryYouTubeAnalytics(ctx, accessToken, query, youtubeMonetaryReportMetrics, start, end)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		status := AnalyticsStatusFailed
		var providerErr *AnalyticsError
		if errors.As(err, &providerErr) {
			status = providerErr.Status
			// Quotas apply to the next request too. Return the failure so the
			// collector preserves its last snapshot and defers further reads.
			if status == AnalyticsStatusRateLimited {
				return nil, err
			}
		}
		slog.WarnContext(ctx, "YouTube monetary report unavailable", "status", status)
		return metrics, nil
	}
	addAnalyticsMeasurements(metrics, revenue)
	return metrics, nil
}

func queryYouTubeAnalytics(ctx context.Context, accessToken string, query url.Values, requested []youtubeReportMetric, start, end time.Time) (AnalyticsMeasurements, error) {
	names := make([]string, len(requested))
	columns := make(map[string]youtubeReportMetric, len(requested))
	for idx, field := range requested {
		names[idx] = field.name
		columns[field.name] = field
	}
	query.Set("metrics", strings.Join(names, ","))
	body, err := getYouTubeAnalytics(ctx, accessToken, youtubeAnalyticsAPIBaseURL+"/reports?"+query.Encode())
	if err != nil {
		return nil, fmt.Errorf("youtube analytics report: %w", err)
	}
	measurements, err := decodeYouTubeAnalyticsReport(body, start, end, columns)
	if err != nil {
		return nil, fmt.Errorf("decoding youtube analytics report: %w", err)
	}
	return measurements, nil
}

type youtubeAnalyticsReportResponse struct {
	ColumnHeaders []struct {
		Name string `json:"name"`
	} `json:"columnHeaders"`
	Rows [][]json.RawMessage `json:"rows"`
}

func decodeYouTubeAnalyticsReport(body []byte, start, end time.Time, columns map[string]youtubeReportMetric) (AnalyticsMeasurements, error) {
	var report youtubeAnalyticsReportResponse
	if err := json.Unmarshal(body, &report); err != nil {
		return nil, err
	}
	measurements := AnalyticsMeasurements{}
	if len(report.Rows) == 0 {
		return measurements, nil
	}
	row := report.Rows[0]
	for column, header := range report.ColumnHeaders {
		metric, requested := columns[header.Name]
		if !requested || column >= len(row) || string(row[column]) == "null" {
			continue
		}
		value, err := strconv.ParseFloat(strings.Trim(string(row[column]), `"`), 64)
		if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
			continue
		}
		normalized := math.Round(value * metric.multiplier)
		if normalized >= float64(math.MaxInt64) || normalized < float64(math.MinInt64) {
			continue
		}
		periodStart, periodEnd := start, end
		measurements[metric.key] = AnalyticsMeasurement{
			Value: int64(normalized),
			AnalyticsMetricMetadata: AnalyticsMetricMetadata{
				Unit:        metric.unit,
				Aggregation: metric.aggregation,
				Source:      youtubeAnalyticsMetricSource,
				PeriodStart: &periodStart,
				PeriodEnd:   &periodEnd,
			},
		}
	}
	return measurements, nil
}

func getYouTubeAnalytics(ctx context.Context, accessToken, endpoint string) ([]byte, error) {
	response, err := doYouTubeRequest(ctx, http.MethodGet, endpoint, nil, bearerHeaders(accessToken))
	if err != nil {
		return nil, err
	}
	if response.statusCode < http.StatusOK || response.statusCode >= http.StatusMultipleChoices {
		return nil, youtubeAnalyticsError(response)
	}
	return response.body, nil
}

func youtubeAnalyticsError(response *youtubeHTTPResponse) error {
	code := strings.TrimSpace(youtubeErrorReason(response.body))
	if !safeProviderCode.MatchString(code) {
		code = "provider_request_failed"
	}
	status := AnalyticsStatusFailed
	switch response.statusCode {
	case http.StatusUnauthorized:
		status = AnalyticsStatusPermissionRequired
	case http.StatusForbidden:
		status = AnalyticsStatusPermissionRequired
		if reason := youtubeAnalyticsQuotaReason(response.body); reason != "" {
			status, code = AnalyticsStatusRateLimited, reason
		}
	case http.StatusTooManyRequests:
		status = AnalyticsStatusRateLimited
	case http.StatusNotFound:
		status = AnalyticsStatusNotFound
	}
	return &AnalyticsError{
		Status: status, Code: code,
		RetryAfter: parseRetryAfter(response.header.Get("Retry-After"), time.Now().UTC()),
	}
}

// Google returns quota failures as either a 429 or a 403 with a typed reason.
// Permission errors may use the same 403 status. Never infer quota from messages.
func youtubeAnalyticsQuotaReason(body []byte) string {
	type detail struct {
		Reason string `json:"reason"`
	}
	var payload struct {
		Error struct {
			Status  string   `json:"status"`
			Errors  []detail `json:"errors"`
			Details []detail `json:"details"`
		} `json:"error"`
	}
	if len(body) > 256*1024 || json.Unmarshal(body, &payload) != nil {
		return ""
	}
	if payload.Error.Status == "RESOURCE_EXHAUSTED" {
		return payload.Error.Status
	}
	for _, item := range append(payload.Error.Errors, payload.Error.Details...) {
		switch item.Reason {
		case "quotaExceeded", "dailyLimitExceeded", "rateLimitExceeded", "userRateLimitExceeded",
			"servingLimitExceeded", "variableTermLimitExceeded", "RATE_LIMIT_EXCEEDED", "QUOTA_EXCEEDED":
			return item.Reason
		}
	}
	return ""
}

func addStringMetric(values AnalyticsValues, metric, raw string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return
	}
	count, err := strconv.ParseInt(raw, 10, 64)
	if err == nil {
		values[metric] += count
	}
}
