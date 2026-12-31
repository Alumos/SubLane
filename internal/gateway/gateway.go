package gateway

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/murongg/SubLane/internal/accounts"
	"github.com/murongg/SubLane/internal/content"
	"github.com/murongg/SubLane/internal/groups"
	"github.com/murongg/SubLane/internal/logging"
	"github.com/murongg/SubLane/internal/metrics"
	"github.com/murongg/SubLane/internal/pricing"
	"github.com/murongg/SubLane/internal/storage/db"
	"github.com/murongg/SubLane/internal/timezone"
	"github.com/murongg/SubLane/internal/upstream"
)

var (
	ErrAffinityUnavailable = errors.New("conversation_account_unavailable")
	ErrModelConflict       = errors.New("conversation_model_conflict")
	ErrNoAccount           = errors.New("no_accounts_available")
	ErrBusy                = errors.New("gateway_busy")
	ErrAffinityLimit       = errors.New("conversation_limit")
)

type Kind uint8

const (
	Responses Kind = iota
	Chat
	Compact
	Messages
	Gemini
	GeminiStream
	Images
	ImageEdits
)

func (k Kind) IsGemini() bool { return k == Gemini || k == GeminiStream }

// IsImage reports OpenAI Images requests, which only Codex subscriptions can serve.
func (k Kind) IsImage() bool { return k == Images || k == ImageEdits }

// codexOnly kinds are served by native Codex endpoints without protocol translation.
func (k Kind) codexOnly() bool { return k == Compact || k.IsImage() }

type Service struct {
	telemetry          *metrics.Collector
	db                 *sql.DB
	queries            *db.Queries
	accounts           *accounts.Service
	tenantID           int64
	provider           *upstream.Client
	slots              chan struct{}
	mu                 sync.Mutex
	next               map[string]int
	health             map[string]*Runtime
	modelHealth        map[modelKey]*modelRuntime
	memberActive       map[int64]int64
	waiting            map[int64]int
	capacityChanged    map[int64]chan struct{}
	accountWaitTimeout time.Duration
	policy             Policy
	now                func() time.Time
	runContext         context.Context
	stopRuntime        context.CancelFunc
	workers            sync.WaitGroup
	closed             bool
	allocationsReady   bool
	failedSettlements  []*observation
	sequence           int64
	usage              *usageCache
	catalog            *catalogCache
	pricing            *pricing.Service
	timeZone           *timezone.Service
	content            *content.Service
}

func (s *Service) SetContent(rules *content.Service) { s.content = rules }

func (s *Service) SetTimeZone(zone *timezone.Service) { s.timeZone = zone }
func (s *Service) location() *time.Location {
	if s.timeZone == nil {
		return time.UTC
	}
	return s.timeZone.Location()
}

func New(ctx context.Context, connection *sql.DB, accounts *accounts.Service, provider *upstream.Client, catalogs ...*pricing.Service) *Service {
	return NewForTenant(ctx, connection, accounts, provider, 1, catalogs...)
}

func NewForTenant(ctx context.Context, connection *sql.DB, accounts *accounts.Service, provider *upstream.Client, tenantID int64, catalogs ...*pricing.Service) *Service {
	return NewForTenantWithPolicy(ctx, connection, accounts, provider, tenantID, DefaultPolicy(), catalogs...)
}

func NewForTenantWithPolicy(ctx context.Context, connection *sql.DB, accounts *accounts.Service, provider *upstream.Client, tenantID int64, policy Policy, catalogs ...*pricing.Service) *Service {
	runContext, stopRuntime := context.WithCancel(ctx)
	var catalog *pricing.Service
	if len(catalogs) > 0 {
		catalog = catalogs[0]
	}
	return &Service{memberActive: make(map[int64]int64), waiting: make(map[int64]int), capacityChanged: make(map[int64]chan struct{}), accountWaitTimeout: policy.QueueTimeout, policy: policy, next: make(map[string]int), health: make(map[string]*Runtime), modelHealth: make(map[modelKey]*modelRuntime), now: time.Now, runContext: runContext, stopRuntime: stopRuntime, db: connection, queries: db.New(connection), accounts: accounts, tenantID: tenantID, provider: provider, slots: make(chan struct{}, policy.Capacity), usage: newUsageCache(ctx), catalog: newCatalogCache(ctx), pricing: catalog}
}

