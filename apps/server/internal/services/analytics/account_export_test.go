package analytics

import (
	"testing"
	"time"

	"github.com/openpost/backend/internal/platform"
	"github.com/stretchr/testify/require"
)

func TestAccountExportIncludesScopedMeasurementsWithUnits(t *testing.T) {
	accounts := []AccountOverview{
		{ID: "one", Platform: "youtube", Metrics: platform.AnalyticsValues{"followers": 30, "estimated_revenue_usd_micros": 0, "views": 43}, MetricMetadata: map[string]platform.AnalyticsMetricMetadata{"estimated_revenue_usd_micros": {Unit: platform.AnalyticsMetricUnitUSDMicros}}},
		{ID: "two", Platform: "instagram", Metrics: platform.AnalyticsValues{"followers": 0, "report_reach": 63}, ErrorCode: "missing_scope"},
		{ID: "other", Platform: "tiktok", Metrics: platform.AnalyticsValues{"private_metric": 9}},
	}
	scope := exportScope{accounts: map[string]bool{"one": true, "two": true}}
	out := exportAccountsTable(accounts, scope, time.UTC)
	require.Equal(t, []string{"Platform", "Account", "Status", "Followers", "Follower change", "Last synced", "Estimated revenue usd micros", "Report reach", "Views", "Metric metadata (JSON)", "Collection issue"}, out.Columns)
	require.Len(t, out.Rows, 2)
	require.Equal(t, []any{int64(0), nil, int64(43)}, out.Rows[0][6:9])
	require.Contains(t, out.Rows[0][9], "usd_micros")
	require.Equal(t, int64(0), out.Rows[1][3])
	require.Nil(t, out.Rows[1][6])
	require.Equal(t, "missing_scope", out.Rows[1][10])
}
