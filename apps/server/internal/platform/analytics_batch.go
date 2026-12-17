package platform

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// BatchContentAnalyticsAdapter reads one account's lifetime counters in a
// single provider request. Keys are provider video IDs. A missing key means the
// provider omitted that video. A present empty map means it returned no counts.
type BatchContentAnalyticsAdapter interface {
	FetchContentAnalyticsBatch(context.Context, string, ContentAnalyticsRequest) (map[string]AnalyticsMeasurements, error)
}

const (
	tiktokVideoQueryLimit  = 20
	youtubeVideoQueryLimit = 50
)

func validateVideoBatch(token string, input ContentAnalyticsRequest, limit int, validID *regexp.Regexp) error {
	if strings.TrimSpace(token) == "" || strings.TrimSpace(input.AccountID) == "" {
		return NewAnalyticsError(AnalyticsStatusPermissionRequired, "missing_account_or_grant")
	}
	if len(input.ExternalIDs) == 0 || len(input.ExternalIDs) > limit {
		return NewAnalyticsError(AnalyticsStatusFailed, "invalid_video_batch_size")
	}
	seen := make(map[string]bool, len(input.ExternalIDs))
	for _, id := range input.ExternalIDs {
		if !validID.MatchString(id) || seen[id] {
			return NewAnalyticsError(AnalyticsStatusFailed, "invalid_video_id")
		}
		seen[id] = true
	}
	return nil
}

func (y *YouTubeAdapter) FetchContentAnalyticsBatch(ctx context.Context, token string, input ContentAnalyticsRequest) (map[string]AnalyticsMeasurements, error) {
	if err := validateVideoBatch(token, input, youtubeVideoQueryLimit, youtubeReportID); err != nil {
		return nil, err
	}
	if !validYouTubeReportChannel(input.AccountID) {
		return nil, NewAnalyticsError(AnalyticsStatusPermissionRequired, "missing_channel_id")
	}
	granted := strings.Join(input.GrantedScopes, " ")
	support := y.AnalyticsSupportForAccount(AnalyticsAccountContext{AccountID: input.AccountID, GrantedScopes: granted})
	native := y.ResolveAccountNativePostSupport(NativePostAccountContext{AccountID: input.AccountID, GrantedScopes: granted})
	if len(MissingAnalyticsScopes(granted, support.ContentRequiredScopes)) != 0 || len(MissingAnalyticsScopes(granted, native.RequiredScopes)) != 0 {
		return nil, NewAnalyticsError(AnalyticsStatusPermissionRequired, "missing_scope")
	}
	videos, err := queryYouTubeVideoStats(ctx, token, input.AccountID, input.ExternalIDs)
	if err != nil {
		return nil, err
	}
	result := make(map[string]AnalyticsMeasurements, len(videos))
	for id, values := range videos {
		result[id] = youtubeLifetimeMeasurements(values, AnalyticsMetricSubjectContent)
	}
	return result, nil
}

func queryYouTubeVideoStats(ctx context.Context, token, channel string, ids []string) (map[string]AnalyticsValues, error) {
	query := url.Values{
		"part":   {"snippet,statistics"},
		"id":     {strings.Join(ids, ",")},
		"fields": {"items(id,snippet(channelId),statistics(viewCount,likeCount,commentCount))"},
	}
	body, err := getYouTubeAnalytics(ctx, token, youtubeAPIBaseURL+"/videos?"+query.Encode())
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
	if response.Items == nil {
		return nil, NewAnalyticsError(AnalyticsStatusFailed, "invalid_youtube_video_response")
	}
	result := make(map[string]AnalyticsValues, len(response.Items))
	for _, video := range response.Items {
		if video.Snippet.ChannelID != channel || !slices.Contains(ids, video.ID) {
			return nil, NewAnalyticsError(AnalyticsStatusPermissionRequired, "channel_mismatch")
		}
		if _, duplicate := result[video.ID]; duplicate {
			return nil, NewAnalyticsError(AnalyticsStatusFailed, "duplicate_video_id")
		}
		values := AnalyticsValues{}
		addStringMetric(values, MetricViews, video.Statistics.ViewCount)
		addStringMetric(values, MetricLikes, video.Statistics.LikeCount)
		addStringMetric(values, MetricComments, video.Statistics.CommentCount)
		result[video.ID] = values
	}
	return result, nil
}

type tiktokVideoStats struct {
	ID           string `json:"id"`
	LikeCount    *int64 `json:"like_count"`
	CommentCount *int64 `json:"comment_count"`
	ShareCount   *int64 `json:"share_count"`
	ViewCount    *int64 `json:"view_count"`
}

func (v tiktokVideoStats) addTo(values AnalyticsValues) {
	addOptionalMetric(values, MetricLikes, v.LikeCount)
	addOptionalMetric(values, MetricComments, v.CommentCount)
	addOptionalMetric(values, MetricShares, v.ShareCount)
	addOptionalMetric(values, MetricViews, v.ViewCount)
}

func queryTikTokVideoStats(ctx context.Context, token string, ids []string) ([]tiktokVideoStats, error) {
	body, err := DoJSON(ctx, http.MethodPost, tiktokVideoQueryURL, map[string]any{
		"filters": map[string]any{"video_ids": ids},
	}, bearerHeaders(token))
	if err != nil {
		return nil, fmt.Errorf("tiktok content analytics: %w", err)
	}
	var response struct {
		Data struct {
			Videos []tiktokVideoStats `json:"videos"`
		} `json:"data"`
		Error tiktokAPIError `json:"error"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		return nil, fmt.Errorf("decoding tiktok content analytics: %w", err)
	}
	if response.Error.Code != "" && response.Error.Code != "ok" {
		return nil, tiktokAnalyticsError(response.Error.Code)
	}
	return response.Data.Videos, nil
}

func (t *TikTokAdapter) FetchContentAnalyticsBatch(ctx context.Context, token string, input ContentAnalyticsRequest) (map[string]AnalyticsMeasurements, error) {
	if err := validateVideoBatch(token, input, tiktokVideoQueryLimit, numericContent); err != nil {
		return nil, err
	}
	support := t.AnalyticsSupport()
	if !support.Content {
		return nil, NewAnalyticsError(AnalyticsStatusUnsupported, "tiktok_display_api_disabled")
	}
	if len(MissingAnalyticsScopes(strings.Join(input.GrantedScopes, " "), support.ContentRequiredScopes)) != 0 {
		return nil, NewAnalyticsError(AnalyticsStatusPermissionRequired, "missing_scope")
	}
	// TikTok scopes this endpoint to the token owner. The service checks
	// the grant subject and selected account before handing over the token.
	videos, err := queryTikTokVideoStats(ctx, token, input.ExternalIDs)
	if err != nil {
		return nil, err
	}
	if videos == nil {
		return nil, NewAnalyticsError(AnalyticsStatusFailed, "invalid_tiktok_video_response")
	}
	result := make(map[string]AnalyticsMeasurements, len(videos))
	for _, video := range videos {
		if _, duplicate := result[video.ID]; duplicate || !slices.Contains(input.ExternalIDs, video.ID) {
			return nil, NewAnalyticsError(AnalyticsStatusFailed, "invalid_video_id")
		}
		values := AnalyticsValues{}
		video.addTo(values)
		items := make(AnalyticsMeasurements, len(values))
		for name, count := range values {
			meta, _ := LegacyAnalyticsMetricMetadata(AnalyticsMetricSubjectContent, name, "tiktok")
			items[name] = AnalyticsMeasurement{Value: count, AnalyticsMetricMetadata: meta}
		}
		result[video.ID] = items
	}
	return result, nil
}
