package main

import (
	"bytes"
	"encoding/json"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/openpost/backend/internal/config"
	"github.com/openpost/backend/internal/database"
	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/accountfeatures"
	"github.com/openpost/backend/internal/services/analytics"
	"github.com/openpost/backend/internal/services/crypto"
	"github.com/openpost/backend/internal/services/postimport"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
)

func TestImportedAnalyticsCommand(t *testing.T) {
	const workspace = "1825c9bf-e2c8-40fa-b06e-25d6492fb48a"
	const account = "00b5c232-3828-44b7-98dc-bc878fe5d02a"
	const cursor = "58635d6e-a76d-465b-b898-f11692afe28e"
	const command = "imported-analytics --workspace-id " + workspace + " --account-id " + account

	for _, input := range []string{"", "--limit 2 --after " + cursor, "--store-report", "--enable-history", "--recheck-threads-reposts", "--account-insights", "--thumbnail-reach", "--create-reach-job", "--retention", "--retention --after " + cursor} {
		parsed, err := parseProcessCommand(strings.Fields(command + " " + input))
		require.NoError(t, err)
		require.Equal(t, processRoleMaintenance, parsed.role)
		require.False(t, parsed.role.runsWeb() || parsed.role.runsWorker() || parsed.role.autoMigrates())
		options := parsed.importedReport
		require.NotNil(t, options)
		require.Equal(t, workspace, options.WorkspaceID)
		require.Equal(t, account, options.AccountID)
		require.Equal(t, input == "--enable-history", options.enableHistory)
		require.Equal(t, input == "--recheck-threads-reposts", options.recheckReposts)
		require.Equal(t, input == "--store-report", options.storeReport)
		require.Equal(t, input == "--account-insights", options.AccountInsights)
		require.Equal(t, input == "--thumbnail-reach", options.ThumbnailReach)
		require.Equal(t, input == "--create-reach-job", options.CreateReachJob)
		require.Equal(t, strings.Contains(input, "--retention"), options.Retention)
		if strings.Contains(input, "--after") {
			require.Equal(t, cursor, options.After)
		}
		switch {
		case options.Retention:
			require.Equal(t, 1, options.Limit)
		case strings.Contains(input, "--limit"):
			require.Equal(t, 2, options.Limit)
		default:
			require.Equal(t, analytics.MaxImportedReportSize, options.Limit)
		}
	}

	for _, input := range []string{
		"imported-analytics", "imported-analytics --account-id " + account,
		"imported-analytics --account-id all --workspace-id " + workspace,
		command + " --thumbnail-reach --create-reach-job", command + " --thumbnail-reach --after " + cursor,
		command + " --create-reach-job=false", command + " --create-reach-job --enable-history", command + " --create-reach-job --retention",
		command + " --store-report --enable-history", command + " --store-report --account-insights", command + " --store-report --create-reach-job",
		command + " --store-report --limit 1", command + " --store-report --after " + cursor, command + " --store-report=false",
		command + " --after invalid", command + " --after=", command + " --limit 0", command + " --limit 11",
		command + " --recheck-threads-reposts=false", command + " --recheck-threads-reposts --limit 2",
		command + " --recheck-threads-reposts --enable-history", command + " --recheck-threads-reposts --store-report",
		command + " --enable-history --limit 1", command + " --account-insights --after " + cursor,
		command + " --enable-history --account-insights", command + " --enable-history=false",
		command + " --retention --limit 1", command + " --retention --enable-history",
		command + " --retention --account-insights", command + " --retention=false", command + " --retention --after bad",
		command + " --account-id=" + cursor + " --enable-history", command + " --unknown", command + " web",
	} {
		_, err := parseProcessCommand(strings.Fields(input))
		require.Error(t, err, input)
	}
}

func TestImportedAnalyticsRequiresSelfHost(t *testing.T) {
	err := runImportedReport(nil, &config.Config{Edition: config.EditionCloud}, nil, importedReportOptions{enableHistory: true}, io.Discard)
	require.ErrorContains(t, err, "self-hosted")
}

func TestImportedAnalyticsStoreRejectsInvalidInput(t *testing.T) {
	for _, input := range []string{
		"", "{} {}", `{"unknown":"secret"}`, `{"account_id":"one","account_id":"two"}`,
		`{"posts":[{"metrics":{"views":null}}]}`, `{"posts":[{"metrics":{"views":2.5}}]}`,
		`{"posts":[{"metrics":{"views":1,"views":2}}]}`, strings.Repeat(" ", 1<<20) + "{}",
	} {
		_, err := readImportedReport(strings.NewReader(input))
		require.Error(t, err)
		require.NotContains(t, err.Error(), "secret")
	}
}