func (s *Service) Acquire() (func(), error) {
	select {
	case s.slots <- struct{}{}:
		return func() { <-s.slots }, nil
	default:
		return nil, ErrBusy
	}
}

func (s *Service) MaxRequestBody() int64 {
	return s.provider.MaxRequestBody()
}

// prepareClaudeEgressBlocks evaluates cached Cloudflare egress verdicts for Claude accounts
// outside of any SQLite transaction so selection never opens a second DB connection under tx.
func (s *Service) prepareClaudeEgressBlocks(ctx context.Context, provider string, kind Kind) map[string]error {
	if s.provider == nil || s.provider.EgressGuard() == nil || !s.provider.EgressGuard().HasReports() {
		return nil
	}
	if (provider != "" && provider != "claude") || kind.codexOnly() || kind.IsGemini() || kind.IsImage() {
		return nil
	}
	antiBan, err := s.accounts.ClaudeAntiBan(ctx)
	if err != nil || antiBan.EgressGuardMode != "block" {
		return nil
	}
	rows, err := s.queries.ListAccounts(ctx, s.tenantID)
	if err != nil {
		return nil
	}
	var blocked map[string]error
	for _, acc := range rows {
		if acc.Provider != "claude" {
			continue
		}
		proxyID := ""
		if acc.ProxyID != nil {
			proxyID = *acc.ProxyID
		}
		if err := s.claudeAccountEgressWithConfig(ctx, acc.ID, proxyID, antiBan, false); err != nil {
			if blocked == nil {
				blocked = make(map[string]error)
			}
			blocked[acc.ID] = err
		}
	}
	return blocked
}

// checkClaudeAccountEgress evaluates the cached workspace egress guard verdict (used during
// selection filtering to avoid probing unselected accounts).
func (s *Service) checkClaudeAccountEgress(ctx context.Context, accountID, proxyID string) error {
	return s.claudeAccountEgress(ctx, accountID, proxyID, false)
}

// verifyClaudeAccountEgress runs a real-time pre-flight /cdn-cgi/trace check when the cached
// verdict is missing or stale, blocking the session before any credentials or payload leave SubLane.
func (s *Service) verifyClaudeAccountEgress(ctx context.Context, accountID, proxyID string) error {
	return s.claudeAccountEgress(ctx, accountID, proxyID, true)
}

func (s *Service) claudeAccountEgress(ctx context.Context, accountID, proxyID string, live bool) error {
	if s.provider == nil || s.provider.EgressGuard() == nil {
		return nil
	}
	antiBan, err := s.accounts.ClaudeAntiBan(ctx)
	if err != nil {
		return &upstream.ClaudeGuardError{
			Status:  http.StatusServiceUnavailable,
			Code:    "egress_blocked",
			Message: "Upstream traffic blocked by egress guard: failed to load workspace policy.",
		}
	}
	return s.claudeAccountEgressWithConfig(ctx, accountID, proxyID, antiBan, live)
}

func (s *Service) claudeAccountEgressWithConfig(ctx context.Context, accountID, proxyID string, antiBan accounts.ClaudeAntiBanConfig, live bool) error {
	if s.provider == nil || s.provider.EgressGuard() == nil || antiBan.EgressGuardMode == "off" {
		return nil
	}
	proxyURL := ""
	if proxyID != "" {
		resolved, pErr := s.accounts.ProxyURL(ctx, proxyID)
		if pErr != nil {
			if antiBan.EgressGuardMode == "block" {
				return &upstream.ClaudeGuardError{
					Status:  http.StatusServiceUnavailable,
					Code:    "egress_blocked",
					Message: "Upstream traffic blocked by egress guard: bound proxy could not be started or resolved.",
					Detail:  pErr.Error(),
				}
			}
		} else {
			proxyURL = resolved
		}
	}
	var profile accounts.ClientProfile
	if p, err := s.accounts.ClientProfileOf(ctx, accountID); err == nil {
		profile = p
	}
	key := upstream.EgressTenantProxyKey(s.tenantID, proxyURL)
	if live {
		return s.provider.EgressGuard().EnsureFreshCheck(ctx, key, proxyURL, antiBan, profile)
	}
	return s.provider.EgressGuard().Check(key, antiBan, profile)
}

