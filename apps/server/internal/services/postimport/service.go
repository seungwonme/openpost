package postimport

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/openpost/backend/internal/jobregistry"
	"github.com/openpost/backend/internal/models"
	"github.com/openpost/backend/internal/platform"
	"github.com/openpost/backend/internal/services/dataretention"
	"github.com/uptrace/bun"
)

const (
	JobTypeSync = jobregistry.TypePostImportSync

	routineCadence   = 24 * time.Hour
	failureBackoff   = time.Hour
	permissionRetry  = 24 * time.Hour
	watermarkOverlap = time.Minute
	defaultPageSize  = 50
	dueSweepLimit    = 100
)

var ErrAccountNotFound = errors.New("post import account not found")
var ErrInvalidCursor = errors.New("invalid post import cursor")

var errImportChanged = errors.New("post import choice changed during sync")

// Policy is instance-owned rate policy. It is provider-overridable but never
// workspace-controlled. ReadRequestsPerDay counts every listing request that
// reaches the provider. X ships with zero: native X reads stay disabled until
// a metered x_read budget exists.
type Policy struct {
	ReadRequestsPerDay int
	PageSize           int
}

func DefaultPolicy(provider string) Policy {
	policy := Policy{ReadRequestsPerDay: 10, PageSize: defaultPageSize}
	if strings.EqualFold(strings.TrimSpace(provider), "x") {
		policy.ReadRequestsPerDay = 0
	}
	return policy
}

type TokenSource interface {
	GetValidAccessToken(ctx context.Context, accountID string) (string, error)
}

type Service struct {
	db              *bun.DB
	tokens          TokenSource
	now             func() time.Time
	maxPages        int
	adaptiveRefresh atomic.Bool

	providersMu sync.RWMutex
	providers   map[string]platform.Adapter

	policiesMu sync.RWMutex
	policies   map[string]Policy
}

func NewService(db *bun.DB, tokens TokenSource) *Service {
	return &Service{
		db:       db,
		tokens:   tokens,
		now:      func() time.Time { return time.Now().UTC() },
		maxPages: 5,
		policies: make(map[string]Policy),
	}
}

// RequireConfiguredProviders keeps an empty registry authoritative when the
// operator disables every provider. Tests can still use standalone readers.
func (s *Service) RequireConfiguredProviders() {
	s.providersMu.Lock()
	defer s.providersMu.Unlock()
	if s.providers == nil {
		s.providers = make(map[string]platform.Adapter)
	}
}

// SetProvider uses the same configured adapters as publishing. Import reads
// must respect installation flags and dynamically registered instances.
func (s *Service) SetProvider(name string, adapter platform.Adapter) {
	s.providersMu.Lock()
	defer s.providersMu.Unlock()
	if s.providers == nil {
		s.providers = make(map[string]platform.Adapter)
	}
	s.providers[name] = adapter
}

func (s *Service) reader(account models.SocialAccount) (platform.NativePostReader, bool) {
	// X remains disabled even if a caller installs an adapter or overrides policy.
	if strings.EqualFold(account.Platform, "x") {
		return nil, false
	}
	key := platform.AccountProviderKey(account.Platform, account.InstanceURL, account.CapabilityState)
	s.providersMu.RLock()
	adapter, found := s.providers[key]
	configured := s.providers != nil
	s.providersMu.RUnlock()
	if found {
		reader, ok := adapter.(platform.NativePostReader)
		return reader, ok
	}
	if configured {
		return nil, false
	}
	if key == "instagram:"+platform.ConnectionModeInstagramLogin {
		return platform.NewInstagramLoginAdapter("", "", ""), true
	}
	return platform.NewNativePostReader(account.Platform, account.InstanceURL)
}

func (s *Service) support(account models.SocialAccount) platform.NativePostSupport {
	reader, ok := s.reader(account)
	if !ok {
		support := platform.NativePostSupportFor(account.Platform)
		if support.Supported {
			return platform.NativePostSupport{UnavailableReason: "Post imports are not configured for this provider on this instance."}
		}
		return support
	}
	support := reader.NativePostSupport()
	if resolver, ok := reader.(platform.AccountNativePostSupportResolver); ok {
		support = resolver.ResolveAccountNativePostSupport(platform.NativePostAccountContext{AccountID: account.AccountID, GrantedScopes: account.GrantedScopes})
	}
	if !support.Supported {
		return support
	}
	if missing := platform.MissingAnalyticsScopes(account.GrantedScopes, support.RequiredScopes); len(missing) > 0 {
		support.Supported = false
		support.UnavailableReason = "Reconnect this account with permission to read posts. Required permissions: " + strings.Join(missing, ", ") + "."
	}
	return support
}

func (s *Service) policy(provider string) Policy {
	provider = strings.ToLower(strings.TrimSpace(provider))
	s.policiesMu.RLock()
	policy, ok := s.policies[provider]
	s.policiesMu.RUnlock()
	if !ok {
		policy = DefaultPolicy(provider)
		if s.discoveryCadence(provider) == discoveryInterval {
			// 48 first-page checks per UTC day, plus room for continuations.
			// A YouTube first page reserves three provider requests.
			policy.ReadRequestsPerDay = 64
			if provider == "youtube" {
				policy.ReadRequestsPerDay *= 3
			}
		}
	}
	return policy
}

