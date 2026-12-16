package platform

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func stubMetaAnalytics(t *testing.T, respond func(*http.Request) (int, string)) {
	t.Helper()
	previous := httpClient
	t.Cleanup(func() { httpClient = previous })
	httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "Bearer fixture", r.Header.Get("Authorization"))
		require.False(t, r.URL.Query().Has("access_token"))
		status, body := respond(r)
		return jsonResponseWithStatus(r, status, body), nil
	})}
}

func TestInstagramAnalyticsStoryUsesStoryMetricsUntilExpiry(t *testing.T) {
	t.Setenv("META_GRAPH_API_VERSION", "v25.0")
	requests := 0
	stubMetaAnalytics(t, func(r *http.Request) (int, string) {
		requests++
		require.Equal(t, "/v25.0/story-id/insights", r.URL.Path)
		metrics := strings.Split(r.URL.Query().Get("metric"), ",")
		require.Contains(t, metrics, "replies")
		require.Contains(t, metrics, "link_clicks")
		require.NotContains(t, metrics, "saved")
		require.NotContains(t, metrics, "comments")
		return 200, `{"data":[{"name":"replies","values":[{"value":2}]},{"name":"link_clicks","values":[{"value":0}]},{"name":"views","values":[{"value":9}]}]}`
	})
	adapter := NewInstagramAdapter("", "", "")
	now := time.Date(2026, 6, 22, 10, 0, 0, 0, time.UTC)
	input := ContentAnalyticsRequest{ExternalIDs: []string{"story-id"}, OutputProfile: "instagram.story", PublishedAt: now.Add(-time.Hour), ReportingPeriodEnd: now}
	values, err := adapter.FetchContentAnalytics(t.Context(), "fixture", input)
	require.NoError(t, err)
	require.Equal(t, AnalyticsValues{MetricComments: 2, MetricClicks: 0, MetricViews: 9}, values)
	input.PublishedAt = now.Add(-24 * time.Hour)
	_, err = adapter.FetchContentAnalytics(t.Context(), "fixture", input)
	var ae *AnalyticsError
	require.ErrorAs(t, err, &ae)
	require.Equal(t, AnalyticsStatusUnsupported, ae.Status)
	require.Equal(t, "instagram_story_expired", ae.Code)
	require.Equal(t, 1, requests)
}

func TestInstagramAnalyticsRecoveryByReadStage(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		wantStatus int
		wantCode   string
	}{
		{"unavailable", 400, `{"error":{"code":100,"error_subcode":33}}`, 404, "meta:nonexistent:100:33"},
		{"unavailable embedded", 200, `{"error":{"code":100,"error_subcode":33}}`, 404, "meta:nonexistent:100:33"},
		{"invalid token", 400, `{"error":{"code":190}}`, 401, "meta:token_expired:190"},
		{"limited", 400, `{"error":{"code":4}}`, 429, "meta:rate_limit:4"},
		{"permission", 400, `{"error":{"code":200}}`, 403, "meta:permission:200"},
		{"outage", 503, `{"error":{"code":2}}`, 503, "meta:transient:2"},
	} {
		for _, stage := range []string{"media", "insights"} {
			t.Run(stage+"/"+tc.name, func(t *testing.T) {
				requests := 0
				stubMetaAnalytics(t, func(r *http.Request) (int, string) {
					requests++
					if stage == "insights" && !strings.HasSuffix(r.URL.Path, "/insights") {
						return 200, `{"like_count":4}`
					}
					return tc.status, tc.body
				})
				input := ContentAnalyticsRequest{ExternalIDs: []string{"media-id"}}
				_, err := NewInstagramAdapter("", "", "").FetchContentAnalytics(t.Context(), "fixture", input)
				var failure *HTTPError
				require.ErrorAs(t, err, &failure)
				require.Equal(t, tc.wantStatus, failure.StatusCode)
				require.Equal(t, tc.wantCode, failure.Code)
				want := 1
				if stage == "insights" {
					want++
				}
				require.Equal(t, want, requests)
			})
		}
	}
}

func TestInstagramAnalyticsFailureMessagesKeepTheRecoveryAction(t *testing.T) {
	adapter := NewInstagramAdapter("", "", "")
	require.Empty(t, adapter.AnalyticsFailureMessage(AnalyticsStatusRateLimited, "100"))
	require.Empty(t, adapter.AnalyticsFailureMessage(AnalyticsStatusPermissionRequired, "meta:100"))
	require.Contains(t, adapter.AnalyticsFailureMessage(AnalyticsStatusPermissionRequired, "meta:permission:10"), "few viewers")
	require.Contains(t, adapter.AnalyticsFailureMessage(AnalyticsStatusNotFound, metaUnavailableTargetCode), "visible to this account")
}

