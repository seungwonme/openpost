package platform

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	testReachJob    = `{"id":"J1","reportTypeId":"channel_reach_basic_a1"}`
	testReachJobs   = `{"jobs":[` + testReachJob + `]}`
	testReachHeader = "date,channel_id,video_id,video_thumbnail_impressions,video_thumbnail_impressions_ctr\n"
)

func runReach(t *testing.T, create bool, calls int, respond func(int, *http.Request) *http.Response) (AccountBreakdowns, error) {
	t.Helper()
	old := httpClient
	t.Cleanup(func() { httpClient = old })
	count := 0
	httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		count++
		require.LessOrEqual(t, count, calls)
		require.Equal(t, "Bearer test-token", req.Header.Get("Authorization"))
		require.NotContains(t, req.URL.String(), "test-token")
		require.Equal(t, "https", req.URL.Scheme)
		return respond(count, req), nil
	})}
	result, err := FetchYouTubeReach(t.Context(), &YouTubeAdapter{}, "test-token", AccountAnalyticsRequest{
		AccountID: "UC1", GrantedScopes: []string{"https://www.googleapis.com/auth/yt-analytics.readonly"},
	}, create)
	require.Equal(t, calls, count)
	if err != nil {
		require.NotContains(t, err.Error(), "test-token")
	}
	return result, err
}

func TestYouTubeReachLatestDailyReport(t *testing.T) {
	tables, err := runReach(t, true, 5, func(call int, r *http.Request) *http.Response {
		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "youtubereporting.googleapis.com", r.URL.Host)
		switch call {
		case 1:
			require.Equal(t, "/v1/jobs", r.URL.Path)
			require.Equal(t, "true", r.URL.Query().Get("includeSystemManaged"))
			return jsonResponse(r, `{"jobs":[{"id":"J0","reportTypeId":"other"}],"nextPageToken":"more jobs"}`)
		case 2:
			require.Equal(t, "more jobs", r.URL.Query().Get("pageToken"))
			return jsonResponse(r, testReachJobs)
		case 3:
			require.Equal(t, "/v1/jobs/J1/reports", r.URL.Path)
			return jsonResponse(r, `{"reports":[
				{"jobId":"J1","startTime":"2026-09-21T07:00:00Z","createTime":"2026-09-22T10:00:00Z","downloadUrl":"https://youtubereporting.googleapis.com/v1/media/original"},
				{"jobId":"J1","startTime":"2026-09-20T07:00:00Z","createTime":"2026-09-25T01:00:00Z","downloadUrl":"https://youtubereporting.googleapis.com/v1/media/older-day"}
			],"nextPageToken":"more reports"}`)
		case 4:
			require.Equal(t, "more reports", r.URL.Query().Get("pageToken"))
			return jsonResponse(r, `{"reports":[{"jobId":"J1","startTime":"2026-09-21T07:00:00Z","createTime":"2026-09-22T12:00:00Z","downloadUrl":"https://youtubereporting.googleapis.com/v1/media/revised"}]}`)
		default:
			require.Equal(t, "/v1/media/revised", r.URL.Path)
			var raw bytes.Buffer
			w := gzip.NewWriter(&raw)
			_, err := io.WriteString(w, "\ufeffvideo_thumbnail_impressions_ctr,channel_id,video_id,date,video_thumbnail_impressions\r\n0.0370,UC1,vid-A,20260921,130\r\n,UC1,vid-B,2026-09-21,0\r\n0,UC1,vid-C,20260921,\r\n")
			require.NoError(t, err)
			require.NoError(t, w.Close())
			return jsonResponse(r, raw.String())
		}
	})
	require.NoError(t, err)
	require.Equal(t, AccountBreakdowns{{
		Name: "channel_reach_basic_a1", Period: "youtube_calendar_days", Start: "2026-09-21", End: "2026-09-21",
		Columns: []string{"date", "channel_id", "video_id", "video_thumbnail_impressions", "video_thumbnail_impressions_ctr"},
		Rows: [][]any{
			{"2026-09-21", "UC1", "vid-A", int64(130), json.Number("0.0370")},
			{"2026-09-21", "UC1", "vid-B", int64(0), nil},
			{"2026-09-21", "UC1", "vid-C", nil, json.Number("0")},
		},
	}}, tables)
}

