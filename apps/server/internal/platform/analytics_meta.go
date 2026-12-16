package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

var metaInsightMetricByName = map[string]string{
	"followers_count":                    MetricFollowers,
	"views":                              MetricViews,
	"plays":                              MetricViews,
	"fb_reels_total_plays":               MetricViews,
	"total_video_views":                  MetricViews,
	"impressions":                        MetricImpressions,
	"post_media_view":                    MetricImpressions,
	"page_story_impressions_by_story_id": MetricImpressions,
	"reach":                              MetricReach,
	"post_total_media_view_unique":       MetricReach,
	"page_story_impressions_by_story_id_unique": MetricReach,
	"likes":                          MetricLikes,
	"post_reactions_like_total":      MetricLikes,
	"comments":                       MetricComments,
	"replies":                        MetricComments,
	"pages_fb_story_replies":         MetricComments,
	"reposts":                        MetricReposts,
	"quotes":                         MetricQuotes,
	"shares":                         MetricShares,
	"pages_fb_story_shares":          MetricShares,
	"saved":                          MetricSaves,
	"link_clicks":                    MetricClicks,
	"follows":                        "follows",
	"profile_visits":                 "profile_visits",
	"total_interactions":             MetricEngagements,
	"ig_reels_avg_watch_time":        MetricAverageViewDuration,
	"ig_reels_video_view_total_time": MetricEstimatedWatchTime,
	"post_clicks":                    MetricClicks,
	"pages_fb_story_thread_lightweight_reactions": MetricReactions,
	"post_video_likes_by_reaction_type":           MetricReactions,
	"story_interaction":                           MetricEngagements,
	"post_video_social_actions":                   MetricEngagements,
}

func (f *FacebookAdapter) AnalyticsSupport() AnalyticsSupport {
	return AnalyticsSupport{
		Account: true,
		Content: true,
	}
}

func (f *FacebookAdapter) FetchAccountAnalytics(ctx context.Context, accessToken string, input AccountAnalyticsRequest) (AnalyticsValues, error) {
	query := url.Values{
		"fields":              {"followers_count,fan_count"},
		oauthParamAccessToken: {accessToken},
	}
	body, err := DoRequest(ctx, http.MethodGet, f.graphURL(input.AccountID)+"?"+query.Encode(), nil, nil)
	if err != nil {
		return nil, fmt.Errorf("facebook account analytics: %w", err)
	}
	var response struct {
		FollowersCount *int64 `json:"followers_count"`
		FanCount       *int64 `json:"fan_count"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("decoding facebook account analytics: %w", err)
	}
	values := AnalyticsValues{}
	if response.FollowersCount != nil {
		values[MetricFollowers] = *response.FollowersCount
	} else if response.FanCount != nil {
		values[MetricFollowers] = *response.FanCount
	}
	return values, nil
}

func (f *FacebookAdapter) FetchContentAnalytics(ctx context.Context, accessToken string, input ContentAnalyticsRequest) (AnalyticsValues, error) {
	total := AnalyticsValues{}
	for _, externalID := range uniqueNonEmpty(input.ExternalIDs) {
		edge, metrics, feedPost := facebookContentInsightRequest(input, externalID)
		if feedPost {
			if err := f.fetchFacebookFeedEngagement(ctx, accessToken, externalID, total); err != nil {
				return nil, err
			}
		}
		response, err := fetchMetaInsightsWithPeriod(ctx, f.graphURL(externalID+"/"+edge), accessToken, metrics, "lifetime")
		if err != nil {
			return nil, fmt.Errorf("facebook content insights: %w", err)
		}
		addMetaInsights(total, response)
	}
	return total, nil
}

func facebookContentInsightRequest(input ContentAnalyticsRequest, externalID string) (string, []string, bool) {
	if input.Profile == "story" || input.OutputProfile == "facebook.story" {
		return "insights", []string{
			"page_story_impressions_by_story_id",
			"page_story_impressions_by_story_id_unique",
			"story_interaction",
			"pages_fb_story_thread_lightweight_reactions",
			"pages_fb_story_replies",
			"pages_fb_story_shares",
		}, false
	}
	if strings.Contains(externalID, "_") {
		return "insights", []string{
			"post_media_view",
			"post_total_media_view_unique",
			"post_reactions_like_total",
			"post_clicks",
		}, true
	}
	viewMetric := "fb_reels_total_plays"
	if input.Profile == "long_video" || input.OutputProfile == "facebook.video" {
		viewMetric = "total_video_views"
	}
	return "video_insights", []string{
		viewMetric,
		"post_video_likes_by_reaction_type",
		"post_video_social_actions",
	}, false
}

func (f *FacebookAdapter) fetchFacebookFeedEngagement(ctx context.Context, accessToken, externalID string, total AnalyticsValues) error {
	query := url.Values{
		"fields":              {"reactions.limit(0).summary(true),comments.limit(0).summary(true),shares"},
		oauthParamAccessToken: {accessToken},
	}
	body, err := DoRequest(ctx, http.MethodGet, f.graphURL(externalID)+"?"+query.Encode(), nil, nil)
	if err != nil {
		return fmt.Errorf("facebook content analytics: %w", err)
	}
	var response struct {
		Reactions struct {
			Summary struct {
				TotalCount *int64 `json:"total_count"`
			} `json:"summary"`
		} `json:"reactions"`
		Comments struct {
			Summary struct {
				TotalCount *int64 `json:"total_count"`
			} `json:"summary"`
		} `json:"comments"`
		Shares struct {
			Count *int64 `json:"count"`
		} `json:"shares"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return fmt.Errorf("decoding facebook content analytics: %w", err)
	}
	addOptionalMetric(total, MetricLikes, response.Reactions.Summary.TotalCount)
	addOptionalMetric(total, MetricComments, response.Comments.Summary.TotalCount)
	addOptionalMetric(total, MetricShares, response.Shares.Count)
	return nil
}