func TestInstagramAnalyticsKeepsBaseFieldsWhenInsightsRejectMetrics(t *testing.T) {
	requests := 0
	stubMetaAnalytics(t, func(r *http.Request) (int, string) {
		requests++
		if strings.HasSuffix(r.URL.Path, "/insights") {
			return 400, `{"error":{"code":100}}`
		}
		return 200, `{"like_count":0,"comments_count":4}`
	})
	values, err := NewInstagramAdapter("", "", "").FetchContentAnalytics(t.Context(), "fixture", ContentAnalyticsRequest{ExternalIDs: []string{"one"}})
	require.NoError(t, err)
	require.Equal(t, AnalyticsValues{MetricLikes: 0, MetricComments: 4}, values)
	require.Greater(t, requests, 1)
	require.LessOrEqual(t, requests, 6)
}

func TestInstagramAnalyticsImportedFormatsUseExistingMediaRead(t *testing.T) {
	for _, tc := range []struct {
		name    string
		adapter *InstagramAdapter
		product string
	}{
		{"reel", NewInstagramAdapter("", "", ""), "REELS"},
		{"story", NewInstagramAdapter("", "", ""), "STORY"},
		{"direct", NewInstagramLoginAdapter("", "", ""), ""},
		{"unified", NewInstagramUnifiedLoginAdapter("", "", ""), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			stubMetaAnalytics(t, func(r *http.Request) (int, string) {
				requests++
				if requests == 1 {
					require.Equal(t, tc.product != "", strings.Contains(r.URL.Query().Get("fields"), "media_product_type"))
					return 200, `{"media_product_type":"` + tc.product + `","comments_count":7}`
				}
				metrics := r.URL.Query().Get("metric")
				require.Equal(t, tc.product == "REELS", strings.Contains(metrics, "ig_reels_avg_watch_time"))
				require.Equal(t, tc.product == "STORY", strings.Contains(metrics, "replies"))
				require.Equal(t, tc.product != "STORY", strings.Contains(metrics, "saved"))
				return 200, `{"data":[{"name":"views","values":[{"value":1}]}]}`
			})
			got, err := tc.adapter.FetchContentAnalytics(t.Context(), "fixture", ContentAnalyticsRequest{ExternalIDs: []string{"import"}})
			require.NoError(t, err)
			_, hasComments := got[MetricComments]
			require.Equal(t, tc.product != "STORY", hasComments)
			require.Equal(t, 2, requests)
		})
	}
}

func TestInstagramAnalyticsRetainsSiblingMetricAfterRejection(t *testing.T) {
	calls := 0
	stubMetaAnalytics(t, func(r *http.Request) (int, string) {
		calls++
		metrics := r.URL.Query().Get("metric")
		switch {
		case metrics == "":
			return 200, `{"like_count":0}`
		case strings.Contains(metrics, "saved"):
			return 400, `{"error":{"code":100}}`
		case metrics == "shares":
			return 200, `{"data":[{"name":"shares","values":[{"value":2}]}]}`
		default:
			// Ignore unexpected keys in a group, including metrics from earlier reads.
			return 200, `{"data":[{"name":"views","values":[{"value":10}]},{"name":"likes","values":[{"value":5}]}]}`
		}
	})
	values, err := NewInstagramAdapter("", "", "").FetchContentAnalytics(t.Context(), "fixture", ContentAnalyticsRequest{ExternalIDs: []string{"id"}})
	require.NoError(t, err)
	require.Equal(t, AnalyticsValues{MetricLikes: 0, MetricViews: 10, MetricShares: 2}, values)
	require.LessOrEqual(t, calls, 8)
}

func TestMetaAnalyticsStopsAtRateLimitAndRetainsRetryAfter(t *testing.T) {
	for _, tc := range []struct {
		name        string
		adapter     SemanticAnalyticsAdapter
		account     bool
		beforeLimit []string
	}{
		{"instagram base", NewInstagramAdapter("", "", ""), false, nil},
		{"instagram account", NewInstagramAdapter("", "", ""), true, []string{`{"followers_count":10}`}},
		{"instagram fallback", NewInstagramAdapter("", "", ""), false, []string{`{"like_count":5}`, `{"error":{"code":100}}`, `{"data":[]}`}},
		{"threads account", NewThreadsAdapter("", "", ""), true, []string{`{"data":[{"name":"followers_count","total_value":{"value":10}}]}`}},
		{"threads post", NewThreadsAdapter("", "", ""), false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := httpClient
			t.Cleanup(func() { httpClient = previous })
			requests := 0
			httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				requests++
				if requests <= len(tc.beforeLimit) {
					return jsonResponse(r, tc.beforeLimit[requests-1]), nil
				}
				// A conflicting object code must never turn a 429 into a missing post.
				response := jsonResponseWithStatus(r, 429, `{"error":{"code":100,"error_subcode":33}}`)
				response.Header.Set("Retry-After", "97")
				return response, nil
			})}
			var err error
			if tc.account {
				_, err = tc.adapter.FetchAccountAnalyticsMeasurements(t.Context(), "fixture", AccountAnalyticsRequest{
					AccountID: "user", GrantedScopes: []string{"instagram_manage_insights", "threads_manage_insights"},
					ReportingPeriodStart: time.Unix(1780272000, 0), ReportingPeriodEnd: time.Unix(1780704000, 0),
				})
			} else {
				_, err = tc.adapter.FetchContentAnalyticsMeasurements(t.Context(), "fixture", ContentAnalyticsRequest{ExternalIDs: []string{"one", "two"}})
			}
			var failure *HTTPError
			require.ErrorAs(t, err, &failure)
			require.Equal(t, 429, failure.StatusCode)
			require.Equal(t, 97*time.Second, failure.RetryAfter)
			require.Equal(t, len(tc.beforeLimit)+1, requests)
		})
	}
}

