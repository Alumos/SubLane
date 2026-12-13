package accounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/murongg/SubLane/internal/storage/db"
)

// AIExitObservation records the real exit observed when reaching an AI provider's own edge
// domain (e.g. api.anthropic.com or chatgpt.com) through a proxy or meowx-core node.
type AIExitObservation struct {
	Reachable bool   `json:"reachable"`
	ExitIP    string `json:"exit_ip,omitempty"`
	Country   string `json:"country,omitempty"`
	Colo      string `json:"colo,omitempty"`
	Warp      string `json:"warp,omitempty"`
	LatencyMS int64  `json:"latency_ms,omitempty"`
	ErrorCode string `json:"error_code,omitempty"`
}

// ProxyAIExits bundles Claude and ChatGPT/OpenAI domain-specific exit probe results for one proxy.
type ProxyAIExits struct {
	Claude    *AIExitObservation `json:"claude,omitempty"`
	OpenAI    *AIExitObservation `json:"openai,omitempty"`
	CheckedAt int64              `json:"checked_at,omitempty"`
}

func (s *Service) proxyAIExitsSettingKey() string {
	return fmt.Sprintf("proxy.ai_exits.tenant.%d", s.tenantID)
}

func (s *Service) loadProxyAIExits(ctx context.Context) map[string]ProxyAIExits {
	raw, err := s.queries.GetClientVersionState(ctx, s.proxyAIExitsSettingKey())
	if err != nil || errors.Is(err, sql.ErrNoRows) || raw == "" {
		return nil
	}
	var m map[string]ProxyAIExits
	if json.Unmarshal([]byte(raw), &m) != nil {
		return nil
	}
	return m
}

// SaveProxyAIExits persists Claude and OpenAI domain-specific exit observations for a proxy.
func (s *Service) SaveProxyAIExits(ctx context.Context, proxyID string, exits ProxyAIExits) error {
	if proxyID == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m := s.loadProxyAIExits(ctx)
	if m == nil {
		m = make(map[string]ProxyAIExits)
	}
	exits.CheckedAt = s.now().Unix()
	m[proxyID] = exits
	encoded, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return s.queries.SaveClientVersionState(ctx, db.SaveClientVersionStateParams{
		Key:   s.proxyAIExitsSettingKey(),
		Value: string(encoded),
	})
}

func (s *Service) deleteProxyAIExits(ctx context.Context, proxyID string) {
	if proxyID == "" {
		return
	}
	m := s.loadProxyAIExits(ctx)
	if m == nil {
		return
	}
	if _, ok := m[proxyID]; !ok {
		return
	}
	delete(m, proxyID)
	if encoded, err := json.Marshal(m); err == nil {
		_ = s.queries.SaveClientVersionState(ctx, db.SaveClientVersionStateParams{
			Key:   s.proxyAIExitsSettingKey(),
			Value: string(encoded),
		})
	}
}