func TestYouTubeReachProvisioning(t *testing.T) {
	for _, tc := range []struct {
		name, jobPage, mine, want string
		create                    bool
		calls                     int
	}{
		{"read only", "{}", "", "no_reach_job", false, 1},
		{"existing job pending", testReachJobs, "", "no_reach_report", true, 2},
		{"explicit creation", "{}", `{"items":[{"id":"UC1"}]}`, "reach_job_created", true, 3},
		{"wrong channel", "{}", `{"items":[{"id":"UC2"}]}`, "", true, 2},
		{"multiple channels", "{}", `{"items":[{"id":"UC1"},{"id":"UC2"}]}`, "", true, 2},
		{"incomplete channel list", "{}", `{"items":[{"id":"UC1"}],"nextPageToken":"p"}`, "", true, 2},
		{"invalid jobs", `{"error":{"message":"test-token"}}`, "", "", true, 1},
		{"null jobs", `{"jobs":null}`, "", "", true, 1},
		{"unexpected list", `{"reports":[]}`, "", "", true, 1},
		{"unresolved jobs", `{"nextPageToken":"recurring"}`, "", "", true, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tables, err := runReach(t, tc.create, tc.calls, func(call int, r *http.Request) *http.Response {
				if call == 1 || r.URL.Path == "/v1/jobs" && r.Method == "GET" {
					return jsonResponse(r, tc.jobPage)
				}
				if r.URL.Path == "/v1/jobs/J1/reports" {
					return jsonResponse(r, "{}")
				}
				if call == 2 {
					require.Equal(t, "www.googleapis.com", r.URL.Host)
					require.Equal(t, "/youtube/v3/channels", r.URL.Path)
					require.Equal(t, "true", r.URL.Query().Get("mine"))
					return jsonResponse(r, tc.mine)
				}
				require.Equal(t, http.MethodPost, r.Method)
				require.Equal(t, "https://youtubereporting.googleapis.com/v1/jobs", r.URL.String())
				var job reachJob
				require.NoError(t, json.NewDecoder(r.Body).Decode(&job))
				require.Equal(t, "channel_reach_basic_a1", job.Type)
				return jsonResponse(r, testReachJob)
			})
			if tc.want == "" {
				require.Error(t, err)
				require.Nil(t, tables)
				return
			}
			require.NoError(t, err)
			require.Len(t, tables, 1)
			require.Equal(t, tc.want, tables[0].Unavailable)
		})
	}
}

func TestYouTubeReachRefusesRedirectAndRateLimit(t *testing.T) {
	for _, status := range []int{302, 403, 429} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			_, err := runReach(t, true, 1, func(_ int, r *http.Request) *http.Response {
				resp := jsonResponseWithStatus(r, status, `{"error":{"errors":[{"reason":"quotaExceeded"}],"message":"test-token"}}`)
				resp.Header.Set("Location", "https://youtubereporting.googleapis.com/another")
				resp.Header.Set("Retry-After", "3900")
				return resp
			})
			var fail *AnalyticsError
			require.ErrorAs(t, err, &fail)
			if status != 302 {
				require.Equal(t, AnalyticsStatusRateLimited, fail.Status)
				require.Equal(t, 3900*time.Second, fail.RetryAfter)
			}
		})
	}
}

func TestYouTubeReachRejectsUntrustedOrMismatchedData(t *testing.T) {
	for _, bad := range []string{"http://youtubereporting.googleapis.com/v1/media/1", "https://youtubereporting.googleapis.com.invalid/test-token", "https://user@youtubereporting.googleapis.com/download", "https://youtubereporting.googleapis.com:8443/v1/media/1"} {
		tables, err := runReach(t, false, 2, func(call int, r *http.Request) *http.Response {
			if call == 1 {
				return jsonResponse(r, testReachJobs)
			}
			return jsonResponse(r, fmt.Sprintf(`{"reports":[{"startTime":"2026-09-21T07:00:00Z","downloadUrl":%q}]}`, bad))
		})
		require.Error(t, err)
		require.Nil(t, tables)
	}
	first := "20260921,UC1,vid-A,4,0.25\n"
	for _, row := range []string{"20260921,UC2,vid-B,1,1", "20260920,UC1,vid-A,4,1", "20260921,UC1,vid-C,-4,0", "20260921,UC1,vid-X,4,NaN", "20260921,UC1,vid-Z,1"} {
		rows, err := parseReachRows([]byte(testReachHeader+first+row), "UC1", "2026-09-21")
		require.Error(t, err)
		require.Nil(t, rows)
	}
	_, err := parseReachRows([]byte(strings.Replace(testReachHeader, "channel_id", "video_id", 1)), "UC1", "2026-09-21")
	require.Error(t, err)
}

func TestYouTubeReachRequiresScope(t *testing.T) {
	old := httpClient
	t.Cleanup(func() { httpClient = old })
	httpClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unauthorized read")
		return nil, nil
	})}
	for _, input := range []AccountAnalyticsRequest{
		{AccountID: "UC1", GrantedScopes: []string{"https://www.googleapis.com/auth/youtube.upload"}},
		{AccountID: "MINE", GrantedScopes: []string{youtubeAnalyticsReadScope}},
	} {
		_, err := FetchYouTubeReach(t.Context(), &YouTubeAdapter{}, "fixture", input, true)
		require.Error(t, err)
	}
}

func TestYouTubeReachRejectsOversizedCSV(t *testing.T) {
	for _, body := range []string{
		testReachHeader + strings.Repeat(",", 4097),
		testReachHeader + strings.Repeat("20260921,UC1,v,1,0\n", reachRowLimit+1),
	} {
		rows, err := parseReachRows([]byte(body), "UC1", "2026-09-21")
		require.Error(t, err)
		require.Nil(t, rows)
	}
}

func TestYouTubeReachCreationResponseMustBeConfirmed(t *testing.T) {
	tables, err := runReach(t, true, 3, func(call int, r *http.Request) *http.Response {
		switch call {
		case 1:
			return jsonResponse(r, `{"jobs":[]}`)
		case 2:
			return jsonResponse(r, `{"items":[{"id":"UC1"}]}`)
		default:
			require.Equal(t, http.MethodPost, r.Method)
			return jsonResponse(r, `{}`)
		}
	})
	require.ErrorContains(t, err, "reach_creation_unconfirmed")
	require.Nil(t, tables)
}
