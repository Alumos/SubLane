package accounts

import (
	"bytes"
	"encoding/json"
	"maps"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	MaxSingleImportBytes = 64 << 10
	MaxBatchImportBytes  = 2 << 20
	MaxBatchImportItems  = 100
)

// ParsedImport represents a normalized subscription credential parsed from Codex CLI,
// CLIProxyAPI (CPA), or Sub2API export JSON.
type ParsedImport struct {
	Provider     string
	Name         string
	Format       string // "codex", "cpa", or "sub2"
	Credential   Credential
	NeedsRefresh bool
}

// BatchCandidate represents one entry extracted from a batch JSON array, Sub2API export
// envelope, or single-object payload. Individual entries carry their own parse error so
// mixed exports (for example containing an API-key entry alongside OAuth accounts) do not
// abort valid entries.
type BatchCandidate struct {
	Index        int
	Name         string
	Provider     string
	Format       string
	Credential   Credential
	NeedsRefresh bool
	Err          error
}

// ParseImport parses a single subscription credential from Codex CLI, CPA, or Sub2API JSON.
// When refresh_token is valid but access_token or account_id is missing, NeedsRefresh is set
// so callers with a configured OAuth refresher can complete the credential before saving.
func ParseImport(defaultProvider string, raw []byte) (ParsedImport, error) {
	return parseAccountObject(defaultProvider, raw, true)
}

// ParseImportBatch extracts one or more subscription import candidates from a single object,
// a JSON array of objects, or a Sub2API export envelope ({ "accounts": [...] }).
func ParseImportBatch(defaultProvider string, raw []byte) ([]BatchCandidate, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > MaxBatchImportBytes {
		return nil, ErrInput
	}
	if defaultProvider != "" && !SubscriptionProvider(defaultProvider) {
		return nil, ErrInput
	}

	var rawItems []json.RawMessage
	switch trimmed[0] {
	case '[':
		if err := json.Unmarshal(trimmed, &rawItems); err != nil || len(rawItems) == 0 {
			return nil, ErrInput
		}
	case '{':
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &envelope); err != nil || envelope == nil {
			return nil, ErrInput
		}
		if accountsField, ok := envelope["accounts"]; ok && len(bytes.TrimSpace(accountsField)) > 0 && string(bytes.TrimSpace(accountsField)) != "null" {
			if err := json.Unmarshal(accountsField, &rawItems); err != nil || len(rawItems) == 0 {
				return nil, ErrInput
			}
		} else {
			rawItems = []json.RawMessage{trimmed}
		}
	default:
		return nil, ErrInput
	}

	if len(rawItems) > MaxBatchImportItems {
		return nil, ErrLimit
	}

	results := make([]BatchCandidate, 0, len(rawItems))
	for i, item := range rawItems {
		parsed, err := parseAccountObject(defaultProvider, item, true)
		candidate := BatchCandidate{
			Index:        i,
			Name:         parsed.Name,
			Provider:     parsed.Provider,
			Format:       parsed.Format,
			Credential:   parsed.Credential,
			NeedsRefresh: parsed.NeedsRefresh,
			Err:          err,
		}
		if candidate.Name == "" {
			candidate.Name = extractFallbackName(item)
		}
		results = append(results, candidate)
	}
	return results, nil
}

// NormalizeAutoName returns a valid 1..64 rune display name chosen from candidate strings.
func NormalizeAutoName(candidates ...string) string {
	for _, candidate := range candidates {
		cleaned := strings.TrimSpace(strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}, candidate))
		if cleaned == "" {
			continue
		}
		if utf8.RuneCountInString(cleaned) > 64 {
			runes := []rune(cleaned)
			cleaned = strings.TrimSpace(string(runes[:64]))
		}
		if name, err := NormalizeName(cleaned); err == nil {
			return name
		}
	}
	return ""
}

