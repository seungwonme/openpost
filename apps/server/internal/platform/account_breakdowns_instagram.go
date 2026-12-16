package platform

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

type instagramBreakdownResponse struct {
	Error json.RawMessage `json:"error"`
	Data  []struct {
		Name  string `json:"name"`
		Total struct {
			Breakdowns []struct {
				Keys    []string `json:"dimension_keys"`
				Results []struct {
					Labels []string `json:"dimension_values"`
					Count  *int64   `json:"value"`
				} `json:"results"`
			} `json:"breakdowns"`
		} `json:"total_value"`
	} `json:"data"`
}

func (i *InstagramAdapter) instagramBreakdowns(ctx context.Context, token, id string, start, end time.Time) (AccountBreakdowns, error) {
	results := AccountBreakdowns{}
	for _, spec := range []struct{ metric, dimension string }{
		{"reach", "follow_type"},
		{"follows_and_unfollows", "follow_type"},
		{"profile_links_taps", "contact_button_type"},
		{"follower_demographics", "age"},
		{"follower_demographics", "gender"},
		{"follower_demographics", "country"},
		{"follower_demographics", "city"},
	} {
		query := url.Values{"metric": {spec.metric}, "metric_type": {"total_value"}, "breakdown": {spec.dimension}}
		table := BreakdownTable{Name: spec.metric, Columns: []string{spec.dimension, "value"}, Rows: [][]any{}}
		if spec.metric == "follower_demographics" {
			query.Set("period", "lifetime")
			query.Set("timeframe", "this_month")
			table.Period = "this_month"
		} else {
			query.Set("period", "day")
			query.Set("since", strconv.FormatInt(start.Unix(), 10))
			query.Set("until", strconv.FormatInt(end.Unix(), 10))
			table.Period = "total_value"
			table.Start, table.End = start.Format(time.RFC3339), end.Format(time.RFC3339)
		}
		body, err := doMetaRequest(ctx, http.MethodGet, i.graphURL(id+"/insights")+"?"+query.Encode(), nil, bearerHeaders(token))
		if err == nil {
			err = fillInstagramBreakdown(body, &table)
		}
		if err != nil {
			if !isMetaInsightParameterError(err) {
				return results, normalizeMetaAnalyticsError(err)
			}
			table.Unavailable = "unsupported_breakdown"
		}
		results = append(results, table)
	}
	return results, nil
}

func fillInstagramBreakdown(body []byte, table *BreakdownTable) error {
	var report instagramBreakdownResponse
	invalid := NewAnalyticsError(AnalyticsStatusFailed, "invalid_instagram_breakdown")
	if json.Unmarshal(body, &report) != nil {
		return invalid
	}
	if err := metaGraphEmbeddedError(report.Error); err != nil {
		return err
	}
	if report.Data == nil {
		return invalid
	}
	for _, item := range report.Data {
		if item.Name != table.Name {
			return invalid
		}
		for _, group := range item.Total.Breakdowns {
			if len(group.Keys) != 1 || group.Keys[0] != table.Columns[0] {
				return invalid
			}
			for _, row := range group.Results {
				if len(row.Labels) != 1 {
					return invalid
				}
				if row.Count != nil {
					table.Rows = append(table.Rows, []any{row.Labels[0], *row.Count})
				}
			}
		}
	}
	if len(table.Rows) == 0 {
		table.Unavailable = "no_data"
	}
	return nil
}
