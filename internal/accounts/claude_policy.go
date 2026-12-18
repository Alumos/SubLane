package accounts

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/murongg/SubLane/internal/audit"
	"github.com/murongg/SubLane/internal/storage/db"
)

// ClaudeModelLimit describes an optional context window / max output pre-flight limit for a model.
type ClaudeModelLimit struct {
	Context   int `json:"context"`
	MaxOutput int `json:"max_output,omitempty"`
}

// ClaudeAntiBanConfig holds workspace-level Claude anti-ban policies ported from ClaudeGate.
type ClaudeAntiBanConfig struct {
	// Attribution & version pinning
	AttributionHeader bool   `json:"attribution_header"`
	Entrypoint        string `json:"entrypoint"`
	// Device & session identity
	DeviceIDMode    string `json:"device_id_mode"`   // "per-account" | "shared"
	SharedDeviceID  string `json:"shared_device_id"` // 64-hex, persisted once adopted/generated
	RewriteUserID   string `json:"rewrite_user_id"`  // "off" | "device" | "full"
	SessionIDTTLSec int64  `json:"session_id_ttl_sec"`
	// Guard, canonical headers, stego, body identity & context limits
	DefaultKeyMode  string                      `json:"default_key_mode"` // "passthrough" | "claude_code"
	KeyPolicies     map[int64]string            `json:"key_policies,omitempty"`
	HeaderMode      string                      `json:"header_mode"`   // "union" | "canonical" | "off"
	StegoMode       string                      `json:"stego_mode"`    // "strip" | "block" | "log" | "off"
	IdentityMode    string                      `json:"identity_mode"` // "block" | "log" | "off"
	ContextHeadroom float64                     `json:"context_headroom"`
	ImageMaxTokens  int                         `json:"image_max_tokens"`
	ModelLimits     map[string]ClaudeModelLimit `json:"model_limits,omitempty"`
	// Egress guard & custom allowed regions & OAuth keepalive
	EgressGuardMode     string   `json:"egress_guard_mode"` // "block" | "warn" | "off"
	BlockedRegions      []string `json:"blocked_regions"`
	AllowedRegions      []string `json:"allowed_regions,omitempty"`
	TokenAutoRefresh    bool     `json:"token_auto_refresh"`
	TokenRefreshLeadSec int64    `json:"token_refresh_lead_sec"`
	TokenKeepaliveSec   int64    `json:"token_keepalive_sec"`
}

var defaultBlockedRegions = []string{"CN", "RU", "IR", "KP", "SY", "CU"}

var isoRegionCode = regexp.MustCompile(`^[A-Z]{2}$`)

// DefaultClaudeAntiBanConfig returns the default Claude anti-ban policy.
func DefaultClaudeAntiBanConfig() ClaudeAntiBanConfig {
	return ClaudeAntiBanConfig{
		AttributionHeader:   true,
		Entrypoint:          "cli",
		DeviceIDMode:        "per-account",
		RewriteUserID:       "device",
		SessionIDTTLSec:     21600,
		DefaultKeyMode:      "passthrough",
		HeaderMode:          "union",
		StegoMode:           "strip",
		IdentityMode:        "block",
		ContextHeadroom:     0.05,
		ImageMaxTokens:      1600,
		EgressGuardMode:     "block",
		BlockedRegions:      slices.Clone(defaultBlockedRegions),
		AllowedRegions:      []string{},
		TokenAutoRefresh:    true,
		TokenRefreshLeadSec: 600,
		TokenKeepaliveSec:   604800,
	}
}

// NormalizeClaudeRegions normalizes and validates a list of 2-letter ISO country/region codes.
func NormalizeClaudeRegions(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return []string{}, nil
	}
	if len(raw) > 64 {
		return nil, ErrInput
	}
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, entry := range raw {
		for part := range strings.SplitSeq(entry, ",") {
			code := strings.ToUpper(strings.TrimSpace(part))
			if code == "" {
				continue
			}
			if !isoRegionCode.MatchString(code) {
				return nil, ErrInput
			}
			if _, ok := seen[code]; ok {
				continue
			}
			seen[code] = struct{}{}
			out = append(out, code)
		}
	}
	return out, nil
}