// RefreshForImport completes a partial subscription credential (e.g., refresh_token-only
// CPA or Sub2API export) through the provider's OAuth refresh endpoint while enforcing
// Claude's live egress guard on the target proxy before any credential leaves SubLane.
func (s *Service) RefreshForImport(ctx context.Context, partial accounts.Credential, proxyID, replaceID string) (accounts.Credential, error) {
	if s.provider == nil {
		return accounts.Credential{}, upstream.ErrUpstream
	}
	if partial.Kind() == "claude" {
		if err := s.verifyClaudeAccountEgress(ctx, replaceID, proxyID); err != nil {
			return accounts.Credential{}, err
		}
	}
	return s.provider.Refresh(ctx, partial)
}

func claudeKeySeed(keyID, userID int64) string {
	return fmt.Sprintf("key:%d:user:%d", keyID, userID)
}

// CountTokens forwards POST /v1/messages/count_tokens to a healthy Claude account in the caller's
// pool without creating conversation affinity or charging generation tokens.
func (s *Service) CountTokens(ctx context.Context, userID, groupID int64, raw []byte, headers http.Header) (*http.Response, error) {
	if err := upstream.ValidateCountTokens(raw, s.MaxRequestBody()); err != nil {
		return nil, err
	}
	var input map[string]json.RawMessage
	if json.Unmarshal(raw, &input) != nil || input == nil {
		return nil, upstream.ErrInput
	}
	var model string
	if json.Unmarshal(input["model"], &model) != nil || !safeModel.MatchString(model) {
		return nil, upstream.ErrInput
	}
	if s.content != nil {
		if _, err := s.content.Check(ctx, raw, s.MaxRequestBody()); err != nil {
			return nil, err
		}
	}
	antiBan, err := s.accounts.ClaudeAntiBan(ctx)
	if err != nil {
		return nil, &upstream.ClaudeGuardError{
			Status:  http.StatusServiceUnavailable,
			Code:    "policy_unavailable",
			Message: "Failed to load Claude workspace policy.",
		}
	}
	if cleaned, findings, err := upstream.ScanClaudeStego(raw, antiBan.StegoMode); err != nil {
		return nil, err
	} else if len(findings) > 0 {
		logging.From(ctx).Warn("claude stego marker handled on count_tokens", "mode", antiBan.StegoMode, "findings", len(findings))
		raw = cleaned
		_ = json.Unmarshal(raw, &input)
	}
	identity, _ := ctx.Value(requestKey{}).(requestIdentity)
	keyMode := antiBan.EffectiveKeyMode(identity.KeyID)
	if keyMode == "claude_code" {
		if ok, missing := upstream.CheckClaudeCodeHeaders(headers); !ok {
			return nil, upstream.GuardRejectedHeaderError(missing)
		}
		if antiBan.IdentityMode != "log" && antiBan.IdentityMode != "off" {
			if err := upstream.CheckClaudeBodyIdentity(raw, antiBan.IdentityMode); err != nil {
				return nil, err
			}
		}
	}
	providerFilter, targetModel := groups.SplitModel(model)
	if targetModel == "" || len(targetModel) > 128 {
		return nil, upstream.ErrInput
	}
	if providerFilter != "" && providerFilter != "claude" {
		return nil, upstream.ErrInput
	}
	policy, err := s.modelPolicy(ctx, userID, groupID)
	if err != nil {
		return nil, err
	}
	if !policy.AllowsResource("claude", targetModel) {
		return nil, ErrModelNotAllowed
	}
	session, fromMetadata, err := requestSession(headers, input, Messages)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	if err := s.admitMember(ctx, userID); err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.memberActive[userID] > 0 {
			s.memberActive[userID]--
		}
		s.mu.Unlock()
	}()
	allowed, err := poolAccounts(ctx, s.queries, userID, groupID)
	if err != nil {
		return nil, err
	}
	rows, err := s.queries.ListAccounts(ctx, s.tenantID)
	if err != nil {
		return nil, err
	}
	nowUnix := s.now().Unix()
	hints := requestStickyHints(headers, input, Messages, session, fromMetadata)
	scope := providerFilter
	if scope == "" {
		scope = "auto"
	}
	match, err := lookupSession(ctx, s.queries, db.ListSessionAffinitiesParams{UserID: userID, GroupID: groupID, Now: nowUnix}, scope, session, hints, policy.Routing.SessionSticky)
	if err != nil {
		return nil, err
	}
	// Try the conversation's account first, subject to all normal count checks.
	if match.binding != nil {
		for i, row := range rows {
			if row.ID == match.binding.AccountID {
				copy(rows[1:i+1], rows[:i])
				rows[0] = row
				break
			}
		}
	}
	var candidate string
	var egressErr error
	for _, row := range rows {
		if !allowed[row.ID] || row.Provider != "claude" || !row.Enabled || row.Status == "reauth_required" {
			continue
		}
		s.mu.Lock()
		st := s.health[row.ID]
		unhealthy := st != nil && (st.CooldownUntil > nowUnix || (row.MaxConcurrency > 0 && st.InFlight >= row.MaxConcurrency))
		s.mu.Unlock()
		if unhealthy {
			continue
		}
		proxyID := ""
		if row.ProxyID != nil {
			proxyID = *row.ProxyID
		}
		if err := s.claudeAccountEgressWithConfig(ctx, row.ID, proxyID, antiBan, true); err != nil {
			egressErr = err
			continue
		}
		candidate = row.ID
		break
	}
	if candidate == "" {
		if egressErr != nil {
			return nil, egressErr
		}
		return nil, ErrNoAccount
	}
	var strip map[stateDigest]bool
	if binding := match.binding; binding != nil {
		if candidate == binding.AccountID {
			strip = decodeForeignState(binding.ForeignState)
		} else {
			var ok bool
			strip, _, ok = newQuotaFailover(input, Messages).stateForMove(binding.ForeignState)
			if !ok {
				return nil, ErrAffinityUnavailable
			}
		}
	}
	if targetModel != model || len(strip) > 0 {
		input["model"], _ = json.Marshal(targetModel)
		if err := stripForeignState(input, strip); err != nil {
			return nil, upstream.ErrInput
		}
		raw, err = json.Marshal(input)
		if err != nil {
			return nil, upstream.ErrInput
		}
	}
	credential, err := s.accounts.Prepare(ctx, candidate, s.provider.Refresh)
	if err != nil {
		return nil, err
	}
	seenVer := upstream.ExtractClaudeClientVersion(headers.Get("User-Agent"))
	pinnedVer, needPin := accounts.PickMonotonicVersion(credential.Profile.CCVersion, seenVer)
	if needPin {
		if v, pErr := s.accounts.PinClaudeCCVersion(ctx, candidate, seenVer); pErr == nil && v != "" {
			pinnedVer = v
		}
	}
	deviceID, _, _ := s.accounts.ResolveClaudeDeviceID(ctx, credential)
	keySeed := claudeKeySeed(identity.KeyID, userID)
	sid, _ := upstream.ResolveClaudeSessionID(nil, headers, raw, keySeed, candidate, antiBan.SessionIDTTLSec)
	countCtx := upstream.WithClaudeExecution(ctx, upstream.ClaudeExecutionOptions{
		Config:        antiBan,
		KeySeed:       keySeed,
		KeyMode:       keyMode,
		PinnedVersion: pinnedVer,
		DeviceID:      deviceID,
		AccountUUID:   accounts.ClaudeAccountUUID(credential),
		AccountID:     candidate,
		SessionID:     sid,
		IsSubagent:    headers.Get("X-Claude-Code-Parent-Agent-Id") != "",
	})
	resp, err := s.provider.CountTokens(countCtx, credential, raw, headers)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		credential, err = s.accounts.RefreshAfterRejection(ctx, candidate, credential.AccessToken, s.provider.Refresh)
		if err != nil {
			return nil, err
		}
		resp, err = s.provider.CountTokens(countCtx, credential, raw, headers)
		if err != nil {
			return nil, err
		}
	}
	return resp, nil
}

