-- Retain only comparable lifetime counters. Provider identifiers, captions
-- and unprojected metrics remain in their existing scoped stores.
CREATE UNIQUE INDEX IF NOT EXISTS imported_posts_history_owner_idx
    ON imported_posts (id, workspace_id, social_account_id, platform);

CREATE TABLE IF NOT EXISTS analytics_imported_history (
    workspace_id TEXT NOT NULL,
    social_account_id TEXT NOT NULL,
    platform TEXT NOT NULL,
    imported_post_id TEXT NOT NULL,
    captured_at DATETIME NOT NULL,
    visibility BIGINT,
    visibility_metric TEXT NOT NULL DEFAULT '',
    engagement BIGINT,
    engagement_basis TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (imported_post_id, captured_at),
    FOREIGN KEY (imported_post_id, workspace_id, social_account_id, platform)
        REFERENCES imported_posts (id, workspace_id, social_account_id, platform) ON DELETE CASCADE,
    FOREIGN KEY (social_account_id, workspace_id, platform)
        REFERENCES social_accounts (id, workspace_id, platform) ON DELETE CASCADE,
    FOREIGN KEY (workspace_id) REFERENCES workspaces (id) ON DELETE CASCADE,
    CHECK (visibility IS NOT NULL OR engagement IS NOT NULL),
    CHECK ((visibility IS NULL AND visibility_metric = '') OR
           (visibility IS NOT NULL AND visibility >= 0 AND visibility_metric IN ('views', 'impressions'))),
    CHECK ((engagement IS NULL AND engagement_basis = '') OR
           (engagement IS NOT NULL AND engagement >= 0 AND engagement_basis <> ''))
);

CREATE INDEX IF NOT EXISTS analytics_imported_history_account_idx
    ON analytics_imported_history (workspace_id, social_account_id, captured_at);
CREATE INDEX IF NOT EXISTS analytics_imported_history_expiry_idx
    ON analytics_imported_history (captured_at) WHERE platform <> 'youtube';
CREATE INDEX IF NOT EXISTS analytics_imported_history_youtube_idx
    ON analytics_imported_history (captured_at) WHERE platform = 'youtube';

-- A lifetime-only refresh may retain a prior YouTube reporting interval.
-- Expire it separately even when the latest totals are still fresh.
ALTER TABLE analytics_sync_states ADD COLUMN imported_period_expires_at DATETIME;
CREATE INDEX IF NOT EXISTS analytics_imported_period_expiry_idx
    ON analytics_sync_states (imported_period_expires_at)
    WHERE imported_period_expires_at IS NOT NULL;
