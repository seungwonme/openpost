package platform

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"
)

type AnalyticsStatus string

const (
	AnalyticsStatusOK                 AnalyticsStatus = "ok"
	AnalyticsStatusPending            AnalyticsStatus = "pending"
	AnalyticsStatusUnsupported        AnalyticsStatus = "unsupported"
	AnalyticsStatusPermissionRequired AnalyticsStatus = "permission_required"
	AnalyticsStatusRateLimited        AnalyticsStatus = "rate_limited"
	AnalyticsStatusNotFound           AnalyticsStatus = "not_found"
	AnalyticsStatusFailed             AnalyticsStatus = "failed"
)

const (
	MetricFollowers      = "followers"
	MetricFollowing      = "following"
	MetricMembers        = "members"
	MetricPosts          = "posts"
	MetricLikes          = "likes"
	MetricReactions      = "reactions"
	MetricComments       = "comments"
	MetricReposts        = "reposts"
	MetricQuotes         = "quotes"
	MetricShares         = "shares"
	MetricSaves          = "saves"
	MetricViews          = "views"
	MetricImpressions    = "impressions"
	MetricReach          = "reach"
	MetricClicks         = "clicks"
	MetricEngagements    = "engagements"
	MetricPinClicks      = "pin_clicks"
	MetricOutboundClicks = "outbound_clicks"
	MetricVideoViews     = "video_views"
	MetricClickRate      = "click_rate"

	MetricReportViews           = "report_views"
	MetricEstimatedWatchTime    = "estimated_watch_time"
	MetricAverageViewDuration   = "average_view_duration"
	MetricAverageViewPercentage = "average_view_percentage"
	MetricSubscribersGained     = "subscribers_gained"
	MetricSubscribersLost       = "subscribers_lost"
	MetricReportLikes           = "report_likes"
	MetricReportComments        = "report_comments"
	MetricReportShares          = "report_shares"

	MetricEstimatedRevenue        = "estimated_revenue_usd_micros"
	MetricEstimatedAdRevenue      = "estimated_ad_revenue_usd_micros"
	MetricEstimatedPremiumRevenue = "estimated_premium_revenue_usd_micros"
	MetricGrossAdRevenue          = "gross_ad_revenue_usd_micros"
	MetricPlaybackBasedCPM        = "playback_based_cpm_usd_micros"
	MetricCPM                     = "cpm_usd_micros"
	MetricMonetizedPlaybacks      = "monetized_playbacks"
	MetricAdImpressions           = "ad_impressions"
)

// AnalyticsValues is deliberately open-ended. Providers expose different
// counters, and a missing key is distinct from a measured zero.
type AnalyticsValues map[string]int64

type AnalyticsSupport struct {
	Account               bool
	Content               bool
	AccountRequiredScopes []string
	ContentRequiredScopes []string
	AccountUnavailable    string
	ContentUnavailable    string
}

// FeatureScopes lets a user enable analytics if at least one supported read
// is authorized. Each actual request still checks its own required scopes.
func (s AnalyticsSupport) FeatureScopes(granted string) (required, missing []string) {
	account := s.Account && len(MissingAnalyticsScopes(granted, s.AccountRequiredScopes)) == 0
	content := s.Content && len(MissingAnalyticsScopes(granted, s.ContentRequiredScopes)) == 0
	if account || (!content && s.Account) {
		required = append(required, s.AccountRequiredScopes...)
	}
	if content || (!account && s.Content) {
		for _, scope := range s.ContentRequiredScopes {
			if !slices.Contains(required, scope) {
				required = append(required, scope)
			}
		}
	}
	return required, MissingAnalyticsScopes(granted, required)
}

// AnalyticsAccountContext lets adapters describe support that varies by the
// selected provider identity. LinkedIn, for example, grants different
// reporting permissions to member profiles and organization Pages.
type AnalyticsAccountContext struct {
	AccountID       string
	GrantedScopes   string
	CapabilityState map[string]string
}

// AccountAnalyticsSupportResolver is optional. Adapters with account-specific
// analytics capabilities can implement it without widening the publishing
// Adapter interface.
type AccountAnalyticsSupportResolver interface {
	AnalyticsSupportForAccount(input AnalyticsAccountContext) AnalyticsSupport
}

type AccountAnalyticsRequest struct {
	ProfileOnly          bool // Skip slower reporting-period requests during a profile refresh.
	AccountID            string
	GrantedScopes        []string
	CapabilityState      map[string]string
	ReportingPeriodStart time.Time
	ReportingPeriodEnd   time.Time
}

type ContentAnalyticsRequest struct {
	AccountID            string
	ExternalIDs          []string
	ProviderReferences   []string
	Profile              string
	OutputProfile        string
	PublishedAt          time.Time
	ReportingPeriodStart time.Time
	ReportingPeriodEnd   time.Time
	GrantedScopes        []string
	OwnReplyCount        int
}

// AnalyticsAdapter is optional so publishing remains independent from
// reporting. Future inbox, notification, and message capabilities can follow
// the same extension pattern without expanding Adapter.
type AnalyticsAdapter interface {
	AnalyticsSupport() AnalyticsSupport
	FetchAccountAnalytics(ctx context.Context, accessToken string, input AccountAnalyticsRequest) (AnalyticsValues, error)
	FetchContentAnalytics(ctx context.Context, accessToken string, input ContentAnalyticsRequest) (AnalyticsValues, error)
}

// ProviderReferenceAnalyticsAdapter marks content analytics that must use the
// durable provider-write receipt rather than reconstructing a read target from
// user-authored settings or provider history.
type ProviderReferenceAnalyticsAdapter interface {
	RequiresProviderReferences() bool
}

type AnalyticsError struct {
	Status     AnalyticsStatus
	Code       string
	RetryAfter time.Duration
}

func (e *AnalyticsError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("analytics unavailable (%s, code %s)", e.Status, e.Code)
	}
	return fmt.Sprintf("analytics unavailable (%s)", e.Status)
}

func NewAnalyticsError(status AnalyticsStatus, code string) error {
	return &AnalyticsError{Status: status, Code: strings.TrimSpace(code)}
}

func MissingAnalyticsScopes(granted string, required []string) []string {
	if len(required) == 0 {
		return nil
	}
	fields := strings.FieldsFunc(granted, func(r rune) bool {
		return r == ' ' || r == ',' || r == ';'
	})
	missing := make([]string, 0, len(required))
	for _, scope := range required {
		if !slices.Contains(fields, scope) {
			missing = append(missing, scope)
		}
	}
	return missing
}

func AddAnalyticsValues(target, values AnalyticsValues) {
	for metric, value := range values {
		target[metric] += value
	}
}

func EngagementTotal(values AnalyticsValues) int64 {
	// Provider aggregate engagement values are authoritative. Adding their
	// component metrics again (for example Pinterest saves and clicks) would
	// double count the same actions.
	if total, measured := values[MetricEngagements]; measured {
		return total
	}
	var total int64
	for _, metric := range engagementMetrics {
		total += values[metric]
	}
	return total
}

var engagementMetrics = []string{
	MetricLikes,
	MetricReactions,
	MetricComments,
	MetricReposts,
	MetricQuotes,
	MetricShares,
	MetricSaves,
	MetricClicks,
}

func HasEngagementMetric(values AnalyticsValues) bool {
	if _, measured := values[MetricEngagements]; measured {
		return true
	}
	for _, metric := range engagementMetrics {
		if _, ok := values[metric]; ok {
			return true
		}
	}
	return false
}