func (s *Service) Open(ctx context.Context, userID, groupID int64, raw []byte, headers http.Header, kind Kind) (exchange *Exchange, failure error) {
	entry, err := s.begin(ctx, userID, groupID, kind)
	if err != nil {
		return nil, err
	}
	ctx = entry.ctx
	defer func() {
		if exchange == nil {
			entry.fail(failure)
		}
	}()
	if int64(len(raw)) > s.MaxRequestBody() {
		return nil, upstream.ErrInput
	}
	if kind == Messages {
		if err := upstream.ValidateMessages(raw, s.MaxRequestBody()); err != nil {
			return nil, err
		}
	}
	if kind.IsGemini() {
		if err := upstream.ValidateGemini(raw, s.MaxRequestBody()); err != nil {
			return nil, err
		}
	}
	var input map[string]json.RawMessage
	if json.Unmarshal(raw, &input) != nil || input == nil {
		return nil, upstream.ErrInput
	}
	var model string
	if json.Unmarshal(input["model"], &model) != nil {
		return nil, upstream.ErrInput
	}
	if !safeModel.MatchString(model) {
		return nil, upstream.ErrInput
	}
	entry.record.Model = model
	entry.record.ReasoningEffort = requestReasoningEffort(input, kind)
	// Inspect before later validation can publish client-supplied model metadata on a failure.
	if err := s.checkContent(ctx, entry, raw); err != nil {
		return nil, err
	}
	var antiBan accounts.ClaudeAntiBanConfig
	if kind == Messages || kind == Chat {
		var policyErr error
		antiBan, policyErr = s.accounts.ClaudeAntiBan(ctx)
		if policyErr != nil {
			return nil, &upstream.ClaudeGuardError{
				Status:  http.StatusServiceUnavailable,
				Code:    "policy_unavailable",
				Message: "Failed to load Claude workspace policy.",
			}
		}
	}
	if kind == Messages || kind == Chat {
		if cleaned, findings, err := upstream.ScanClaudeStego(raw, antiBan.StegoMode); err != nil {
			logging.From(ctx).Warn("claude stego marker blocked", "detail", err.Error(), "findings", len(findings))
			return nil, err
		} else if len(findings) > 0 {
			logging.From(ctx).Warn("claude stego marker handled", "mode", antiBan.StegoMode, "findings", len(findings))
			raw = cleaned
			if json.Unmarshal(raw, &input) != nil || input == nil {
				return nil, upstream.ErrInput
			}
		}
	}
	if kind == Messages {
		if antiBan.EffectiveKeyMode(entry.record.KeyID) == "claude_code" {
			if ok, missing := upstream.CheckClaudeCodeHeaders(headers); !ok {
				guardErr := upstream.GuardRejectedHeaderError(missing)
				logging.From(ctx).Warn("claude header guard rejected request", "missing", guardErr.Detail)
				return nil, guardErr
			}
			if antiBan.IdentityMode == "log" {
				if ok, detail := upstream.InspectClaudeBodyIdentity(raw); !ok {
					logging.From(ctx).Debug("claude body identity check mismatch", "detail", detail)
				}
			} else if err := upstream.CheckClaudeBodyIdentity(raw, antiBan.IdentityMode); err != nil {
				var g *upstream.ClaudeGuardError
				if errors.As(err, &g) {
					logging.From(ctx).Warn("claude body identity rejected request", "detail", g.Detail)
				}
				return nil, err
			}
		}
		if err := upstream.CheckClaudeContextLimit(antiBan, model, raw); err != nil {
			var g *upstream.ClaudeGuardError
			if errors.As(err, &g) {
				logging.From(ctx).Warn("claude context window pre-flight blocked", "detail", g.Detail)
			}
			return nil, err
		}
	}
	requestedModel := model
	// Retry checks inspect client content before routing adds internal session IDs.
	original := raw
	provider, model := groups.SplitModel(model)
	if model == "" || len(model) > 128 {
		return nil, upstream.ErrInput
	}
	entry.record.Provider = provider
	input["model"], _ = json.Marshal(model)
	if kind.codexOnly() && provider != "" && provider != "codex" {
		return nil, upstream.ErrInput
	}
	// Image models only exist behind the Images endpoints, and those endpoints only accept them.
	if kind.IsImage() != upstream.IsImageModel(model) {
		return nil, upstream.ErrInput
	}
	session, fromMetadata, err := requestSession(headers, input, kind)
	if err != nil {
		return nil, err
	}
	policy, err := s.authorizeModelPolicy(ctx, userID, groupID, requestedModel)
	if err != nil {
		return nil, err
	}
	discoveryProvider := provider
	if kind.codexOnly() {
		discoveryProvider = "codex"
	}
	if err := s.warmCatalogsWithPolicy(ctx, policy, groupID, discoveryProvider, true); err != nil {
		return nil, err
	}
	if err := s.warmUsageAuthorized(ctx, groupID, discoveryProvider); err != nil {
		return nil, err
	}
	affinity := requestAffinity(input, kind)
	if continued, _ := ctx.Value(continuationKey{}).(bool); continued {
		affinity = continuationAffinity
	}
	// Hints are inert unless the group enables stickiness; selection reads that policy in its transaction.
	ctx = withStickyHints(ctx, requestStickyHints(headers, input, kind, session, fromMetadata))
	failover := newQuotaFailover(input, kind)
	ctx = withQuotaFailover(ctx, failover)
	id, digest, err := s.leaseAccount(ctx, entry, session, provider, model, kind, affinity, reviewParentThread(input, headers, model, kind))
	if err != nil {
		if id != "" {
			if account, lookupErr := s.accounts.Get(ctx, id); lookupErr == nil {
				entry.record.Provider = account.Provider
			}
		}
		return nil, err
	}
	retry := func(result *upstream.Stream) bool {
		return s.replaceRejectedClaude(ctx, entry, session, digest, original, result)
	}
	exchange, err = s.forwardLeased(ctx, entry, digest, original, input, headers, antiBan, retry)
	if errors.Is(err, errClaudeReplaced) {
		// Rebuild the outgoing body and execution identity from the new lease.
		return s.forwardLeased(ctx, entry, digest, original, input, headers, antiBan, nil)
	}
	return exchange, err
}