func (i *InstagramAdapter) AnalyticsSupport() AnalyticsSupport {
	return AnalyticsSupport{
		Account:               true,
		Content:               true,
		ContentRequiredScopes: []string{i.instagramScope("instagram_manage_insights")},
	}
}

func (i *InstagramAdapter) FetchAccountAnalytics(ctx context.Context, accessToken string, input AccountAnalyticsRequest) (AnalyticsValues, error) {
	query := url.Values{
		"fields":              {"followers_count,follows_count,media_count"},
		oauthParamAccessToken: {accessToken},
	}
	body, err := doMetaRequest(ctx, http.MethodGet, i.graphURL(input.AccountID)+"?"+query.Encode(), nil, nil)
	if err != nil {
		return nil, fmt.Errorf("instagram account analytics: %w", normalizeMetaAnalyticsError(err))
	}
	var response struct {
		FollowersCount *int64          `json:"followers_count"`
		FollowsCount   *int64          `json:"follows_count"`
		MediaCount     *int64          `json:"media_count"`
		Error          json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("decoding instagram account analytics: %w", err)
	}
	if err := metaGraphEmbeddedError(response.Error); err != nil {
		return nil, normalizeMetaAnalyticsError(err)
	}
	values := AnalyticsValues{}
	addOptionalMetric(values, MetricFollowers, response.FollowersCount)
	addOptionalMetric(values, MetricFollowing, response.FollowsCount)
	addOptionalMetric(values, MetricPosts, response.MediaCount)
	return values, nil
}