// Enable opts one account into native-post imports. The watermark is set to
// now, so activation never backfills provider history: only posts published
// after opt-in are importable. It enqueues the first sync job.
func (s *Service) Enable(ctx context.Context, workspaceID, accountID string) (*models.PostImportState, error) {
	account, err := s.loadAccount(ctx, workspaceID, accountID)
	if err != nil {
		return nil, err
	}
	support := s.support(account)
	if !support.Supported {
		return nil, fmt.Errorf("native post imports are not supported for %s: %s", account.Platform, support.UnavailableReason)
	}
	return s.activate(ctx, account, false)
}

func (s *Service) activate(ctx context.Context, account models.SocialAccount, history bool) (*models.PostImportState, error) {
	now := s.now().UTC()
	existing, err := s.Status(ctx, account.WorkspaceID, account.ID)
	if err == nil && existing.Enabled {
		return s.activeImport(ctx, existing, history, now)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("read post import state: %w", err)
	}
	if history && existing != nil {
		return nil, ErrImportsDisabled
	}
	state, mutated, err := s.storeActivation(ctx, account, existing, history, now)
	if err != nil {
		return nil, err
	}
	if !mutated {
		return s.activeImport(ctx, state, history, now)
	}
	if !state.NextEligibleAt.After(now) {
		if _, err := s.enqueueSync(ctx, account.WorkspaceID, account.ID, now); err != nil {
			return nil, err
		}
	}
	return state, nil
}

// A competing activation can win between the initial read and the upsert.
// In either case only the explicit history request may extend an active import.
func (s *Service) activeImport(ctx context.Context, state *models.PostImportState, history bool, now time.Time) (*models.PostImportState, error) {
	if !state.Enabled {
		return nil, ErrImportsDisabled
	}
	if history && state.HistoryPhase == "" {
		return s.requestHistory(ctx, state, now)
	}
	return state, nil
}

func (s *Service) storeActivation(ctx context.Context, account models.SocialAccount, existing *models.PostImportState, history bool, now time.Time) (*models.PostImportState, bool, error) {
	state := &models.PostImportState{
		ID:              uuid.NewString(),
		WorkspaceID:     account.WorkspaceID,
		SocialAccountID: account.ID,
		Platform:        account.Platform,
		Enabled:         true,
		Status:          string(platform.NativePostPartial),
		ImportWatermark: now,
		CycleStartedAt:  now,
		CreatedAt:       now,
		UpdatedAt:       now,
	}
	if history {
		state.HistoryPhase = historyRunning
	}
	var disabledID string
	if existing != nil {
		disabledID = existing.ID
		if existing.Status == string(platform.NativePostRateLimited) && existing.NextEligibleAt.After(now) {
			state.Status = existing.Status
			state.FailureCode = existing.FailureCode
			state.FailureMessage = existing.FailureMessage
			state.NextEligibleAt = existing.NextEligibleAt
		}
	}
	mutated := false
	err := s.db.RunInTx(ctx, &sql.TxOptions{}, func(txCtx context.Context, tx bun.Tx) error {
		result, err := tx.NewInsert().Model(state).
			On("CONFLICT (social_account_id) DO UPDATE SET id = EXCLUDED.id, enabled = EXCLUDED.enabled, status = EXCLUDED.status, history_phase = EXCLUDED.history_phase, cursor = '', import_watermark = EXCLUDED.import_watermark, cycle_started_at = EXCLUDED.cycle_started_at, initial_finished_at = NULL, initial_items_seen = 0, failure_code = EXCLUDED.failure_code, failure_message = EXCLUDED.failure_message, next_eligible_at = EXCLUDED.next_eligible_at, updated_at = EXCLUDED.updated_at").
			Where("?TableAlias.enabled = FALSE AND ?TableAlias.id = ? AND ? = FALSE", disabledID, history).
			Exec(txCtx)
		if err != nil {
			return fmt.Errorf("enable post import: %w", err)
		}
		rows, err := result.RowsAffected()
		if err != nil {
			return fmt.Errorf("count enabled post import rows: %w", err)
		}
		mutated = rows > 0
		reloaded := &models.PostImportState{}
		if err := tx.NewSelect().Model(reloaded).Where("social_account_id = ?", account.ID).Scan(txCtx); err != nil {
			return fmt.Errorf("reload post import state: %w", err)
		}
		*state = *reloaded
		return nil
	})
	return state, mutated, err
}

// Disable stops future imports for one account. The imported library stays
// readable; rows are never deleted by disable.
func (s *Service) Disable(ctx context.Context, workspaceID, accountID string) error {
	if _, err := s.loadAccount(ctx, workspaceID, accountID); err != nil {
		return err
	}
	now := s.now().UTC()
	_, err := s.db.NewUpdate().Model((*models.PostImportState)(nil)).
		Set("enabled = ?", false).
		Set("history_phase = ''").
		Set("cursor = ?", "").
		Set("next_eligible_at = CASE WHEN status = ? AND next_eligible_at > ? THEN next_eligible_at ELSE NULL END", string(platform.NativePostRateLimited), now).
		Set("updated_at = ?", now).
		Where("social_account_id = ?", strings.TrimSpace(accountID)).
		Where("workspace_id = ?", strings.TrimSpace(workspaceID)).
		Exec(ctx)
	if err != nil {
		return fmt.Errorf("disable post import: %w", err)
	}
	return nil
}

func (s *Service) Status(ctx context.Context, workspaceID, accountID string) (*models.PostImportState, error) {
	state := &models.PostImportState{}
	err := s.db.NewSelect().Model(state).
		Where("social_account_id = ?", strings.TrimSpace(accountID)).
		Where("workspace_id = ?", strings.TrimSpace(workspaceID)).
		Scan(ctx)
	if err != nil {
		return nil, err
	}
	return state, nil
}

