package platform

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const testYouTubeMoneyScope = "https://www.googleapis.com/auth/yt-analytics-monetary.readonly"

func youtubeReportingAdapter(t *testing.T, enabled bool) *YouTubeAdapter {
	t.Helper()
	adapters, _, err := BuildAdapterRegistry([]AppConfig{{
		Provider: "youtube", ClientID: "client", ClientSecret: "fixture",
		RedirectURI: "https://app.example/api/v1/accounts/youtube/callback",
	}}, RegistryOptions{YouTubeMonetaryAnalytics: enabled})
	require.NoError(t, err)
	adapter, ok := adapters["youtube"].(*YouTubeAdapter)
	require.True(t, ok)
	return adapter
}

func TestYouTubeMonetaryConsentOptIn(t *testing.T) {
	normal := []string{
		"https://www.googleapis.com/auth/youtube.upload",
		"https://www.googleapis.com/auth/youtube.force-ssl",
		"https://www.googleapis.com/auth/yt-analytics.readonly",
	}
	for _, enabled := range []bool{false, true} {
		adapter := youtubeReportingAdapter(t, enabled)
		authURL, _ := adapter.GenerateAuthURL("state")
		u, err := url.Parse(authURL)
		require.NoError(t, err)
		want := normal
		if enabled {
			want = append(want, testYouTubeMoneyScope)
		}
		require.Equal(t, want, strings.Fields(u.Query().Get("scope")))
		support := adapter.AnalyticsSupportForAccount(AnalyticsAccountContext{GrantedScopes: strings.Join(normal, " ")})
		require.Equal(t, normal[2:], support.AccountRequiredScopes)
		require.Equal(t, normal[2:], support.ContentRequiredScopes)
	}
	monetary := youtubeReportingAdapter(t, true).AnalyticsSupportForAccount(AnalyticsAccountContext{GrantedScopes: testYouTubeMoneyScope})
	require.Equal(t, []string{testYouTubeMoneyScope}, monetary.AccountRequiredScopes)
	require.Equal(t, []string{testYouTubeMoneyScope}, monetary.ContentRequiredScopes)
}

