# Analytics Architecture

Analytics is an optional platform feature, not part of the core publishing adapter. Publishing, analytics, comments, and inboxes use separate interfaces so a network can support only the features its API allows.

This page is for contributors changing analytics collection, storage, or presentation boundaries.

## Boundaries

`platform.AnalyticsAdapter` is optional and declares account and OpenPost-managed content support plus required scopes. Its methods return normalized counters. Missing keys mean “not reported”; zero means the provider returned a measured zero. Every metric carries a unit, aggregation meaning, provider source, and reporting period where applicable.

The web dashboard opens with all networks selected. The source selector combines the filtered OpenPost destination count and [native post library](native-post-imports.md) count or shows either source separately. A publication sent to two accounts contributes two posts. The API still exposes `publication_total` for distinct authored publications. Measuring an import never creates a publication or makes that post eligible for repurposing.

The header adds visibility, engagement and their measured counts from the full server summaries after provider identity reconciliation. It never derives totals from the visible page. Missing observations display as a dash. The date filter selects posts by publication date and the cards show their latest available cumulative measurements. Followers belong to accounts and count once across sources. A partial follower delta shows how many selected accounts supplied a comparison. Imported posts have windowed changes from measured history. The chart labels the scope of OpenPost changes, and the imported view omits the publication chart and publication-only actions.

The publishing `platform.Adapter` remains unchanged. `platform.CommentAdapter`, `platform.EngagementAdapter`, and `platform.MessagingAdapter` stay separate from analytics. Each read path has its own access checks, cursors, data limits, and audit records.

## Persistence

- `analytics_account_snapshots` stores immutable normalized account measurements.
- `analytics_rendition_snapshots` stores one total per published Rendition. Thread segment IDs are collected together and OpenPost's own replies are removed from reply totals.
- `analytics_sync_states` stores the latest metrics, collection status, safe error code, last attempt and success, next due time, and unchanged streak.
- Within that table, `imported_post` records the latest observation for each imported post ID. The separate `imported_report` row holds the account reservation and retry deadline. A first successful read with no counters marks the post's metrics as unavailable. A later empty or missing result preserves any previous measurements and their original observation time.

Snapshots include workspace and provider identity for scoped queries and deletion. Raw provider payloads, remote media, access tokens, bot credentials, and webhook secrets are intentionally discarded.

## Jobs and cadence

The worker uses `analytics_sweep`, `analytics_account_sync`, `analytics_rendition_sync` and `analytics_imported_sync`. Database constraints prevent two active jobs for the same subject. A running sweep may schedule its single pending successor. A continuation page keeps the original cutoff, the account and the import activation ID. Each page rechecks authorization and reserves the same per-account lease as an operator report. A completed page stores observations before releasing the lease.

With the self-hosted setting `OPENPOST_IMPORTED_ANALYTICS_REFRESH_ENABLED=true`, the analytics worker looks for due work every five minutes. The independent discovery worker checks enabled [native post imports](native-post-imports.md) on its own schedule. Instagram, Threads, YouTube, TikTok and eligible LinkedIn accounts use an hourly profile check. Meta account reports use six-hour windows and YouTube account reports use daily windows when the previous measurements and grant are still reusable. Missing or changed grants require a new authorization check. New reporting data can arrive later than profile counters.

| Age of post | Target interval for cumulative post metrics |
|---|---|
| Under 6 hours | 15 minutes |
| 6 to under 24 hours | 30 minutes |
| 1 to under 3 days | 1 hour |
| 3 to under 7 days | 3 hours |
| 7 to under 30 days | 12 hours |
| 30 days or older | 72 hours |

The selected accounts must have analytics enabled. Imported posts also require enabled imports. The schedule leaves room for dispatch delay, published-post availability, provider quotas and retry deadlines. Without this setting, the standard daily account schedule and first-week publication checks apply. X keeps its original cost policy and has no import reader.