func TestImportedAnalyticsStoreReadsOnePreviousReport(t *testing.T) {
	ctx := t.Context()
	db, account := importedReportDB(t)
	now := time.Now().UTC()
	grant := &models.OAuthGrant{ID: uuid.NewString(), Provider: account.Platform, WorkspaceID: account.WorkspaceID, AccessTokenEnc: []byte("not decryptable"), GrantedScopes: account.GrantedScopes, ValidationStatus: "valid"}
	_, err := db.NewInsert().Model(grant).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewUpdate().Model(&account).Set("oauth_grant_id = ?", grant.ID).WherePK().Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewInsert().Model(&models.AccountFeature{
		WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID, Feature: "analytics", Enabled: true, DecidedAt: now.Add(-time.Hour),
	}).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewInsert().Model(&models.PostImportState{
		ID: uuid.NewString(), WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID, Platform: account.Platform, Enabled: true,
		Status: "rate_limited", NextEligibleAt: now.Add(time.Hour), ImportWatermark: now.Add(-time.Hour),
	}).Exec(ctx)
	require.NoError(t, err)
	post := models.ImportedPost{ID: uuid.NewString(), WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID, Platform: account.Platform,
		PublishedAt: now.Add(-48 * time.Hour).Truncate(time.Microsecond), FirstSeenAt: now.Add(-time.Minute), LastSeenAt: now, ProviderPostID: "remote"}
	_, err = db.NewInsert().Model(&post).Exec(ctx)
	require.NoError(t, err)
	encoded, err := json.Marshal(analytics.ImportedReport{WorkspaceID: account.WorkspaceID, AccountID: account.ID, Platform: account.Platform, ObservedAt: now.Add(-time.Second),
		Status: platform.AnalyticsStatusRateLimited, Posts: []analytics.ImportedPostMetrics{{
			PostID: post.ID, ProviderPostID: post.ProviderPostID, PublishedAt: post.PublishedAt, ObservedAt: now, Status: platform.AnalyticsStatusOK,
			Metrics: platform.AnalyticsValues{"views": 0}, MetricMetadata: map[string]platform.AnalyticsMetricMetadata{
				"views": {Unit: platform.AnalyticsMetricUnitCount, Aggregation: platform.AnalyticsMetricAggregationLifetimeTotal, Source: "threads"},
			},
		}},
	})
	require.NoError(t, err)
	options, err := parseImportedReport([]string{"--workspace-id", account.WorkspaceID, "--account-id", account.ID, "--store-report"})
	require.NoError(t, err)
	cfg := &config.Config{Edition: config.EditionSelfHost, ProviderApps: []platform.AppConfig{{Provider: "threads", ClientID: "client", ClientSecret: "fixture", RedirectURI: "https://app.test/callback"}}}
	for _, want := range []int{1, 0} {
		var out bytes.Buffer
		require.NoError(t, runImportedReportWithInput(db, cfg, crypto.NewTokenEncryptor("fixture-key"), options, bytes.NewReader(encoded), &out))
		var result map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &result))
		require.Equal(t, map[string]any{"workspace_id": account.WorkspaceID, "account_id": account.ID, "stored": float64(want), "skipped": float64(1 - want)}, result)
	}
}

func importedReportDB(t *testing.T) (*bun.DB, models.SocialAccount) {
	t.Helper()
	db, err := database.InitDB("file:" + filepath.Join(t.TempDir(), "history.db") + "?mode=rwc")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	require.NoError(t, database.CreateSchema(db))
	ctx := t.Context()
	account := models.SocialAccount{
		ID: uuid.NewString(), WorkspaceID: uuid.NewString(), Platform: "threads", Slug: "example",
		AccountID: "remote-account", GrantedScopes: "threads_basic threads_manage_insights", IsActive: true,
		AccessTokenEnc: []byte("encrypted"), CreatedAt: time.Now().UTC(),
	}
	organization := &models.Organization{ID: uuid.NewString(), Name: "Analytics", CreatedByID: uuid.NewString()}
	_, err = db.NewInsert().Model(organization).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewInsert().Model(&models.Workspace{ID: account.WorkspaceID, OrganizationID: organization.ID, Name: "Analytics"}).Exec(ctx)
	require.NoError(t, err)
	_, err = db.NewInsert().Model(&account).Exec(ctx)
	require.NoError(t, err)
	return db, account
}

