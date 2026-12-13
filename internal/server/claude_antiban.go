package server

import (
	"context"
	"net/http"

	"github.com/go-chi/chi/v5"
	"github.com/murongg/SubLane/internal/accounts"
	"github.com/murongg/SubLane/internal/upstream"
)

type claudeAntiBanHTTP struct {
	accounts *accounts.Service
	egress   *upstream.EgressGuard
}

func (h *claudeAntiBanHTTP) register(router chi.Router) {
	router.Get("/", h.get)
	router.Put("/", h.update)
	router.Post("/egress-check", h.checkEgress)
}

func (h *claudeAntiBanHTTP) workspaceEgressTargets(ctx context.Context, cfg accounts.ClaudeAntiBanConfig) (
	proxies []accounts.Proxy,
	accountRegions map[string][]string,
	hasDirectClaude bool,
) {
	proxies, _ = h.accounts.ListProxies(ctx)
	accountRegions = make(map[string][]string)
	if list, err := h.accounts.List(ctx); err == nil {
		for _, acc := range list {
			if acc.Provider != "claude" {
				continue
			}
			if acc.ProxyID == "" {
				hasDirectClaude = true
				continue
			}
			if fp, fpErr := h.accounts.Fingerprint(ctx, acc.ID); fpErr == nil {
				if custom := fp.Profile.AllowedRegionList(); len(custom) > 0 {
					accountRegions[acc.ProxyID] = custom
				}
			}
		}
	}
	return proxies, accountRegions, hasDirectClaude
}

func (h *claudeAntiBanHTTP) collectReports(ctx context.Context, cfg accounts.ClaudeAntiBanConfig, probe bool) map[string]upstream.EgressReport {
	results := map[string]upstream.EgressReport{}
	if h.egress == nil {
		return results
	}
	proxies, accountRegions, hasDirectClaude := h.workspaceEgressTargets(ctx, cfg)
	for _, p := range proxies {
		allowed := cfg.AllowedRegions
		if custom, ok := accountRegions[p.ID]; ok {
			allowed = custom
		}
		proxyURL, pErr := h.accounts.ProxyURL(ctx, p.ID)
		if pErr != nil || proxyURL == "" {
			if probe {
				results["proxy:"+p.ID] = upstream.EgressReport{
					ProxyKey:        "proxy:" + p.ID,
					ProxyID:         p.ID,
					ProxyName:       p.Name,
					ProxyConfigured: true,
					Conclusive:      true,
					Verdict:         "fatal",
					Reason:          "proxy_unreachable",
				}
			}
			continue
		}
		key := upstream.EgressProxyKey(proxyURL)
		var rep upstream.EgressReport
		var ok bool
		if probe {
			rep = h.egress.Probe(ctx, key, proxyURL, allowed, cfg.BlockedRegions)
			ok = true
		} else {
			rep, ok = h.egress.Report(key, allowed, cfg.BlockedRegions)
		}
		if ok {
			rep.ProxyID = p.ID
			rep.ProxyName = p.Name
			results["proxy:"+p.ID] = rep
		}
	}
	// Only show/probe direct (VPS) egress if a Claude account runs without a proxy, or if no
	// proxies exist in the workspace yet. When all Claude traffic uses dedicated proxy nodes,
	// direct VPS egress is only used internally as the proxy-bypass control group.
	if hasDirectClaude || len(proxies) == 0 {
		var rep upstream.EgressReport
		var ok bool
		if probe {
			rep = h.egress.Probe(ctx, "direct", "", cfg.AllowedRegions, cfg.BlockedRegions)
			ok = true
		} else {
			rep, ok = h.egress.Report("direct", cfg.AllowedRegions, cfg.BlockedRegions)
		}
		if ok {
			results["direct"] = rep
		}
	}
	return results
}

func (h *claudeAntiBanHTTP) get(w http.ResponseWriter, r *http.Request) {
	if h.accounts == nil {
		writeJSON(w, 503, map[string]string{"error": "unavailable"})
		return
	}
	cfg, err := h.accounts.ClaudeAntiBan(r.Context())
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "internal_error"})
		return
	}
	writeJSON(w, 200, map[string]any{
		"config": cfg,
		"egress": h.collectReports(r.Context(), cfg, false),
	})
}

func (h *claudeAntiBanHTTP) update(w http.ResponseWriter, r *http.Request) {
	if h.accounts == nil {
		writeJSON(w, 503, map[string]string{"error": "unavailable"})
		return
	}
	var input accounts.ClaudeAntiBanConfig
	if !decodeJSON(w, r, &input) {
		return
	}
	saved, err := h.accounts.SetClaudeAntiBan(r.Context(), input)
	if err != nil {
		accountError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{
		"config": saved,
		"egress": h.collectReports(r.Context(), saved, false),
	})
}

func (h *claudeAntiBanHTTP) checkEgress(w http.ResponseWriter, r *http.Request) {
	if h.accounts == nil || h.egress == nil {
		writeJSON(w, 503, map[string]string{"error": "unavailable"})
		return
	}
	var input struct {
		ProxyID string `json:"proxy_id"`
	}
	if r.ContentLength > 0 && !decodeJSON(w, r, &input) {
		return
	}
	cfg, err := h.accounts.ClaudeAntiBan(r.Context())
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "internal_error"})
		return
	}
	var results map[string]upstream.EgressReport
	if input.ProxyID != "" {
		proxyURL, err := h.accounts.ProxyURL(r.Context(), input.ProxyID)
		if err != nil {
			accountError(w, err)
			return
		}
		key := upstream.EgressProxyKey(proxyURL)
		rep := h.egress.Probe(r.Context(), key, proxyURL, cfg.AllowedRegions, cfg.BlockedRegions)
		rep.ProxyID = input.ProxyID
		if proxies, err := h.accounts.ListProxies(r.Context()); err == nil {
			for _, p := range proxies {
				if p.ID == input.ProxyID {
					rep.ProxyName = p.Name
					break
				}
			}
		}
		results = map[string]upstream.EgressReport{"proxy:" + input.ProxyID: rep}
	} else {
		results = h.collectReports(r.Context(), cfg, true)
	}
	writeJSON(w, 200, map[string]any{
		"config": cfg,
		"egress": results,
	})
}