func extractFallbackName(raw []byte) string {
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil || top == nil {
		return ""
	}
	if s, ok := rawString(top["name"]); ok && s != "" {
		return NormalizeAutoName(s)
	}
	if s, ok := rawString(top["email"]); ok && s != "" {
		return NormalizeAutoName(s)
	}
	return ""
}

func parseAccountObject(expectedProvider string, raw []byte, allowPartial bool) (ParsedImport, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || len(trimmed) > MaxSingleImportBytes || trimmed[0] != '{' {
		return ParsedImport{}, ErrInput
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil || top == nil {
		return ParsedImport{}, ErrInput
	}

	// Reject explicit API-key payloads everywhere (top-level and nested blocks).
	if hasAPIKeyMaterial(top) {
		return ParsedImport{}, ErrInput
	}
	var credsMap, tokensMap, extraMap map[string]json.RawMessage
	if rawCreds, ok := top["credentials"]; ok && !isJSONNull(rawCreds) {
		if err := json.Unmarshal(rawCreds, &credsMap); err != nil || credsMap == nil {
			return ParsedImport{}, ErrInput
		}
		if hasAPIKeyMaterial(credsMap) {
			return ParsedImport{}, ErrInput
		}
	}
	if rawTokens, ok := top["tokens"]; ok && !isJSONNull(rawTokens) {
		if err := json.Unmarshal(rawTokens, &tokensMap); err != nil || tokensMap == nil {
			return ParsedImport{}, ErrInput
		}
		if hasAPIKeyMaterial(tokensMap) {
			return ParsedImport{}, ErrInput
		}
	}
	if rawExtra, ok := top["extra"]; ok && !isJSONNull(rawExtra) {
		if err := json.Unmarshal(rawExtra, &extraMap); err != nil {
			extraMap = nil
		}
	}

	// Validate auth mode / auth kind markers.
	authMode, ok := optionalString(top, "auth_mode")
	if !ok {
		return ParsedImport{}, ErrInput
	}
	authKind, ok := optionalString(top, "auth_kind")
	if !ok {
		return ParsedImport{}, ErrInput
	}
	if authKind == "" && credsMap != nil {
		if authKind, ok = optionalString(credsMap, "auth_kind"); !ok {
			return ParsedImport{}, ErrInput
		}
	}
	if authMode != "" {
		switch strings.ToLower(strings.TrimSpace(authMode)) {
		case "chatgpt", "oauth":
		default:
			return ParsedImport{}, ErrInput
		}
	}
	if authKind != "" && strings.ToLower(strings.TrimSpace(authKind)) != "oauth" {
		return ParsedImport{}, ErrInput
	}

	// Resolve and cross-check provider across platform / provider / type markers.
	provider, err := resolveImportProvider(expectedProvider, top, credsMap, tokensMap, authMode)
	if err != nil {
		return ParsedImport{}, err
	}

	// Identify source format for UI diagnostics.
	format := "cpa"
	if credsMap != nil || hasNonEmptyString(top, "platform") || strings.EqualFold(firstString(top, "type"), "oauth") {
		format = "sub2"
	} else if tokensMap != nil || strings.EqualFold(authMode, "chatgpt") {
		format = "codex"
	}

	// Extract core credential fields. Prefer nested credentials/tokens over top-level.
	sources := make([]map[string]json.RawMessage, 0, 4)
	if credsMap != nil {
		sources = append(sources, credsMap)
	}
	if tokensMap != nil {
		sources = append(sources, tokensMap)
	}
	sources = append(sources, top)
	if extraMap != nil {
		sources = append(sources, extraMap)
	}

	accessToken, ok := lookupStrictString(sources, "access_token", "accessToken")
	if !ok {
		return ParsedImport{}, ErrInput
	}
	refreshToken, ok := lookupStrictString(sources, "refresh_token", "refreshToken")
	if !ok {
		return ParsedImport{}, ErrInput
	}
	idToken, ok := lookupStrictString(sources, "id_token", "idToken")
	if !ok {
		return ParsedImport{}, ErrInput
	}
	accountID, ok := lookupStrictString(sources, "account_id", "accountId", "chatgpt_account_id", "chatgptAccountId")
	if !ok {
		return ParsedImport{}, ErrInput
	}
	email, ok := lookupStrictString(sources, "email")
	if !ok {
		return ParsedImport{}, ErrInput
	}
	plan, ok := lookupStrictString(sources, "plan", "plan_type", "chatgpt_plan_type", "planType", "chatgptPlanType")
	if !ok {
		return ParsedImport{}, ErrInput
	}
	displayName, _ := lookupStrictString([]map[string]json.RawMessage{top, extraMap}, "name")

	expiresAt, err := lookupFlexExpiry(sources)
	if err != nil {
		return ParsedImport{}, ErrInput
	}

	c := Credential{
		Provider:     provider,
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		IDToken:      idToken,
		AccountID:    accountID,
		Email:        email,
		Plan:         plan,
		ExpiresAt:    expiresAt,
	}

	if provider == "codex" {
		c.Provider = ""
		c.Metadata = nil
		if err := enrichCodexCredential(&c); err != nil {
			return ParsedImport{}, err
		}
	} else {
		if err := enrichNonCodexCredential(&c, provider, top, credsMap, extraMap); err != nil {
			return ParsedImport{}, err
		}
	}

	// Never trust imported endpoint or proxy overrides.
	c.BaseURL = ""
	c.APIPlatform = ""
	c.APIProtocol = ""
	c.ProxyURL = ""

	needsRefresh := false
	if allowPartial && validToken(c.RefreshToken) && (c.AccessToken == "" || c.AccountID == "") {
		if err := validatePartialCredential(c); err != nil {
			return ParsedImport{}, err
		}
		needsRefresh = true
	} else {
		if err := c.validate(); err != nil {
			return ParsedImport{}, err
		}
	}

	name := NormalizeAutoName(displayName, c.Email, c.AccountID, provider)
	return ParsedImport{
		Provider:     provider,
		Name:         name,
		Format:       format,
		Credential:   c,
		NeedsRefresh: needsRefresh,
	}, nil
}

func hasAPIKeyMaterial(m map[string]json.RawMessage) bool {
	for _, key := range []string{"OPENAI_API_KEY", "api_key", "apiKey"} {
		raw, ok := m[key]
		if !ok || isJSONNull(raw) {
			continue
		}
		var s string
		if json.Unmarshal(raw, &s) == nil {
			if strings.TrimSpace(s) != "" {
				return true
			}
			continue
		}
		// Non-null, non-string value in an API key field is invalid.
		return true
	}
	return false
}

func importableProvider(provider string) bool {
	return SubscriptionProvider(provider) && provider != "copilot" && provider != "google-ultra"
}

func resolveImportProvider(expected string, top, creds, tokens map[string]json.RawMessage, authMode string) (string, error) {
	if expected != "" && !importableProvider(expected) {
		return "", ErrInput
	}
	hasOAuthShape := creds != nil || tokens != nil || strings.EqualFold(authMode, "chatgpt") || strings.EqualFold(authMode, "oauth")

	// Collect all explicit provider hints across top-level and credentials block.
	type hint struct {
		key   string
		value string
	}
	var hints []hint
	for _, src := range []map[string]json.RawMessage{top, creds} {
		if src == nil {
			continue
		}
		for _, key := range []string{"type", "platform", "provider"} {
			val, ok := optionalString(src, key)
			if !ok {
				return "", ErrInput
			}
			if val != "" {
				hints = append(hints, hint{key: key, value: strings.ToLower(strings.TrimSpace(val))})
			}
		}
	}

	detected := ""
	for _, h := range hints {
		mapped, isGenericOAuth, valid := mapProviderHint(h.key, h.value, hasOAuthShape)
		if !valid {
			return "", ErrInput
		}
		if isGenericOAuth {
			hasOAuthShape = true
			continue
		}
		if mapped != "" {
			if detected != "" && detected != mapped {
				return "", ErrInput
			}
			detected = mapped
		}
	}

	// Re-check if "openai" appeared before "type":"oauth" was seen.
	if detected == "" {
		for _, h := range hints {
			if h.value == "openai" && hasOAuthShape {
				detected = "codex"
			}
		}
	}

	if expected != "" {
		if detected != "" && detected != expected {
			return "", ErrInput
		}
		return expected, nil
	}
	if detected != "" {
		return detected, nil
	}
	return "codex", nil
}

func mapProviderHint(key, value string, hasOAuthShape bool) (mapped string, isGenericOAuth bool, valid bool) {
	switch value {
	case "api_key", "apikey", "api-key", "openai-api-key", "setup-token", "setup_token", "console":
		return "", false, false
	case "oauth", "oauth2", "session", "subscription":
		if key == "type" {
			return "", true, true
		}
		return "", false, false
	case "codex", "chatgpt", "chatgpt-codex":
		return "codex", false, true
	case "openai":
		// Accept "openai" as Codex subscription only when used in Sub2API platform/OAuth form,
		// not as an arbitrary non-Codex provider tag when an API key was intended.
		if key == "platform" || hasOAuthShape {
			return "codex", false, true
		}
		return "", false, false
	case "claude", "anthropic":
		return "claude", false, true
	case "antigravity":
		return "antigravity", false, true
	case "xai", "grok":
		return "xai", false, true
	default:
		return "", false, false
	}
}

func enrichCodexCredential(c *Credential) error {
	idClaims := tokenClaims(c.IDToken)
	accessClaims := tokenClaims(c.AccessToken)

	// Merge AccountID from id_token, then access_token, checking agreement with any explicit account_id.
	for _, claimAccountID := range []string{idClaims.AccountID, accessClaims.AccountID} {
		if claimAccountID == "" {
			continue
		}
		if c.AccountID != "" && c.AccountID != claimAccountID {
			return ErrIdentity
		}
		c.AccountID = claimAccountID
	}

	// Merge Email and Plan, preferring id_token claims then access_token claims.
	if idClaims.Email != "" {
		c.Email = idClaims.Email
	} else if accessClaims.Email != "" {
		c.Email = accessClaims.Email
	}
	if idClaims.Plan != "" {
		c.Plan = idClaims.Plan
	} else if accessClaims.Plan != "" {
		c.Plan = accessClaims.Plan
	}
	if c.ExpiresAt == 0 {
		c.ExpiresAt = accessClaims.Expiry
	}
	return nil
}

func enrichNonCodexCredential(c *Credential, provider string, top, creds, extra map[string]json.RawMessage) error {
	c.Provider = provider
	c.Metadata = make(map[string]json.RawMessage)

	metaSources := make([]map[string]json.RawMessage, 0, 3)
	if top != nil {
		metaSources = append(metaSources, top)
	}
	if creds != nil {
		metaSources = append(metaSources, creds)
	}
	if extra != nil {
		metaSources = append(metaSources, extra)
	}

	// Preserve and strictly validate supported metadata keys across top-level and credentials blocks.
	type metaAlias struct {
		canonical string
		aliases   []string
	}
	metaKeys := []metaAlias{
		{"account_uuid", []string{"account_uuid", "accountUuid"}},
		{"organization_uuid", []string{"organization_uuid", "organizationUuid", "org_uuid"}},
		{"organization_name", []string{"organization_name", "organizationName"}},
		{"claude_device_ids", []string{"claude_device_ids"}},
		{"project_id", []string{"project_id", "projectId"}},
		{"token_type", []string{"token_type", "tokenType"}},
		{"scope", []string{"scope"}},
	}
	for _, spec := range metaKeys {
		for _, src := range metaSources {
			for _, alias := range spec.aliases {
				value, ok := src[alias]
				if !ok || isJSONNull(value) {
					continue
				}
				if spec.canonical == "claude_device_ids" {
					var ids []string
					if json.Unmarshal(value, &ids) != nil || len(ids) > 16 {
						return ErrInput
					}
					for _, id := range ids {
						if !validMetadata(id) {
							return ErrInput
						}
					}
				} else {
					var text string
					if json.Unmarshal(value, &text) != nil || !validMetadata(text) {
						return ErrInput
					}
				}
				if _, exists := c.Metadata[spec.canonical]; !exists {
					c.Metadata[spec.canonical] = value
				}
			}
		}
	}

	explicitAccountID := c.AccountID
	c.AccountID = strings.ToLower(strings.TrimSpace(c.Email))

	switch provider {
	case "claude":
		accountUUID := metadataString(c.Metadata, "account_uuid")
		orgUUID := metadataString(c.Metadata, "organization_uuid")
		if accountUUID != "" {
			c.AccountID = accountUUID
			if orgUUID != "" {
				c.AccountID += ":" + orgUUID
			}
		} else if c.AccountID == "" && explicitAccountID != "" {
			c.AccountID = explicitAccountID
		}
	case "antigravity":
		if c.AccountID == "" && explicitAccountID != "" {
			c.AccountID = explicitAccountID
		}
	case "xai":
		sub, ok := lookupStrictString(metaSources, "sub")
		if !ok {
			return ErrInput
		}
		identity := tokenClaims(c.IDToken)
		if identity.Subject != "" {
			if sub != "" && sub != identity.Subject {
				return ErrIdentity
			}
			sub = identity.Subject
		}
		if identity.Email != "" {
			c.Email = identity.Email
		}
		// The stable OAuth subject survives email changes and must agree with imported identity.
		if sub != "" {
			if explicitAccountID != "" && explicitAccountID != sub {
				return ErrIdentity
			}
			c.AccountID = sub
		} else if explicitAccountID != "" {
			c.AccountID = explicitAccountID
		}
	}

	if c.ExpiresAt == 0 {
		c.ExpiresAt = tokenClaims(c.AccessToken).Expiry
	}
	return nil
}

func validatePartialCredential(c Credential) error {
	if !SubscriptionProvider(c.Kind()) || !validToken(c.RefreshToken) || len(c.IDToken) > 16384 || len(c.AccountID) > 256 || len(c.Email) > 320 || len(c.Plan) > 64 || c.ExpiresAt < 0 {
		return ErrInput
	}
	if c.AccessToken != "" && !validToken(c.AccessToken) {
		return ErrInput
	}
	if c.BaseURL != "" || c.APIPlatform != "" || c.APIProtocol != "" {
		return ErrInput
	}
	for _, value := range []string{c.AccountID, c.Email, c.Plan} {
		if strings.IndexFunc(value, unicode.IsControl) >= 0 {
			return ErrInput
		}
	}
	if c.Kind() == "codex" {
		id, access := tokenClaims(c.IDToken), tokenClaims(c.AccessToken)
		for _, token := range []claims{id, access} {
			for _, value := range []string{token.UserID, token.UserAlias, token.Subject} {
				if len(value) > 256 || strings.IndexFunc(value, unicode.IsControl) >= 0 {
					return ErrInput
				}
			}
			if c.AccountID != "" && token.AccountID != "" && token.AccountID != c.AccountID {
				return ErrIdentity
			}
			if token.UserAlias != "" && token.UserAlias != token.UserID {
				return ErrIdentity
			}
		}
		if id.UserID != "" && access.UserID != "" && id.UserID != access.UserID {
			return ErrIdentity
		}
		if id.Subject != "" && access.Subject != "" && id.Subject != access.Subject {
			return ErrIdentity
		}
	}
	return nil
}

// mergeCompletedImport fills non-conflicting metadata/email/plan from a partial import
// when the upstream refresh response omits them.
func mergeCompletedImport(partial, completed Credential) Credential {
	if completed.Email == "" {
		completed.Email = partial.Email
	}
	if completed.Plan == "" {
		completed.Plan = partial.Plan
	}
	if len(partial.Metadata) > 0 {
		if completed.Metadata == nil {
			completed.Metadata = make(map[string]json.RawMessage, len(partial.Metadata))
		} else {
			completed.Metadata = maps.Clone(completed.Metadata)
		}
		for k, v := range partial.Metadata {
			if _, exists := completed.Metadata[k]; !exists {
				completed.Metadata[k] = v
			}
		}
	}
	return completed
}

func metadataString(metadata map[string]json.RawMessage, key string) string {
	raw, ok := metadata[key]
	if !ok {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return ""
	}
	return strings.TrimSpace(s)
}

func isJSONNull(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func rawString(raw json.RawMessage) (string, bool) {
	if isJSONNull(raw) {
		return "", true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

func optionalString(m map[string]json.RawMessage, key string) (string, bool) {
	raw, ok := m[key]
	if !ok || isJSONNull(raw) {
		return "", true
	}
	return rawString(raw)
}

func firstString(m map[string]json.RawMessage, key string) string {
	s, ok := optionalString(m, key)
	if !ok {
		return ""
	}
	return s
}

func hasNonEmptyString(m map[string]json.RawMessage, key string) bool {
	return strings.TrimSpace(firstString(m, key)) != ""
}

func lookupStrictString(sources []map[string]json.RawMessage, keys ...string) (string, bool) {
	for _, src := range sources {
		if src == nil {
			continue
		}
		for _, key := range keys {
			raw, ok := src[key]
			if !ok || isJSONNull(raw) {
				continue
			}
			s, valid := rawString(raw)
			if !valid {
				return "", false
			}
			if s != "" {
				return s, true
			}
		}
	}
	return "", true
}

func lookupFlexExpiry(sources []map[string]json.RawMessage) (int64, error) {
	for _, src := range sources {
		if src == nil {
			continue
		}
		for _, key := range []string{"expires_at", "expiresAt", "expired"} {
			raw, ok := src[key]
			if !ok || isJSONNull(raw) {
				continue
			}
			ts, err := parseFlexExpiry(raw)
			if err != nil {
				return 0, err
			}
			if ts > 0 {
				return ts, nil
			}
		}
	}
	return 0, nil
}

var flexExpiryLayouts = []string{
	time.RFC3339Nano,
	time.RFC3339,
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05",
}

func parseFlexExpiry(raw json.RawMessage) (int64, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, nil
	}
	if trimmed[0] == '"' {
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return 0, ErrInput
		}
		text = strings.TrimSpace(text)
		if text == "" {
			return 0, nil
		}
		if n, err := strconv.ParseInt(text, 10, 64); err == nil {
			return normalizeEpoch(n)
		}
		for _, layout := range flexExpiryLayouts {
			if layout == time.RFC3339Nano || layout == time.RFC3339 {
				if parsed, err := time.Parse(layout, text); err == nil {
					return normalizeEpoch(parsed.Unix())
				}
			} else {
				if parsed, err := time.ParseInLocation(layout, text, time.UTC); err == nil {
					return normalizeEpoch(parsed.Unix())
				}
			}
		}
		return 0, ErrInput
	}
	var num float64
	if err := json.Unmarshal(trimmed, &num); err != nil || math.IsNaN(num) || math.IsInf(num, 0) || num < 0 {
		return 0, ErrInput
	}
	return normalizeEpoch(int64(num))
}

func normalizeEpoch(value int64) (int64, error) {
	if value < 0 {
		return 0, ErrInput
	}
	if value >= 1_000_000_000_000 {
		value /= 1000
	}
	if value > 253402300799 {
		return 0, ErrInput
	}
	return value, nil
}