// ListImported serves the imported library from stored rows only. It makes
// no provider calls. Expired YouTube API caches are cleared before reading.
func (s *Service) ListImported(ctx context.Context, workspaceID, accountID string, limit int) ([]models.ImportedPost, error) {
	posts, _, err := s.ListImportedPage(ctx, workspaceID, accountID, "", limit)
	return posts, err
}

type importedPostCursor struct {
	PublishedAt time.Time `json:"published_at"`
	ID          string    `json:"id"`
}

func (s *Service) ListImportedPage(ctx context.Context, workspaceID, accountID, cursor string, limit int) ([]models.ImportedPost, string, error) {
	if err := dataretention.PurgeYouTube(ctx, s.db, s.now(), workspaceID, ""); err != nil {
		return nil, "", err
	}
	limit = min(max(1, limit), 100)
	var posts []models.ImportedPost
	query := s.db.NewSelect().Model(&posts).
		Where("origin = ?", platform.ImportedPostOriginExternal).
		Where("workspace_id = ?", strings.TrimSpace(workspaceID)).
		Where("social_account_id = ?", strings.TrimSpace(accountID))
	if cursor != "" {
		payload, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil {
			return nil, "", ErrInvalidCursor
		}
		var after importedPostCursor
		if json.Unmarshal(payload, &after) != nil || after.PublishedAt.IsZero() || after.ID == "" {
			return nil, "", ErrInvalidCursor
		}
		query = query.Where("(published_at < ? OR (published_at = ? AND id < ?))", after.PublishedAt, after.PublishedAt, after.ID)
	}
	err := query.Order("published_at DESC", "id DESC").Limit(limit + 1).Scan(ctx)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, "", fmt.Errorf("list imported posts: %w", err)
	}
	if len(posts) <= limit {
		return posts, "", nil
	}
	posts = posts[:limit]
	last := posts[len(posts)-1]
	payload, err := json.Marshal(importedPostCursor{PublishedAt: last.PublishedAt.UTC(), ID: last.ID})
	if err != nil {
		return nil, "", fmt.Errorf("encode imported post cursor: %w", err)
	}
	return posts, base64.RawURLEncoding.EncodeToString(payload), nil
}

type Overview struct {
	Platform   string
	Support    platform.NativePostSupport
	State      *models.PostImportState
	Posts      []models.ImportedPost
	NextCursor string
}

// ReadOverview serves account import state and stored posts without calling a
// provider. An account that has never opted in has an empty library.
func (s *Service) ReadOverview(ctx context.Context, workspaceID, accountID, cursor string, limit int) (Overview, error) {
	account, err := s.loadAccount(ctx, workspaceID, accountID)
	if err != nil {
		return Overview{}, err
	}
	state, err := s.Status(ctx, workspaceID, accountID)
	if errors.Is(err, sql.ErrNoRows) {
		state = nil
	} else if err != nil {
		return Overview{}, fmt.Errorf("read post import state: %w", err)
	}
	posts, nextCursor, err := s.ListImportedPage(ctx, workspaceID, accountID, cursor, limit)
	if err != nil {
		return Overview{}, err
	}
	return Overview{Platform: account.Platform, Support: s.support(account), State: state, Posts: posts, NextCursor: nextCursor}, nil
}

// EnqueueDue recovers import work from the stored account checkpoints. It is
// safe to run on every worker: the active-job index admits one job per account.
func (s *Service) EnqueueDue(ctx context.Context) (int, error) {
	now := s.now().UTC()
	var states []models.PostImportState
	if err := s.dueImports(s.db.NewSelect().Model(&states), now).
		Where("enabled = ?", true).
		Where("social_account_id IN (SELECT id FROM social_accounts WHERE is_active = ?)", true).
		Where("social_account_id NOT IN (SELECT dedupe_key FROM jobs WHERE type = ? AND status IN (?, ?))", JobTypeSync, jobregistry.StatusPending, jobregistry.StatusProcessing).
		Order("next_eligible_at ASC").
		Limit(dueSweepLimit).
		Scan(ctx); err != nil {
		return 0, fmt.Errorf("list due post imports: %w", err)
	}
	queued := 0
	for _, state := range states {
		inserted, err := s.enqueueSync(ctx, state.WorkspaceID, state.SocialAccountID, now)
		if err != nil {
			return queued, err
		}
		if inserted {
			queued++
		}
	}
	return queued, nil
}

func (s *Service) loadAccount(ctx context.Context, workspaceID, accountID string) (models.SocialAccount, error) {
	account, _, err := s.loadAccountGrant(ctx, workspaceID, accountID)
	return account, err
}

func (s *Service) loadAccountGrant(ctx context.Context, workspaceID, accountID string) (models.SocialAccount, bool, error) {
	account, status, err := s.readGrantStatus(ctx, workspaceID, accountID)
	return account, status == "revoked", err
}

