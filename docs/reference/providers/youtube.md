# YouTube

This page is for operators configuring YouTube and users connecting a channel.

YouTube supports Shorts and long-form video uploads. It uses Google OAuth, asks the user to choose a channel, and stores the Google refresh token for scheduled uploads.

## Requirements

- Google Cloud OAuth app with the YouTube Data API v3 enabled. Enable the YouTube Analytics API to collect reports.
- OAuth redirect URL:

```text
https://your-domain.com/api/v1/accounts/youtube/callback
```

- Default OAuth scopes are `https://www.googleapis.com/auth/youtube.upload`, `https://www.googleapis.com/auth/youtube.force-ssl` and `https://www.googleapis.com/auth/yt-analytics.readonly`.
- Optional revenue and ad reports require `https://www.googleapis.com/auth/yt-analytics-monetary.readonly` and a channel in the YouTube Partner Program.
- One video attachment on the OpenPost post or YouTube-specific variant

## Configuration

Configure YouTube through the provider app registry. For bootstrap/self-hosting, use `OPENPOST_PROVIDER_APPS`:

```json
[
  {
    "provider": "youtube",
    "client_id": "your-google-oauth-client-id",
    "client_secret": "your-google-oauth-client-secret"
  }
]
```

If `redirect_uri` is omitted, OpenPost derives it from `OPENPOST_APP_URL`.

## Current Scope

- Connects a selected YouTube channel.
- Uploads one video through the YouTube Data API `videos.insert` endpoint with resumable-upload handling.
- Uploads videos as private by default, with YouTube-specific privacy settings available through publication/variant settings.
- Supports title, description, tags, category, made-for-kids, thumbnail, and playlist settings when provided. A thumbnail can be uploaded or captured from the attached video in destination settings.
- Uses the post or account version for a fallback title and description when those fields are empty.
- Supports scheduling and platform variants through the normal OpenPost post flow.
- Lists comments, sends replies, moderates comments, and deletes comments from the connected channel when Comments and replies is enabled for that channel and Google grants access. Comments and replies is an optional per-account feature that starts off.
- YouTube does not support Direct messages in OpenPost, and Grow is not available for YouTube.

## Current Limits

- Comment and moderation actions require YouTube permissions and can vary by channel or comment.
- Comments, replies, and moderation require `youtube.force-ssl`. Add it to the OAuth app's data access and reconnect older accounts to grant it. OpenPost no longer requests `youtube` or `youtube.readonly`; accounts that already hold them keep working. Account details shows this scope as missing until the connection grants it.
- Test a live account before you rely on YouTube publishing, especially for app review, playlists, and thumbnails.

## Analytics

Analytics is an optional feature per connected YouTube channel. It starts off for a new account. Enable it after connection or in Account details. OpenPost keeps Data API channel and video counters labeled as lifetime values. Separate, date-bounded YouTube Analytics reports collect views, watch time, average view duration, average viewed percentage, subscriber gains and losses, likes, comments, and shares when Google returns those columns. Accounts connected before the `yt-analytics.readonly` scope was added must reconnect. Disabling Analytics stops future YouTube analytics collection without deleting stored metrics or revoking authorization.

Access to Analytics and Comments and replies depends on the channel's granted scopes, provider support and plan access. Enabling a feature for one channel leaves other channels unchanged.

OpenPost uses the selected YouTube channel ID for activity and monetary reports. Account reports cover the previous 30 complete days in Pacific time. Video reports cover the publication date through the date of collection in Pacific time. Recent measurements may be incomplete.

Revenue collection is off by default. Add the optional scope to Google Auth Platform, complete any required verification, set `OPENPOST_YOUTUBE_MONETARY_ANALYTICS_ENABLED=true` and restart OpenPost. Reconnect the channel to grant the extra permission. Channels that grant only the original scopes can continue collecting ordinary analytics.

After a refresh, check `GET /api/v1/analytics?workspace_id=<workspace-id>`. The API records estimated total, advertising and Premium revenue, gross advertising revenue and both CPM averages in millionths of a US dollar (`usd_micros`). Ad impressions and monetized playbacks are counts. Use `metric_metadata` to check the period and unit. Missing revenue means no measurement was available.

## Troubleshooting

- `google account has no YouTube channels` usually means the authenticated Google user has no YouTube channel available to the OAuth app.
- `invalidTitle` usually means the first line of the post or variant is empty or invalid after trimming.
- `mediaBodyRequired` usually means the video file could not be read from OpenPost media storage.
- Upload permission errors usually mean the Google Cloud project lacks YouTube Data API v3 access or the OAuth app has not been verified for the requested scopes.
