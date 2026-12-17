package platform

import (
	"io"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func batchYouTubeRequest() ContentAnalyticsRequest {
	return ContentAnalyticsRequest{
		AccountID: "selected-channel", ExternalIDs: []string{"a", "b", "c"},
		GrantedScopes: []string{
			"https://www.googleapis.com/auth/youtube.force-ssl",
			"https://www.googleapis.com/auth/yt-analytics.readonly",
			"https://www.googleapis.com/auth/yt-analytics-monetary.readonly",
		},
	}
}

func batchTikTokRequest() ContentAnalyticsRequest {
	return ContentAnalyticsRequest{
		AccountID: "owner", ExternalIDs: []string{"7100000000000000001", "7100000000000000002", "7100000000000000003"},
		GrantedScopes: []string{"video.list"},
	}
}

func TestVideoBatchOneRequestPerOwnerKeepsSeparateLifetimeCounts(t *testing.T) {
	original := httpClient
	t.Cleanup(func() { httpClient = original })
	calls := 0
	httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, "Bearer fixture", req.Header.Get("Authorization"))
		switch req.URL.Host {
		case "www.googleapis.com":
			require.Equal(t, http.MethodGet, req.Method)
			require.Equal(t, "/youtube/v3/videos", req.URL.Path)
			q := req.URL.Query()
			require.Equal(t, "snippet,statistics", q.Get("part"))
			require.Equal(t, "a,b,c", q.Get("id"))
			require.Equal(t, "items(id,snippet(channelId),statistics(viewCount,likeCount,commentCount))", q.Get("fields"))
			return jsonResponse(req, `{"items":[
				{"id":"c","snippet":{"channelId":"selected-channel"},"statistics":{"viewCount":"14","commentCount":"0"}},
				{"id":"a","snippet":{"channelId":"selected-channel"},"statistics":{"viewCount":"0","likeCount":"2","commentCount":null}}]}`), nil
		case "open.tiktokapis.com":
			require.Equal(t, http.MethodPost, req.Method)
			require.Equal(t, "/v2/video/query/", req.URL.Path)
			require.Equal(t, "id,like_count,comment_count,share_count,view_count", req.URL.Query().Get("fields"))
			body, err := io.ReadAll(req.Body)
			require.NoError(t, err)
			require.JSONEq(t, `{"filters":{"video_ids":["7100000000000000001","7100000000000000002","7100000000000000003"]}}`, string(body))
			return jsonResponse(req, `{"error":{"code":"ok"},"data":{"videos":[
				{"id":"7100000000000000003","view_count":14,"comment_count":0,"share_count":1},
				{"id":"7100000000000000001","view_count":0,"like_count":2,"comment_count":null}]}}`), nil
		default:
			t.Fatalf("unexpected batch endpoint: %s", req.URL.Host)
			return nil, nil
		}
	})}
	for _, tc := range []struct {
		adapter BatchContentAnalyticsAdapter
		req     ContentAnalyticsRequest
		source  string
	}{
		{youtubeReportingAdapter(t, true), batchYouTubeRequest(), "youtube_data_api"},
		{NewTikTokAdapter("", "", ""), batchTikTokRequest(), "tiktok"},
	} {
		before := calls
		rows, err := tc.adapter.FetchContentAnalyticsBatch(t.Context(), "fixture", tc.req)
		require.NoError(t, err)
		require.Equal(t, before+1, calls)
		require.Len(t, rows, 2)
		require.NotContains(t, rows, tc.req.ExternalIDs[1])
		want := []AnalyticsValues{{"views": 0, "likes": 2}, nil, {"views": 14, "comments": 0}}
		if tc.source == "tiktok" {
			want[2]["shares"] = 1
		}
		for _, index := range []int{0, 2} {
			values, metadata, err := rows[tc.req.ExternalIDs[index]].ValuesAndMetadata("")
			require.NoError(t, err)
			require.Equal(t, want[index], values)
			require.Len(t, metadata, len(values))
			for key := range values {
				require.Equal(t, AnalyticsMetricMetadata{Source: tc.source, Unit: "count", Aggregation: "lifetime_total"}, metadata[key])
			}
		}
	}
}

func TestVideoBatchFailsClosedBeforeRequests(t *testing.T) {
	original := httpClient
	t.Cleanup(func() { httpClient = original })
	httpClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("invalid batch reached provider")
		return nil, nil
	})}
	check := func(adapter BatchContentAnalyticsAdapter, req ContentAnalyticsRequest) {
		t.Helper()
		rows, err := adapter.FetchContentAnalyticsBatch(t.Context(), "fixture", req)
		require.Error(t, err)
		require.Nil(t, rows)
	}
	y := youtubeReportingAdapter(t, true)
	tt := NewTikTokAdapter("", "", "")
	check(NewTikTokAdapterWithCapabilities("", "", "", TikTokMinimalScopeCapabilities()), batchTikTokRequest())
	video := batchYouTubeRequest()
	video.AccountID = "MINE"
	check(y, video)
	video = batchYouTubeRequest()
	video.GrantedScopes = video.GrantedScopes[1:]
	check(y, video)
	video = batchYouTubeRequest()
	video.GrantedScopes = video.GrantedScopes[:1]
	check(y, video)
	for _, tc := range []struct {
		adapter BatchContentAnalyticsAdapter
		req     ContentAnalyticsRequest
		limit   int
	}{{y, batchYouTubeRequest(), 50}, {tt, batchTikTokRequest(), 20}} {
		rows, err := tc.adapter.FetchContentAnalyticsBatch(t.Context(), " ", tc.req)
		require.Error(t, err)
		require.Nil(t, rows)
		req := tc.req
		req.AccountID = ""
		check(tc.adapter, req)
		req = tc.req
		req.GrantedScopes = nil
		check(tc.adapter, req)
		req = tc.req
		for _, ids := range [][]string{nil, {""}, {"1", "1"}, {"1,2"}} {
			req.ExternalIDs = ids
			check(tc.adapter, req)
		}
		req.ExternalIDs = nil
		for i := 0; i <= tc.limit; i++ {
			req.ExternalIDs = append(req.ExternalIDs, strconv.Itoa(i+1))
		}
		check(tc.adapter, req)
	}
}

