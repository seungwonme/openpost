package platform

import (
	"context"
	"net/url"
	"strings"
	"time"
)

// AccountBreakdowns keeps dimensions and observation windows separate from
// additive totals. Reports are returned to the requesting operator only.
type AccountBreakdowns []BreakdownTable

type BreakdownTable struct {
	Name        string   `json:"name"`
	Period      string   `json:"period"`
	Start       string   `json:"start,omitempty"`
	End         string   `json:"end,omitempty"`
	Columns     []string `json:"columns"`
	Rows        [][]any  `json:"rows"`
	Unavailable string   `json:"unavailable,omitempty"`
}

// FetchAccountBreakdowns reads only providers and scopes with a concrete
// dimension contract. Unsupported accounts never trigger a request.
func FetchAccountBreakdowns(ctx context.Context, adapter AnalyticsAdapter, accessToken string, input AccountAnalyticsRequest) (AccountBreakdowns, error) {
	start, end := input.ReportingPeriodStart.UTC(), input.ReportingPeriodEnd.UTC()
	if start.IsZero() || !start.Before(end) || end.Sub(start) > 31*24*time.Hour {
		return nil, NewAnalyticsError(AnalyticsStatusFailed, "invalid_reporting_period")
	}
	if strings.TrimSpace(input.AccountID) == "" || accessToken == "" {
		return nil, NewAnalyticsError(AnalyticsStatusPermissionRequired, "missing_account_or_grant")
	}
	granted := strings.Join(input.GrantedScopes, " ")
	var required []string
	switch a := adapter.(type) {
	case *YouTubeAdapter:
		if !validYouTubeReportChannel(input.AccountID) {
			return nil, NewAnalyticsError(AnalyticsStatusPermissionRequired, "missing_channel_id")
		}
		required = a.AnalyticsSupportForAccount(AnalyticsAccountContext{AccountID: input.AccountID, GrantedScopes: granted}).AccountRequiredScopes
	case *InstagramAdapter:
		required = a.AnalyticsSupport().ContentRequiredScopes
	default:
		return nil, NewAnalyticsError(AnalyticsStatusUnsupported, "account_breakdowns_unsupported")
	}
	if len(MissingAnalyticsScopes(granted, required)) > 0 {
		return nil, NewAnalyticsError(AnalyticsStatusPermissionRequired, "missing_scope")
	}
	if a, ok := adapter.(*InstagramAdapter); ok {
		return a.instagramBreakdowns(ctx, accessToken, url.PathEscape(input.AccountID), start, end)
	}
	return youtubeBreakdowns(ctx, accessToken, input.AccountID, start, end)
}