func (s *Service) readGrantStatus(ctx context.Context, workspaceID, accountID string) (models.SocialAccount, string, error) {
	var account models.SocialAccount
	err := s.db.NewSelect().Model(&account).
		ExcludeColumn("access_token_encrypted", "refresh_token_encrypted").
		Where("id = ? AND is_active = ?", strings.TrimSpace(accountID), true).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return account, "", ErrAccountNotFound
		}
		return account, "", fmt.Errorf("load post import account: %w", err)
	}
	if workspaceID != "" && account.WorkspaceID != strings.TrimSpace(workspaceID) {
		return account, "", ErrAccountNotFound
	}
	if account.OAuthGrantID != "" {
		var grant models.OAuthGrant
		err := s.db.NewSelect().Model(&grant).Column("granted_scopes", "revoked_at", "validation_status").Where("id = ? AND workspace_id = ? AND provider = ?", account.OAuthGrantID, account.WorkspaceID, account.Platform).Scan(ctx)
		if err != nil {
			return account, "", fmt.Errorf("load post import authorization: %w", err)
		}
		account.GrantedScopes = grant.GrantedScopes
		if !grant.RevokedAt.IsZero() || grant.ValidationStatus == "revoked" {
			account.GrantedScopes = ""
			return account, "revoked", nil
		}
		return account, grant.ValidationStatus, nil
	}
	return account, "", nil
}

func (s *Service) loadState(ctx context.Context, accountID string) (*models.PostImportState, error) {
	state := &models.PostImportState{}
	err := s.db.NewSelect().Model(state).
		Where("social_account_id = ?", strings.TrimSpace(accountID)).
		Scan(ctx)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, fmt.Errorf("load post import state: %w", err)
	}
	return state, nil
}

// SyncAccount runs one bounded import cycle: at most maxPages provider reads,
// each page committed with its checkpoint so a crash resumes from the stored
// cursor on retry without duplicating committed pages.
func (s *Service) SyncAccount(ctx context.Context, workspaceID, accountID string) (err error) {
	defer func() {
		if errors.Is(err, errImportChanged) {
			err = nil
		}
	}()

	now := s.now().UTC()
	prepared, err := s.prepareSync(ctx, workspaceID, accountID, now)
	if err != nil || prepared == nil {
		return err
	}
	cursor := prepared.state.Cursor
	for pages := 0; pages < max(1, s.maxPages); pages++ {
		if reserved, err := s.reservePageRead(ctx, prepared, now); err != nil || !reserved {
			return err
		}
		page, err := prepared.reader.ListNativePosts(ctx, prepared.accessToken, platform.NativePostRequest{
			AccountID:      prepared.account.AccountID,
			AccountHandle:  prepared.account.AccountUsername,
			InstanceURL:    prepared.account.InstanceURL,
			Cursor:         cursor,
			PublishedAfter: prepared.publishedAfter,
			PageSize:       prepared.policy.PageSize,
		})
		if err != nil {
			// The reserved budget stays spent: the provider was called.
			return s.recordReadFailure(ctx, prepared.state, err, now)
		}
		unresolved, identityErr := s.unresolvedPublicationOverlap(ctx, prepared.account, page.Items, now)
		if identityErr != nil {
			return identityErr
		}
		if unresolved {
			return s.recordOutcome(ctx, prepared.state, platform.NativePostPartial, "published_identity_pending", "An OpenPost publication is still resolving its provider identity. Import will retry without guessing authorship.", now.Add(15*time.Minute), now)
		}
		page.Items = filterOwnPosts(page.Items, prepared.ownPostIDs)
		page.Revalidated = filterOwnPosts(page.Revalidated, prepared.ownPostIDs)
		if err := s.commitPage(ctx, prepared.account, prepared.state, page, now); err != nil {
			return err
		}
		cursor = prepared.state.Cursor
		if cursor == "" {
			return nil
		}
	}
	prepared.state.NextEligibleAt = now.Add(s.discoveryCadence(prepared.account.Platform))
	if prepared.state.HistoryPhase == historyRunning {
		// Continue on the next worker sweep while the daily budget permits.
		prepared.state.NextEligibleAt = now
		if prepared.state.ReadBudgetUsed >= prepared.policy.ReadRequestsPerDay {
			prepared.state.NextEligibleAt = nextUTCDay(now)
		}
	}
	prepared.state.LastAttemptedAt = now
	prepared.state.UpdatedAt = now
	return s.saveState(ctx, prepared.state)
}

func (s *Service) reservePageRead(ctx context.Context, prepared *syncPreparation, now time.Time) (bool, error) {
	if allowed, err := s.recheckPageAccess(ctx, prepared, now); err != nil || !allowed {
		return false, err
	}
	cost := 1
	if estimator, ok := prepared.reader.(platform.NativePostReadEstimator); ok {
		cost = max(1, estimator.NativePostReadCost(platform.NativePostRequest{PageSize: prepared.policy.PageSize, Cursor: prepared.state.Cursor}))
	}
	reserved := s.reserveBudget(prepared.state, prepared.policy.ReadRequestsPerDay, cost, now)
	if err := s.persistBudget(ctx, prepared.state, now); err != nil {
		return false, err
	}
	if !reserved {
		return false, s.recordOutcome(ctx, prepared.state, platform.NativePostCostLimited,
			"provider_read_budget_exhausted", "The provider read budget for today is exhausted.", nextUTCDay(now), now)
	}
	return true, nil
}