func TestYouTubeMonetaryVideoReport(t *testing.T) {
	adapter := youtubeReportingAdapter(t, true)
	start := time.Date(2026, 7, 1, 5, 6, 0, 0, time.UTC)
	end := start.AddDate(0, 0, 3)
	old := httpClient
	t.Cleanup(func() { httpClient = old })
	requests := 0
	httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		require.Equal(t, "Bearer fixture", req.Header.Get("Authorization"))
		query := req.URL.Query()
		require.Equal(t, http.MethodGet, req.Method)
		if requests == 1 {
			require.Equal(t, "/youtube/v3/videos", req.URL.Path)
			require.Equal(t, "video-1,video-2", query.Get("id"))
			require.Contains(t, query.Get("part"), "snippet")
			require.Contains(t, query.Get("fields"), "channelId")
			return jsonResponse(req, `{"items":[{"id":"video-1","snippet":{"channelId":"UC-selected"},"statistics":{"viewCount":"101"}}]}`), nil
		}
		require.Equal(t, "youtubeanalytics.googleapis.com", req.URL.Hostname())
		require.Equal(t, "/v2/reports", req.URL.Path)
		require.Equal(t, "video==video-1,video-2", query.Get("filters"))
		require.Equal(t, "channel==UC-selected", query.Get("ids"))
		require.Equal(t, "2026-06-30", query.Get("startDate"))
		require.Equal(t, "2026-07-03", query.Get("endDate"))
		if requests == 2 {
			require.False(t, query.Has("currency"))
			require.NotContains(t, query.Get("metrics"), "Revenue")
			return jsonResponse(req, `{"columnHeaders":[{"name":"views"},{"name":"estimatedMinutesWatched"},
				{"name":"averageViewDuration"},{"name":"averageViewPercentage"}],"rows":[[83,2.5,1.125,72.54]]}`), nil
		}
		require.Equal(t, "USD", query.Get("currency"))
		require.ElementsMatch(t, []string{
			"estimatedRevenue", "estimatedAdRevenue", "estimatedRedPartnerRevenue", "grossRevenue",
			"monetizedPlaybacks", "adImpressions", "cpm", "playbackBasedCpm",
		}, strings.Split(query.Get("metrics"), ","))
		return jsonResponse(req, `{"columnHeaders":[
			{"name":"adImpressions"},{"name":"grossRevenue"},{"name":"estimatedRevenue"},{"name":"estimatedAdRevenue"},
			{"name":"estimatedRedPartnerRevenue"},{"name":"cpm"},{"name":"monetizedPlaybacks"},{"name":"playbackBasedCpm"},
			{"name":"views"}],"rows":[[210,"1.05",0.5050099,0.450001,0.055009,5,175,"6.000003",1]]}`), nil
	})}
	m, err := adapter.FetchContentAnalyticsMeasurements(t.Context(), "fixture", ContentAnalyticsRequest{
		AccountID: "UC-selected", PublishedAt: start,
		ExternalIDs: []string{"video-1", "video-1", "video-2"}, GrantedScopes: []string{youtubeAnalyticsReadScope, testYouTubeMoneyScope},
		ReportingPeriodStart: start.AddDate(0, 0, -3), ReportingPeriodEnd: end,
	})
	require.NoError(t, err)
	require.Equal(t, 3, requests)
	values, metadata, err := m.ValuesAndMetadata("")
	require.NoError(t, err)
	require.Equal(t, AnalyticsValues{
		"views": 101, "report_views": 83, "ad_impressions": 210, "monetized_playbacks": 175,
		"estimated_watch_time": 150000, "average_view_duration": 1125, "average_view_percentage": 7254,
		"estimated_revenue_usd_micros": 505010, "estimated_ad_revenue_usd_micros": 450001,
		"estimated_premium_revenue_usd_micros": 55009, "gross_ad_revenue_usd_micros": 1050000,
		"cpm_usd_micros": 5000000, "playback_based_cpm_usd_micros": 6000003,
	}, values)
	for key, meta := range metadata {
		if key == "views" {
			require.Equal(t, AnalyticsMetricAggregationLifetimeTotal, meta.Aggregation)
			continue
		}
		require.Equal(t, "youtube_analytics_api", meta.Source)
		require.Equal(t, time.Date(2026, 6, 30, 7, 0, 0, 0, time.UTC), *meta.PeriodStart)
		require.Equal(t, &end, meta.PeriodEnd)
		switch {
		case strings.HasSuffix(key, "_usd_micros"):
			require.Equal(t, AnalyticsMetricUnitUSDMicros, meta.Unit)
		case key == "estimated_watch_time" || key == "average_view_duration":
			require.Equal(t, AnalyticsMetricUnitMilliseconds, meta.Unit)
		case key == "average_view_percentage":
			require.Equal(t, AnalyticsMetricUnitBasisPoints, meta.Unit)
		default:
			require.Equal(t, AnalyticsMetricUnitCount, meta.Unit)
		}
		if strings.HasSuffix(key, "cpm_usd_micros") || strings.HasPrefix(key, "average_view_") {
			require.Equal(t, AnalyticsMetricAggregationReportingPeriodAverage, meta.Aggregation)
		} else {
			require.Equal(t, AnalyticsMetricAggregationReportingPeriodTotal, meta.Aggregation)
		}
	}
}