A jump of at least 100 views or impressions can shorten the next check to 30 minutes if the counter also grew by at least 10 percent or averaged 100 new exposures per hour. The comparison requires the same counter, a positive interval and samples at most four days apart. Empty results keep earlier measurements and defer the next attempt for at least a day. The worker respects provider restrictions and only resumes a local configuration failure after the current checks pass.

Each pass selects up to 10 managed destinations per account in the background. Imported reads use up to two pages of ten posts per account per sweep. A manual workspace refresh can schedule up to 50 import pages per account and skips attempts less than 15 minutes old. New and rising posts take priority. After 75 percent of the local hourly limit, background updates defer ordinary older posts. The rolling limits are 80 observed posts for Instagram, Threads and LinkedIn, and 240 for YouTube and TikTok. These are local workload estimates. Actual API cost depends on batching and the provider. Both paths obey provider retry deadlines. Fast TikTok and YouTube reads check each video ID separately in the batch response. Detailed YouTube video reads run on the first eligible check of a UTC half-day and on manual refresh.

## History and reporting

The `analytics_imported_history` table keeps scoped timestamped counters, including measured zeroes. Its lifetime is 22 days for YouTube and 90 days for other providers. The worker preserves an existing observation at its actual capture time when replacing it. A fast refresh cannot extend the expiry of older YouTube detail fields. The account, post, and workspace identities constrain reads and deletion.

The dashboard reports signed visibility changes over one hour, one day and one week, plus the number of comparable posts per window. It ranks up to five rising posts by the shortest comparable window and the actual elapsed hours. Post-age milestones show the cumulative value near 1, 6 and 24 hours after publication. Sparse samples leave gaps. The page includes the latest observed and estimated next collection times when known.

For private, additional snapshots set `OPENPOST_ANALYTICS_SUPPLEMENTAL_ENABLED=true` alongside the self-hosted refresh flag. The worker can read Instagram audience demographics daily, YouTube traffic sources twice daily, and a rotating sample of one recent YouTube video's retention per 12-hour interval. `OPENPOST_ANALYTICS_REACH_ENABLED=true` also allows daily downloads from existing thumbnail reporting jobs. No worker creates a reporting job, changes a grant or requests an upgrade. The `analytics_supplemental` store holds at most one normalized table set per account and kind for up to 22 days. Disconnection or a changed grant or activation invalidates it. These operator-only tables do not contribute to exposure totals.

## API and UI

The first result page includes a separate `imported` summary and up to 500 read-only items in the requested order. Account, date and workspace filters apply before the summary. The UI displays ten at a time. Narrow the selection for larger libraries. Publication exports, trends, highlights and repurpose actions keep their original scope. The UI refreshes local results after queue admission and checks again while `pending_syncs` reports due or running jobs and queued import continuations in the current workspace.

`GET /api/v1/analytics` serves stored data and prunes expired YouTube cache entries. The account, sort, range, and offset are bound into the opaque next cursor. It returns flat content references for OpenPost publications, metric metadata, and server-owned insights calculated before content pagination. Account growth remains explicitly account-wide. Page reads never call a provider.

`POST /api/v1/analytics/refresh` requires editor access and reconsiders collection without bypassing provider gates. `POST /api/v1/analytics/repurpose` accepts a Workspace ID, discriminated content reference, and range in the request body. It recomputes bounded evidence and returns a fresh local composer handoff without writing a Publication, changing the source, or calling an AI provider.

The API preserves engagement and exposure types. The frontend and mobile declarations are regenerated from Huma through OpenAPI. Analytics is intentionally not a first-class CLI or MCP workflow; their parity documentation continues to mark it unavailable rather than publishing a divergent contract.

## Self-hosted reports

The server binary supports operator reports for Instagram, Threads, LinkedIn, TikTok and YouTube when the adapter and grant support the requested read. X is excluded. Use the OpenPost workspace and social account IDs. The server applies the instance configuration, account choice and grant checks. Each type of read requires its own scopes. Use the operator command only for accounts you are authorized to manage.