// Refresh can replace the grant or narrow its permissions. Re-read before
// every page, including the first one after token acquisition. persistBudget
// then checks that the same activation is still enabled before any I/O.
func (s *Service) recheckPageAccess(ctx context.Context, prepared *syncPreparation, now time.Time) (bool, error) {
	prior := prepared.account
	current, grantStatus, err := s.readGrantStatus(ctx, prior.WorkspaceID, prior.ID)
	if errors.Is(err, ErrAccountNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if current.Platform != prior.Platform || current.OAuthGrantID != prior.OAuthGrantID ||
		current.AccountID != prior.AccountID || current.InstanceURL != prior.InstanceURL ||
		current.CapabilityState != prior.CapabilityState {
		return false, s.recordOutcome(ctx, prepared.state, platform.NativePostPermissionRequired,
			"account_changed", "The connected account changed during import.", now.Add(permissionRetry), now)
	}
	if (current.OAuthGrantID != "" && grantStatus != "valid") || !s.support(current).Supported {
		return false, s.recordOutcome(ctx, prepared.state, platform.NativePostPermissionRequired,
			"grant_unavailable", "Reconnect this account with permission to read posts.", now.Add(permissionRetry), now)
	}
	if blocked, err := s.discoveryBlocked(ctx, current, now); err != nil || blocked {
		return false, err
	}
	prepared.account = current
	return true, nil
}

func (s *Service) finishSync(state *models.PostImportState, coverage platform.NativePostStatus, now time.Time) {
	state.Cursor = ""
	state.InitialFinishedAt = coalesceTime(state.InitialFinishedAt, now)
	state.LastSuccessAt = coalesceTime(state.CycleStartedAt, now)
	state.CycleStartedAt = time.Time{}
	state.Status = string(coverage)
	state.FailureCode = ""
	state.FailureMessage = ""
	state.NextEligibleAt = now.Add(s.discoveryCadence(state.Platform))
	switch state.HistoryPhase {
	case historyQueued:
		state.HistoryPhase = historyRunning
		state.Status = string(platform.NativePostPartial)
		state.NextEligibleAt = now
	case historyRunning:
		state.HistoryPhase = historyComplete
	}
}

type syncPreparation struct {
	account        models.SocialAccount
	state          *models.PostImportState
	policy         Policy
	reader         platform.NativePostReader
	accessToken    string
	publishedAfter time.Time
	ownPostIDs     map[string]struct{}
}

// prepareSync resolves the reader, credentials, and window for one import
// cycle. A nil preparation with a nil error means the account is not due;
// every recorded outcome leaves the account connected.
func (s *Service) prepareSync(ctx context.Context, workspaceID, accountID string, now time.Time) (*syncPreparation, error) {
	account, state, policy, proceed, err := s.loadImportEligibility(ctx, workspaceID, accountID, now)
	if err != nil || !proceed {
		return nil, err
	}
	reader, ok := s.reader(account)
	if !ok {
		return nil, s.recordOutcome(ctx, state, platform.NativePostUnsupported,
			"native_read_not_supported", "This provider does not expose native post reads in OpenPost.", now.Add(routineCadence), now)
	}
	if s.tokens == nil {
		return nil, s.recordOutcome(ctx, state, platform.NativePostFailed,
			"token_source_missing", "Post imports are not configured on this instance.", now.Add(failureBackoff), now)
	}
	accessToken, err := s.tokens.GetValidAccessToken(ctx, account.ID)
	if err != nil || strings.TrimSpace(accessToken) == "" {
		// A failed token read is recorded on the import checkpoint. The
		// account itself stays connected; imports never disconnect.
		return nil, s.recordOutcome(ctx, state, platform.NativePostPermissionRequired,
			"account_token_unavailable", "Reconnect this account to continue importing native posts.", now.Add(permissionRetry), now)
	}
	publishedAfter := state.ImportWatermark
	if state.HistoryPhase == historyRunning {
		publishedAfter = time.Time{}
	} else if !state.InitialFinishedAt.IsZero() && !state.LastSuccessAt.IsZero() {
		publishedAfter = state.LastSuccessAt.Add(-watermarkOverlap)
		if publishedAfter.Before(state.ImportWatermark) {
			publishedAfter = state.ImportWatermark
		}
	}
	if state.Cursor == "" {
		state.CycleStartedAt = now
	}
	ownPostIDs, err := s.openPostPublishedIDs(ctx, account)
	if err != nil {
		return nil, err
	}
	return &syncPreparation{
		account:        account,
		state:          state,
		policy:         policy,
		reader:         reader,
		accessToken:    accessToken,
		publishedAfter: publishedAfter,
		ownPostIDs:     ownPostIDs,
	}, nil
}

// loadImportEligibility centralizes the import gates: explicit opt-in,
// read-cost policy, provider support, and cadence. Proceed is false when the
// account is not due or when an outcome was already recorded; a recorded
// outcome surfaces as a nil error so the job does not retry a settled state.
func (s *Service) loadImportEligibility(ctx context.Context, workspaceID, accountID string, now time.Time) (models.SocialAccount, *models.PostImportState, Policy, bool, error) {
	account, revoked, err := s.loadAccountGrant(ctx, workspaceID, accountID)
	if err != nil {
		return account, nil, Policy{}, false, err
	}
	state, err := s.loadState(ctx, account.ID)
	if err != nil {
		return account, nil, Policy{}, false, err
	}
	if state == nil || !state.Enabled {
		return account, state, Policy{}, false, nil
	}
	if expired, err := dataretention.ExpireYouTubeImportCursor(ctx, s.db, now, *state); expired || err != nil {
		return account, state, Policy{}, false, err
	}
	policy := s.policy(account.Platform)
	if allowed, err := s.checkImportProvider(ctx, account, state, revoked, policy, now); err != nil || !allowed {
		return account, state, policy, false, err
	}
	if due, err := s.discoveryDue(ctx, state, now); err != nil || !due {
		return account, state, policy, false, err
	}
	if blocked, err := s.discoveryBlocked(ctx, account, now); err != nil || blocked {
		return account, state, policy, false, err
	}
	return account, state, policy, true, nil
}

func (s *Service) checkImportProvider(ctx context.Context, account models.SocialAccount, state *models.PostImportState, revoked bool, policy Policy, now time.Time) (bool, error) {
	if state.Status == string(platform.NativePostRateLimited) && state.NextEligibleAt.After(now) {
		return false, nil
	}
	if revoked {
		return false, s.recordOutcome(ctx, state, platform.NativePostPermissionRequired,
			"grant_revoked", "Reconnect this account to continue importing native posts.", now.Add(permissionRetry), now)
	}
	if state.HistoryPhase == historyRunning && !s.hasConfiguredProvider(account) {
		return false, s.recordOutcome(ctx, state, platform.NativePostUnsupported,
			"native_read_not_configured", "The provider is unavailable for historical imports.", now.Add(routineCadence), now)
	}
	if policy.ReadRequestsPerDay <= 0 {
		return false, s.recordOutcome(ctx, state, platform.NativePostCostLimited,
			"provider_read_budget_disabled", "Native reads are disabled by the provider read-cost policy.", nextUTCDay(now), now)
	}
	support := s.support(account)
	if !support.Supported {
		status := platform.NativePostUnsupported
		if len(platform.MissingAnalyticsScopes(account.GrantedScopes, support.RequiredScopes)) > 0 {
			status = platform.NativePostPermissionRequired
		}
		reason := strings.TrimSpace(support.UnavailableReason)
		if reason == "" {
			reason = "This provider does not expose native post reads in OpenPost."
		}
		return false, s.recordOutcome(ctx, state, status,
			"native_read_not_supported", boundedOutcomeMessage(reason), now.Add(routineCadence), now)
	}
	return true, nil
}

// filterOwnPosts drops native items OpenPost already published (matched by
// the rendition's provider post ID). This is the loop guard: our own posts
// can never re-enter the library as external rows.
func filterOwnPosts(items []platform.NativePostItem, own map[string]struct{}) []platform.NativePostItem {
	if len(own) == 0 {
		return items
	}
	kept := items[:0]
	for _, item := range items {
		isOwn := false
		for _, identity := range append([]string{strings.TrimSpace(item.ProviderPostID)}, item.IdentityAliases...) {
			if _, exists := own[strings.TrimSpace(identity)]; exists {
				isOwn = true
				break
			}
		}
		if isOwn {
			continue
		}
		kept = append(kept, item)
	}
	return kept
}

func (s *Service) openPostPublishedIDs(ctx context.Context, account models.SocialAccount) (map[string]struct{}, error) {
	var externalIDs []string
	err := s.db.NewSelect().
		Model((*models.Rendition)(nil)).
		Column("external_id").
		Where("social_account_id = ?", account.ID).
		Where("external_id <> ''").
		Scan(ctx, &externalIDs)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("load published post IDs: %w", err)
	}
	var segmentIDs []string
	err = s.db.NewSelect().Model((*models.RenditionSegment)(nil)).ColumnExpr("rendition_segment.external_id").Join("JOIN renditions AS r ON r.id = rendition_segment.rendition_id").Where("r.social_account_id = ? AND rendition_segment.external_id <> ''", account.ID).Scan(ctx, &segmentIDs)
	if err != nil {
		return nil, fmt.Errorf("load published segment IDs: %w", err)
	}
	var deliveryIDs []string
	err = s.db.NewSelect().Model((*models.ProviderDelivery)(nil)).Column("external_id").Where("social_account_id = ? AND external_id <> ''", account.ID).Scan(ctx, &deliveryIDs)
	if err != nil {
		return nil, fmt.Errorf("load provider delivery IDs: %w", err)
	}
	allIDs := make([]string, 0, len(externalIDs)+len(segmentIDs)+len(deliveryIDs))
	allIDs = append(allIDs, externalIDs...)
	allIDs = append(allIDs, segmentIDs...)
	allIDs = append(allIDs, deliveryIDs...)
	own := make(map[string]struct{}, len(allIDs))
	for _, id := range allIDs {
		trimmed := strings.TrimSpace(id)
		if trimmed == "" {
			continue
		}
		own[trimmed] = struct{}{}
		if identity := platform.NativePostPublishedIdentity(account.Platform, trimmed); identity != "" {
			own[identity] = struct{}{}
		}
	}

	return own, nil
}

