package gateway

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/murongg/SubLane/internal/allocations"
	"github.com/murongg/SubLane/internal/groups"
	"github.com/murongg/SubLane/internal/storage/db"
	"github.com/murongg/SubLane/internal/upstream"
)

var errClaudeReplaced = errors.New("claude account replaced")

type claudeRetry struct {
	entry      *observation
	digest     [32]byte
	modelState *modelRuntime
}

// Called only for a complete HTTP rejection, before the response has a downstream reader.
func (s *Service) replaceRejectedClaude(ctx context.Context, entry *observation, session string, digest [32]byte, original []byte, result *upstream.Stream) bool {
	switch result.StatusCode {
	case 403, 429, 500, 502, 503, 504, 529:
	default:
		return false
	}
	carrier := quotaFailoverFrom(ctx)
	if entry.record.Provider != "claude" || !carrier.retryEnabled || s.policy.Retries == 0 || ctx.Err() != nil {
		return false
	}
	carrier.retryEnabled = false
	if err := s.checkContent(ctx, entry, original); err != nil {
		return false
	}

	// Keep the original response readable if the pool cannot supply a replacement.
	rejected := &observation{
		ctx: entry.ctx, service: s, record: entry.record, suppressModel: entry.suppressModel,
		quotaReadStartedAt: entry.quotaReadStartedAt, quotaRevision: entry.quotaRevision,
		leased: true, revision: entry.revision, sequence: entry.sequence, modelState: entry.modelState,
	}
	attempt := &Exchange{Stream: result, raw: result.Body, entry: rejected}
	attempt.observeResponse()
	result.Body = attempt.raw
	retry := &claudeRetry{entry: entry, digest: digest}
	next := *carrier
	next.retry = retry
	route := &RouteExplanation{}
	retryCtx := context.WithValue(withQuotaFailover(ctx, &next), routeKey{}, route)
	provider, model := groups.SplitModel(entry.record.Model)
	s.mu.Lock()
	if s.closed || ctx.Err() != nil {
		s.mu.Unlock()
		return false
	}
	id, _, err := s.selectAllocationAccount(retryCtx, entry.record.UserID, entry.record.GroupID, session, provider, model, Messages, entry.schemeID, pinnedAffinity, "")
	if err != nil {
		s.mu.Unlock()
		return false
	}
	// Once committed, release the rejected lease and activate the new one even if
	// the client just canceled. Open's finalizer now owns the replacement.
	finishCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	runtimeFailed := s.finishAccountAttempt(finishCtx, rejected, attempt.outcome, attempt.code, attempt.penalty, attempt.retry)
	s.notifyCapacity(entry.record.AccountID)
	s.activateLease(entry, id, retry.modelState)
	entry.route = route
	entry.upstreamDispatched = false
	carrier.Strip = next.Strip
	s.mu.Unlock()
	result.Body.Close()
	if runtimeFailed {
		rejected.log(slog.LevelError, "Unable to persist account cooldown", "persist_cooldown_failed")
	}
	if rejected.quota != nil {
		if err := s.observeUsage(finishCtx, rejected.record.AccountID, rejected.quotaRevision, *rejected.quota); err != nil {
			rejected.log(slog.LevelWarn, "Unable to persist response quota", "persist_quota_failed")
		}
	}
	entry.quotaRevision = 0
	return true
}

// Selection runs this in the same transaction as the binding and replacement
// reservation. A failed candidate search rolls back to the first reservation.
func (s *Service) checkClaudeRetry(ctx context.Context, q *db.Queries, entry *observation, now int64) error {
	if err := s.recheckMember(ctx, q, entry); err != nil {
		return err
	}
	r := entry.record
	scheme, err := allocations.KeyScheme(ctx, q, r.KeyID, r.UserID, r.GroupID, now)
	if err != nil {
		return err
	}
	if scheme != entry.schemeID {
		return groups.ErrUnavailable
	}
	if scheme == 0 {
		return nil
	}
	return allocations.ReleaseRejected(ctx, q, allocations.Request{ID: r.RequestID, SchemeID: scheme, UserID: r.UserID, AccountID: r.AccountID})
}