func (i *InstagramAdapter) FetchContentAnalytics(ctx context.Context, accessToken string, input ContentAnalyticsRequest) (AnalyticsValues, error) {
	ids := uniqueNonEmpty(input.ExternalIDs)
	total := AnalyticsValues{}
	for _, id := range ids {
		item := AnalyticsValues{}
		product, err := i.fetchMediaCounts(ctx, accessToken, id, item, input)
		if err != nil {
			return nil, fmt.Errorf("instagram media counts: %w", err)
		}

		if product == "STORY" && !input.PublishedAt.IsZero() && input.ReportingPeriodEnd.Sub(input.PublishedAt) >= 24*time.Hour {
			// Unsupported keeps the last snapshot visible. Expiry does not mean deletion.
			return nil, NewAnalyticsError(AnalyticsStatusUnsupported, "instagram_story_expired")
		}
		groups := instagramMediaMetricGroups(product, len(ids) == 1)
		response, err := fetchMetaInsightGroups(ctx, i.graphURL(id+"/insights"), url.Values{oauthParamAccessToken: {accessToken}}, groups)
		if err != nil {
			// Keep genuine base counts if this format has no compatible insight metric.
			if !isMetaInsightParameterError(err) || len(item) == 0 {
				return nil, fmt.Errorf("instagram content insights: %w", metaContentReadError(err))
			}
		}
		addMetaInsights(item, response)
		AddAnalyticsValues(total, item)
	}
	return total, nil
}