func TestVideoBatchRejectsAmbiguousResponsesAndPreservesBackoff(t *testing.T) {
	yt, tt := youtubeReportingAdapter(t, false), NewTikTokAdapter("", "", "")
	yReq, tReq := batchYouTubeRequest(), batchTikTokRequest()
	for _, tc := range []struct {
		name    string
		adapter BatchContentAnalyticsAdapter
		req     ContentAnalyticsRequest
		status  int
		body    string
		want    AnalyticsStatus
	}{
		{"wrong channel", yt, yReq, 200, `{"items":[{"id":"a","snippet":{"channelId":"selected-channel"}},{"id":"c","snippet":{"channelId":"foreign"}}]}`, AnalyticsStatusPermissionRequired},
		{"wrong video", yt, yReq, 200, `{"items":[{"id":"z","snippet":{"channelId":"selected-channel"}}]}`, AnalyticsStatusPermissionRequired},
		{"repeated video", yt, yReq, 200, `{"items":[{"id":"a","snippet":{"channelId":"selected-channel"}},{"id":"a","snippet":{"channelId":"selected-channel"}}]}`, AnalyticsStatusFailed},
		{"missing items", yt, yReq, 200, `{}`, AnalyticsStatusFailed},
		{"foreign tiktok", tt, tReq, 200, `{"data":{"videos":[{"id":"7100000000000000001"},{"id":"999"}]}}`, AnalyticsStatusFailed},
		{"missing tiktok id", tt, tReq, 200, `{"data":{"videos":[{"view_count":55}]}}`, AnalyticsStatusFailed},
		{"repeated tiktok", tt, tReq, 200, `{"data":{"videos":[{"id":"7100000000000000001"},{"id":"7100000000000000001"}]}}`, AnalyticsStatusFailed},
		{"absent videos", tt, tReq, 200, `{"error":{"code":"ok"}}`, AnalyticsStatusFailed},
		{"denied", tt, tReq, 200, `{"error":{"code":"scope_not_authorized"}}`, AnalyticsStatusPermissionRequired},
		{"tiktok embedded quota", tt, tReq, 200, `{"error":{"code":"rate_limit_exceeded"}}`, AnalyticsStatusRateLimited},
		{"youtube quota", yt, yReq, 403, `{"error":{"errors":[{"reason":"quotaExceeded"}]}}`, AnalyticsStatusRateLimited},
		{"tiktok quota", tt, tReq, 429, `{"error":{"code":"rate_limit_exceeded"}}`, AnalyticsStatusRateLimited},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := httpClient
			t.Cleanup(func() { httpClient = original })
			calls := 0
			httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				response := jsonResponseWithStatus(req, tc.status, tc.body)
				response.Header.Set("Retry-After", "7200")
				return response, nil
			})}
			rows, err := tc.adapter.FetchContentAnalyticsBatch(t.Context(), "fixture", tc.req)
			require.Equal(t, 1, calls)
			require.Nil(t, rows)
			if tc.status == 429 {
				var httpErr *HTTPError
				require.ErrorAs(t, err, &httpErr)
				require.Equal(t, 429, httpErr.StatusCode)
				require.Equal(t, 2*time.Hour, httpErr.RetryAfter)
			} else {
				var failure *AnalyticsError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, tc.want, failure.Status)
				if tc.status == 403 {
					require.Equal(t, 2*time.Hour, failure.RetryAfter)
				}
			}
		})
	}
}

func TestVideoBatchAtProviderLimitsDistinguishesEmptyFromMissing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		adapter BatchContentAnalyticsAdapter
		req     ContentAnalyticsRequest
		limit   int
		body    string
	}{
		{"youtube", youtubeReportingAdapter(t, false), batchYouTubeRequest(), 50, `{"items":[{"id":"50","snippet":{"channelId":"selected-channel"},"statistics":{}}]}`},
		{"tiktok", NewTikTokAdapter("", "", ""), batchTikTokRequest(), 20, `{"error":{"code":"ok"},"data":{"videos":[{"id":"20","view_count":null}]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := httpClient
			t.Cleanup(func() { httpClient = original })
			calls := 0
			httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				return jsonResponse(req, tc.body), nil
			})}
			input := tc.req
			input.ExternalIDs = make([]string, tc.limit)
			for i := range input.ExternalIDs {
				input.ExternalIDs[i] = strconv.Itoa(i + 1)
			}
			rows, err := tc.adapter.FetchContentAnalyticsBatch(t.Context(), "fixture", input)
			require.NoError(t, err)
			require.Equal(t, 1, calls)
			require.Len(t, rows, 1)
			metrics, present := rows[strconv.Itoa(tc.limit)]
			require.True(t, present)
			require.Empty(t, metrics)
			require.NotContains(t, rows, "1")
		})
	}
}