func (s *Service) forwardLeased(ctx context.Context, entry *observation, digest [32]byte, original []byte, input map[string]json.RawMessage, headers http.Header, antiBan accounts.ClaudeAntiBanConfig, replace func(*upstream.Stream) bool) (exchange *Exchange, failure error) {
	id, kind := entry.record.AccountID, entry.kind
	_, model := groups.SplitModel(entry.record.Model)
	leasedAccount, err := s.accounts.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	entry.record.Provider = leasedAccount.Provider
	if leasedAccount.Provider == "claude" {
		if kind != Messages && kind != Chat {
			var policyErr error
			antiBan, policyErr = s.accounts.ClaudeAntiBan(ctx)
			if policyErr != nil {
				return nil, &upstream.ClaudeGuardError{
					Status:  http.StatusServiceUnavailable,
					Code:    "egress_blocked",
					Message: "Upstream traffic blocked by egress guard: failed to load workspace policy.",
				}
			}
		}
		if egressErr := s.claudeAccountEgressWithConfig(ctx, id, leasedAccount.ProxyID, antiBan, true); egressErr != nil {
			logging.From(ctx).Warn("claude pre-flight egress check blocked session", "account_id", id, "error", egressErr)
			return nil, egressErr
		}
	}
	// The first native client pins the account's fingerprint; later clients on any machine reuse it.
	if profile, ok := accounts.ObservedProfile(entry.record.Provider, headers); ok {
		if learnErr := s.accounts.LearnClientProfile(ctx, id, profile); learnErr != nil {
			entry.log(slog.LevelWarn, "Unable to pin client fingerprint", "client_profile_failed")
		}
	}
	outgoing := headers.Clone()
	if outgoing == nil {
		outgoing = make(http.Header)
	}
	// Isolate provider-side session and prompt-cache identifiers between SubLane members.
	// Always marshal on replacement retries (replace == nil) because input may have been mutated
	// on the initial attempt (e.g. prompt_cache_key stripped) while original still holds client bytes.
	outgoing.Set("Session_id", fmt.Sprintf("%x-%x-%x-%x-%x", digest[:4], digest[4:6], digest[6:8], digest[8:10], digest[10:16]))
	bodyModified := entry.record.Model != model || replace == nil
	if kind == Messages || kind.IsGemini() || kind.IsImage() {
		if _, exists := input["prompt_cache_key"]; exists {
			delete(input, "prompt_cache_key")
			bodyModified = true
		}
	} else {
		input["prompt_cache_key"], _ = json.Marshal(hex.EncodeToString(digest[:]))
		bodyModified = true
	}
	// Selection names encrypted items from accounts this conversation left; the leased account cannot read them.
	strip := quotaFailoverFrom(ctx).Strip
	if len(strip) > 0 {
		if stripForeignState(input, strip) != nil {
			return nil, upstream.ErrInput
		}
		bodyModified = true
	}
	raw := original
	if bodyModified {
		raw, err = json.Marshal(input)
		if err != nil {
			return nil, upstream.ErrInput
		}
	}
	credential, err := s.accounts.Prepare(ctx, id, s.provider.Refresh)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	upstreamCtx := ctx
	var releaseUpstream func()
	if entry.record.Provider == "codex" && !kind.codexOnly() {
		upstreamCtx, releaseUpstream = drainingUpstreamContext(ctx, s.runContext, canceledStreamDrain)
		defer func() {
			if exchange == nil {
				releaseUpstream()
			}
		}()
	}
	// Use the local resource ID here; a provider credential's account ID may identify a user.
	upstreamCtx = logging.WithLogger(upstreamCtx, logging.From(ctx).With("request_id", entry.record.RequestID, "tenant_id", s.tenantID, "account_id", id, "provider", entry.record.Provider))
	if credential.Kind() == "claude" {
		seenVer := upstream.ExtractClaudeClientVersion(headers.Get("User-Agent"))
		pinnedVer, needPin := accounts.PickMonotonicVersion(credential.Profile.CCVersion, seenVer)
		if needPin {
			if v, pErr := s.accounts.PinClaudeCCVersion(ctx, id, seenVer); pErr == nil && v != "" {
				pinnedVer = v
			}
		}
		deviceID, _, _ := s.accounts.ResolveClaudeDeviceID(ctx, credential)
		keySeed := claudeKeySeed(entry.record.KeyID, entry.record.UserID)
		sid, _ := upstream.ResolveClaudeSessionID(nil, headers, raw, keySeed, id, antiBan.SessionIDTTLSec)
		upstreamCtx = upstream.WithClaudeExecution(upstreamCtx, upstream.ClaudeExecutionOptions{
			Config:        antiBan,
			KeySeed:       keySeed,
			KeyMode:       antiBan.EffectiveKeyMode(entry.record.KeyID),
			PinnedVersion: pinnedVer,
			DeviceID:      deviceID,
			AccountUUID:   accounts.ClaudeAccountUUID(credential),
			AccountID:     id,
			SessionID:     sid,
			IsSubagent:    headers.Get("X-Claude-Code-Parent-Agent-Id") != "",
		})
	}
	executeOnce := func(c accounts.Credential) (*upstream.Stream, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if kind.IsGemini() {
			return s.provider.Gemini(upstreamCtx, c, raw, outgoing, kind == GeminiStream)
		}
		if kind == Messages {
			result, err := s.provider.Messages(upstreamCtx, c, raw, outgoing)
			if replace != nil && err == nil && result != nil && replace(result) {
				return nil, errClaudeReplaced
			}
			return result, err
		}
		if kind == Chat {
			return s.provider.Chat(upstreamCtx, c, raw, outgoing)
		}
		if kind.IsImage() {
			return s.provider.Images(upstreamCtx, c, raw, outgoing, kind == ImageEdits)
		}
		return s.provider.Responses(upstreamCtx, c, raw, outgoing, kind == Compact)
	}
	execute := func(c accounts.Credential) (*upstream.Stream, error) {
		if replace == nil {
			return executeOnce(c)
		}
		return s.executeWithRetry(ctx, entry, id, model, original, c, executeOnce)
	}
	if entry.record.Provider == "codex" || entry.record.Provider == "claude" {
		if row, err := s.queries.GetAccountUsage(ctx, id); err == nil {
			entry.quotaRevision = row.Revision
		} else if entry.record.Provider == "codex" {
			return nil, err
		}
	}
	entry.quotaReadStartedAt = s.now().UnixMilli()
	entry.upstreamDispatched = true
	result, err := execute(credential)
	if errors.Is(err, upstream.ErrStreamHeadFailed) && entry.record.Provider == "claude" {
		// First-byte gate triggered before any byte left upstream: retry once cleanly.
		result, err = execute(credential)
		if errors.Is(err, upstream.ErrStreamHeadFailed) {
			return nil, &upstream.UpstreamError{Status: http.StatusBadGateway}
		}
	}
	if err != nil {
		return nil, err
	}
	if result.StatusCode == 401 {
		result.Body.Close()
		credential, err = s.accounts.RefreshAfterRejection(ctx, id, credential.AccessToken, s.provider.Refresh)
		if err != nil {
			return nil, err
		}
		result, err = execute(credential)
		if err != nil {
			return nil, err
		}
	}
	if result.StatusCode == 401 {
		_ = s.accounts.RecordUse(ctx, id, credential.AccessToken, false)
	}
	if result.StatusCode >= 200 && result.StatusCode < 300 && (leasedAccount.Status != "ready" || credential.Rejected) {
		_ = s.accounts.RecordUse(ctx, id, credential.AccessToken, true)
	}
	return trackExchange(result, entry, upstreamCtx, releaseUpstream), nil
}