func (s *Service) pageCheckpoint(state *models.PostImportState, page platform.NativePostPage, now time.Time) models.PostImportState {
	next := *state
	next.Cursor = strings.TrimSpace(page.NextCursor)
	next.Status = string(platform.NativePostPartial)
	next.FailureCode = ""
	next.FailureMessage = ""
	next.LastAttemptedAt = now
	next.UpdatedAt = now
	if next.Cursor == "" {
		s.finishSync(&next, coverageStatus(page.Coverage), now)
	} else if s.sampleFirstPage(state, now) {
		next.Cursor = ""
		next.CycleStartedAt = time.Time{}
		next.NextEligibleAt = now.Add(discoveryInterval)
	}
	return next
}

// The final page, including its empty cursor, is durable only together with
// the successful checkpoint. A failed checkpoint rolls back every page row.
func (s *Service) commitPage(ctx context.Context, account models.SocialAccount, state *models.PostImportState, page platform.NativePostPage, now time.Time) error {
	next := s.pageCheckpoint(state, page, now)
	renew := account.Platform == "youtube" && s.adaptiveRefresh.Load()
	err := s.db.RunInTx(ctx, &sql.TxOptions{}, func(txCtx context.Context, tx bun.Tx) error {
		if renew {
			if err := renewYouTubeInventory(txCtx, tx, account, page.Revalidated, now); err != nil {
				return err
			}
		}
		if account.Platform == "threads" && len(page.RepostIDs) > 0 {
			_, err := tx.NewUpdate().Model((*models.ImportedPost)(nil)).
				Set("origin = ?, updated_at = ?", platform.ImportedPostOriginRepost, now).
				Where("workspace_id = ? AND social_account_id = ? AND platform = ?", account.WorkspaceID, account.ID, account.Platform).
				Where("origin = ? AND provider_post_id IN (?)", platform.ImportedPostOriginExternal, bun.List(page.RepostIDs)).
				Exec(txCtx)
			if err != nil {
				return fmt.Errorf("classify imported reposts: %w", err)
			}
		}
		for _, item := range page.Items {
			if item.PublishedAt.IsZero() || (state.HistoryPhase != historyRunning && !item.PublishedAt.After(state.ImportWatermark)) {
				continue
			}
			item, err := platform.NormalizeNativePostItem(item)
			if err != nil {
				return err
			}
			row := &models.ImportedPost{
				ID:               uuid.NewString(),
				WorkspaceID:      account.WorkspaceID,
				SocialAccountID:  account.ID,
				Platform:         account.Platform,
				ProviderPostID:   item.ProviderPostID,
				ProviderParentID: item.ProviderParentID,
				Title:            item.Title,
				Text:             item.Text,
				ExternalURL:      item.ExternalURL,
				PublishedAt:      item.PublishedAt.UTC(),
				Origin:           platform.ImportedPostOriginExternal,
				FirstSeenAt:      now,
				LastSeenAt:       now,
				CreatedAt:        now,
				UpdatedAt:        now,
			}
			if err := storeObservation(txCtx, tx, row, renew); err != nil {
				return fmt.Errorf("store imported post: %w", err)
			}
			next.InitialItemsSeen++
		}
		result, err := tx.NewUpdate().Model(&next).WherePK().Where("enabled = ? AND import_watermark = ?", true, state.ImportWatermark).Exec(txCtx)
		return importUpdateResult(result, err)
	})
	if err != nil {
		return err
	}
	*state = next
	return nil
}