func TestYouTubeMonetaryAccountReportIsOptional(t *testing.T) {
	for _, tc := range []struct {
		name             string
		enabled, granted bool
		status           int
		body             string
		wantZero         bool
	}{
		{name: "disabled even with a grant", granted: true},
		{name: "old grant", enabled: true},
		{name: "channel not in partner program", enabled: true, granted: true, status: 403, body: `{"error":{"message":"private detail"}}`},
		{name: "monetary permission denied", enabled: true, granted: true, status: 403, body: `{"error":{"errors":[{"reason":"insufficientPermissions"}]}}`},
		{name: "monetary report unsupported", enabled: true, granted: true, status: 400, body: `{"error":{"errors":[{"reason":"unsupportedQuery"}]}}`},
		{name: "malformed response", enabled: true, granted: true, status: 200, body: `{`},
		{name: "empty result", enabled: true, granted: true, status: 200, body: `{"rows":[]}`},
		{name: "missing value", enabled: true, granted: true, status: 200, body: `{"columnHeaders":[{"name":"estimatedRevenue"}],"rows":[[null]]}`},
		{name: "invalid amount", enabled: true, granted: true, status: 200, body: `{"columnHeaders":[{"name":"estimatedRevenue"}],"rows":[[1e30]]}`},
		{name: "measured zero", enabled: true, granted: true, status: 200, body: `{"columnHeaders":[{"name":"estimatedRevenue"}],"rows":[[0]]}`, wantZero: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter := youtubeReportingAdapter(t, tc.enabled)
			old := httpClient
			t.Cleanup(func() { httpClient = old })
			requests := 0
			httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				if requests == 1 {
					require.Equal(t, "/youtube/v3/channels", req.URL.Path)
					require.Equal(t, "channel", req.URL.Query().Get("id"))
					return jsonResponse(req, `{"items":[{"id":"channel","statistics":{"subscriberCount":"10"}}]}`), nil
				}
				require.Equal(t, "/v2/reports", req.URL.Path)
				require.False(t, req.URL.Query().Has("filters"))
				require.Equal(t, "channel==channel", req.URL.Query().Get("ids"))
				require.Equal(t, "2026-02-08", req.URL.Query().Get("startDate"))
				require.Equal(t, "2026-03-09", req.URL.Query().Get("endDate"))
				if requests == 2 {
					require.False(t, req.URL.Query().Has("currency"))
					require.NotContains(t, req.URL.Query().Get("metrics"), "Revenue")
					return jsonResponse(req, `{"columnHeaders":[{"name":"views"},{"name":"estimatedRevenue"}],"rows":[[50,2]]}`), nil
				}
				require.Equal(t, "USD", req.URL.Query().Get("currency"))
				return jsonResponseWithStatus(req, tc.status, tc.body), nil
			})}
			// 00:30 Pacific after the spring change is 23:30 the prior
			// day in winter, so subtracting 720 hours locally loses a date.
			end := time.Date(2026, 3, 10, 7, 30, 0, 0, time.UTC)
			input := AccountAnalyticsRequest{AccountID: "channel", GrantedScopes: []string{youtubeAnalyticsReadScope},
				ReportingPeriodStart: end.AddDate(0, 0, -30), ReportingPeriodEnd: end}
			expectedCalls := 2
			if tc.granted {
				input.GrantedScopes = append(input.GrantedScopes, testYouTubeMoneyScope)
				if tc.enabled {
					expectedCalls++
				}
			}
			m, err := adapter.FetchAccountAnalyticsMeasurements(t.Context(), "fixture", input)
			require.NoError(t, err)
			require.Equal(t, expectedCalls, requests)
			require.Equal(t, int64(10), m[MetricFollowers].Value)
			require.Equal(t, int64(50), m[MetricReportViews].Value)
			require.Equal(t, time.Date(2026, 2, 8, 8, 0, 0, 0, time.UTC), *m[MetricReportViews].PeriodStart)
			require.Equal(t, time.Date(2026, 3, 10, 7, 0, 0, 0, time.UTC), *m[MetricReportViews].PeriodEnd)
			value, present := m[MetricEstimatedRevenue]
			require.Equal(t, tc.wantZero, present)
			if present {
				require.Zero(t, value.Value)
			}
		})
	}
}

