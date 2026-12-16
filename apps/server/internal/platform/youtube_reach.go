package platform

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	youtubeReportingHost = "youtubereporting.googleapis.com"
	youtubeJobsURL       = "https://" + youtubeReportingHost + "/v1/jobs"
	youtubeReachType     = "channel_reach_basic_a1"
	reachPageLimit       = 5
	reachRowLimit        = 50_000
)

var reachColumns = []string{"date", "channel_id", "video_id", "video_thumbnail_impressions", "video_thumbnail_impressions_ctr"}

type reachJob struct {
	ID   string `json:"id"`
	Type string `json:"reportTypeId"`
}

type reachReport struct {
	JobID    string    `json:"jobId"`
	Start    time.Time `json:"startTime"`
	Created  time.Time `json:"createTime"`
	Download string    `json:"downloadUrl"`
}

type reachPage struct {
	Jobs    []reachJob    `json:"jobs"`
	Reports []reachReport `json:"reports"`
	Next    string        `json:"nextPageToken"`
}

// FetchYouTubeReach returns the latest daily thumbnail report. Provisioning
// is a separate, explicit choice, never an effect of a normal analytics read.
func FetchYouTubeReach(ctx context.Context, adapter AnalyticsAdapter, token string, input AccountAnalyticsRequest, create bool) (AccountBreakdowns, error) {
	y, ok := adapter.(*YouTubeAdapter)
	if !ok || y == nil {
		return nil, NewAnalyticsError(AnalyticsStatusUnsupported, "youtube_required")
	}
	scopes := strings.Join(input.GrantedScopes, " ")
	support := y.AnalyticsSupportForAccount(AnalyticsAccountContext{AccountID: input.AccountID, GrantedScopes: scopes})
	if token == "" || !validYouTubeReportChannel(input.AccountID) || len(MissingAnalyticsScopes(scopes, support.AccountRequiredScopes)) != 0 {
		return nil, NewAnalyticsError(AnalyticsStatusPermissionRequired, "missing_account_or_grant")
	}
	table := BreakdownTable{Name: youtubeReachType, Period: "youtube_calendar_days", Columns: append([]string(nil), reachColumns...), Rows: [][]any{}}
	jobID, err := findReachJob(ctx, token)
	if err != nil {
		return nil, err
	}
	if jobID == "" {
		table.Unavailable = "no_reach_job"
		if create {
			if err := createReachJob(ctx, token, input.AccountID); err != nil {
				return nil, err
			}
			table.Unavailable = "reach_job_created"
		}
		return AccountBreakdowns{table}, nil
	}
	report, err := latestReachReport(ctx, token, jobID)
	if err != nil {
		return nil, err
	}
	if report.Download == "" {
		table.Unavailable = "no_reach_report"
		return AccountBreakdowns{table}, nil
	}
	body, err := reachRequest(ctx, token, report.Download, "", true)
	if err != nil {
		return nil, err
	}
	table.Start = report.Start.UTC().Format(time.DateOnly)
	table.End = table.Start
	table.Rows, err = parseReachRows(body, input.AccountID, table.Start)
	if err != nil {
		return nil, err
	}
	if len(table.Rows) == 0 {
		table.Unavailable = "no_data"
	}
	return AccountBreakdowns{table}, nil
}

func findReachJob(ctx context.Context, token string) (string, error) {
	var jobID string
	err := reachPages(ctx, token, youtubeJobsURL, func(page reachPage) error {
		if len(page.Reports) != 0 {
			return NewAnalyticsError(AnalyticsStatusFailed, "invalid_reach_jobs")
		}
		for _, job := range page.Jobs {
			if job.Type == "" {
				return NewAnalyticsError(AnalyticsStatusFailed, "invalid_reach_job")
			}
			if job.Type != youtubeReachType {
				continue
			}
			if !youtubeReportID.MatchString(job.ID) || (jobID != "" && jobID != job.ID) {
				return NewAnalyticsError(AnalyticsStatusFailed, "ambiguous_reach_job")
			}
			jobID = job.ID
		}
		return nil
	})
	return jobID, err
}