func TestMetaAccountReportsSkipUnauthorizedAndMissingValues(t *testing.T) {
	requests := 0
	stubMetaAnalytics(t, func(r *http.Request) (int, string) {
		requests++
		switch {
		case r.URL.Host == "graph.instagram.com":
			require.False(t, strings.HasSuffix(r.URL.Path, "/insights"))
			return 200, `{"followers_count":0}`
		case r.URL.Query().Get("metric") == "followers_count":
			return 200, `{"data":[]}`
		default:
			return 200, `{"data":[{"name":"views","values":[{"value":1},{"value":null}]},{"name":"clicks","link_total_values":[]},{"name":"quotes","total_value":{"value":1.5}},{"name":"likes","total_value":{"value":"0"}},{"name":"reposts","total_value":{"value":{"nested":2}}},{"name":"replies","period":"lifetime","total_value":{"value":5}}]}`
		}
	})
	req := AccountAnalyticsRequest{AccountID: "user", GrantedScopes: []string{"instagram_manage_insights", "threads_manage_insights"}, ReportingPeriodStart: time.Unix(1780272000, 0), ReportingPeriodEnd: time.Unix(1780704000, 0)}
	profile, err := NewInstagramLoginAdapter("", "", "").FetchAccountAnalyticsMeasurements(t.Context(), "fixture", req)
	require.NoError(t, err)
	require.Contains(t, profile, MetricFollowers)
	require.Len(t, profile, 1)
	report, err := NewThreadsAdapter("", "", "").FetchAccountAnalyticsMeasurements(t.Context(), "fixture", req)
	require.NoError(t, err)
	require.Contains(t, report, "report_likes")
	require.Len(t, report, 1)
	require.Equal(t, 3, requests)
}

func TestMetaAnalyticsReelsPreserveUnits(t *testing.T) {
	requests := 0
	stubMetaAnalytics(t, func(r *http.Request) (int, string) {
		requests++
		if !strings.HasSuffix(r.URL.Path, "/insights") {
			return 200, `{"comments_count":1}`
		}
		require.Contains(t, r.URL.Query().Get("metric"), "ig_reels_avg_watch_time")
		require.Contains(t, r.URL.Query().Get("metric"), "ig_reels_video_view_total_time")
		require.Contains(t, r.URL.Query().Get("metric"), "reels_skip_rate")
		return 200, `{"data":[{"name":"ig_reels_avg_watch_time","values":[{"value":9525}]},{"name":"ig_reels_video_view_total_time","values":[{"value":261000}]},{"name":"reels_skip_rate","values":[{"value":17.35}]},{"name":"views","values":[{"value":0}]}]}`
	})
	adapter, ok := any(NewInstagramAdapter("", "", "")).(SemanticAnalyticsAdapter)
	require.True(t, ok)
	got, err := adapter.FetchContentAnalyticsMeasurements(t.Context(), "fixture", ContentAnalyticsRequest{OutputProfile: "instagram.reel", ExternalIDs: []string{"one"}})
	require.NoError(t, err)
	values, metadata, err := got.ValuesAndMetadata("instagram")
	require.NoError(t, err)
	require.Equal(t, AnalyticsValues{MetricEstimatedWatchTime: 261000, MetricAverageViewDuration: 9525, "skip_rate": 1735, MetricComments: 1, MetricViews: 0}, values)
	require.Equal(t, AnalyticsMetricUnitMilliseconds, metadata[MetricAverageViewDuration].Unit)
	require.Equal(t, AnalyticsMetricAggregationCurrentSnapshot, metadata[MetricAverageViewDuration].Aggregation)
	require.Equal(t, AnalyticsMetricUnitMilliseconds, metadata[MetricEstimatedWatchTime].Unit)
	require.Equal(t, AnalyticsMetricAggregationLifetimeTotal, metadata[MetricEstimatedWatchTime].Aggregation)
	require.Equal(t, AnalyticsMetricUnitBasisPoints, metadata["skip_rate"].Unit)
	require.Equal(t, 2, requests)
}