func storeObservation(ctx context.Context, tx bun.Tx, row *models.ImportedPost, renew bool) error {
	upsert := tx.NewInsert().Model(row).On("CONFLICT (social_account_id, provider_post_id) DO UPDATE").
		Set("last_seen_at = EXCLUDED.last_seen_at, updated_at = EXCLUDED.updated_at")
	if renew {
		upsert = upsert.Set("title = EXCLUDED.title, text = EXCLUDED.text, external_url = EXCLUDED.external_url, published_at = EXCLUDED.published_at").
			Where("?TableAlias.workspace_id = EXCLUDED.workspace_id AND ?TableAlias.platform = EXCLUDED.platform AND ?TableAlias.origin = EXCLUDED.origin")
	}
	_, err := upsert.Exec(ctx)
	return err
}

// reserveBudget spends read budget for the current UTC day. The budget is a
// UTC-day fence, like the X engagement read budget: an exhausted budget is
// retried at nextUTCDay, so it has to be fresh by then. A window rolling 24
// hours from the first read was still spent at that midnight and pushed the
// account back another full day.
func (s *Service) reserveBudget(state *models.PostImportState, dailyLimit, cost int, now time.Time) bool {
	if state.ReadBudgetStart.IsZero() || !utcDay(state.ReadBudgetStart).Equal(utcDay(now)) {
		state.ReadBudgetStart = now
		state.ReadBudgetUsed = 0
	}
	if state.ReadBudgetUsed+cost > dailyLimit {
		return false
	}
	state.ReadBudgetUsed += cost
	return true
}

func (s *Service) persistBudget(ctx context.Context, state *models.PostImportState, now time.Time) error {
	state.UpdatedAt = now
	result, err := s.db.NewUpdate().Model(state).
		Set("read_budget_start = ?", state.ReadBudgetStart).
		Set("read_budget_used = ?", state.ReadBudgetUsed).
		Set("updated_at = ?", now).
		WherePK().
		Where("enabled = ? AND import_watermark = ?", true, state.ImportWatermark).
		Exec(ctx)
	return importUpdateResult(result, err)
}

func (s *Service) saveState(ctx context.Context, state *models.PostImportState) error {
	state.UpdatedAt = s.now().UTC()
	result, err := s.db.NewUpdate().Model(state).WherePK().Where("enabled = ? AND import_watermark = ?", true, state.ImportWatermark).Exec(ctx)
	return importUpdateResult(result, err)
}

func (s *Service) recordOutcome(ctx context.Context, state *models.PostImportState, status platform.NativePostStatus, code, message string, eligibleAt, now time.Time) error {
	state.Status = string(status)
	state.FailureCode = strings.TrimSpace(code)
	state.FailureMessage = boundedOutcomeMessage(message)
	state.LastAttemptedAt = now
	state.NextEligibleAt = eligibleAt
	state.UpdatedAt = now
	if status == platform.NativePostComplete || (status == platform.NativePostPartial && code == "") {
		state.FailureCode = ""
		state.FailureMessage = ""
	}
	return s.saveState(ctx, state)
}