func latestReachReport(ctx context.Context, token, jobID string) (reachReport, error) {
	var newest reachReport
	err := reachPages(ctx, token, youtubeJobsURL+"/"+jobID+"/reports", func(page reachPage) error {
		for _, report := range page.Reports {
			if report.Start.IsZero() || report.Download == "" || (report.JobID != "" && report.JobID != jobID) {
				return NewAnalyticsError(AnalyticsStatusFailed, "invalid_reach_report")
			}
			if report.Start.After(newest.Start) || (report.Start.Equal(newest.Start) && report.Created.After(newest.Created)) {
				newest = report
			}
		}
		return nil
	})
	return newest, err
}

// A valid empty response may be {}. Never turn an unexpected payload into
// permission to create a job, even if the server returned HTTP 200.
func decodeReachPage(body []byte, jobs bool) (reachPage, error) {
	var raw map[string]json.RawMessage
	var page reachPage
	invalid := NewAnalyticsError(AnalyticsStatusFailed, "invalid_reach_page")
	if json.Unmarshal(body, &raw) != nil || raw == nil || raw["error"] != nil {
		return page, invalid
	}
	list := "reports"
	if jobs {
		list = "jobs"
	}
	if data, ok := raw[list]; ok && !bytes.HasPrefix(bytes.TrimSpace(data), []byte("[")) {
		return page, invalid
	}
	if json.Unmarshal(body, &page) != nil || len(page.Jobs)+len(page.Reports) > 100 {
		return page, invalid
	}
	if len(raw) > 0 && raw[list] == nil && page.Next == "" {
		return page, invalid
	}
	return page, nil
}

func reachPages(ctx context.Context, token, endpoint string, visit func(reachPage) error) error {
	query := url.Values{"pageSize": {"100"}}
	if endpoint == youtubeJobsURL {
		query.Set("includeSystemManaged", "true")
	}
	seen := map[string]bool{}
	for range reachPageLimit {
		body, err := reachRequest(ctx, token, endpoint+"?"+query.Encode(), "", false)
		if err != nil {
			return err
		}
		page, err := decodeReachPage(body, endpoint == youtubeJobsURL)
		if err != nil {
			return err
		}
		if err := visit(page); err != nil || page.Next == "" {
			return err
		}
		if seen[page.Next] || len(page.Next) > 2048 {
			break
		}
		seen[page.Next] = true
		query.Set("pageToken", page.Next)
	}
	return NewAnalyticsError(AnalyticsStatusFailed, "incomplete_reach_listing")
}

// Reporting jobs have no channel selector. A grant that resolves to more
// than one channel cannot prove which channel a new job would belong to.
func createReachJob(ctx context.Context, token, channel string) error {
	body, err := reachRequest(ctx, token, youtubeAPIBaseURL+"/channels?mine=true&part=id&maxResults=2", "", false)
	if err != nil {
		return err
	}
	var mine struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
		Next string `json:"nextPageToken"`
	}
	if json.Unmarshal(body, &mine) != nil || len(mine.Items) != 1 || mine.Next != "" || mine.Items[0].ID != channel {
		return NewAnalyticsError(AnalyticsStatusPermissionRequired, "channel_mismatch")
	}
	body, err = reachRequest(ctx, token, youtubeJobsURL, `{"name":"OpenPost thumbnail reach","reportTypeId":"`+youtubeReachType+`"}`, false)
	if err != nil {
		return err
	}
	var job reachJob
	if json.Unmarshal(body, &job) != nil || job.Type != youtubeReachType || !youtubeReportID.MatchString(job.ID) {
		return NewAnalyticsError(AnalyticsStatusFailed, "reach_creation_unconfirmed")
	}
	return nil
}

