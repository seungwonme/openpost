package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/openpost/backend/internal/config"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/accountfeatures"
	"github.com/openpost/backend/internal/services/analytics"
	"github.com/openpost/backend/internal/services/crypto"
	"github.com/openpost/backend/internal/services/entitlements"
	"github.com/openpost/backend/internal/services/postimport"
	"github.com/openpost/backend/internal/services/providerapps"
	"github.com/openpost/backend/internal/services/tokenmanager"
	"github.com/uptrace/bun"
)

const importedReportUsage = "       openpost imported-analytics --workspace-id UUID --account-id UUID [--store-report | --enable-history | --recheck-threads-reposts | --account-insights | --thumbnail-reach | --create-reach-job | [--retention | --limit 1..10] [--after UUID]]\n" +
	"       Post reports save eligible measurements for the workspace dashboard.\n" +
	"       --store-report reads one previous post report from stdin without contacting a provider.\n" +
	"       --enable-history queues a one-time history import. For a new account it also enables ongoing imports of future posts. It respects an explicit opt-out.\n" +
	"       --recheck-threads-reposts queues a fresh pass over completed Threads history to classify reposts and import missing originals.\n" +
	"       --account-insights reads account breakdowns for Instagram or YouTube.\n" +
	"       --thumbnail-reach reads the latest available YouTube thumbnail report.\n" +
	"       --create-reach-job requests daily YouTube thumbnail reports if the channel has no active job.\n" +
	"       --retention reads audience retention for one imported YouTube video.\n" +
	"       --after UUID    Resume from the previous next_after ID"

type importedReportOptions struct {
	analytics.ImportedReportRequest
	enableHistory  bool
	recheckReposts bool
	storeReport    bool
}

func parseImportedReport(args []string) (importedReportOptions, error) {
	var options importedReportOptions
	flags := flag.NewFlagSet("imported-analytics", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&options.WorkspaceID, "workspace-id", "", "Workspace ID")
	flags.StringVar(&options.AccountID, "account-id", "", "Social account ID")
	flags.StringVar(&options.After, "after", "", "Previous page's last imported post ID")
	flags.IntVar(&options.Limit, "limit", analytics.MaxImportedReportSize, "Number of posts")
	flags.BoolVar(&options.storeReport, "store-report", false, "Save an existing post report from stdin")
	flags.BoolVar(&options.ThumbnailReach, "thumbnail-reach", false, "Read the latest daily YouTube reach report")
	flags.BoolVar(&options.CreateReachJob, "create-reach-job", false, "Create YouTube daily reach reports when missing")
	flags.BoolVar(&options.Retention, "retention", false, "Read audience retention for one imported YouTube video")
	flags.BoolVar(&options.AccountInsights, "account-insights", false, "Read account breakdowns only")
	flags.BoolVar(&options.recheckReposts, "recheck-threads-reposts", false, "Recheck completed Threads history for reposts")
	flags.BoolVar(&options.enableHistory, "enable-history", false, "Import this account's history once and enable ongoing imports of future posts")
	if err := flags.Parse(args); err != nil || flags.NArg() != 0 || !options.validFlags(args) {
		return importedReportOptions{}, errors.New(processUsage)
	}
	if !reportIDValid(options.WorkspaceID) || !reportIDValid(options.AccountID) || options.Limit < 1 || options.Limit > analytics.MaxImportedReportSize {
		return importedReportOptions{}, errors.New(processUsage)
	}
	if options.Retention {
		options.Limit = 1
	}
	return options, nil
}

func reportIDValid(id string) bool {
	u, err := uuid.Parse(id)
	return err == nil && u != uuid.Nil && u.String() == id
}

// The standard flag parser lets the last occurrence override the target.
// Reject ambiguous commands, particularly for the persistent opt-in.
func (o importedReportOptions) validFlags(args []string) bool {
	seen := make(map[string]bool)
	for _, arg := range args {
		if !strings.HasPrefix(arg, "-") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		if name == "" || seen[name] {
			return false
		}
		seen[name] = true
	}
	exclusive := map[string]bool{
		"store-report": o.storeReport, "account-insights": o.AccountInsights,
		"enable-history": o.enableHistory, "recheck-threads-reposts": o.recheckReposts,
		"thumbnail-reach": o.ThumbnailReach, "create-reach-job": o.CreateReachJob,
	}
	for flagName, enabled := range exclusive {
		if seen[flagName] {
			return len(seen) == 3 && enabled
		}
	}
	if seen["retention"] && (!o.Retention || seen["limit"]) {
		return false
	}
	return !seen["after"] || reportIDValid(o.After)
}

// Keep maintenance reads on the same adapter settings as the running server.
func runtimeRegistryOptions(cfg *config.Config) platform.RegistryOptions {
	return platform.RegistryOptions{
		LinkedInAuthMode:              cfg.LinkedInAuthMode,
		DisableLinkedInThreadReplies:  cfg.DisableLinkedInThreadReplies,
		EnableLinkedInOrganizations:   cfg.EnableLinkedInOrganizations,
		EnableLinkedInMemberReads:     cfg.EnableLinkedInMemberReads,
		EnableLinkedInMemberAnalytics: cfg.EnableLinkedInMemberAnalytics,
		DisableTikTokDisplayAPI:       cfg.DisableTikTokDisplayAPI,
		YouTubeMonetaryAnalytics:      cfg.YouTubeMonetaryAnalytics,
	}
}

