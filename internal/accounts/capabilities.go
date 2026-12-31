package accounts

const MaxModelTokens = 1_000_000_000

// validReasoningLevel matches ^[a-zA-Z0-9][a-zA-Z0-9_-]{0,15}$ without regexp overhead.
func validReasoningLevel(s string) bool {
	if len(s) == 0 || len(s) > 16 {
		return false
	}
	c0 := s[0]
	if !((c0 >= 'a' && c0 <= 'z') || (c0 >= 'A' && c0 <= 'Z') || (c0 >= '0' && c0 <= '9')) {
		return false
	}
	for i := 1; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// Nil fields mean unreported, including booleans: unknown must never become false.
type ModelCapabilities struct {
	ContextWindow            *int64   `json:"context_window,omitempty"`
	MaxOutputTokens          *int64   `json:"max_output_tokens,omitempty"`
	SupportedReasoningLevels []string `json:"supported_reasoning_levels,omitempty"`
	SupportsImages           *bool    `json:"supports_images,omitempty"`
	SupportsTools            *bool    `json:"supports_tools,omitempty"`
}

func (c ModelCapabilities) Valid() bool {
	for _, limit := range []*int64{c.ContextWindow, c.MaxOutputTokens} {
		if limit != nil && (*limit <= 0 || *limit > MaxModelTokens) {
			return false
		}
	}
	if len(c.SupportedReasoningLevels) > 8 {
		return false
	}
	for _, level := range c.SupportedReasoningLevels {
		if !validReasoningLevel(level) {
			return false
		}
	}
	return true
}

func (c ModelCapabilities) Empty() bool {
	return c.ContextWindow == nil && c.MaxOutputTokens == nil && len(c.SupportedReasoningLevels) == 0 && c.SupportsImages == nil && c.SupportsTools == nil
}

func normalizedCapabilities(modelSet map[string]struct{}, capabilities map[string]ModelCapabilities) (map[string]ModelCapabilities, error) {
	if len(capabilities) > len(modelSet) {
		return nil, ErrInput
	}
	if len(capabilities) == 0 {
		return map[string]ModelCapabilities{}, nil
	}
	result := make(map[string]ModelCapabilities, len(capabilities))
	for id, capability := range capabilities {
		if _, ok := modelSet[id]; !ok || !capability.Valid() {
			return nil, ErrInput
		}
		if !capability.Empty() {
			result[id] = capability
		}
	}
	return result, nil
}
