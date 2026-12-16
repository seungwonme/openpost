# Analytics Architecture

Analytics is an optional platform feature, not part of the core publishing adapter. Publishing, analytics, comments, and inboxes use separate interfaces so a network can support only the features its API allows.

This page is for contributors changing analytics collection, storage, or presentation boundaries.

## Boundaries

`platform.AnalyticsAdapter` is optional and declares account and OpenPost-managed content support plus required scopes. Its methods return normalized counters. Missing keys mean “not reported”; zero means the provider returned a measured zero. Every metric carries a unit, aggregation meaning, provider source, and reporting period where applicable.

The workspace dashboard and its content totals cover OpenPost publications. The [native post library](native-post-imports.md) separately stores opted-in imports from the provider. An operator can measure those posts on demand without creating publications or changing dashboard totals. The publishing `platform.Adapter` remains unchanged. `platform.CommentAdapter`, `platform.EngagementAdapter`, and `platform.MessagingAdapter` stay separate from analytics. Each read path has its own access checks, cursors, data limits, and audit records.

## Persistence

- `analytics_account_snapshots` stores immutable normalized account measurements.
- `analytics_rendition_snapshots` stores one total per published Rendition. Thread segment IDs are collected together and OpenPost's own replies are removed from reply totals.
- `analytics_sync_states` stores the latest metrics, collection status, safe error code, last attempt and success, next due time, and unchanged streak.

Snapshots include workspace and provider identity for scoped queries and deletion. Raw provider payloads, remote media, access tokens, bot credentials, and webhook secrets are intentionally discarded.

## Jobs and cadence

The worker handles `analytics_sweep`, `analytics_account_sync`, and `analytics_rendition_sync`. A partial unique job index prevents duplicate active work for the same subject. The sweep runs every 15 minutes, queues only due subjects, and always schedules its successor.

Explicit Workspace refreshes can collect published renditions of any age through the existing permission, readiness, deduplication, and rate-limit gates. Background collection retains its seven-day eligibility window.

Account checks start on a daily cadence. Rendition checks use 1, 3, 12, and 24 hour bands until day 7. Repeated unchanged results can increase the current interval to 8× its base cadence. Stored backoff and `Retry-After` apply to scheduled and manual refresh alike.

Permission and unsupported states do not consume provider quota. OpenPost re-evaluates them during sweeps so reconnects and newly added adapter support recover without manual database changes. Rate limits preserve the last successful values and use the provider's retry hint when available.

The sweep uniqueness rule applies to pending sweeps. A running sweep can queue its successor, and worker recovery marks a stale running sweep complete when that successor already exists. Do not broaden the sweep index to pending and processing rows without changing this lifecycle.

## API and UI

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

- The first example measures one imported post. Imports must already be enabled. See [native post imports](native-post-imports.md) for the separate history and ongoing collection opt-in. A page contains at most ten posts, newest first.
- The second reads Instagram or YouTube account breakdowns independently of post imports. Instagram reports reach, follow changes and profile link taps by category over 30 days and available follower demographics for this month. YouTube reports daily activity, traffic sources, countries, subscription status and viewer demographics for the previous 30 complete Pacific calendar days.
- The third reads the retention curve for one imported YouTube video from publication through observation. It reports segment watch ratios, relative retention, starts, stops and impressions where available. This mode accepts a cursor and has a fixed page size of one.
- Continue with `--after` and the returned `next_after` only after a successful page. An empty cursor ends the list. Stop on errors, check the status and respect `retry_at`. Provider rate limits block manual and scheduled analytics for the same account. Imported reports share an account reservation. They return JSON without saving report rows or access tokens in the analytics tables. Keep any exported data private and apply the provider's retention rules to copies.
- YouTube revenue is optional and disabled by default. The server needs `OPENPOST_YOUTUBE_MONETARY_ANALYTICS_ENABLED=true`, an eligible channel and its explicit monetary grant. The dashboard formats `usd_micros` as USD. Raw export amounts retain the unit in the metric metadata. Account exports preserve their first six columns and append measured fields, metadata and collection issues.

### YouTube Reporting API

For one YouTube channel, `--thumbnail-reach` reads the latest available daily `channel_reach_basic_a1` report. Preserve the provider's date, channel, video, impressions and click-through rate. A missing job or pending report is distinct from zero impressions. The operator must explicitly request `--create-reach-job` to start daily report generation. The CLI checks existing jobs first. Inspect the current state after any ambiguous outcome before attempting another creation. Neither command changes the scopes of an existing grant.

## Reporting windows

Overview, exports, and repurpose evidence share the same range contract. `days` accepts 7, 30, 90, 365, or 0 for all time. Existing requests still default to 30 days. A custom range supplies both `from` and `to` as inclusive UTC calendar dates and takes precedence over `days`. The server resolves an inclusive start and exclusive end, caps the interval at the current time, and rejects incomplete, inverted, or invalid dates. Pagination binds the requested dates as well as the preset and account.

All time begins at the earliest stored published post or analytics snapshot in the Workspace. It does not initiate provider history reads. Published-content inventory follows its original publication time; trends include only measurements captured within the selected interval. Lifetime counters and account-wide current measurements retain their existing scope labels, so choosing a historical interval never relabels a lifetime total as activity during that interval. Exports use the resolved interval, and the web URL preserves the selected preset or custom dates.
