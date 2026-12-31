package gateway

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/murongg/SubLane/internal/accounts"
	"github.com/murongg/SubLane/internal/allocations"
	"github.com/murongg/SubLane/internal/groups"
	"github.com/murongg/SubLane/internal/storage/db"
	"github.com/murongg/SubLane/internal/upstream"
)

// Called under s.mu by Open, keeping policy, selection and account reservation atomic.
func (s *Service) selectAccount(ctx context.Context, userID, groupID int64, session, provider, model string, kind Kind) (string, [32]byte, error) {
	return s.selectAllocationAccount(ctx, userID, groupID, session, provider, model, kind, 0, pinnedAffinity, "")
}
func (s *Service) selectAllocationAccount(ctx context.Context, userID, groupID int64, session, provider, model string, kind Kind, scheme int64, affinity affinityMode, parentThread string) (selected string, digest [32]byte, failure error) {
	route, _ := ctx.Value(routeKey{}).(*RouteExplanation)
	if route == nil {
		route = &RouteExplanation{}
	}
	// Queued attempts replace the previous snapshot; counts describe one actual selection.
	*route = RouteExplanation{Version: 1, Strategy: "none", Result: "rejected"}
	defer func() {
		if failure == nil {
			route.Result = "selected"
		} else if route.Strategy == "affinity" {
			route.Exclusions.reject(failure)
		}
	}()
	if userID <= 0 || groupID <= 0 {
		return "", digest, upstream.ErrInput
	}
	if provider != "" && !s.accounts.ProviderEnabled(provider) {
		return "", digest, accounts.ErrProviderDisabled
	}
	if err := s.loadRuntime(ctx); err != nil {
		return "", digest, err
	}
	// Resolve Claude egress blocks BEFORE opening the SQLite transaction to avoid nested DB
	// queries deadlocking on single-connection SQLite pools.
	claudeEgressBlocks := s.prepareClaudeEgressBlocks(ctx, provider, kind)
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", digest, err
	}
	defer tx.Rollback()
	q := s.queries.WithTx(tx)
	rows, err := q.ListRoutingAccounts(ctx, db.ListRoutingAccountsParams{TenantID: s.tenantID, GroupID: groupID})
	if err != nil {
		return "", digest, err
	}
	available := make([]accounts.Account, 0, len(rows))
	snapshots := make(map[string]db.ListRoutingAccountsRow, len(rows))
	for _, row := range rows {
		available = append(available, accounts.Account{ID: row.ID, Provider: row.Provider, Enabled: row.Enabled, Status: row.Status})
		snapshots[row.ID] = row
	}
	// Catalogs, quota and pool policy share this transaction; no decrypted management metadata is needed.
	supports := func(id, model, provider string) (bool, bool, error) {
		row := snapshots[id]
		value, err := accounts.DecodeCatalog(row.ModelsSnapshot, row.ModelsRevision)
		if err != nil {
			return false, false, err
		}
		known, supported := s.catalogSupports(value, model, provider)
		return known, supported, nil
	}
	quotaDecisions := make(map[string]quotaDecision, len(rows))
	quotaAdmission := func(account accounts.Account, model string) error {
		row := snapshots[account.ID]
		decision := s.snapshotQuota(account.Provider, model, row.UsageSnapshot, row.UsageUpdatedAt)
		quotaDecisions[account.ID] = decision
		if decision.State == "exhausted" {
			return &QuotaError{RetryAfter: max(1, decision.RetryAt-s.now().Unix())}
		}
		return nil
	}
	allowed, err := poolAccounts(ctx, q, userID, groupID)
	if err != nil {
		return "", digest, err
	}
	policy, err := groups.ReadPolicy(ctx, q, userID, groupID)
	if err != nil {
		return "", digest, err
	}
	scope := provider
	// Automatic routing needs one binding across providers so a new catalog or cooldown cannot move a conversation.
	if scope == "" {
		scope = "auto"
	}
	now := s.now().Unix()
	hints := stickyFrom(ctx)
	match, err := lookupSession(ctx, q, db.ListSessionAffinitiesParams{UserID: userID, GroupID: groupID, Now: now}, scope, session, hints, policy.Routing.SessionSticky)
	if err != nil {
		return "", digest, err
	}
	session, digest = match.session, match.digest
	derived, existing := match.derived, match.binding
	if session == "" {
		if _, err := rand.Read(digest[:]); err != nil {
			return "", digest, err
		}
	}
	if policy.Routing.SessionSticky && parentThread == "" && hints.Parent != session {
		parentThread = hints.Parent
	}
	requested := model
	if provider != "" {
		requested = provider + "/" + model
	}
	if model != "" && !policy.Allows(requested) {
		route.Exclusions.Policy = min(maxRouteCount, len(available))
		return "", digest, ErrModelNotAllowed
	}
	expires := now + 24*3600
	if derived {
		expires = now + derivedAffinitySeconds
	}
	bindingModel := upstream.CatalogModelID(model)
	var replacement *db.ListSessionAffinitiesRow
	stickyAccount := ""
	carrier := quotaFailoverFrom(ctx)
	var retry *claudeRetry
	var rejectedID, concurrentTarget string
	if carrier != nil {
		carrier.Strip = nil
		retry = carrier.retry
		carrier.retryEnabled = kind == Messages && carrier.Movable && policy.Routing.QuotaFailover
	}
	// failoverProvider is set when an exhausted binding moves; foreignState is the binding's new fingerprint set.
	failoverProvider := ""
	var foreignState []byte
	var failoverFrom error
	existingAccount := ""
	if retry != nil {
		if !carrier.retryEnabled || session != "" && digest != retry.digest {
			return "", digest, ErrAffinityUnavailable
		}
		if err := s.checkClaudeRetry(ctx, q, retry.entry, now); err != nil {
			return "", digest, err
		}
		// A concurrent turn may already have moved this binding. Only follow its
		// destination if it is still eligible, never race it to a third account.
		rejectedID = retry.entry.record.AccountID
		var stored []byte
		if existing != nil {
			if existing.Provider != scope || existing.Model != "" && existing.Model != bindingModel {
				return "", digest, ErrAffinityUnavailable
			}
			if existing.AccountID != rejectedID {
				concurrentTarget = existing.AccountID
			}
			replacement, stored = existing, existing.ForeignState
		} else if session != "" && !derived {
			return "", digest, ErrAffinityUnavailable
		}
		set, encoded, ok := carrier.stateForMove(stored)
		if !ok {
			return "", digest, ErrAffinityUnavailable
		}
		carrier.Strip, foreignState, failoverProvider = set, encoded, "claude"
	} else if existing != nil {
		if derived {
			stickyAccount, replacement = existing.AccountID, existing
		} else {
			route.Strategy = "affinity"
			id := existing.AccountID
			existingAccount = id
			var bound *accounts.Account
			for i := range available {
				if available[i].ID == id {
					bound = &available[i]
					break
				}
			}
			boundProvider := preferredProvider(kind)
			if bound != nil {
				boundProvider = bound.Provider
			}
			// failover moves an unusable binding when the group allows it and the request carries no
			// provider-held state; otherwise it returns the cause and the conversation keeps its account.
			failover := func(cause error) error {
				if !failoverCause(cause) || !policy.Routing.QuotaFailover || carrier == nil || existing.Provider != scope {
					return cause
				}
				set, encoded, ok := carrier.stateForMove(existing.ForeignState)
				if !ok {
					return cause
				}
				carrier.Strip, foreignState, failoverProvider, replacement, failoverFrom = set, encoded, boundProvider, existing, cause
				return nil
			}
			switch {
			case !allowed[id]:
				if err := failover(ErrAffinityUnavailable); err != nil {
					return id, digest, err
				}
			case bound == nil:
				if err := failover(accounts.ErrNotFound); err != nil {
					return id, digest, err
				}
			case !s.accounts.ProviderEnabled(bound.Provider):
				return id, digest, accounts.ErrProviderDisabled
			case !policy.AllowsProvider(bound.Provider):
				return id, digest, ErrAffinityUnavailable
			case kind.codexOnly() && bound.Provider != "codex":
				return id, digest, upstream.ErrInput
			}
			reselect := false
			if failoverProvider == "" && model != "" && bound.Enabled && bound.Status != "reauth_required" {
				// A model change alone does not change account identity. After a recorded
				// account move, older opaque state must still stay off the new account.
				if affinity == continuationAffinity && existing.Rebound && existing.Model != "" && bindingModel != existing.Model {
					return id, digest, ErrModelConflict
				}
				known, supported, err := supports(id, model, bound.Provider)
				if err != nil {
					return id, digest, err
				}
				if !known {
					return id, digest, ErrCatalogUnavailable
				}
				if !supported {
					// A missing capability is not a failover signal. Only an explicit
					// model change with portable history may replace a known binding.
					if affinity != portableAffinity || existing.Model == "" || existing.Model == bindingModel {
						return id, digest, ErrModelConflict
					}
					reselect = true
				}
			}
			admit := func() error {
				if model != "" && !policy.AllowsResource(bound.Provider, model) {
					return ErrModelNotAllowed
				}
				if err := claudeEgressBlocks[bound.ID]; err != nil {
					return err
				}
				if err := s.accountAdmission(*bound); err != nil {
					return err
				}
				if err := s.modelAdmission(ctx, q, id, model); err != nil {
					return err
				}
				if err := quotaAdmission(*bound, model); err != nil {
					return err
				}
				if scheme != 0 {
					if _, err := allocations.Check(ctx, q, scheme, userID, groupID, id, model, now, s.location()); err != nil {
						return err
					}
				}
				return nil
			}
			switch {
			case reselect:
				replacement = existing
			case failoverProvider != "":
			default:
				if err := admit(); err != nil {
					if err := failover(err); err != nil {
						return id, digest, err
					}
					break
				}
				if bindingModel == "" {
					bindingModel = existing.Model
				}
				if existing.Provider != scope {
					if err := rememberAffinity(ctx, q, userID, groupID, digest, scope, id, bindingModel, now, expires, existing.Rebound, false); err != nil {
						return "", digest, err
					}
				}
				if err := q.TouchAccountAffinity(ctx, db.TouchAccountAffinityParams{GroupID: groupID, Provider: existing.Provider, UserID: userID, SessionHash: digest[:], Model: bindingModel, ExpiresAt: expires, Threshold: expires - 1800}); err != nil {
					return "", digest, err
				}
				if err := tx.Commit(); err != nil {
					return "", digest, err
				}
				if carrier != nil && len(existing.ForeignState) > 0 {
					// State written by accounts this conversation left stays off the current one.
					carrier.Strip = decodeForeignState(existing.ForeignState)
				}
				route.Candidates = 1
				return id, digest, nil
			}
		}
	}
	// A portable model change resumes scheduling rather than retaining the previous binding.
	route.Strategy = "none"
	route.ParentFallback = parentThread != "" && affinity != continuationAffinity
	parentAccount := ""
	if parentThread != "" && affinity != continuationAffinity {
		// Resolve only in the authenticated user's pool; parent hints never contain trusted account IDs.
		// Parent lookups are read-only: an explicit parent binding wins, then a derived parent preference.
		hashes := [][32]byte{sessionDigest(userID, groupID, parentThread)}
		if policy.Routing.SessionSticky {
			hashes = append(hashes, derivedDigest(userID, groupID, parentThread))
		}
		for _, hash := range hashes {
			binding, err := sessionBinding(ctx, q, db.ListSessionAffinitiesParams{GroupID: groupID, UserID: userID, SessionHash: hash[:], Now: now}, "auto")
			if err != nil && !errors.Is(err, ErrAffinityUnavailable) {
				return "", digest, err
			}
			if binding != nil {
				parentAccount = binding.AccountID
				break
			}
		}
	}
	candidates := make([]string, 0, len(available))
	preferred := preferredProvider(kind)
	bestRank := 4
	busy, unknown, eligible := false, false, false
	var cooling, quotaWait int64
	var coolingModel string
	var allocationErr error
	var egressErr error
	// allocations.Check depends only on (scheme, user, group, model), never on the candidate account.
	// Evaluate it lazily on the first otherwise-eligible candidate so error precedence stays identical.
	allocChecked := false
	var allocCheckErr error
	for _, account := range available {
		if account.ID == rejectedID || concurrentTarget != "" && account.ID != concurrentTarget {
			route.Exclusions.Unavailable = min(maxRouteCount, route.Exclusions.Unavailable+1)
			continue
		}
		if !s.accounts.ProviderEnabled(account.Provider) || !policy.AllowsProvider(account.Provider) || !allowed[account.ID] || !account.Enabled || account.Status == "reauth_required" || (provider != "" && account.Provider != provider) || (kind.codexOnly() && account.Provider != "codex") || (failoverProvider != "" && account.Provider != failoverProvider) {
			if !s.accounts.ProviderEnabled(account.Provider) || !account.Enabled || account.Status == "reauth_required" {
				route.Exclusions.Unavailable = min(maxRouteCount, route.Exclusions.Unavailable+1)
			} else {
				route.Exclusions.Policy = min(maxRouteCount, route.Exclusions.Policy+1)
			}
			continue
		}
		if model != "" && !policy.AllowsResource(account.Provider, model) {
			route.Exclusions.Policy = min(maxRouteCount, route.Exclusions.Policy+1)
			continue
		}
		eligible = true
		if model != "" {
			known, supported, err := supports(account.ID, model, account.Provider)
			if err != nil {
				return "", digest, err
			}
			if !known {
				route.Exclusions.Model = min(maxRouteCount, route.Exclusions.Model+1)
				unknown = true
				continue
			}
			if !supported {
				route.Exclusions.Model = min(maxRouteCount, route.Exclusions.Model+1)
				continue
			}
		}
		if err := claudeEgressBlocks[account.ID]; err != nil {
			route.Exclusions.Unavailable = min(maxRouteCount, route.Exclusions.Unavailable+1)
			egressErr = err
			continue
		}
		if err := s.accountAdmission(account); err != nil {
			route.Exclusions.reject(err)
			if errors.Is(err, ErrAccountBusy) {
				busy = true
			}
			var wait *CoolingError
			if errors.As(err, &wait) && (cooling == 0 || wait.RetryAfter < cooling) {
				cooling = wait.RetryAfter
				coolingModel = ""
			}
			continue
		}
		if err := quotaAdmission(account, model); err != nil {
			route.Exclusions.reject(err)
			var quota *QuotaError
			if !errors.As(err, &quota) {
				return "", digest, err
			}
			if quotaWait == 0 || quota.RetryAfter < quotaWait {
				quotaWait = quota.RetryAfter
			}
			continue
		}
		if err := s.modelAdmission(ctx, q, account.ID, model); err != nil {
			route.Exclusions.reject(err)
			if errors.Is(err, ErrAccountBusy) {
				busy = true
				continue
			}
			var wait *CoolingError
			if errors.As(err, &wait) {
				if cooling == 0 || wait.RetryAfter < cooling {
					cooling = wait.RetryAfter
					coolingModel = wait.Model
				}
				continue
			}
			return "", digest, err
		}
		if scheme != 0 {
			if !allocChecked {
				_, allocCheckErr = allocations.Check(ctx, q, scheme, userID, groupID, account.ID, model, now, s.location())
				allocChecked = true
			}
			if allocCheckErr != nil {
				if !errors.Is(allocCheckErr, allocations.ErrQuota) && !errors.Is(allocCheckErr, allocations.ErrPending) && !errors.Is(allocCheckErr, allocations.ErrRisk) && !errors.Is(allocCheckErr, allocations.ErrUnpriced) && !errors.Is(allocCheckErr, allocations.ErrUnavailable) {
					return "", digest, allocCheckErr
				}
				route.Exclusions.reject(allocCheckErr)
				allocationErr = allocCheckErr
				continue
			}
		}
		// Preference only ranks accounts that passed every policy and availability check.
		// Existing affinities returned above must never move to a more direct provider.
		rank := policy.Routing.Rank(account.Provider, preferred)
		// Parent metadata is only a preference among admitted accounts, never a binding or permission grant.
		if account.ID == parentAccount {
			rank = -1
		}
		// The conversation's own sticky resource outranks its parent's.
		if account.ID == stickyAccount {
			rank = -2
		}
		if rank < bestRank {
			candidates = candidates[:0]
			bestRank = rank
		}
		if rank == bestRank {
			candidates = append(candidates, account.ID)
		}
	}
	if len(candidates) == 0 {
		// A conversation that found nowhere to move reports why its own account failed.
		if failoverFrom != nil {
			return existingAccount, digest, failoverFrom
		}
		if egressErr != nil && !busy && cooling == 0 && quotaWait == 0 && allocationErr == nil {
			return "", digest, egressErr
		}
		if allocationErr != nil {
			return "", digest, allocationErr
		}
		if busy {
			return "", digest, ErrAccountBusy
		}
		if cooling > 0 {
			return "", digest, &CoolingError{RetryAfter: cooling, Model: coolingModel}
		}
		if quotaWait > 0 {
			return "", digest, &QuotaError{RetryAfter: quotaWait}
		}
		if unknown {
			return "", digest, ErrCatalogUnavailable
		}
		if eligible && model != "" {
			return "", digest, ErrModelUnavailable
		}
		return "", digest, ErrNoAccount
	}
	route.Strategy = "rotation"
	route.Candidates = min(maxRouteCount, len(candidates))
	// Isolate rotation across preference tiers so traffic using another protocol cannot starve this pool.
	cursor := fmt.Sprintf("%d:%s:%s:%s:%d", groupID, scope, policy.Routing.Preference, preferred, bestRank)
	id := candidates[s.next[cursor]%len(candidates)]
	period := len(candidates)
	if s.policy.QuotaWeighted && len(candidates) > 1 {
		weights := make([]int, len(candidates))
		total := 0
		for i, candidate := range candidates {
			row := snapshots[candidate]
			decision, ok := quotaDecisions[candidate]
			if !ok {
				decision = s.snapshotQuota(row.Provider, model, row.UsageSnapshot, row.UsageUpdatedAt)
			}
			// Percentages across providers are incomparable; partial observations keep equal rotation.
			if row.Provider != snapshots[candidates[0]].Provider || decision.Weight == 0 {
				total = 0
				break
			}
			weights[i] = decision.Weight
			total += decision.Weight
		}
		if total > 0 {
			route.Strategy = "quota_weighted"
			period = total
			ticket := s.next[cursor] % total
			for i, weight := range weights {
				if ticket < weight {
					id = candidates[i]
					break
				}
				ticket -= weight
			}
		}
	}
	if id == parentAccount {
		route.Strategy = "parent"
		route.ParentFallback = false
	}
	if stickyAccount != "" && id == stickyAccount {
		route.Strategy = "affinity"
		route.ParentFallback = false
	}
	// A soft preference can also change accounts. Apply the same state isolation on
	// that move and every subsequent turn, including after process restart.
	moved := failoverProvider != "" && replacement != nil
	if retry == nil && derived && existing != nil && kind == Messages && carrier != nil {
		if id == existing.AccountID {
			carrier.Strip = decodeForeignState(existing.ForeignState)
		} else {
			set, encoded, ok := carrier.stateForMove(existing.ForeignState)
			if !ok || existing.Provider != scope {
				return existing.AccountID, digest, ErrAffinityUnavailable
			}
			carrier.Strip, foreignState, moved = set, encoded, true
		}
	}
	if session != "" {
		if moved {
			if bindingModel == "" {
				bindingModel = replacement.Model
			}
			err = q.MoveAccountAffinity(ctx, db.MoveAccountAffinityParams{UserID: userID, GroupID: groupID, SessionHash: digest[:], Provider: scope, AccountID: id, Model: bindingModel, ExpiresAt: expires, ForeignState: foreignState})
		} else if replacement != nil && replacement.Provider == scope {
			err = q.ReplaceAccountAffinity(ctx, db.ReplaceAccountAffinityParams{UserID: userID, GroupID: groupID, SessionHash: digest[:], Provider: scope, AccountID: id, Model: bindingModel, ExpiresAt: expires})
		} else {
			// Creating an auto binding from a legacy scope can also move the account.
			err = rememberAffinity(ctx, q, userID, groupID, digest, scope, id, bindingModel, now, expires, replacement != nil && !derived, derived)
		}
		// Derived preferences must never reject traffic that would otherwise be scheduled.
		if derived && errors.Is(err, ErrAffinityLimit) {
			err = nil
		}
		if err != nil {
			return "", digest, err
		}
	}
	if retry != nil {
		retry.modelState, err = s.modelLease(ctx, q, id, model)
		if err != nil {
			return "", digest, err
		}
		if scheme != 0 {
			request := allocations.Request{ID: retry.entry.record.RequestID, SchemeID: scheme, UserID: userID, GroupID: groupID, AccountID: id, Model: model, StartedAt: now}
			if err := allocations.Begin(ctx, q, request, now, s.location()); err != nil {
				return "", digest, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return "", digest, err
	}
	s.next[cursor] = (s.next[cursor] + 1) % period
	return id, digest, nil
}

func preferredProvider(kind Kind) string {
	switch kind {
	case Messages:
		return "claude"
	case Gemini, GeminiStream:
		return "antigravity"
	default:
		return "codex"
	}
}

const (
	affinityLimit = 4096
	// Derived preferences may hold at most a quarter of the shared table.
	derivedAffinityLimit = affinityLimit / 4
)

func rememberAffinity(ctx context.Context, q *db.Queries, userID, groupID int64, digest [32]byte, scope, id, model string, now, expires int64, rebound, derived bool) error {
	if err := q.PruneAccountAffinity(ctx, now); err != nil {
		return err
	}
	count, err := q.CountAccountAffinity(ctx)
	if err != nil {
		return err
	}
	if derived {
		preferences, err := q.CountDerivedAffinity(ctx)
		if err != nil {
			return err
		}
		if count >= affinityLimit || preferences >= derivedAffinityLimit {
			return ErrAffinityLimit
		}
	} else if count >= affinityLimit {
		// An explicit conversation never fails because preferences filled the table.
		evicted, err := q.EvictDerivedAffinity(ctx)
		if err != nil {
			return err
		}
		if evicted == 0 {
			return ErrAffinityLimit
		}
	}
	return q.CreateAccountAffinity(ctx, db.CreateAccountAffinityParams{GroupID: groupID, Provider: scope, UserID: userID, SessionHash: digest[:], AccountID: id, Model: model, ExpiresAt: expires, Rebound: rebound, Derived: derived})
}