// NormalizeClaudeAntiBanConfig validates and applies defaults to a ClaudeAntiBanConfig.
func NormalizeClaudeAntiBanConfig(in ClaudeAntiBanConfig) (ClaudeAntiBanConfig, error) {
	out := in
	out.Entrypoint = strings.TrimSpace(out.Entrypoint)
	if out.Entrypoint == "" {
		out.Entrypoint = "cli"
	}
	if len(out.Entrypoint) > 64 {
		return ClaudeAntiBanConfig{}, ErrInput
	}
	switch strings.ToLower(strings.TrimSpace(out.DeviceIDMode)) {
	case "", "per-account", "per_account":
		out.DeviceIDMode = "per-account"
	case "shared", "shared-all", "shared_all":
		out.DeviceIDMode = "shared"
	default:
		return ClaudeAntiBanConfig{}, ErrInput
	}
	out.SharedDeviceID = strings.ToLower(strings.TrimSpace(out.SharedDeviceID))
	if out.SharedDeviceID != "" {
		if len(out.SharedDeviceID) != 64 {
			return ClaudeAntiBanConfig{}, ErrInput
		}
		if raw, err := hex.DecodeString(out.SharedDeviceID); err != nil || len(raw) != 32 {
			return ClaudeAntiBanConfig{}, ErrInput
		}
	}
	switch strings.ToLower(strings.TrimSpace(out.RewriteUserID)) {
	case "", "device":
		out.RewriteUserID = "device"
	case "off", "full":
		out.RewriteUserID = strings.ToLower(strings.TrimSpace(out.RewriteUserID))
	default:
		return ClaudeAntiBanConfig{}, ErrInput
	}
	if out.SessionIDTTLSec < 0 || out.SessionIDTTLSec > 30*86400 {
		return ClaudeAntiBanConfig{}, ErrInput
	}
	switch strings.ToLower(strings.TrimSpace(out.DefaultKeyMode)) {
	case "", "passthrough":
		out.DefaultKeyMode = "passthrough"
	case "claude_code":
		out.DefaultKeyMode = "claude_code"
	default:
		return ClaudeAntiBanConfig{}, ErrInput
	}
	if len(out.KeyPolicies) > 0 {
		cleanKeys := make(map[int64]string, len(out.KeyPolicies))
		for id, mode := range out.KeyPolicies {
			if id <= 0 {
				continue
			}
			m := strings.ToLower(strings.TrimSpace(mode))
			if m == "" || m == "inherit" {
				continue
			}
			if m != "passthrough" && m != "claude_code" {
				return ClaudeAntiBanConfig{}, ErrInput
			}
			cleanKeys[id] = m
		}
		out.KeyPolicies = cleanKeys
	}
	switch strings.ToLower(strings.TrimSpace(out.HeaderMode)) {
	case "", "union":
		out.HeaderMode = "union"
	case "canonical", "off":
		out.HeaderMode = strings.ToLower(strings.TrimSpace(out.HeaderMode))
	default:
		return ClaudeAntiBanConfig{}, ErrInput
	}
	switch strings.ToLower(strings.TrimSpace(out.StegoMode)) {
	case "", "strip":
		out.StegoMode = "strip"
	case "block", "log", "off":
		out.StegoMode = strings.ToLower(strings.TrimSpace(out.StegoMode))
	default:
		return ClaudeAntiBanConfig{}, ErrInput
	}
	switch strings.ToLower(strings.TrimSpace(out.IdentityMode)) {
	case "", "block":
		out.IdentityMode = "block"
	case "log", "off":
		out.IdentityMode = strings.ToLower(strings.TrimSpace(out.IdentityMode))
	default:
		return ClaudeAntiBanConfig{}, ErrInput
	}
	if out.ContextHeadroom < 0 || out.ContextHeadroom > 0.5 {
		return ClaudeAntiBanConfig{}, ErrInput
	}
	if out.ImageMaxTokens <= 0 {
		out.ImageMaxTokens = 1600
	}
	if out.ImageMaxTokens > 100000 {
		return ClaudeAntiBanConfig{}, ErrInput
	}
	if len(out.ModelLimits) > 128 {
		return ClaudeAntiBanConfig{}, ErrInput
	}
	for k, lim := range out.ModelLimits {
		if strings.TrimSpace(k) == "" || len(k) > 128 || lim.Context <= 0 || lim.MaxOutput < 0 {
			return ClaudeAntiBanConfig{}, ErrInput
		}
	}
	switch strings.ToLower(strings.TrimSpace(out.EgressGuardMode)) {
	case "", "block":
		out.EgressGuardMode = "block"
	case "warn", "off":
		out.EgressGuardMode = strings.ToLower(strings.TrimSpace(out.EgressGuardMode))
	default:
		return ClaudeAntiBanConfig{}, ErrInput
	}
	if out.BlockedRegions == nil {
		out.BlockedRegions = slices.Clone(defaultBlockedRegions)
	} else {
		regions, err := NormalizeClaudeRegions(out.BlockedRegions)
		if err != nil {
			return ClaudeAntiBanConfig{}, err
		}
		out.BlockedRegions = regions
	}
	allowed, err := NormalizeClaudeRegions(out.AllowedRegions)
	if err != nil {
		return ClaudeAntiBanConfig{}, err
	}
	out.AllowedRegions = allowed
	if out.TokenRefreshLeadSec <= 0 {
		out.TokenRefreshLeadSec = 600
	}
	if out.TokenRefreshLeadSec < 60 || out.TokenRefreshLeadSec > 86400 {
		return ClaudeAntiBanConfig{}, ErrInput
	}
	if out.TokenKeepaliveSec <= 0 {
		out.TokenKeepaliveSec = 604800
	}
	if out.TokenKeepaliveSec < 3600 || out.TokenKeepaliveSec > 30*86400 {
		return ClaudeAntiBanConfig{}, ErrInput
	}
	return out, nil
}