func TestInstagramAnalyticsMultipleReelsSkipAveragesAndRates(t *testing.T) {
	stubMetaAnalytics(t, func(r *http.Request) (int, string) {
		if !strings.HasSuffix(r.URL.Path, "/insights") {
			return 200, `{"like_count":1}`
		}
		metrics := r.URL.Query().Get("metric")
		require.NotContains(t, metrics, "reels_skip_rate")
		require.NotContains(t, metrics, "ig_reels_avg_watch_time")
		return 200, `{"data":[{"name":"ig_reels_video_view_total_time","values":[{"value":3500}]},{"name":"reels_skip_rate","values":[{"value":98}]}]}`
	})
	values, err := NewInstagramAdapter("", "", "").FetchContentAnalytics(t.Context(), "fixture", ContentAnalyticsRequest{
		Profile: "short_video", ExternalIDs: []string{"one", "one", "two"},
	})
	require.NoError(t, err)
	require.Equal(t, AnalyticsValues{MetricLikes: 2, MetricEstimatedWatchTime: 7000}, values)
}

func TestMetaAccountReportsHaveSeparatePeriods(t *testing.T) {
	start, end := time.Unix(1780272000, 0).UTC(), time.Unix(1780704000, 0).UTC()
	for _, tc := range []struct {
		name                    string
		adapter                 AnalyticsAdapter
		scope, baseBody, report string
		want                    AnalyticsValues
	}{
		{"instagram", NewInstagramAdapter("", "", ""), "instagram_manage_insights", `{"followers_count":14,"follows_count":3}`, `{"data":[{"name":"views","total_value":{"value":150}},{"name":"reach","total_value":{"value":85}},{"name":"likes","total_value":{"value":0}},{"name":"shares","total_value":{"value":null}},{"name":"replies","period":"day","total_value":{"value":3}},{"name":"reposts","total_value":{"value":7}}]}`, AnalyticsValues{"followers": 14, "following": 3, "report_views": 150, "report_reach": 85, "report_likes": 0, "report_story_replies": 3, "report_reposts": 7}},
		{"threads", NewThreadsAdapter("", "", ""), "threads_manage_insights", `{"data":[{"name":"followers_count","total_value":{"value":19}}]}`, `{"data":[{"name":"views","period":"day","values":[{"value":11},{"value":30}]},{"name":"replies","total_value":{"value":3}},{"name":"clicks","link_total_values":[{"value":2},{"value":3}]}]}`, AnalyticsValues{"followers": 19, "report_profile_views": 41, "report_replies": 3, "report_clicks": 5}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requests := 0
			stubMetaAnalytics(t, func(r *http.Request) (int, string) {
				requests++
				q := r.URL.Query()
				if requests == 1 {
					require.Empty(t, q.Get("since"))
					require.Empty(t, q.Get("until"))
					if tc.name == "instagram" {
						require.Contains(t, q.Get("fields"), "follows_count")
					} else {
						require.Equal(t, "followers_count", q.Get("metric"))
					}
					return 200, tc.baseBody
				}
				require.Equal(t, "1780272000", q.Get("since"))
				require.Equal(t, "1780704000", q.Get("until"))
				require.NotContains(t, q.Get("metric"), "followers_count")
				require.Contains(t, q.Get("metric"), "views")
				if tc.name == "instagram" {
					require.Equal(t, "day", q.Get("period"))
					require.Equal(t, "total_value", q.Get("metric_type"))
				}
				return 200, tc.report
			})
			adapter, ok := tc.adapter.(SemanticAnalyticsAdapter)
			require.True(t, ok)
			got, err := adapter.FetchAccountAnalyticsMeasurements(t.Context(), "fixture", AccountAnalyticsRequest{AccountID: "user", ReportingPeriodStart: start, ReportingPeriodEnd: end, GrantedScopes: []string{tc.scope}})
			require.NoError(t, err)
			values, metadata, err := got.ValuesAndMetadata(tc.name)
			require.NoError(t, err)
			require.Equal(t, tc.want, values)
			for name, meta := range metadata {
				if strings.HasPrefix(name, "report_") {
					require.Equal(t, AnalyticsMetricAggregationReportingPeriodTotal, meta.Aggregation)
					require.Equal(t, &start, meta.PeriodStart)
					require.Equal(t, &end, meta.PeriodEnd)
				} else {
					require.Equal(t, AnalyticsMetricAggregationCurrentSnapshot, meta.Aggregation)
					require.Nil(t, meta.PeriodStart)
				}
			}
			require.Equal(t, 2, requests)
		})
	}
}
