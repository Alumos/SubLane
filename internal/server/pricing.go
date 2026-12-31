package server

import (
	"encoding/json"
	"net/http"
	"sync"

	"github.com/murongg/SubLane/internal/pricing"
)

type pricingHTTP struct {
	service   *pricing.Service
	mu        sync.RWMutex
	version   uint64
	updatedAt int64
	payload   []byte
}

func (h *pricingHTTP) catalog(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
		return
	}
	version := h.service.Version()
	updatedAt := h.service.UpdatedAt()
	h.mu.RLock()
	if h.payload != nil && h.version == version && h.updatedAt == updatedAt {
		payload := h.payload
		h.mu.RUnlock()
		writeRawJSON(w, payload)
		return
	}
	h.mu.RUnlock()

	encoded, err := json.Marshal(map[string]any{
		"unit":       "micro_usd_per_million_tokens",
		"updated_at": updatedAt,
		"prices":     h.service.List(),
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "unavailable"})
		return
	}
	h.mu.Lock()
	h.version = version
	h.updatedAt = updatedAt
	h.payload = encoded
	h.mu.Unlock()
	writeRawJSON(w, encoded)
}

func (h *pricingHTTP) refresh(w http.ResponseWriter, r *http.Request) {
	if h.service == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "unavailable"})
		return
	}
	if err := h.service.RefreshNow(r.Context()); err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "pricing_sync_failed"})
		return
	}
	h.catalog(w, r)
}