```sh
openpost imported-analytics --workspace-id "$WORKSPACE_ID" --account-id "$SOCIAL_ACCOUNT_ID" --limit 1
openpost imported-analytics --workspace-id "$WORKSPACE_ID" --account-id "$SOCIAL_ACCOUNT_ID" --account-insights
openpost imported-analytics --workspace-id "$WORKSPACE_ID" --account-id "$SOCIAL_ACCOUNT_ID" --retention
```

- The first example measures one imported post and saves eligible metrics for the dashboard. Imports and analytics must already be enabled. See [native post imports](native-post-imports.md) for the separate history and ongoing collection opt-in. A page contains at most ten posts, newest first.
- The second reads Instagram or YouTube account breakdowns independently of post imports. Instagram reports reach, follow changes and profile link taps by category over 30 days and available follower demographics for this month. YouTube reports daily activity, traffic sources, countries, subscription status and viewer demographics for the previous 30 complete Pacific calendar days.
- The third reads the retention curve for one imported YouTube video from publication through observation. It reports segment watch ratios, relative retention, starts, stops and impressions where available. This mode accepts a cursor and has a fixed page size of one.
- Continue with `--after` and the returned `next_after` only after a successful page. An empty cursor ends the list. Stop on errors, check the status and respect `retry_at`. Provider rate limits block manual and scheduled analytics for the same account. Imported reports share an account reservation. The dashboard stores only recognized post metrics and their metadata. It excludes revenue, advertising metrics, account breakdowns and retention curves from imported posts. Keep any exported data private and apply the provider's retention rules to copies.
- YouTube revenue is optional and disabled by default. The server needs `OPENPOST_YOUTUBE_MONETARY_ANALYTICS_ENABLED=true`, an eligible channel and its explicit monetary grant. The dashboard formats `usd_micros` as USD. Raw export amounts retain the unit in the metric metadata. Account exports preserve their first six columns and append measured fields, metadata and collection issues.

### Store a previous post report

Use a trusted copy of a previous operator report for the same account. The command accepts a single JSON page from standard input, up to 1 MiB. It makes no provider requests, refreshes no credentials and leaves retry deadlines intact.

```sh
openpost imported-analytics --workspace-id "$WORKSPACE_ID" --account-id "$SOCIAL_ACCOUNT_ID" --store-report < report.json
```

The server verifies current account access, import and analytics settings, provider scopes, post identities, publication times and measurement periods. The original files are unsigned, so these checks cannot authenticate the provider's original values. Use only reports produced by your own installation. Expired YouTube rows and observations are rejected. A malformed page rolls back as a unit. Successful rows from a `rate_limited` page are usable. The command returns `stored` and `skipped` counts. Replaying an older or duplicate observation cannot overwrite a newer measurement.

### YouTube Reporting API

For one YouTube channel, `--thumbnail-reach` reads the latest available daily `channel_reach_basic_a1` report. Preserve the provider's date, channel, video, impressions and click-through rate. A missing job or pending report is distinct from zero impressions. The operator must explicitly request `--create-reach-job` to start daily report generation. The CLI checks existing jobs first. Inspect the current state after any ambiguous outcome before attempting another creation. Neither command changes the scopes of an existing grant.

## Reporting windows

Overview, exports, and repurpose evidence share the same range contract. `days` accepts 7, 30, 90, 365, or 0 for all time. Existing requests still default to 30 days. A custom range supplies both `from` and `to` as inclusive UTC calendar dates and takes precedence over `days`. The server resolves an inclusive start and exclusive end, caps the interval at the current time, and rejects incomplete, inverted, or invalid dates. Pagination binds the requested dates as well as the preset and account.

All time begins at the earliest stored published post or analytics snapshot in the Workspace. It does not initiate provider history reads. Published-content inventory follows its original publication time; trends include only measurements captured within the selected interval. Lifetime counters and account-wide current measurements retain their existing scope labels, so choosing a historical interval never relabels a lifetime total as activity during that interval. Exports use the resolved interval, and the web URL preserves the selected preset or custom dates.
