-- Operator-only normalized reports. A slot holds at most one current snapshot.
CREATE TABLE IF NOT EXISTS analytics_supplemental (
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    social_account_id TEXT NOT NULL,
    platform TEXT NOT NULL,
    provider_account_id TEXT NOT NULL,
    oauth_grant_id TEXT NOT NULL REFERENCES oauth_grants(id) ON DELETE CASCADE,
    granted_scopes TEXT NOT NULL,
    activation_id TEXT NOT NULL,
    kind TEXT NOT NULL,
    status TEXT NOT NULL,
    last_attempted_at DATETIME NOT NULL,
    next_sync_at DATETIME NOT NULL,
    observed_at DATETIME,
    imported_post_id TEXT,
    tables_json TEXT NOT NULL DEFAULT '[]',
    PRIMARY KEY (workspace_id, social_account_id, kind),
    FOREIGN KEY (social_account_id, workspace_id, platform)
        REFERENCES social_accounts (id, workspace_id, platform) ON DELETE CASCADE,
    FOREIGN KEY (imported_post_id, workspace_id, social_account_id, platform)
        REFERENCES imported_posts (id, workspace_id, social_account_id, platform) ON DELETE CASCADE,
    CHECK ((platform = 'instagram' AND kind = 'demographics') OR
           (platform = 'youtube' AND kind IN ('traffic', 'retention', 'reach'))),
    CHECK (kind = 'retention' OR imported_post_id IS NULL),
    CHECK (length(tables_json) <= 131072)
);
CREATE INDEX IF NOT EXISTS analytics_supplemental_grant_idx ON analytics_supplemental(oauth_grant_id);
