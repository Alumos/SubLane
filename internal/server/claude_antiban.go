package server

import (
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
	reports := map[string]upstream.EgressReport{}
	if h.egress != nil {
		reports = h.egress.AllReports()
	}
	writeJSON(w, 200, map[string]any{
		"config": cfg,
		"egress": reports,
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
	reports := map[string]upstream.EgressReport{}
	if h.egress != nil {
		reports = h.egress.AllReports()
	}
	writeJSON(w, 200, map[string]any{
		"config": saved,
		"egress": reports,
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
	results := map[string]upstream.EgressReport{}
	if input.ProxyID != "" {
		proxyURL, err := h.accounts.ProxyURL(r.Context(), input.ProxyID)
		if err != nil {
			accountError(w, err)
			return
		}
		key := upstream.EgressProxyKey(proxyURL)
		results[key] = h.egress.Probe(r.Context(), key, proxyURL, cfg.AllowedRegions, cfg.BlockedRegions)
	} else {
		// Probe direct egress plus every proxy bound to any Claude account in this workspace.
		results["direct"] = h.egress.Probe(r.Context(), "direct", "", cfg.AllowedRegions, cfg.BlockedRegions)
		list, err := h.accounts.List(r.Context())
		if err == nil {
			seen := map[string]bool{"direct": true}
			for _, acc := range list {
				if acc.Provider != "claude" || acc.ProxyID == "" {
					continue
				}
				proxyURL, pErr := h.accounts.ProxyURL(r.Context(), acc.ProxyID)
				if pErr != nil || proxyURL == "" {
					continue
				}
				key := upstream.EgressProxyKey(proxyURL)
				if seen[key] {
					continue
				}
				seen[key] = true
				var profile accounts.ClientProfile
				if fp, fpErr := h.accounts.Fingerprint(r.Context(), acc.ID); fpErr == nil {
					profile = fp.Profile
				}
				allowed, blocked := accounts.EffectiveClaudeRegions(cfg, profile)
				results[key] = h.egress.Probe(r.Context(), key, proxyURL, allowed, blocked)
			}
		}
	}
	writeJSON(w, 200, map[string]any{
		"config": cfg,
		"egress": results,
	})
}