// EffectiveKeyMode returns the Claude fingerprint policy ("passthrough" or "claude_code") for a key.
func (c ClaudeAntiBanConfig) EffectiveKeyMode(keyID int64) string {
	if keyID > 0 && c.KeyPolicies != nil {
		if mode, ok := c.KeyPolicies[keyID]; ok && (mode == "passthrough" || mode == "claude_code") {
			return mode
		}
	}
	if c.DefaultKeyMode == "claude_code" {
		return "claude_code"
	}
	return "passthrough"
}

func (s *Service) claudeAntiBanSettingKey() string {
	return fmt.Sprintf("claude.antiban.tenant.%d", s.tenantID)
}

// ClaudeAntiBan returns the workspace's Claude anti-ban configuration (or defaults if unset).
func (s *Service) ClaudeAntiBan(ctx context.Context) (ClaudeAntiBanConfig, error) {
	s.antiBanMu.RLock()
	if s.antiBanLoaded {
		cached := cloneClaudeAntiBanConfig(s.antiBanCache)
		s.antiBanMu.RUnlock()
		return cached, nil
	}
	s.antiBanMu.RUnlock()

	def := DefaultClaudeAntiBanConfig()
	raw, err := s.queries.GetClientVersionState(ctx, s.claudeAntiBanSettingKey())
	if errors.Is(err, sql.ErrNoRows) {
		s.storeAntiBanCache(def)
		return def, nil
	}
	if err != nil {
		return def, err
	}
	cfg := def
	if json.Unmarshal([]byte(raw), &cfg) != nil {
		s.storeAntiBanCache(def)
		return def, nil
	}
	normalized, err := NormalizeClaudeAntiBanConfig(cfg)
	if err != nil {
		s.storeAntiBanCache(def)
		return def, nil
	}
	s.storeAntiBanCache(normalized)
	return normalized, nil
}

func cloneClaudeAntiBanConfig(in ClaudeAntiBanConfig) ClaudeAntiBanConfig {
	out := in
	if in.BlockedRegions != nil {
		out.BlockedRegions = slices.Clone(in.BlockedRegions)
	}
	if in.AllowedRegions != nil {
		out.AllowedRegions = slices.Clone(in.AllowedRegions)
	}
	if in.KeyPolicies != nil {
		out.KeyPolicies = make(map[int64]string, len(in.KeyPolicies))
		for k, v := range in.KeyPolicies {
			out.KeyPolicies[k] = v
		}
	}
	if in.ModelLimits != nil {
		out.ModelLimits = make(map[string]ClaudeModelLimit, len(in.ModelLimits))
		for k, v := range in.ModelLimits {
			out.ModelLimits[k] = v
		}
	}
	return out
}

func (s *Service) storeAntiBanCache(cfg ClaudeAntiBanConfig) {
	s.antiBanMu.Lock()
	s.antiBanCache = cloneClaudeAntiBanConfig(cfg)
	s.antiBanLoaded = true
	s.antiBanMu.Unlock()
}

