package platform

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func breakdownFixture(t *testing.T, serve func(*http.Request) (int, string)) {
	t.Helper()
	orig := httpClient
	t.Cleanup(func() { httpClient = orig })
	httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "Bearer fixture", r.Header.Get("Authorization"))
		require.False(t, r.URL.Query().Has("access_token"))
		status, body := serve(r)
		return jsonResponseWithStatus(r, status, body), nil
	})}
}

func breakdownRequest(scope string) AccountAnalyticsRequest {
	end := time.Date(2026, 5, 11, 4, 0, 0, 0, time.UTC)
	return AccountAnalyticsRequest{AccountID: "example", GrantedScopes: []string{scope}, ReportingPeriodStart: end.AddDate(0, 0, -30), ReportingPeriodEnd: end}
}

func TestAccountBreakdownsFailClosed(t *testing.T) {
	breakdownFixture(t, func(*http.Request) (int, string) { t.Fatal("unexpected request"); return 0, "" })
	for _, adapter := range []AnalyticsAdapter{&YouTubeAdapter{}, &InstagramAdapter{}, &TikTokAdapter{}} {
		result, err := FetchAccountBreakdowns(t.Context(), adapter, "fixture", breakdownRequest("unrelated"))
		require.Error(t, err)
		require.Empty(t, result)
	}
	in := breakdownRequest(youtubeAnalyticsReadScope)
	in.ReportingPeriodStart = in.ReportingPeriodEnd
	_, err := FetchAccountBreakdowns(t.Context(), &YouTubeAdapter{}, "fixture", in)
	require.ErrorContains(t, err, "invalid_reporting_period")
}

func TestYouTubeBreakdownColumnsPreserveMissingZeroAndFraction(t *testing.T) {
	b := []byte(`{"columnHeaders":[{"name":"viewerPercentage"},{"name":"gender"},{"name":"ageGroup"}],"rows":[[0,"female","age18-24"],[null,"male","age25-34"],[3.125,"female","age35-44"]]}`)
	table, err := decodeYouTubeBreakdown(b, "ageGroup,gender", "viewerPercentage")
	require.NoError(t, err)
	require.Equal(t, [][]any{{"age18-24", "female", json.Number("0")}, {"age25-34", "male", nil}, {"age35-44", "female", json.Number("3.125")}}, table.Rows)
	for _, invalid := range []string{`{}`, `{"columnHeaders":[{"name":"country"},{"name":"views"}],"rows":[["US"]]}`, `{"columnHeaders":[{"name":"country"},{"name":"views"}],"rows":[["US","private payload"]]}`} {
		_, err = decodeYouTubeBreakdown([]byte(invalid), "country", "views")
		require.ErrorContains(t, err, "invalid_youtube_breakdown")
		require.NotContains(t, err.Error(), "private payload")
	}
}

func TestYouTubeBreakdownsUsePacificDatesAndStopOnDenial(t *testing.T) {
	var calls int
	breakdownFixture(t, func(r *http.Request) (int, string) {
		calls++
		q := r.URL.Query()
		require.Equal(t, "https://youtubeanalytics.googleapis.com/v2/reports", r.URL.Scheme+"://"+r.URL.Host+r.URL.Path)
		require.Equal(t, "channel==example", q.Get("ids"))
		require.Equal(t, "2026-04-10", q.Get("startDate"))
		require.Equal(t, "2026-05-09", q.Get("endDate"))
		if calls == 2 {
			require.Equal(t, "insightTrafficSourceType", q.Get("dimensions"))
			require.Equal(t, "views,engagedViews,estimatedMinutesWatched", q.Get("metrics"))
			return 403, `{"error":{"errors":[{"reason":"forbidden"}]}}`
		}
		require.Equal(t, "day", q.Get("dimensions"))
		require.Equal(t, "views,engagedViews,estimatedMinutesWatched,likes,comments,shares,subscribersGained,subscribersLost", q.Get("metrics"))
		return 200, `{"columnHeaders":[{"name":"day"},{"name":"views"},{"name":"engagedViews"},{"name":"estimatedMinutesWatched"},{"name":"likes"},{"name":"comments"},{"name":"shares"},{"name":"subscribersGained"},{"name":"subscribersLost"}],"rows":[]}`
	})
	result, err := FetchAccountBreakdowns(t.Context(), &YouTubeAdapter{}, "fixture", breakdownRequest(youtubeAnalyticsReadScope))
	var fail *AnalyticsError
	require.ErrorAs(t, err, &fail)
	require.Equal(t, AnalyticsStatusPermissionRequired, fail.Status)
	require.Len(t, result, 1)
	require.Empty(t, result[0].Rows)
	require.Equal(t, 2, calls)
}