func TestYouTubeAnalyticsStopsAtRateLimit(t *testing.T) {
	for _, tc := range []struct {
		name   string
		failAt int
		status int
		body   string
	}{
		{"channel statistics", 1, 429, `{"error":{"message":"private detail"}}`},
		{"activity report", 2, 429, `{}`},
		{"monetary report", 3, 429, `{"error":{"message":"private detail"}}`},
		{"account quota", 1, 403, `{"error":{"errors":[{"reason":"quotaExceeded"}]}}`},
		{"user rate limit", 2, 403, `{"error":{"errors":[{"reason":"userRateLimitExceeded"}]}}`},
		{"monetary quota", 3, 403, `{"error":{"errors":[{"reason":"dailyLimitExceeded"}]}}`},
		{"monetary typed quota", 3, 403, `{"error":{"details":[{"reason":"RATE_LIMIT_EXCEEDED"}]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := httpClient
			t.Cleanup(func() { httpClient = old })
			requests := 0
			httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				requests++
				require.LessOrEqual(t, requests, tc.failAt)
				if requests == 1 {
					require.Equal(t, "/youtube/v3/channels", req.URL.Path)
				} else {
					require.Equal(t, "/v2/reports", req.URL.Path)
					require.Equal(t, requests == 3, req.URL.Query().Has("currency"))
				}
				if requests == tc.failAt {
					response := jsonResponseWithStatus(req, tc.status, tc.body)
					response.Header.Set("Retry-After", "2719")
					return response, nil
				}
				if requests == 1 {
					return jsonResponse(req, `{"items":[{"id":"channel","statistics":{"subscriberCount":"28"}}]}`), nil
				}
				return jsonResponse(req, `{"columnHeaders":[{"name":"views"}],"rows":[[37]]}`), nil
			})}
			got, err := youtubeReportingAdapter(t, true).FetchAccountAnalyticsMeasurements(t.Context(), "fixture", AccountAnalyticsRequest{
				AccountID: "channel", GrantedScopes: []string{youtubeAnalyticsReadScope, testYouTubeMoneyScope},
				ReportingPeriodStart: time.Now().AddDate(0, 0, -30), ReportingPeriodEnd: time.Now(),
			})
			require.Equal(t, tc.failAt, requests)
			var limited *AnalyticsError
			require.ErrorAs(t, err, &limited)
			require.Equal(t, AnalyticsStatusRateLimited, limited.Status)
			require.Equal(t, 2719*time.Second, limited.RetryAfter)
			require.NotContains(t, err.Error(), "private detail")
			require.Nil(t, got, "partial data must not replace the previous successful snapshot")
		})
	}
}

func TestYouTubeVideoAnalyticsStopsBeforeNextBatch(t *testing.T) {
	old := httpClient
	t.Cleanup(func() { httpClient = old })
	requests := 0
	retryAt := time.Now().UTC().Add(time.Hour).Truncate(time.Second)
	httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		requests++
		require.Equal(t, "/youtube/v3/videos", req.URL.Path)
		require.Len(t, strings.Split(req.URL.Query().Get("id"), ","), 50)
		response := jsonResponseWithStatus(req, http.StatusForbidden, `{"error":{"errors":[{"reason":"rateLimitExceeded"}]}}`)
		response.Header.Set("Retry-After", retryAt.Format(http.TimeFormat))
		return response, nil
	})}
	ids := make([]string, 51)
	for i := range ids {
		ids[i] = "video-" + strconv.Itoa(i)
	}
	now := time.Now()
	got, err := youtubeReportingAdapter(t, true).FetchContentAnalyticsMeasurements(t.Context(), "fixture", ContentAnalyticsRequest{
		AccountID: "UC-selected", ExternalIDs: ids, GrantedScopes: []string{youtubeAnalyticsReadScope, testYouTubeMoneyScope},
		ReportingPeriodStart: now.Add(-time.Hour), ReportingPeriodEnd: now,
	})
	require.Equal(t, 1, requests)
	var limited *AnalyticsError
	require.ErrorAs(t, err, &limited)
	require.Equal(t, AnalyticsStatusRateLimited, limited.Status)
	require.WithinDuration(t, retryAt, now.Add(limited.RetryAfter), time.Second)
	require.Nil(t, got)
}

func TestYouTubeAnalyticsRejectsUnselectedChannel(t *testing.T) {
	for _, tc := range []struct {
		name, channel, body string
		video               bool
		wantCalls           int
	}{
		{"missing selected channel", "", "", false, 0},
		{"ambiguous channel", "MINE", "", true, 0},
		{"multiple channels", "channel-A,channel-B", "", false, 0},
		{"different channel", "UC-selected", `{"items":[{"id":"UC-other","statistics":{"viewCount":"9001"}}]}`, false, 1},
		{"video on different channel", "UC-selected", `{"items":[{"id":"v","snippet":{"channelId":"UC-other"},"statistics":{"viewCount":"9001"}}]}`, true, 1},
		{"video without owner", "UC-selected", `{"items":[{"id":"v","statistics":{"viewCount":"9001"}}]}`, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := httpClient
			t.Cleanup(func() { httpClient = old })
			calls := 0
			httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				calls++
				require.LessOrEqual(t, calls, tc.wantCalls)
				return jsonResponse(req, tc.body), nil
			})}
			y := youtubeReportingAdapter(t, true)
			last := time.Now()
			first := last.AddDate(0, 0, -30)
			var got AnalyticsMeasurements
			var err error
			if tc.video {
				got, err = y.FetchContentAnalyticsMeasurements(t.Context(), "fixture", ContentAnalyticsRequest{
					AccountID: tc.channel, ExternalIDs: []string{"v"}, ReportingPeriodStart: first, ReportingPeriodEnd: last,
				})
			} else {
				got, err = y.FetchAccountAnalyticsMeasurements(t.Context(), "fixture", AccountAnalyticsRequest{
					AccountID: tc.channel, ReportingPeriodStart: first, ReportingPeriodEnd: last,
				})
			}
			require.Equal(t, tc.wantCalls, calls)
			require.Error(t, err)
			require.Nil(t, got)
		})
	}
}

func TestYouTubeReportingDaysAcrossPacificFallBack(t *testing.T) {
	// 23:30 PST on November 2. The previous complete day lasted 25 hours.
	end := time.Date(2026, 11, 3, 7, 30, 0, 0, time.UTC)
	first, last, err := youtubeReportingDays(end.AddDate(0, 0, -30), end, false)
	require.NoError(t, err)
	require.Equal(t, "2026-10-03", first.Format(time.DateOnly))
	require.Equal(t, "2026-11-01", last.Format(time.DateOnly))
	require.Equal(t, 721*time.Hour, last.AddDate(0, 0, 1).Sub(first))

	// A same-day video keeps its publication date even across a UTC midnight.
	first, last, err = youtubeReportingDays(end.Add(-9*time.Hour), end, true)
	require.NoError(t, err)
	require.Equal(t, "2026-11-02", first.Format(time.DateOnly))
	require.Equal(t, first, last)
}