func importUpdateResult(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return errImportChanged
	}
	return nil
}

func (s *Service) recordReadFailure(ctx context.Context, state *models.PostImportState, err error, now time.Time) error {
	var nativeErr *platform.NativePostError
	if errors.As(err, &nativeErr) {
		switch nativeErr.Status {
		case platform.NativePostPermissionRequired:
			return s.recordOutcome(ctx, state, nativeErr.Status, firstNonEmpty(nativeErr.Code, "permission_required"),
				"Reconnect this account to continue importing native posts.", now.Add(permissionRetry), now)
		case platform.NativePostRateLimited:
			retryAfter := max(nativeErr.RetryAfter, time.Minute)
			return s.recordOutcome(ctx, state, nativeErr.Status, firstNonEmpty(nativeErr.Code, "rate_limited"),
				"The provider is rate limiting. OpenPost will retry.", now.Add(retryAfter), now)
		case platform.NativePostCostLimited:
			return s.recordOutcome(ctx, state, nativeErr.Status, firstNonEmpty(nativeErr.Code, "cost_limited"),
				"Native reads are disabled by the provider read-cost policy.", nextUTCDay(now), now)
		case platform.NativePostUnsupported:
			return s.recordOutcome(ctx, state, nativeErr.Status, firstNonEmpty(nativeErr.Code, "native_read_not_supported"),
				"This provider does not expose native post reads in OpenPost.", now.Add(routineCadence), now)
		default:
			return s.recordOutcome(ctx, state, platform.NativePostFailed, firstNonEmpty(nativeErr.Code, "provider_error"),
				"The provider is temporarily unavailable. OpenPost will retry.", now.Add(failureBackoff), now)
		}
	}
	return s.recordOutcome(ctx, state, platform.NativePostFailed, "provider_error",
		"The provider is temporarily unavailable. OpenPost will retry.", now.Add(failureBackoff), now)
}

func (s *Service) enqueueSync(ctx context.Context, workspaceID, accountID string, now time.Time) (bool, error) {
	payload := fmt.Sprintf(`{"workspace_id":%q,"social_account_id":%q}`, workspaceID, accountID)
	job, err := jobregistry.NewJob(JobTypeSync, payload, now)
	if err != nil {
		return false, err
	}
	job.ScopeID = workspaceID
	job.DedupeKey = accountID
	result, err := s.db.NewInsert().Model(job).On("CONFLICT DO NOTHING").Exec(ctx)
	if err != nil {
		return false, fmt.Errorf("enqueue post import sync: %w", err)
	}
	rows, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return rows > 0, nil
}

func utcDay(t time.Time) time.Time {
	return t.UTC().Truncate(24 * time.Hour)
}

func nextUTCDay(now time.Time) time.Time {
	next := now.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
	if !next.After(now.UTC()) {
		return now.UTC().Add(time.Minute)
	}
	return next
}

func coverageStatus(status platform.NativePostStatus) platform.NativePostStatus {
	switch status {
	case platform.NativePostComplete, platform.NativePostPartial:
		return status
	default:
		return platform.NativePostPartial
	}
}

func boundedOutcomeMessage(message string) string {
	const limit = 500
	runes := []rune(strings.TrimSpace(message))
	if len(runes) <= limit {
		return string(runes)
	}
	return string(runes[:limit])
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if trimmed := strings.TrimSpace(value); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func coalesceTime(primary, fallback time.Time) time.Time {
	if !primary.IsZero() {
		return primary
	}
	return fallback
}

// Hold the page when a provider could expose a public object whose durable
// OpenPost receipt has not resolved its identity. Never infer authorship from text.
func (s *Service) unresolvedPublicationOverlap(ctx context.Context, account models.SocialAccount, items []platform.NativePostItem, now time.Time) (bool, error) {
	if len(items) == 0 || (account.Platform != "instagram" && account.Platform != "tiktok") {
		return false, nil
	}
	var receipts []models.ProviderDelivery
	err := s.db.NewSelect().Model(&receipts).Where("social_account_id = ?", account.ID).Where("external_id = '' OR provider = ?", "tiktok").Where("state IN (?)", bun.List([]string{"processing", "ambiguous", "manual_resolution", "awaiting_user", "live"})).Where("current_attempt_created_at >= ?", now.AddDate(0, 0, -30)).Scan(ctx)
	if err != nil {
		return false, fmt.Errorf("load unresolved publication identities: %w", err)
	}
	for _, receipt := range receipts {
		if receipt.ExternalID != "" && isTikTokPublicPostID(receipt.ExternalID) {
			continue
		}
		start := receipt.CurrentAttemptCreatedAt
		if start.IsZero() {
			start = receipt.CreatedAt
		}
		end := receipt.UpdatedAt
		if receipt.State == "processing" || receipt.State == "awaiting_user" {
			end = now
		}
		for _, item := range items {
			if !item.PublishedAt.IsZero() && !item.PublishedAt.Before(start.Add(-time.Minute)) && !item.PublishedAt.After(end.Add(time.Minute)) {
				return true, nil
			}
		}
	}
	return false, nil
}

func isTikTokPublicPostID(value string) bool {
	if len(value) == 0 || len(value) > 32 {
		return false
	}
	for _, char := range value {
		if char < '0' || char > '9' {
			return false
		}
	}
	return true
}