// SetClaudeAntiBan validates and persists the workspace's Claude anti-ban policy.
// When transitioning into "shared" device_id mode without a stored shared_device_id, it smoothly
// adopts the earliest existing Claude account's device_id rather than inventing a brand new one.
func (s *Service) SetClaudeAntiBan(ctx context.Context, cfg ClaudeAntiBanConfig) (ClaudeAntiBanConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	normalized, err := NormalizeClaudeAntiBanConfig(cfg)
	if err != nil {
		return ClaudeAntiBanConfig{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ClaudeAntiBanConfig{}, err
	}
	defer tx.Rollback()
	q := s.queries.WithTx(tx)

	// Preserve existing shared_device_id if caller omitted it.
	if normalized.SharedDeviceID == "" {
		if prevRaw, err := q.GetClientVersionState(ctx, s.claudeAntiBanSettingKey()); err == nil {
			var prev ClaudeAntiBanConfig
			if json.Unmarshal([]byte(prevRaw), &prev) == nil && len(prev.SharedDeviceID) == 64 {
				normalized.SharedDeviceID = prev.SharedDeviceID
			}
		}
	}
	if normalized.DeviceIDMode == "shared" && normalized.SharedDeviceID == "" {
		adopted, err := s.adoptOrCreateSharedDeviceID(ctx, q)
		if err != nil {
			return ClaudeAntiBanConfig{}, err
		}
		normalized.SharedDeviceID = adopted
	}
	encoded, err := json.Marshal(normalized)
	if err != nil {
		return ClaudeAntiBanConfig{}, err
	}
	if err := q.SaveClientVersionState(ctx, db.SaveClientVersionStateParams{
		Key:   s.claudeAntiBanSettingKey(),
		Value: string(encoded),
	}); err != nil {
		return ClaudeAntiBanConfig{}, err
	}
	if err := audit.Record(ctx, q, "settings.update", "settings", "claude_antiban"); err != nil {
		return ClaudeAntiBanConfig{}, err
	}
	if err := tx.Commit(); err != nil {
		return ClaudeAntiBanConfig{}, err
	}
	s.storeAntiBanCache(normalized)
	return normalized, nil
}

// ShareClaudeAccountDevice switches the workspace into "shared" device_id mode and pins
// shared_device_id to the specified Claude account's existing device_id.
func (s *Service) ShareClaudeAccountDevice(ctx context.Context, accountID string) (ClaudeAntiBanConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.get(ctx, accountID)
	if err != nil {
		return ClaudeAntiBanConfig{}, err
	}
	if row.Provider != "claude" {
		return ClaudeAntiBanConfig{}, ErrFingerprintUnsupported
	}
	cred, err := s.decrypt(row)
	if err != nil {
		return ClaudeAntiBanConfig{}, err
	}
	deviceID := claudeDeviceID(cred.Metadata)
	if deviceID == "" {
		return ClaudeAntiBanConfig{}, ErrInput
	}
	cfg, err := s.ClaudeAntiBan(ctx)
	if err != nil {
		return ClaudeAntiBanConfig{}, err
	}
	cfg.DeviceIDMode = "shared"
	cfg.SharedDeviceID = deviceID
	encoded, err := json.Marshal(cfg)
	if err != nil {
		return ClaudeAntiBanConfig{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return ClaudeAntiBanConfig{}, err
	}
	defer tx.Rollback()
	q := s.queries.WithTx(tx)
	if err := q.SaveClientVersionState(ctx, db.SaveClientVersionStateParams{
		Key:   s.claudeAntiBanSettingKey(),
		Value: string(encoded),
	}); err != nil {
		return ClaudeAntiBanConfig{}, err
	}
	if err := audit.Record(ctx, q, "account.share_device", "account", accountID); err != nil {
		return ClaudeAntiBanConfig{}, err
	}
	if err := tx.Commit(); err != nil {
		return ClaudeAntiBanConfig{}, err
	}
	s.storeAntiBanCache(cfg)
	return cfg, nil
}

// adoptOrCreateSharedDeviceID implements ClaudeGate's smooth adoption rule:
// prefer the oldest Claude account that already has a device_id so existing accounts don't all
// jump to a brand new machine simultaneously; only generate a new ID if none exist.
func (s *Service) adoptOrCreateSharedDeviceID(ctx context.Context, q *db.Queries) (string, error) {
	rows, err := q.ListAccounts(ctx, s.tenantID)
	if err != nil {
		return "", err
	}
	// ListAccounts is ordered created_at DESC; iterate from oldest to newest.
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Provider != "claude" {
			continue
		}
		full, err := q.GetAccount(ctx, db.GetAccountParams{ID: rows[i].ID, TenantID: s.tenantID})
		if err != nil {
			continue
		}
		cred, err := s.decrypt(full)
		if err != nil {
			continue
		}
		if device := claudeDeviceID(cred.Metadata); device != "" {
			return device, nil
		}
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// ResolveClaudeDeviceID returns the effective 64-hex device_id for a Claude credential under the
// workspace policy, along with whether it is shared across accounts.
func (s *Service) ResolveClaudeDeviceID(ctx context.Context, cred Credential) (string, bool, error) {
	cfg, err := s.ClaudeAntiBan(ctx)
	if err != nil {
		return claudeDeviceID(cred.Metadata), false, err
	}
	if cfg.DeviceIDMode != "shared" {
		return claudeDeviceID(cred.Metadata), false, nil
	}
	if cfg.SharedDeviceID != "" {
		return cfg.SharedDeviceID, true, nil
	}
	updated, err := s.SetClaudeAntiBan(ctx, cfg)
	if err != nil {
		return claudeDeviceID(cred.Metadata), false, err
	}
	return updated.SharedDeviceID, true, nil
}

// CompareSemver compares two 3-part decimal versions ("a.b.c"). Returns -1, 0, or 1.
func CompareSemver(a, b string) int {
	pa := strings.Split(strings.TrimSpace(a), ".")
	pb := strings.Split(strings.TrimSpace(b), ".")
	if len(pa) < 3 || len(pb) < 3 {
		return 0
	}
	for i := range 3 {
		na, errA := strconv.Atoi(pa[i])
		nb, errB := strconv.Atoi(pb[i])
		if errA != nil || errB != nil || na < 0 || nb < 0 {
			return 0
		}
		if na != nb {
			if na > nb {
				return 1
			}
			return -1
		}
	}
	return 0
}

// PickMonotonicVersion ensures an account's Claude Code version never regresses when multiple
// clients share one account. Returns the version to use and whether storage should be updated.
func PickMonotonicVersion(stored, seen string) (string, bool) {
	stored = strings.TrimSpace(stored)
	seen = strings.TrimSpace(seen)
	if seen == "" {
		return stored, false
	}
	if stored == "" {
		return seen, true
	}
	if CompareSemver(seen, stored) > 0 {
		return seen, true
	}
	return stored, false
}

// PinClaudeCCVersion monotonically advances accounts.client_profile.cc_version for a Claude account.
func (s *Service) PinClaudeCCVersion(ctx context.Context, id, seen string) (string, error) {
	seen = strings.TrimSpace(seen)
	if seen != "" && !claudePackage.MatchString(seen) {
		seen = ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	row, err := s.get(ctx, id)
	if err != nil {
		return "", err
	}
	if row.Provider != "claude" {
		return "", nil
	}
	profile := decodeProfile(row.ClientProfile)
	use, update := PickMonotonicVersion(profile.CCVersion, seen)
	if !update {
		return use, nil
	}
	profile.CCVersion = use
	if profile.Source == "" {
		profile.Source = "learned"
	}
	raw, err := json.Marshal(profile)
	if err != nil {
		return use, err
	}
	encoded := string(raw)
	if _, err := s.queries.SetClientProfile(ctx, db.SetClientProfileParams{
		ID:            id,
		TenantID:      s.tenantID,
		ClientProfile: &encoded,
		UpdatedAt:     s.now().Unix(),
	}); err != nil {
		return use, err
	}
	return use, nil
}

// EffectiveClaudeRegions returns the effective (allowedRegions, blockedRegions) for an account.
// An account's own AllowedRegions overrides workspace AllowedRegions when set.
func EffectiveClaudeRegions(cfg ClaudeAntiBanConfig, profile ClientProfile) ([]string, []string) {
	if list := profile.AllowedRegionList(); len(list) > 0 {
		return list, cfg.BlockedRegions
	}
	return cfg.AllowedRegions, cfg.BlockedRegions
}

// ClaudeDeviceID exposes the account's persisted 64-hex Claude device ID from credential metadata.
func ClaudeDeviceID(c Credential) string {
	return claudeDeviceID(c.Metadata)
}

// ClaudeAccountUUID exposes the account's persisted account_uuid from credential metadata.
func ClaudeAccountUUID(c Credential) string {
	var uuid string
	if raw, ok := c.Metadata["account_uuid"]; ok {
		_ = json.Unmarshal(raw, &uuid)
	}
	return strings.TrimSpace(uuid)
}

// WithClaudeDeviceID returns a shallow copy of Credential whose Metadata["claude_device_ids"]
// is overridden with deviceID (used for workspace shared device_id mode without mutating DB).
func WithClaudeDeviceID(c Credential, deviceID string) Credential {
	if deviceID == "" || c.Kind() != "claude" {
		return c
	}
	next, _, err := prepareClaudeIdentity(c, deviceID)
	if err != nil {
		return c
	}
	return next
}
