package server

import (
	"context"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/murongg/SubLane/internal/accounts"
	"github.com/murongg/SubLane/internal/mihomo"
	"github.com/murongg/SubLane/internal/upstream"
)

type proxyHTTP struct {
	service  *accounts.Service
	check    func(context.Context, string) (upstream.ProxyCheck, error)
	egress   *upstream.EgressGuard
	mihomo   *mihomo.Manager
	tenantID int64
}

func (h *proxyHTTP) register(router chi.Router) {
	routeErrors(router)
	router.Get("/", h.list)
	router.Get("/mihomo/status", h.mihomoStatus)
	router.Get("/ai-rules", h.aiRules)
	router.Post("/", h.create)
	router.Post("/import", h.importBatch)
	router.Post("/prune", h.pruneFailed)
	router.Post("/{id}/check", h.checkOne)
	router.Get("/{id}/ip-report", h.ipReport)
	router.Post("/{id}/ip-report/refresh", h.refreshIPReport)
	router.Put("/{id}", h.update)
	router.Delete("/{id}", h.remove)
}

func (h *proxyHTTP) mihomoStatus(w http.ResponseWriter, r *http.Request) {
	if h.mihomo == nil {
		writeJSON(w, 200, mihomo.Status{})
		return
	}
	writeJSON(w, 200, h.mihomo.Status())
}

func (h *proxyHTTP) aiRules(w http.ResponseWriter, r *http.Request) {
	claudeGroup := r.URL.Query().Get("claude_group")
	openaiGroup := r.URL.Query().Get("openai_group")
	includeShared := r.URL.Query().Get("shared") != "0"
	writeJSON(w, 200, map[string]any{
		"rule_set": mihomo.DefaultAIRuleSet(),
		"rules":    mihomo.RenderMihomoRules(claudeGroup, openaiGroup, includeShared),
	})
}

func (h *proxyHTTP) pruneFailed(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		writeJSON(w, 503, map[string]string{"error": "unavailable"})
		return
	}
	var input struct{}
	if !decodeJSON(w, r, &input) {
		return
	}
	deleted, err := h.service.DeleteFailedProxies(r.Context())
	if err != nil {
		accountError(w, err)
		return
	}
	writeJSON(w, 200, map[string]int64{"deleted_count": deleted})
}

func (h *proxyHTTP) importBatch(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		writeJSON(w, 503, map[string]string{"error": "unavailable"})
		return
	}
	var input struct {
		Text string `json:"text"`
	}
	if !decodeJSONLimit(w, r, &input, 145<<10) {
		return
	}
	rows, err := h.service.ImportProxies(r.Context(), input.Text)
	if err != nil {
		accountError(w, err)
		return
	}
	writeJSON(w, 201, map[string]any{"proxies": rows})
}

func (h *proxyHTTP) checkOne(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		writeJSON(w, 503, map[string]string{"error": "unavailable"})
		return
	}
	var input struct{}
	if !decodeJSON(w, r, &input) {
		return
	}
	id := chi.URLParam(r, "id")
	address, revision, err := h.service.ProxyCheckTarget(r.Context(), id)
	if err != nil {
		accountError(w, err)
		return
	}
	var result upstream.ProxyCheck
	var claudeExit, openaiExit upstream.AIExitProbe
	hasAI := false
	if h.check != nil {
		result, err = h.check(r.Context(), address)
	} else {
		result, claudeExit, openaiExit, err = upstream.CheckProxyWithAI(r.Context(), address)
		hasAI = true
	}
	if err != nil {
		accountError(w, err)
		return
	}
	if hasAI {
		_ = h.service.SaveProxyAIExits(r.Context(), id, accounts.ProxyAIExits{
			Claude: &accounts.AIExitObservation{
				Reachable: claudeExit.Reachable,
				ExitIP:    claudeExit.ExitIP,
				Country:   claudeExit.Country,
				Colo:      claudeExit.Colo,
				Warp:      claudeExit.Warp,
				LatencyMS: claudeExit.LatencyMS,
				ErrorCode: claudeExit.ErrorCode,
			},
			OpenAI: &accounts.AIExitObservation{
				Reachable: openaiExit.Reachable,
				ExitIP:    openaiExit.ExitIP,
				Country:   openaiExit.Country,
				Colo:      openaiExit.Colo,
				Warp:      openaiExit.Warp,
				LatencyMS: openaiExit.LatencyMS,
				ErrorCode: openaiExit.ErrorCode,
			},
		})
		if h.egress != nil && claudeExit.Reachable {
			// Feed the live Claude domain exit directly into EgressGuard so custom region allowlists react immediately.
			trace := upstream.EgressTrace{
				OK:   true,
				IP:   claudeExit.ExitIP,
				Loc:  claudeExit.Country,
				Colo: claudeExit.Colo,
				Warp: claudeExit.Warp,
			}
			egressKey := upstream.EgressTenantProxyKey(h.tenantID, address)
			h.egress.RecordReport(egressKey, upstream.EgressReport{
				ProxyKey:        egressKey,
				ProxyID:         id,
				ProxyConfigured: true,
				Proxied:         trace,
				Observed:        trace,
				Conclusive:      true,
				Verdict:         "ok",
				CheckedAt:       time.Now().Unix(),
			})
		}
	}
	proxy, err := h.service.SaveProxyCheck(r.Context(), id, revision, accounts.ProxyObservation{Reachable: result.Reachable, ExitIP: result.ExitIP, Country: result.Country, Region: result.Region, City: result.City, LatencyMS: result.LatencyMS, ErrorCode: result.ErrorCode})
	if err != nil {
		accountError(w, err)
		return
	}
	writeJSON(w, 200, proxy)
}

func (h *proxyHTTP) list(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		writeJSON(w, 503, map[string]string{"error": "unavailable"})
		return
	}
	rows, err := h.service.ListProxies(r.Context())
	if err != nil {
		accountError(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"proxies": rows})
}

func (h *proxyHTTP) create(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		writeJSON(w, 503, map[string]string{"error": "unavailable"})
		return
	}
	var input struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	}
	if !decodeJSONLimit(w, r, &input, 8<<10) {
		return
	}
	proxy, err := h.service.CreateProxy(r.Context(), input.Name, input.URL)
	if err != nil {
		accountError(w, err)
		return
	}
	writeJSON(w, 201, proxy)
}

func (h *proxyHTTP) update(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		writeJSON(w, 503, map[string]string{"error": "unavailable"})
		return
	}
	var input struct {
		Name string `json:"name"`
		URL  string `json:"url"`
	}
	if !decodeJSONLimit(w, r, &input, 8<<10) {
		return
	}
	proxy, err := h.service.UpdateProxy(r.Context(), chi.URLParam(r, "id"), input.Name, input.URL)
	if err != nil {
		accountError(w, err)
		return
	}
	writeJSON(w, 200, proxy)
}

func (h *proxyHTTP) remove(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		writeJSON(w, 503, map[string]string{"error": "unavailable"})
		return
	}
	var input struct{}
	if !decodeJSON(w, r, &input) {
		return
	}
	if err := h.service.DeleteProxy(r.Context(), chi.URLParam(r, "id")); err != nil {
		accountError(w, err)
		return
	}
	w.WriteHeader(204)
}
