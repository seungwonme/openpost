package analytics

import (
	"encoding/json"
	"regexp"
	"slices"
	"time"

	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/dataretention"
)

// Only keep the requested dimensions from the normalized adapter output.
// Never serialize an operator report, URLs, provider errors or extra columns.
var supplementalSchemas = map[string][]string{
	supplementalDemographics: {"follower_demographics"},
	supplementalTraffic:      {"insightTrafficSourceType", "views", "engagedViews", "estimatedMinutesWatched"},
	supplementalRetention:    {"elapsedVideoTimeRatio", "audienceWatchRatio", "relativeRetentionPerformance", "startedWatching", "stoppedWatching", "totalSegmentImpressions"},
	supplementalThumbnails:   {"channel_reach_basic_a1", "date", "channel_id", "video_id", "video_thumbnail_impressions", "video_thumbnail_impressions_ctr"},
}

func normalizeSupplemental(slot supplementalSlot, target reportCandidate, report ImportedReport) (string, string) {
	if slot.Kind == supplementalRetention {
		if len(report.Posts) != 1 {
			return "[]", "invalid"
		}
		row := report.Posts[0]
		if row.PostID != target.ID || row.ProviderPostID != target.ProviderPostID || !row.PublishedAt.Equal(target.PublishedAt) {
			return "[]", "invalid"
		}
		if row.Status == platform.AnalyticsStatusNotFound {
			return "[]", "no_data"
		}
		if row.Status != platform.AnalyticsStatusOK {
			return "[]", "invalid"
		}
	}
	return selectSupplementalTables(slot, report.Breakdowns)
}

func selectSupplementalTables(slot supplementalSlot, tables platform.AccountBreakdowns) (string, string) {
	var selected platform.AccountBreakdowns
	empty := "unsupported"
	for _, table := range tables {
		if table.Name != supplementalSchemas[slot.Kind][0] {
			continue
		}
		switch table.Unavailable {
		case "no_reach_job", "unsupported_breakdown":
			continue
		case "no_data", "no_reach_report":
			empty = "no_data"
			continue
		case "":
			if len(table.Rows) == 0 {
				empty = "no_data"
				continue
			}
		default:
			return "[]", "invalid"
		}
		if !validSupplementalTable(slot, table) {
			return "[]", "invalid"
		}
		selected = append(selected, table)
	}
	if len(selected) == 0 {
		return "[]", empty
	}
	body, err := json.Marshal(selected)
	if err != nil || len(body) > 128<<10 {
		return "[]", "invalid"
	}
	return string(body), "ok"
}

func validSupplementalTable(slot supplementalSlot, table platform.BreakdownTable) bool {
	if len(table.Rows) > 1024 || !validSupplementalColumns(slot, table) {
		return false
	}
	for _, row := range table.Rows {
		if len(row) != len(table.Columns) || !validSupplementalRow(slot, table.Start, row) {
			return false
		}
	}
	return true
}

func validSupplementalColumns(slot supplementalSlot, table platform.BreakdownTable) bool {
	if slot.Kind == supplementalDemographics {
		return table.Period == "this_month" && table.Start == "" && table.End == "" && len(table.Columns) == 2 &&
			slices.Contains([]string{"age", "gender", "country", "city"}, table.Columns[0]) && table.Columns[1] == "value"
	}
	start, err := time.Parse(time.DateOnly, table.Start)
	if err != nil || table.Period != "youtube_calendar_days" {
		return false
	}
	end, err := time.Parse(time.DateOnly, table.End)
	if err != nil || end.Before(start) || end.After(slot.LastAttemptedAt) {
		return false
	}
	columns := supplementalSchemas[slot.Kind]
	if slot.Kind == supplementalThumbnails {
		if !start.Equal(end) || !start.After(slot.LastAttemptedAt.Add(-dataretention.YouTubeCacheAge)) {
			return false
		}
		columns = columns[1:]
	}
	return slices.Equal(table.Columns, columns)
}

var (
	supplementalLabel = regexp.MustCompile(`^[\pL\pM\pN ,.'()+_’–/-]{1,128}$`)
	supplementalID    = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
)

func validSupplementalRow(slot supplementalSlot, day string, row []any) bool {
	start := 1
	switch slot.Kind {
	case supplementalDemographics, supplementalTraffic:
		label, ok := row[0].(string)
		if !ok || !supplementalLabel.MatchString(label) {
			return false
		}
	case supplementalThumbnails:
		video, ok := row[2].(string)
		if !ok || !supplementalID.MatchString(video) || row[0] != day || row[1] != slot.ProviderAccountID {
			return false
		}
		start = 3
	case supplementalRetention:
		start = 0
	}
	return validSupplementalAmounts(row[start:])
}

func validSupplementalAmounts(values []any) bool {
	for _, value := range values {
		switch v := value.(type) {
		case nil:
		case int64:
			if v < 0 {
				return false
			}
		case json.Number:
			if amount, err := v.Float64(); err != nil || amount < 0 {
				return false
			}
		default:
			return false
		}
	}
	return true
}