func readProviderDisabled(disabled []string, key string) bool {
	// Provider keys can include a connection mode or instance URL.
	provider, _, _ := strings.Cut(key, ":")
	return slices.ContainsFunc(disabled, func(name string) bool {
		return strings.EqualFold(provider, strings.TrimSpace(name))
	})
}

// Apply one policy to startup, dynamically registered providers and the
// operator command. An empty registry must not enable implicit native reads.
func newReadProviderRegistrar(disabled []string, service *analytics.Service, imports *postimport.Service) func(string, platform.Adapter) {
	imports.RequireConfiguredProviders()
	return func(key string, adapter platform.Adapter) {
		if !readProviderDisabled(disabled, key) {
			service.SetProvider(key, adapter)
			imports.SetProvider(key, adapter)
		}
	}
}

func runImportedReport(db *bun.DB, cfg *config.Config, encryptor *crypto.TokenEncryptor, options importedReportOptions, out io.Writer) error {
	return runImportedReportWithInput(db, cfg, encryptor, options, os.Stdin, out)
}

func runImportedReportWithInput(db *bun.DB, cfg *config.Config, encryptor *crypto.TokenEncryptor, options importedReportOptions, in io.Reader, out io.Writer) error {
	if cfg.Edition != config.EditionSelfHost {
		return errors.New("imported-analytics requires a self-hosted instance")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	apps, err := providerapps.NewService(db, encryptor).ListActiveAppConfigs(ctx)
	if err != nil {
		return errors.New("cannot load provider settings")
	}
	apps = platform.MergeAppConfigs(apps, cfg.ProviderApps...)
	apps = slices.DeleteFunc(apps, func(app platform.AppConfig) bool {
		return !analytics.SupportsImportedReport(app.Provider) || readProviderDisabled(cfg.DisabledProviders, app.Provider)
	})
	providers, _, err := platform.BuildAdapterRegistry(apps, runtimeRegistryOptions(cfg))
	if err != nil {
		return errors.New("cannot build provider registry")
	}
	tokens := tokenmanager.NewTokenManager(db, encryptor)
	service := analytics.NewService(db, tokens)
	imports := postimport.NewService(db, tokens)
	registerReadProvider := newReadProviderRegistrar(cfg.DisabledProviders, service, imports)
	for key, provider := range providers {
		tokens.SetProvider(key, provider)
		registerReadProvider(key, provider)
	}
	service.SetFeatureGate(accountfeatures.NewService(db, providers, &accountfeatures.EntitlementPlanPolicy{Entitlements: entitlements.NewSelfHostedService()}))
	if options.storeReport {
		report, err := readImportedReport(in)
		if err != nil {
			return err
		}
		stored, err := service.StoreImportedReport(ctx, imports, options.WorkspaceID, options.AccountID, report)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(map[string]any{
			"workspace_id": options.WorkspaceID, "account_id": options.AccountID,
			"stored": stored, "skipped": len(report.Posts) - stored,
		})
	}
	if options.enableHistory || options.recheckReposts {
		request := imports.EnableHistory
		if options.recheckReposts {
			request = imports.RecheckThreadsReposts
		}
		state, err := request(ctx, options.WorkspaceID, options.AccountID)
		if err != nil {
			return err
		}
		return json.NewEncoder(out).Encode(map[string]any{
			"workspace_id": options.WorkspaceID, "account_id": options.AccountID, "platform": state.Platform,
			"enabled": state.Enabled, "status": state.Status, "watermark": state.ImportWatermark,
			"history_phase": state.HistoryPhase, "has_cursor": state.Cursor != "",
		})
	}
	report, err := service.ImportedReport(ctx, imports, options.ImportedReportRequest)
	if err != nil {
		return fmt.Errorf("imported analytics: %w", err)
	}
	return json.NewEncoder(out).Encode(report)
}

func readImportedReport(in io.Reader) (analytics.ImportedReport, error) {
	const maxSize = 1 << 20
	var report analytics.ImportedReport
	data, err := io.ReadAll(io.LimitReader(in, maxSize+1))
	if err != nil || len(data) > maxSize || !json.Valid(data) {
		return report, errors.New("expected one post report of at most 1 MiB")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&report) != nil || !validReportValue(json.NewDecoder(bytes.NewReader(data)), 0) {
		return analytics.ImportedReport{}, errors.New("invalid post report JSON")
	}
	return report, nil
}

// encoding/json otherwise accepts duplicate properties and null integer
// values. Provider reports omit unavailable counters and preserve real zeroes.
func validReportValue(decoder *json.Decoder, depth int) bool {
	token, err := decoder.Token()
	if err != nil || token == nil || depth > 8 {
		return false
	}
	delim, container := token.(json.Delim)
	if !container {
		return true
	}
	seen := make(map[string]bool)
	for decoder.More() {
		if delim == '{' {
			field, err := decoder.Token()
			key, ok := field.(string)
			if err != nil || !ok || key != strings.ToLower(key) || seen[key] {
				return false
			}
			seen[key] = true
		}
		if !validReportValue(decoder, depth+1) {
			return false
		}
	}
	_, err = decoder.Token()
	return err == nil
}