func validReachDownload(endpoint string) bool {
	u, err := url.Parse(endpoint)
	return err == nil && len(endpoint) <= 4096 && u.Scheme == "https" && u.Host == youtubeReportingHost && u.User == nil && u.Fragment == ""
}

func reachRequest(ctx context.Context, token, endpoint, payload string, download bool) ([]byte, error) {
	if download && !validReachDownload(endpoint) {
		return nil, NewAnalyticsError(AnalyticsStatusFailed, "invalid_reach_download")
	}
	client := *httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	method := http.MethodGet
	headers := bearerHeaders(token)
	if payload != "" {
		method = http.MethodPost
		headers[headerContentType] = contentTypeJSON
	}
	response, err := doYouTubeRequestWithClient(ctx, &client, method, endpoint, strings.NewReader(payload), headers)
	if err != nil {
		return nil, sanitizeTransportError(err)
	}
	if response.statusCode < 200 || response.statusCode >= 300 {
		return nil, youtubeAnalyticsError(response)
	}
	body := response.body
	if !download && len(body) > 1<<20 {
		return nil, NewAnalyticsError(AnalyticsStatusFailed, "reach_metadata_too_large")
	}
	if download && bytes.HasPrefix(body, []byte{0x1f, 0x8b}) {
		r, err := gzip.NewReader(bytes.NewReader(body))
		if err != nil {
			return nil, NewAnalyticsError(AnalyticsStatusFailed, "invalid_reach_gzip")
		}
		defer r.Close()
		body, err = io.ReadAll(io.LimitReader(r, maxProviderResponseBytes+1))
		if err != nil || len(body) > maxProviderResponseBytes {
			return nil, NewAnalyticsError(AnalyticsStatusFailed, "invalid_reach_gzip")
		}
	}
	return body, nil
}

func parseReachRows(body []byte, channel, day string) ([][]any, error) {
	invalid := NewAnalyticsError(AnalyticsStatusFailed, "invalid_reach_csv")
	// These five dimensions and metrics need only a short, single-line
	// record. Bound field allocation before handing the file to encoding/csv.
	for line := range bytes.Lines(body) {
		if len(line) > 4096 {
			return nil, invalid
		}
	}
	reader := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf"))))
	header, err := reader.Read()
	if err != nil || len(header) > 32 {
		return nil, invalid
	}
	index := map[string]int{}
	for i, key := range header {
		if _, exists := index[key]; exists {
			return nil, invalid
		}
		index[key] = i
	}
	for _, key := range reachColumns {
		if _, ok := index[key]; !ok {
			return nil, invalid
		}
	}
	rows := [][]any{}
	for {
		fields, err := reader.Read()
		if err == io.EOF {
			return rows, nil
		}
		if err != nil || len(rows) >= reachRowLimit {
			return nil, invalid
		}
		row, ok := reachRow(fields, index, channel, day)
		if !ok {
			return nil, invalid
		}
		rows = append(rows, row)
	}
}

func reachRow(fields []string, index map[string]int, channel, day string) ([]any, bool) {
	date, video := fields[index["date"]], fields[index["video_id"]]
	if fields[index["channel_id"]] != channel || !youtubeReportID.MatchString(video) || (date != day && date != strings.ReplaceAll(day, "-", "")) {
		return nil, false
	}
	row := []any{day, channel, video, nil, nil}
	if raw := fields[index["video_thumbnail_impressions"]]; raw != "" {
		amount, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || amount < 0 {
			return nil, false
		}
		row[3] = amount
	}
	if raw := fields[index["video_thumbnail_impressions_ctr"]]; raw != "" {
		var rate json.Number
		if json.Unmarshal([]byte(raw), &rate) != nil {
			return nil, false
		}
		value, err := rate.Float64()
		if err != nil || value < 0 || value > 100 {
			return nil, false
		}
		row[4] = rate
	}
	return row, true
}