func TestInstagramBreakdownsUseGrantedScopeAndSeparateTimeframes(t *testing.T) {
	t.Setenv("META_GRAPH_API_VERSION", "v25.0")
	const endpoint = "https://graph.facebook.com/v25.0/example/insights?"
	steps := []struct {
		query  string
		status int
		body   string
	}{
		{"breakdown=follow_type&metric=reach&metric_type=total_value&period=day&since=1775880000&until=1778472000", 200, `{"data":[{"name":"reach","total_value":{"breakdowns":[{"dimension_keys":["follow_type"],"results":[{"dimension_values":["FOLLOWER"],"value":0},{"dimension_values":["UNKNOWN"],"value":null}]}]}}]}`},
		{"breakdown=follow_type&metric=follows_and_unfollows&metric_type=total_value&period=day&since=1775880000&until=1778472000", 200, `{"data":[{"name":"follows_and_unfollows","total_value":{"breakdowns":[{"dimension_keys":["follow_type"],"results":[{"dimension_values":["FOLLOW"],"value":2}]}]}}]}`},
		{"breakdown=contact_button_type&metric=profile_links_taps&metric_type=total_value&period=day&since=1775880000&until=1778472000", 400, `{"error":{"code":100}}`},
		{"breakdown=age&metric=follower_demographics&metric_type=total_value&period=lifetime&timeframe=this_month", 200, `{"data":[]}`},
		{"breakdown=gender&metric=follower_demographics&metric_type=total_value&period=lifetime&timeframe=this_month", 200, `{"data":[]}`},
		{"breakdown=country&metric=follower_demographics&metric_type=total_value&period=lifetime&timeframe=this_month", 200, `{"data":[{"name":"follower_demographics","total_value":{"breakdowns":[{"dimension_keys":["country"],"results":[{"dimension_values":["KR"],"value":32}]}]}}]}`},
		{"breakdown=city&metric=follower_demographics&metric_type=total_value&period=lifetime&timeframe=this_month", 200, `{"data":[]}`},
	}
	calls := 0
	breakdownFixture(t, func(r *http.Request) (int, string) {
		require.Less(t, calls, len(steps))
		step := steps[calls]
		calls++
		require.Equal(t, endpoint+step.query, r.URL.String())
		return step.status, step.body
	})
	tables, err := FetchAccountBreakdowns(t.Context(), NewInstagramAdapter("", "", ""), "fixture", breakdownRequest("instagram_manage_insights"))
	require.NoError(t, err)
	require.Len(t, tables, 7)
	require.Equal(t, 7, calls)
	require.Equal(t, [][]any{{"FOLLOWER", int64(0)}}, tables[0].Rows)
	require.Equal(t, [][]any{{"FOLLOW", int64(2)}}, tables[1].Rows)
	require.Equal(t, "2026-04-11T04:00:00Z", tables[1].Start)
	require.Equal(t, "2026-05-11T04:00:00Z", tables[1].End)
	require.Equal(t, "unsupported_breakdown", tables[2].Unavailable)
	require.Equal(t, "no_data", tables[3].Unavailable)
	require.Empty(t, tables[3].Start)
	require.Equal(t, "this_month", tables[5].Period)
	require.Equal(t, [][]any{{"KR", int64(32)}}, tables[5].Rows)
}

func TestInstagramBreakdownsStopOnGraphFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		retry      time.Duration
		wantStatus int
	}{
		{"app limit", 400, `{"error":{"code":4}}`, 0, 429},
		{"user limit", 400, `{"error":{"code":17}}`, 0, 429},
		{"expired", 400, `{"error":{"code":190}}`, 0, 401},
		{"permission", 400, `{"error":{"code":200}}`, 0, 403},
		{"embedded", 200, `{"error":{"code":4}}`, 0, 429},
		{"object", 400, `{"error":{"code":100,"error_subcode":33}}`, 0, 400},
		{"retry", 400, `{"error":{"code":100}}`, 47 * time.Second, 400},
		{"limited", 429, `{"error":{"code":100}}`, 47 * time.Second, 429},
		{"redirect", 302, "", 0, 302},
		{"outage", 503, `{"error":{"code":2}}`, 0, 503},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := httpClient
			t.Cleanup(func() { httpClient = previous })
			calls := 0
			httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				require.Equal(t, "graph.instagram.com", r.URL.Host)
				require.Equal(t, "Bearer fixture", r.Header.Get("Authorization"))
				require.False(t, r.URL.Query().Has("access_token"))
				if calls == 1 {
					return jsonResponse(r, `{"data":[]}`), nil
				}
				response := jsonResponseWithStatus(r, tc.status, tc.body)
				if tc.retry > 0 {
					response.Header.Set("Retry-After", fmt.Sprint(int(tc.retry.Seconds())))
				}
				if tc.status == 302 {
					response.Header.Set("Location", "https://example.com/redirect")
				}
				return response, nil
			})}
			tables, err := FetchAccountBreakdowns(t.Context(), NewInstagramLoginAdapter("", "", ""), "fixture", breakdownRequest("instagram_business_manage_insights"))
			var failure *HTTPError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, tc.wantStatus, failure.StatusCode)
			require.Equal(t, tc.retry, failure.RetryAfter)
			require.Len(t, tables, 1)
			require.Equal(t, 2, calls)
		})
	}
}

func TestYouTubeMonetaryOnlyBreakdownsAndRetention(t *testing.T) {
	calls := 0
	breakdownFixture(t, func(r *http.Request) (int, string) {
		calls++
		q := r.URL.Query()
		require.Equal(t, "https://youtubeanalytics.googleapis.com/v2/reports", r.URL.Scheme+"://"+r.URL.Host+r.URL.Path)
		require.Equal(t, "channel==example", q.Get("ids"))
		if calls == 1 {
			require.Equal(t, "day", q.Get("dimensions"))
			return 429, `{"error":{"code":429}}`
		}
		require.Equal(t, "video==abc-123", q.Get("filters"))
		require.Equal(t, "2026-04-10", q.Get("startDate"))
		require.Equal(t, "2026-05-10", q.Get("endDate"))
		require.Equal(t, "elapsedVideoTimeRatio", q.Get("dimensions"))
		require.Equal(t, "audienceWatchRatio,relativeRetentionPerformance,startedWatching,stoppedWatching,totalSegmentImpressions", q.Get("metrics"))
		return 200, `{"columnHeaders":[{"name":"elapsedVideoTimeRatio"},{"name":"audienceWatchRatio"},{"name":"relativeRetentionPerformance"},{"name":"startedWatching"},{"name":"stoppedWatching"},{"name":"totalSegmentImpressions"}],"rows":[[0.01,1.2,null,5,0,16]]}`
	})
	a := &YouTubeAdapter{monetaryAnalytics: true}
	in := breakdownRequest(youtubeMonetaryReadScope)
	_, err := FetchAccountBreakdowns(t.Context(), a, "fixture", in)
	var failure *AnalyticsError
	require.ErrorAs(t, err, &failure)
	require.Equal(t, AnalyticsStatusRateLimited, failure.Status)
	video := ContentAnalyticsRequest{AccountID: in.AccountID, PublishedAt: in.ReportingPeriodStart, ReportingPeriodEnd: in.ReportingPeriodEnd, GrantedScopes: in.GrantedScopes, ExternalIDs: []string{"abc-123"}}
	result, err := FetchVideoRetention(t.Context(), a, "fixture", video)
	require.NoError(t, err)
	require.Len(t, result, 1)
	require.Equal(t, [][]any{{json.Number("0.01"), json.Number("1.2"), nil, json.Number("5"), json.Number("0"), json.Number("16")}}, result[0].Rows)
	_, err = FetchVideoRetention(t.Context(), &YouTubeAdapter{}, "fixture", video)
	require.ErrorContains(t, err, "missing_scope")
	video.ExternalIDs = []string{"abc-123,other"}
	_, err = FetchVideoRetention(t.Context(), a, "fixture", video)
	require.Error(t, err)
	require.Equal(t, 2, calls)
}