func (i *InstagramAdapter) fetchMediaCounts(ctx context.Context, token, id string, item AnalyticsValues, input ContentAnalyticsRequest) (string, error) {
	if input.Profile == "story" || input.OutputProfile == "instagram.story" {
		return "STORY", nil
	}
	fields := "like_count,comments_count"
	// Imported posts may lack a format. Facebook Login exposes the product
	// in this same read, so imported Reels need no discovery request.
	if input.Profile == "" && input.OutputProfile == "" && !i.instagramLogin && !i.unifiedLogin {
		fields += ",media_product_type"
	}
	query := url.Values{"fields": {fields}, oauthParamAccessToken: {token}}
	body, err := doMetaRequest(ctx, http.MethodGet, i.graphURL(id)+"?"+query.Encode(), nil, nil)
	if err != nil {
		return "", metaContentReadError(normalizeMetaAnalyticsError(err))
	}
	var base struct {
		LikeCount     *int64          `json:"like_count"`
		CommentsCount *int64          `json:"comments_count"`
		Product       string          `json:"media_product_type"`
		Error         json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(body, &base); err != nil {
		return "", fmt.Errorf("decode media counts: %w", err)
	}
	if err := metaGraphEmbeddedError(base.Error); err != nil {
		return "", metaContentReadError(normalizeMetaAnalyticsError(err))
	}
	if base.Product != "STORY" {
		addOptionalMetric(item, MetricLikes, base.LikeCount)
		addOptionalMetric(item, MetricComments, base.CommentsCount)
	}
	if input.OutputProfile == "instagram.reel" || input.Profile == "short_video" {
		return "REELS", nil
	}
	return base.Product, nil
}

func normalizeMetaAnalyticsError(err error) error {
	var failure *HTTPError
	if !errors.As(err, &failure) {
		return err
	}
	// A conflicting Graph code must not replace HTTP throttling, permission
	// or outage status. Preserve the original retry hint in every case.
	original := *failure
	err = normalizeMetaPublishError(err)
	if original.StatusCode != http.StatusBadRequest && original.StatusCode != failure.StatusCode {
		*failure = original
	}
	return err
}

func metaContentReadError(err error) error {
	// Meta reports inaccessible and missing objects as code 100/subcode 33.
	// Only a read of this content gets not-found backoff, never a publish.
	var failure *HTTPError
	if errors.As(err, &failure) && failure.Code == metaUnavailableTargetCode && failure.StatusCode == http.StatusBadRequest {
		failure.StatusCode = http.StatusNotFound
	}
	return err
}

func instagramMediaMetricGroups(product string, single bool) []string {
	if product == "STORY" {
		return []string{"views,reach", "replies,shares", "link_clicks", "profile_visits,follows", "reposts,total_interactions"}
	}
	if product == "REELS" {
		groups := []string{"views,reach", "saved,shares", "ig_reels_video_view_total_time", "reposts,total_interactions"}
		// Ratios and averages cannot be summed across media.
		if single {
			groups = append(groups, "ig_reels_avg_watch_time,reels_skip_rate")
		}
		return groups
	}
	return []string{"views,reach", "saved,shares", "profile_visits,follows", "reposts,total_interactions"}
}

func (i *InstagramAdapter) AnalyticsFailureMessage(status AnalyticsStatus, code string) string {
	// The shared rate-limit and reconnect messages take precedence over a
	// conflicting Graph parameter code. Story audience thresholds are the
	// exception: Graph also reports those as permission error 10.
	if status == AnalyticsStatusRateLimited || (status == AnalyticsStatusPermissionRequired && code != "meta:permission:10") {
		return ""
	}
	switch code {
	case "instagram_story_expired":
		return "Instagram reports story insights only during the first 24 hours."
	case metaUnavailableTargetCode:
		return "Instagram cannot access this media. Check that it still exists and is visible to this account."
	case "meta:100":
		return "Instagram rejected the request. Check that you selected the correct account."
	case "100":
		return "Instagram could not report the requested insights."
	case "meta:permission:10":
		return "Check Instagram analytics access. Stories may also have too few viewers to show insights."
	default:
		return ""
	}
}

func (t *ThreadsAdapter) AnalyticsSupport() AnalyticsSupport {
	return AnalyticsSupport{
		Account:               true,
		Content:               true,
		AccountRequiredScopes: []string{"threads_manage_insights"},
		ContentRequiredScopes: []string{"threads_manage_insights"},
	}
}

func (t *ThreadsAdapter) FetchAccountAnalytics(ctx context.Context, accessToken string, input AccountAnalyticsRequest) (AnalyticsValues, error) {
	response, err := fetchMetaInsights(
		ctx,
		"https://graph.threads.net/v1.0/"+url.PathEscape(input.AccountID)+"/threads_insights",
		accessToken,
		[]string{"followers_count"},
	)
	if err != nil {
		return nil, fmt.Errorf("threads account analytics: %w", err)
	}
	values := AnalyticsValues{}
	addMetaInsights(values, response)
	return values, nil
}

func (t *ThreadsAdapter) FetchContentAnalytics(ctx context.Context, accessToken string, input ContentAnalyticsRequest) (AnalyticsValues, error) {
	total := AnalyticsValues{}
	for _, externalID := range uniqueNonEmpty(input.ExternalIDs) {
		response, err := fetchMetaInsights(
			ctx,
			"https://graph.threads.net/v1.0/"+url.PathEscape(externalID)+"/insights",
			accessToken,
			[]string{"views", "likes", "replies", "reposts", "quotes", "shares"},
		)
		if err != nil {
			return nil, fmt.Errorf("threads content analytics: %w", metaContentReadError(err))
		}
		addMetaInsights(total, response)
	}
	subtractOwnReplies(total, input.OwnReplyCount)
	return total, nil
}

func (i *InstagramAdapter) FetchAccountAnalyticsMeasurements(ctx context.Context, token string, input AccountAnalyticsRequest) (AnalyticsMeasurements, error) {
	counts, err := i.FetchAccountAnalytics(ctx, token, input)
	if err != nil {
		return nil, err
	}
	current := metaMeasurements(counts, AnalyticsMetricAggregationCurrentSnapshot, "instagram")
	// The profile still works for existing grants without insight access.
	if len(MissingAnalyticsScopes(strings.Join(input.GrantedScopes, " "), i.AnalyticsSupport().ContentRequiredScopes)) > 0 {
		return current, nil
	}
	return addMetaAccountReport(ctx, token, input, i.graphURL(input.AccountID+"/insights"), current, "instagram")
}

func (t *ThreadsAdapter) FetchAccountAnalyticsMeasurements(ctx context.Context, token string, input AccountAnalyticsRequest) (AnalyticsMeasurements, error) {
	// Threads rejects date ranges on followers_count, which is a point-in-time value.
	counts, err := t.FetchAccountAnalytics(ctx, token, input)
	if err != nil {
		return nil, err
	}
	current := metaMeasurements(counts, AnalyticsMetricAggregationCurrentSnapshot, "threads")
	endpoint := "https://graph.threads.net/v1.0/" + url.PathEscape(input.AccountID) + "/threads_insights"
	return addMetaAccountReport(ctx, token, input, endpoint, current, "threads")
}

func addMetaAccountReport(ctx context.Context, token string, input AccountAnalyticsRequest, endpoint string, current AnalyticsMeasurements, provider string) (AnalyticsMeasurements, error) {
	start, end := input.ReportingPeriodStart.Truncate(time.Second), input.ReportingPeriodEnd.Truncate(time.Second)
	if start.IsZero() || !start.Before(end) {
		return current, nil
	}
	query := url.Values{oauthParamAccessToken: {token}, "since": {strconv.FormatInt(start.Unix(), 10)}, "until": {strconv.FormatInt(end.Unix(), 10)}}
	groups := []string{"views", "likes,replies,reposts,quotes", "clicks"}
	if provider == "instagram" {
		query.Set("metric_type", "total_value")
		query.Set("period", "day")
		groups = []string{"views,reach", "likes,comments,shares,saves", "accounts_engaged,total_interactions", "replies,reposts"}
	}
	response, err := fetchMetaInsightGroups(ctx, endpoint, query, groups)
	if err != nil {
		if len(current) > 0 && isMetaInsightParameterError(err) {
			return current, nil
		}
		return nil, fmt.Errorf("%s account insights: %w", provider, err)
	}
	for _, item := range response.Data {
		value, ok := item.accountReportValue(provider)
		if !ok {
			continue
		}
		name := "report_" + item.Name
		if provider == "threads" && item.Name == "views" {
			name = "report_profile_views"
		}
		if provider == "instagram" && item.Name == "replies" {
			name = "report_story_replies"
		}
		current[name] = AnalyticsMeasurement{Value: value, AnalyticsMetricMetadata: AnalyticsMetricMetadata{
			Source: provider, Unit: AnalyticsMetricUnitCount, Aggregation: AnalyticsMetricAggregationReportingPeriodTotal, PeriodStart: &start, PeriodEnd: &end,
		}}
	}
	return current, nil
}

func (item metaInsightMetric) accountReportValue(provider string) (int64, bool) {
	if item.Period != "" && item.Period != "day" {
		return 0, false
	}
	if value, ok := metaReportCount(item.TotalValue.Value); ok || provider != "threads" {
		return value, ok
	}
	// Profile views are daily counts. Link clicks are grouped by URL.
	// Never save the links themselves or count the last bucket alone.
	switch item.Name {
	case "views":
		return sumMetaReportBuckets(item.Values)
	case "clicks":
		return sumMetaReportBuckets(item.LinkTotalValues)
	default:
		return 0, false
	}
}

func metaReportCount(raw json.RawMessage) (int64, bool) {
	value, err := strconv.ParseInt(strings.Trim(string(raw), "\""), 10, 64)
	return value, err == nil && value >= 0
}

func sumMetaReportBuckets(items []metaInsightValue) (int64, bool) {
	var sum int64
	for _, item := range items {
		value, ok := metaReportCount(item.Value)
		if !ok || value > math.MaxInt64-sum {
			return 0, false
		}
		sum += value
	}
	return sum, len(items) > 0
}

func (i *InstagramAdapter) FetchContentAnalyticsMeasurements(ctx context.Context, token string, input ContentAnalyticsRequest) (AnalyticsMeasurements, error) {
	values, err := i.FetchContentAnalytics(ctx, token, input)
	if err != nil {
		return nil, err
	}
	return metaMeasurements(values, AnalyticsMetricAggregationLifetimeTotal, "instagram"), nil
}

func (t *ThreadsAdapter) FetchContentAnalyticsMeasurements(ctx context.Context, token string, input ContentAnalyticsRequest) (AnalyticsMeasurements, error) {
	values, err := t.FetchContentAnalytics(ctx, token, input)
	if err != nil {
		return nil, err
	}
	return metaMeasurements(values, AnalyticsMetricAggregationLifetimeTotal, "threads"), nil
}

func metaMeasurements(values AnalyticsValues, aggregation AnalyticsMetricAggregation, source string) AnalyticsMeasurements {
	items := make(AnalyticsMeasurements, len(values))
	for key, value := range values {
		meta := AnalyticsMetricMetadata{Source: source, Unit: AnalyticsMetricUnitCount, Aggregation: aggregation}
		switch key {
		case MetricEstimatedWatchTime:
			meta.Unit = AnalyticsMetricUnitMilliseconds
		case MetricAverageViewDuration:
			meta.Unit = AnalyticsMetricUnitMilliseconds
			meta.Aggregation = AnalyticsMetricAggregationCurrentSnapshot
		case "skip_rate":
			meta.Unit = AnalyticsMetricUnitBasisPoints
			meta.Aggregation = AnalyticsMetricAggregationCurrentSnapshot
		}
		items[key] = AnalyticsMeasurement{Value: value, AnalyticsMetricMetadata: meta}
	}
	return items
}

type metaInsightsResponse struct {
	Error json.RawMessage     `json:"error"`
	Data  []metaInsightMetric `json:"data"`
}

type metaInsightMetric struct {
	Name            string             `json:"name"`
	Period          string             `json:"period"`
	Values          []metaInsightValue `json:"values"`
	LinkTotalValues []metaInsightValue `json:"link_total_values"`
	TotalValue      struct {
		Value json.RawMessage `json:"value"`
	} `json:"total_value"`
}

type metaInsightValue struct {
	Value json.RawMessage `json:"value"`
}

func fetchMetaInsights(
	ctx context.Context,
	endpoint string,
	accessToken string,
	metrics []string,
) (metaInsightsResponse, error) {
	return fetchMetaInsightsWithPeriod(ctx, endpoint, accessToken, metrics, "")
}

func fetchMetaInsightsWithPeriod(
	ctx context.Context,
	endpoint string,
	accessToken string,
	metrics []string,
	period string,
) (metaInsightsResponse, error) {
	query := url.Values{oauthParamAccessToken: {accessToken}}
	if period != "" {
		query.Set("period", period)
	}
	return fetchMetaInsightGroups(ctx, endpoint, query, metrics)
}

// Try one batch first. Only a plain metric-parameter rejection can trigger
// smaller, format-specific batches. Do not fan out on object or access errors.
func fetchMetaInsightGroups(ctx context.Context, endpoint string, query url.Values, groups []string) (metaInsightsResponse, error) {
	response, err := requestMetaInsights(ctx, endpoint, query, strings.Join(groups, ","))
	if err == nil || len(groups) < 2 || !isMetaInsightParameterError(err) {
		return response, err
	}

	combined, rejected, readErr := readMetaInsightGroups(ctx, endpoint, query, groups)
	if readErr != nil {
		return metaInsightsResponse{}, readErr
	}
	// A general parameter error (for example, a bad date range) affects
	// every group. Do not keep probing individual metrics in that case.
	if len(rejected) == len(groups) {
		return metaInsightsResponse{}, err
	}
	// One unsupported metric can spoil its whole group. Isolate it once,
	// only after another group has confirmed the endpoint works.
	if len(rejected) == 1 && strings.Contains(rejected[0], ",") {
		partial, _, readErr := readMetaInsightGroups(ctx, endpoint, query, strings.Split(rejected[0], ","))
		if readErr != nil {
			return metaInsightsResponse{}, readErr
		}
		combined.Data = append(combined.Data, partial.Data...)
	}
	return combined, nil
}

func readMetaInsightGroups(ctx context.Context, endpoint string, query url.Values, groups []string) (metaInsightsResponse, []string, error) {
	var combined metaInsightsResponse
	var rejected []string
	for _, group := range groups {
		item, itemErr := requestMetaInsights(ctx, endpoint, query, group)
		if itemErr != nil {
			if isMetaInsightParameterError(itemErr) {
				rejected = append(rejected, group)
				continue
			}
			return metaInsightsResponse{}, nil, itemErr
		}
		combined.Data = append(combined.Data, item.Data...)
	}
	return combined, rejected, nil
}

func requestMetaInsights(
	ctx context.Context,
	endpoint string,
	query url.Values,
	metrics string,
) (metaInsightsResponse, error) {
	query.Set("metric", metrics)
	body, err := doMetaRequest(ctx, http.MethodGet, endpoint+"?"+query.Encode(), nil, nil)
	var response metaInsightsResponse
	if err == nil {
		if err := json.Unmarshal(body, &response); err != nil {
			return metaInsightsResponse{}, fmt.Errorf("decoding insights: %w", err)
		}
		err = metaGraphEmbeddedError(response.Error)
	}
	if err != nil {
		if !isMetaInsightParameterError(err) {
			// Graph often uses HTTP 400 for token, permission, and rate-limit
			// failures. Preserve their recovery status for the analytics service.
			err = normalizeMetaAnalyticsError(err)
		}
		return metaInsightsResponse{}, err
	}
	requested := strings.Split(metrics, ",")
	response.Data = slices.DeleteFunc(response.Data, func(metric metaInsightMetric) bool {
		return !slices.Contains(requested, metric.Name)
	})
	return response, nil
}

func isMetaInsightParameterError(err error) bool {
	var providerErr *HTTPError
	// Invalid parameters use Graph code 100 without a subcode. Keep
	// subcoded errors visible: code 100/subcode 33, for example, means the
	// requested object is unavailable, not that this metric can be skipped.
	return errors.As(err, &providerErr) && providerErr.StatusCode == http.StatusBadRequest && providerErr.Code == "100" && providerErr.Subcode == "" && providerErr.RetryAfter == 0
}

func addMetaInsights(target AnalyticsValues, response metaInsightsResponse) {
	for _, item := range response.Data {
		metric, supported := metaInsightMetricByName[item.Name]
		if !supported && item.Name != "reels_skip_rate" {
			continue
		}
		raw := item.TotalValue.Value
		if len(raw) == 0 && len(item.Values) > 0 {
			raw = item.Values[len(item.Values)-1].Value
		}
		if item.Name == "reels_skip_rate" {
			// The endpoint returns a percentage, including fractional percentages.
			v, err := strconv.ParseFloat(strings.Trim(string(raw), "\""), 64)
			if err == nil && v >= 0 && v <= 100 {
				target["skip_rate"] = int64(math.Round(v * 100))
			}
			continue
		}
		value, ok := analyticsInt(raw)
		if !ok {
			continue
		}
		target[metric] += value
	}
}

func analyticsInt(raw json.RawMessage) (int64, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var integer int64
	if json.Unmarshal(raw, &integer) == nil {
		return integer, true
	}
	var text string
	if json.Unmarshal(raw, &text) == nil {
		value, err := strconv.ParseInt(text, 10, 64)
		return value, err == nil
	}
	var composite any
	if json.Unmarshal(raw, &composite) == nil {
		return analyticsCompositeTotal(composite)
	}
	return 0, false
}

func analyticsCompositeTotal(value any) (int64, bool) {
	switch item := value.(type) {
	case float64:
		return int64(item), true
	case string:
		parsed, err := strconv.ParseInt(item, 10, 64)
		return parsed, err == nil
	case []any:
		var total int64
		measured := false
		for _, child := range item {
			value, ok := analyticsCompositeTotal(child)
			if ok {
				total += value
				measured = true
			}
		}
		return total, measured
	case map[string]any:
		var total int64
		measured := false
		for _, child := range item {
			value, ok := analyticsCompositeTotal(child)
			if ok {
				total += value
				measured = true
			}
		}
		return total, measured
	default:
		return 0, false
	}
}

func uniqueNonEmpty(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	result := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		result = append(result, value)
	}
	return result
}

func subtractOwnReplies(values AnalyticsValues, count int) {
	if count <= 0 {
		return
	}
	comments, measured := values[MetricComments]
	if !measured {
		return
	}
	values[MetricComments] = max(0, comments-int64(count))
}

func addOptionalMetric(values AnalyticsValues, metric string, value *int64) {
	if value != nil {
		values[metric] += *value
	}
}