func drainingUpstreamContext(clientCtx, runCtx context.Context, grace time.Duration) (context.Context, func()) {
	base := context.WithoutCancel(clientCtx)
	var upstreamCtx context.Context
	var cancel context.CancelFunc
	if deadline, ok := clientCtx.Deadline(); ok {
		upstreamCtx, cancel = context.WithDeadline(base, deadline)
	} else {
		upstreamCtx, cancel = context.WithCancel(base)
	}
	stopClient := context.AfterFunc(clientCtx, func() {
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-timer.C:
			cancel()
		case <-upstreamCtx.Done():
		}
	})
	stopRuntime := context.AfterFunc(runCtx, cancel)
	return upstreamCtx, func() { stopClient(); stopRuntime(); cancel() }
}

// Account reads share the same refresh owner and stale-token rejection rules as forwarding.
func readAccount[T any](ctx context.Context, s *Service, id string, read func(context.Context, accounts.Credential) (T, error)) (T, error) {
	var empty T
	if account, lookupErr := s.accounts.Get(ctx, id); lookupErr == nil && account.Provider == "claude" {
		if err := s.verifyClaudeAccountEgress(ctx, id, account.ProxyID); err != nil {
			return empty, err
		}
	}
	credential, err := s.accounts.Prepare(ctx, id, s.provider.Refresh)
	if err != nil {
		return empty, err
	}
	result, err := read(ctx, credential)
	var rejected *upstream.UpstreamError
	if errors.As(err, &rejected) && rejected.Status == 401 {
		credential, err = s.accounts.RefreshAfterRejection(ctx, id, credential.AccessToken, s.provider.Refresh)
		if err != nil {
			return empty, err
		}
		result, err = read(ctx, credential)
	}
	if err == nil {
		if err := s.accounts.RecordUse(ctx, id, credential.AccessToken, true); err != nil {
			return empty, err
		}
	}
	if errors.As(err, &rejected) && rejected.Status == 401 {
		_ = s.accounts.RecordUse(ctx, id, credential.AccessToken, false)
	}
	return result, err
}

func poolAccounts(ctx context.Context, queries *db.Queries, userID, groupID int64) (map[string]bool, error) {
	allowed, err := queries.CanUseGroup(ctx, db.CanUseGroupParams{UserID: userID, GroupID: groupID})
	if err != nil {
		return nil, err
	}
	if !allowed {
		return nil, groups.ErrUnavailable
	}
	ids, err := queries.ListGroupAccounts(ctx, groupID)
	if err != nil {
		return nil, err
	}
	result := make(map[string]bool, len(ids))
	for _, id := range ids {
		result[id] = true
	}
	return result, nil
}
