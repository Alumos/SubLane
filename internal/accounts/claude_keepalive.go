package accounts

import (
	"context"
	"log/slog"
	"sync"
	"time"
)

// ClaudeTokenNeedsRefresh implements ClaudeGate's proactive refresh & 7-day keepalive policy:
//  1. Missing expires_at (e.g. pasted refresh_token import)
//  2. Idle longer than keepaliveSec (default 7 days) since last refresh
//  3. Within leadSec (default 10 minutes) of expires_at
func ClaudeTokenNeedsRefresh(expiresAt, updatedAt, nowSec, leadSec, keepaliveSec int64) bool {
	if expiresAt <= 0 {
		return true
	}
	if keepaliveSec > 0 && updatedAt > 0 && nowSec-updatedAt >= keepaliveSec {
		return true
	}
	if leadSec > 0 && expiresAt-nowSec <= leadSec {
		return true
	}
	return false
}

// MaintainClaudeTokens periodically scans Claude OAuth accounts (first pass 3s after start, then
// every 60s) to proactively refresh expiring tokens and keep refresh_tokens alive across 7-day
// idle windows. If egressCheck returns an error (proxy ignored or exit outside allowed regions),
// refresh is completely cut off for that account.
func MaintainClaudeTokens(
	ctx context.Context,
	svc *Service,
	refresh func(context.Context, Credential) (Credential, error),
	egressCheck func(ctx context.Context, proxyURL string, cfg ClaudeAntiBanConfig, profile ClientProfile) error,
) {
	if svc == nil || refresh == nil {
		return
	}
	var running sync.Mutex
	runPass := func() {
		if !running.TryLock() {
			return
		}
		defer running.Unlock()
		cfg, err := svc.ClaudeAntiBan(ctx)
		if err != nil || !cfg.TokenAutoRefresh {
			return
		}
		rows, err := svc.queries.ListAccounts(ctx, svc.tenantID)
		if err != nil {
			return
		}
		nowSec := svc.now().Unix()
		for _, row := range rows {
			if ctx.Err() != nil {
				return
			}
			if row.Provider != "claude" || row.Status == "reauth_required" {
				continue
			}
			if !ClaudeTokenNeedsRefresh(row.ExpiresAt, row.UpdatedAt, nowSec, cfg.TokenRefreshLeadSec, cfg.TokenKeepaliveSec) {
				continue
			}
			proxyURL := ""
			if row.ProxyID != nil && *row.ProxyID != "" {
				if resolved, pErr := svc.ProxyURL(ctx, *row.ProxyID); pErr == nil {
					proxyURL = resolved
				}
			}
			var profile ClientProfile
			if fp, fpErr := svc.Fingerprint(ctx, row.ID); fpErr == nil {
				profile = fp.Profile
			}
			if egressCheck != nil {
				if err := egressCheck(ctx, proxyURL, cfg, profile); err != nil {
					slog.Warn("Skipping Claude OAuth keepalive refresh: egress guard blocked", "account_id", row.ID, "error", err)
					continue
				}
			}
			// Force refresh via Prepare / RefreshAfterRejection path without leaking secrets.
			if _, err := svc.refreshClaudeKeepalive(ctx, row.ID, refresh); err != nil && ctx.Err() == nil {
				slog.Warn("Claude OAuth background keepalive refresh failed", "account_id", row.ID, "error", err)
			}
		}
	}

	startTimer := time.NewTimer(3 * time.Second)
	defer startTimer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-startTimer.C:
		runPass()
	}

	ticker := time.NewTicker(60 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runPass()
		}
	}
}

// RefreshKeepalive forces a single-account OAuth token refresh for background keepalive.
func (s *Service) RefreshKeepalive(ctx context.Context, id string, refresh func(context.Context, Credential) (Credential, error)) (Credential, error) {
	return s.refreshClaudeKeepalive(ctx, id, refresh)
}

func (s *Service) refreshClaudeKeepalive(ctx context.Context, id string, refresh func(context.Context, Credential) (Credential, error)) (Credential, error) {
	s.mu.Lock()
	row, err := s.get(ctx, id)
	if err != nil {
		s.mu.Unlock()
		return Credential{}, err
	}
	cred, err := s.decrypt(row)
	if err != nil {
		s.mu.Unlock()
		return Credential{}, err
	}
	if row.ProxyID != nil && *row.ProxyID != "" {
		if proxyURL, pErr := s.proxyURL(ctx, *row.ProxyID); pErr == nil {
			cred.ProxyURL = proxyURL
		}
	}
	s.mu.Unlock()
	if cred.RefreshToken == "" {
		return cred, nil
	}
	next, err := refresh(ctx, cred)
	if err != nil {
		return Credential{}, err
	}
	next.ProxyURL = cred.ProxyURL
	s.mu.Lock()
	defer s.mu.Unlock()
	if !sameIdentity(cred, next) {
		return Credential{}, ErrReauthorize
	}
	if next, _, err = prepareClaudeIdentity(next, claudeDeviceID(cred.Metadata)); err != nil {
		return Credential{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Credential{}, err
	}
	defer tx.Rollback()
	q := s.queries.WithTx(tx)
	if err := s.persist(ctx, q, id, next, row.Status); err != nil {
		return Credential{}, err
	}
	if err := tx.Commit(); err != nil {
		return Credential{}, err
	}
	return next, nil
}
