package gateway

import (
	"context"
	"database/sql"
	"log/slog"
	"time"

	"github.com/murongg/SubLane/internal/accounts"
	"github.com/murongg/SubLane/internal/allocations"
	"github.com/murongg/SubLane/internal/storage/db"
	"github.com/murongg/SubLane/internal/upstream"
	"github.com/murongg/SubLane/internal/vault"
)

const maintenanceBatchSize = 500

// MaintainHistory runs one catch-up pass on startup and repeats it independently of requests.
func MaintainHistory(ctx context.Context, connection *sql.DB) {
	run := func() {
		if err := pruneHistory(ctx, connection, time.Now()); err != nil && ctx.Err() == nil {
			slog.Error("Unable to prune retained history", "error", err)
		}
	}
	run()
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			run()
		}
	}
}

func dailyStatisticsStart(now time.Time) int64 {
	return now.UTC().Truncate(24*time.Hour).AddDate(0, 0, -89).Unix()
}

func pruneHistory(ctx context.Context, connection *sql.DB, now time.Time) error {
	q := db.New(connection)
	today := now.UTC().Truncate(24 * time.Hour).Unix()
	prunes := []func(context.Context) (int64, error){
		func(ctx context.Context) (int64, error) {
			return allocations.Prune(ctx, q, now.Add(-90*24*time.Hour).Unix())
		},
		func(ctx context.Context) (int64, error) { return q.PruneStatistics(ctx, dailyStatisticsStart(now)) },
		func(ctx context.Context) (int64, error) { return q.PruneHourlyUsage(ctx, today-90*86400) },
		// Local 90-day reports can begin on the preceding UTC date.
		func(ctx context.Context) (int64, error) { return q.PruneMinuteStatistics(ctx, today-90*86400) },
		func(ctx context.Context) (int64, error) { return pruneAccountUsage(ctx, connection, today-90*86400) },
		func(ctx context.Context) (int64, error) { return q.PruneRequests(ctx, now.Add(-7*24*time.Hour).Unix()) },
	}
	for _, prune := range prunes {
		for {
			deleted, err := prune(ctx)
			if err != nil {
				return err
			}
			if deleted < maintenanceBatchSize {
				break
			}
			// SQLite has one writer; give request settlement a chance between large catch-up batches.
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	return nil
}

// MaintainClaudeAntiBan runs background Claude OAuth token pre-refresh (10m lead + 7-day keepalive,
// every 60s) and Cloudflare /cdn-cgi/trace dual-probe egress verification (every 5m) across all
// tenants. When egress fails region or proxy verification, OAuth refreshes are completely cut off.
func MaintainClaudeAntiBan(
	ctx context.Context,
	connection *sql.DB,
	cipher *vault.Vault,
	provider *upstream.Client,
	proxyResolver ...func(ctx context.Context, proxyID, rawAddress string) (string, error),
) {
	if connection == nil || cipher == nil || provider == nil {
		return
	}
	var resolver func(ctx context.Context, proxyID, rawAddress string) (string, error)
	if len(proxyResolver) > 0 {
		resolver = proxyResolver[0]
	}
	newAccounts := func(tid int64) *accounts.Service {
		svc := accounts.NewForTenant(connection, cipher, tid)
		if resolver != nil {
			svc.SetProxyRuntime(resolver, nil)
		}
		return svc
	}
	egressGuard := provider.EgressGuard()

	tenantIDs := func() []int64 {
		rows, err := connection.QueryContext(ctx, "SELECT id FROM tenants WHERE status = 'active'")
		if err != nil {
			return []int64{1}
		}
		defer rows.Close()
		var ids []int64
		for rows.Next() {
			var id int64
			if rows.Scan(&id) == nil {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			return []int64{1}
		}
		return ids
	}

	probeEgressAll := func() {
		if egressGuard == nil {
			return
		}
		for _, tid := range tenantIDs() {
			if ctx.Err() != nil {
				return
			}
			acctSvc := newAccounts(tid)
			cfg, err := acctSvc.ClaudeAntiBan(ctx)
			if err != nil || cfg.EgressGuardMode == "off" {
				continue
			}
			list, err := acctSvc.List(ctx)
			if err != nil {
				continue
			}
			probed := map[string]bool{}
			for _, acc := range list {
				if ctx.Err() != nil {
					return
				}
				if acc.Provider != "claude" {
					continue
				}
				proxyURL := ""
				if acc.ProxyID != "" {
					resolved, pErr := acctSvc.ProxyURL(ctx, acc.ProxyID)
					if pErr != nil {
						slog.Warn("Skipping Claude egress probe: bound proxy unavailable", "tenant_id", tid, "account_id", acc.ID, "error", pErr)
						continue
					}
					proxyURL = resolved
				}
				key := upstream.EgressTenantProxyKey(tid, proxyURL)
				if probed[key] {
					continue
				}
				probed[key] = true
				var profile accounts.ClientProfile
				if p, pErr := acctSvc.ClientProfileOf(ctx, acc.ID); pErr == nil {
					profile = p
				}
				allowed, blocked := accounts.EffectiveClaudeRegions(cfg, profile)
				rep := egressGuard.Probe(ctx, key, proxyURL, allowed, blocked)
				if rep.Verdict == "fatal" {
					slog.Warn("Claude egress guard fatal", "tenant_id", tid, "proxy_key", rep.ProxyKey, "reason", rep.Reason, "loc", rep.Observed.Loc, "ip", rep.Observed.IP)
				}
			}
		}
	}

	refreshTokensAll := func() {
		for _, tid := range tenantIDs() {
			if ctx.Err() != nil {
				return
			}
			acctSvc := newAccounts(tid)
			cfg, err := acctSvc.ClaudeAntiBan(ctx)
			if err != nil || !cfg.TokenAutoRefresh {
				continue
			}
			list, err := acctSvc.List(ctx)
			if err != nil {
				continue
			}
			nowSec := time.Now().Unix()
			for _, acc := range list {
				if ctx.Err() != nil {
					return
				}
				if acc.Provider != "claude" || acc.Status == "reauth_required" {
					continue
				}
				if !accounts.ClaudeTokenNeedsRefresh(acc.ExpiresAt, acc.UpdatedAt, nowSec, cfg.TokenRefreshLeadSec, cfg.TokenKeepaliveSec) {
					continue
				}
				proxyURL := ""
				if acc.ProxyID != "" {
					resolved, pErr := acctSvc.ProxyURL(ctx, acc.ProxyID)
					if pErr != nil {
						slog.Warn("Skipping Claude OAuth keepalive: bound proxy unavailable", "tenant_id", tid, "account_id", acc.ID, "error", pErr)
						continue
					}
					proxyURL = resolved
				}
				var profile accounts.ClientProfile
				if p, pErr := acctSvc.ClientProfileOf(ctx, acc.ID); pErr == nil {
					profile = p
				}
				if egressGuard != nil {
					if err := egressGuard.EnsureFreshCheck(ctx, upstream.EgressTenantProxyKey(tid, proxyURL), proxyURL, cfg, profile); err != nil {
						slog.Warn("Claude OAuth keepalive cut off by egress guard", "tenant_id", tid, "account_id", acc.ID, "error", err)
						continue
					}
				}
				if _, err := acctSvc.RefreshKeepalive(ctx, acc.ID, provider.Refresh); err != nil && ctx.Err() == nil {
					slog.Warn("Claude OAuth keepalive refresh failed", "tenant_id", tid, "account_id", acc.ID, "error", err)
				}
			}
		}
	}

	// Run initial egress check and token keepalive pass shortly after startup.
	bootTimer := time.NewTimer(3 * time.Second)
	defer bootTimer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-bootTimer.C:
		probeEgressAll()
		refreshTokensAll()
	}

	tokenTicker := time.NewTicker(60 * time.Second)
	egressTicker := time.NewTicker(5 * time.Minute)
	defer tokenTicker.Stop()
	defer egressTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-egressTicker.C:
			probeEgressAll()
		case <-tokenTicker.C:
			refreshTokensAll()
		}
	}
}