func TestReadProviderRegistrarAppliesDisabledProvidersToWorkers(t *testing.T) {
	ctx := t.Context()
	db, account := importedReportDB(t)
	_, err := db.NewInsert().Model(&models.AccountFeature{
		WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID, Feature: "analytics", Enabled: true, DecidedAt: time.Now().UTC(),
	}).Exec(ctx)
	require.NoError(t, err)
	service := analytics.NewService(db, nil)
	imports := postimport.NewService(db, nil)
	adapter := platform.NewThreadsAdapter("client", "fixture", "https://app.test/callback")
	// Other runtime features can remain configured while reads are disabled.
	service.SetFeatureGate(accountfeatures.NewService(db, map[string]platform.Adapter{"threads": adapter}, accountfeatures.AlwaysAllowedPolicy{}))
	register := newReadProviderRegistrar([]string{"threads"}, service, imports)
	register("threads", adapter)
	_, err = imports.Enable(ctx, account.WorkspaceID, account.ID)
	require.ErrorContains(t, err, "not configured")
	queued, err := service.RefreshWorkspace(ctx, account.WorkspaceID)
	require.NoError(t, err)
	require.Zero(t, queued)

	register = newReadProviderRegistrar(nil, service, imports)
	register("threads", adapter)
	_, err = imports.CheckReadAccess(ctx, account.WorkspaceID, account.ID)
	require.NoError(t, err)
	queued, err = service.RefreshWorkspace(ctx, account.WorkspaceID)
	require.NoError(t, err)
	require.Equal(t, 1, queued)

	require.True(t, readProviderDisabled([]string{"Instagram"}, platform.InstagramUnifiedProviderKey))
	require.True(t, readProviderDisabled([]string{"mastodon"}, "mastodon:https://example.test"))
	require.False(t, readProviderDisabled([]string{"mastodon"}, "pixelfed:https://example.test"))
}

func TestImportedAnalyticsHistorySchedulesOnlyOptedInAccount(t *testing.T) {
	ctx := t.Context()
	db, account := importedReportDB(t)
	configured := &config.Config{
		Edition: config.EditionSelfHost, DisabledProviders: []string{"threads"},
		ProviderApps: []platform.AppConfig{{Provider: "threads", ClientID: "client", ClientSecret: "fixture", RedirectURI: "https://app.test/callback"}},
	}
	args, err := parseImportedReport([]string{"--workspace-id", account.WorkspaceID, "--account-id", account.ID, "--enable-history"})
	require.NoError(t, err)
	encryptor := crypto.NewTokenEncryptor("test-key")
	var out bytes.Buffer
	require.Error(t, runImportedReport(db, configured, encryptor, args, &out))
	require.Empty(t, out.String())
	configured.DisabledProviders = nil
	for range 2 {
		out.Reset()
		require.NoError(t, runImportedReport(db, configured, encryptor, args, &out))
		var status map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &status))
		require.Equal(t, "running", status["history_phase"])
		require.Equal(t, true, status["enabled"])
		require.NotContains(t, status, "cursor")
		require.NotContains(t, out.String(), "encrypted")
	}
	var jobs []models.Job
	require.NoError(t, db.NewSelect().Model(&jobs).Scan(ctx))
	require.Len(t, jobs, 1)
	require.Equal(t, postimport.JobTypeSync, jobs[0].Type)
	require.Equal(t, account.ID, jobs[0].DedupeKey)

	// Historical opt-in alone cannot turn on account analytics.
	out.Reset()
	args.enableHistory = false
	require.ErrorContains(t, runImportedReport(db, configured, encryptor, args, &out), "disabled")
	require.Empty(t, out.String())
	_, err = db.NewInsert().Model(&models.AccountFeature{
		WorkspaceID: account.WorkspaceID, SocialAccountID: account.ID, Feature: "analytics", Enabled: true, DecidedAt: time.Now().UTC(),
	}).Exec(ctx)
	require.NoError(t, err)
	require.NoError(t, runImportedReport(db, configured, encryptor, args, &out))
	var report analytics.ImportedReport
	require.NoError(t, json.Unmarshal(out.Bytes(), &report))
	require.Equal(t, platform.AnalyticsStatusOK, report.Status)
	require.Empty(t, report.Posts)

	// A valid command and both opt-ins still cannot request retention for
	// the Threads account, even when the imported library is empty.
	out.Reset()
	args, err = parseImportedReport([]string{"--workspace-id", account.WorkspaceID, "--account-id", account.ID, "--retention"})
	require.NoError(t, err)
	require.ErrorContains(t, runImportedReport(db, configured, encryptor, args, &out), "requires a YouTube account")
	require.Empty(t, out.String())
}
