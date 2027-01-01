package upstream

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/murongg/SubLane/internal/accounts"
)

const claudeSessionMaxEntries = 5000

// ClaudeSessionStore maintains idle-window derived session IDs keyed by (keySeed|accountID).
// Mixing accountID prevents two accounts from ever sharing one derived session ID, while idle-based
// expiration avoids mid-conversation rotation during long dialogues.
type ClaudeSessionStore struct {
	mu      sync.Mutex
	entries map[string]*claudeSessionEntry
	now     func() time.Time
}

type claudeSessionEntry struct {
	id     string
	seenAt time.Time
}

func NewClaudeSessionStore() *ClaudeSessionStore {
	return &ClaudeSessionStore{
		entries: make(map[string]*claudeSessionEntry),
		now:     time.Now,
	}
}

var defaultClaudeSessions = NewClaudeSessionStore()

// ClaudeUUIDFromSeed mirrors ClaudeGate's uuidFrom(seed): deterministic UUIDv4-shaped string.
func ClaudeUUIDFromSeed(seed string) string {
	sum := sha256.Sum256([]byte(seed))
	h := hex.EncodeToString(sum[:])
	return h[0:8] + "-" + h[8:12] + "-4" + h[13:16] + "-a" + h[17:20] + "-" + h[20:32]
}

// Derive returns an active session ID for (keySeed, accountID), rotating only after idle >= ttlSec.
func (s *ClaudeSessionStore) Derive(keySeed, accountID string, ttlSec int64) string {
	now := s.now()
	ttl := time.Duration(ttlSec) * time.Second
	key := keySeed + "|" + accountID

	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.entries[key]; ok {
		if ttl <= 0 || now.Sub(cur.seenAt) < ttl {
			cur.seenAt = now
			return cur.id
		}
	}
	if len(s.entries) >= claudeSessionMaxEntries {
		var oldestKey string
		var oldestTime time.Time
		for k, v := range s.entries {
			if oldestKey == "" || v.seenAt.Before(oldestTime) {
				oldestKey = k
				oldestTime = v.seenAt
			}
		}
		if oldestKey != "" {
			delete(s.entries, oldestKey)
		}
	}
	id := ClaudeUUIDFromSeed(key + "|" + strconv.FormatInt(now.UnixMilli(), 10))
	s.entries[key] = &claudeSessionEntry{id: id, seenAt: now}
	return id
}

// BodySessionOf extracts metadata.user_id.session_id from a Claude Messages JSON payload.
func BodySessionOf(body []byte) string {
	var root struct {
		Metadata struct {
			UserID string `json:"user_id"`
		} `json:"metadata"`
	}
	if json.Unmarshal(body, &root) != nil || root.Metadata.UserID == "" {
		return ""
	}
	var parsed struct {
		SessionID string `json:"session_id"`
	}
	if json.Unmarshal([]byte(root.Metadata.UserID), &parsed) != nil {
		return ""
	}
	return strings.TrimSpace(parsed.SessionID)
}

// ResolveClaudeSessionID resolves the session ID using ClaudeGate's 3-level priority:
// 1) X-Claude-Code-Session-Id header
// 2) body.metadata.user_id.session_id
// 3) idle-window derived UUID bound to (keySeed, accountID)
func ResolveClaudeSessionID(store *ClaudeSessionStore, headers http.Header, body []byte, keySeed, accountID string, ttlSec int64) (string, string) {
	if store == nil {
		store = defaultClaudeSessions
	}
	if h := strings.TrimSpace(getHeaderCI(headers, "X-Claude-Code-Session-Id")); h != "" {
		return h, "client-header"
	}
	if b := BodySessionOf(body); b != "" {
		return b, "client-body"
	}
	return store.Derive(keySeed, accountID, ttlSec), "derived"
}

// ClaudeUserIDOptions configures metadata.user_id rewriting.
type ClaudeUserIDOptions struct {
	Mode          string // "off" | "device" | "full"
	DeviceID      string
	AccountUUID   string
	SessionID     string
	fallbackCheck bool
}

type orderedJSONPair struct {
	key string
	val json.RawMessage
}

func parseOrderedJSONObject(raw []byte) ([]orderedJSONPair, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, false
	}
	var pairs []orderedJSONPair
	for dec.More() {
		ktok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, ok := ktok.(string)
		if !ok {
			return nil, false
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return nil, false
		}
		pairs = append(pairs, orderedJSONPair{key: key, val: val})
	}
	return pairs, true
}

func marshalOrderedJSONObject(pairs []orderedJSONPair) string {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, p := range pairs {
		if i > 0 {
			buf.WriteByte(',')
		}
		k, _ := json.Marshal(p.key)
		buf.Write(k)
		buf.WriteByte(':')
		buf.Write(bytes.TrimSpace(p.val))
	}
	buf.WriteByte('}')
	return buf.String()
}

// RewriteClaudeUserID rewrites body.metadata.user_id while strictly preserving Claude Code's
// canonical key order: device_id -> account_uuid -> session_id -> any remaining unknown keys.
func RewriteClaudeUserID(body []byte, opts ClaudeUserIDOptions) ([]byte, bool) {
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	rewriteIdentity := mode != "off" && opts.DeviceID != ""
	if (!rewriteIdentity && !opts.fallbackCheck) || len(body) == 0 {
		return body, false
	}
	var root map[string]json.RawMessage
	if json.Unmarshal(body, &root) != nil || root == nil {
		return body, false
	}
	if !rewriteClaudeUserIDRoot(root, opts) {
		return body, false
	}
	out, err := json.Marshal(root)
	if err != nil {
		return body, false
	}
	return out, true
}

func rewriteClaudeUserIDRoot(root map[string]json.RawMessage, opts ClaudeUserIDOptions) bool {
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	rewriteIdentity := mode != "off" && opts.DeviceID != ""
	if (!rewriteIdentity && !opts.fallbackCheck) || root == nil {
		return false
	}
	if mode == "" {
		mode = "device"
	}
	var meta map[string]json.RawMessage
	if rawMeta, ok := root["metadata"]; ok && len(rawMeta) > 0 && string(rawMeta) != "null" {
		if json.Unmarshal(rawMeta, &meta) != nil {
			meta = make(map[string]json.RawMessage)
		}
	}
	if meta == nil {
		meta = make(map[string]json.RawMessage)
	}

	var existingUserID string
	hasExisting := false
	if rawUID, ok := meta["user_id"]; ok && len(rawUID) > 0 && string(rawUID) != "null" {
		if json.Unmarshal(rawUID, &existingUserID) == nil && existingUserID != "" {
			hasExisting = true
		}
	}

	pairs, valid := parseOrderedJSONObject([]byte(existingUserID))
	var ordered []orderedJSONPair
	switch {
	case !rewriteIdentity:
		if !valid {
			return false
		}
		ordered = pairs
	case valid:
		var existingAccountUUID json.RawMessage
		var existingSessionID json.RawMessage
		var rest []orderedJSONPair
		for _, p := range pairs {
			switch p.key {
			case "device_id":
			case "account_uuid":
				existingAccountUUID = p.val
			case "session_id":
				existingSessionID = p.val
			default:
				rest = append(rest, p)
			}
		}
		ordered = make([]orderedJSONPair, 0, len(pairs)+3)
		ordered = append(ordered, orderedJSONPair{key: "device_id", val: mustMarshalJSON(opts.DeviceID)})
		if mode == "full" && opts.AccountUUID != "" {
			ordered = append(ordered, orderedJSONPair{key: "account_uuid", val: mustMarshalJSON(opts.AccountUUID)})
		} else if len(existingAccountUUID) > 0 {
			ordered = append(ordered, orderedJSONPair{key: "account_uuid", val: existingAccountUUID})
		}
		if len(existingSessionID) > 0 {
			ordered = append(ordered, orderedJSONPair{key: "session_id", val: existingSessionID})
		} else if opts.SessionID != "" {
			ordered = append(ordered, orderedJSONPair{key: "session_id", val: mustMarshalJSON(opts.SessionID)})
		}
		ordered = append(ordered, rest...)
	default:
		accUUID := ""
		if mode == "full" {
			accUUID = opts.AccountUUID
		}
		ordered = []orderedJSONPair{
			{key: "device_id", val: mustMarshalJSON(opts.DeviceID)},
			{key: "account_uuid", val: mustMarshalJSON(accUUID)},
			{key: "session_id", val: mustMarshalJSON(opts.SessionID)},
		}
	}

	// The executor rebuilds the identity and can drop Claude Code's review marker.
	// Restore only a marker explicitly supplied by the client.
	if opts.fallbackCheck && !slices.ContainsFunc(ordered, func(p orderedJSONPair) bool { return p.key == "fallback_check" }) {
		ordered = append(ordered, orderedJSONPair{key: "fallback_check", val: json.RawMessage("1")})
	}
	nextUserID := marshalOrderedJSONObject(ordered)
	if hasExisting && nextUserID == existingUserID {
		return false
	}
	meta["user_id"] = mustMarshalJSON(nextUserID)
	root["metadata"], _ = json.Marshal(meta)
	return true
}

// ClaudeExecutionOptions carries per-request Claude anti-ban policy & resolved identity into upstream.
type ClaudeExecutionOptions struct {
	Config        accounts.ClaudeAntiBanConfig
	KeySeed       string
	KeyMode       string // "passthrough" | "claude_code"
	PinnedVersion string
	DeviceID      string
	AccountUUID   string
	AccountID     string
	SessionID     string
	IsSubagent    bool
	PrevRequestID string
	fallbackCheck bool
}

type claudeExecCtxKey struct{}

// WithClaudeExecution attaches ClaudeExecutionOptions to a request context.
func WithClaudeExecution(ctx context.Context, opts ClaudeExecutionOptions) context.Context {
	return context.WithValue(ctx, claudeExecCtxKey{}, opts)
}

// ClaudeExecutionFromContext retrieves ClaudeExecutionOptions if attached.
func ClaudeExecutionFromContext(ctx context.Context) (ClaudeExecutionOptions, bool) {
	opts, ok := ctx.Value(claudeExecCtxKey{}).(ClaudeExecutionOptions)
	return opts, ok
}

// applyClaudeExecution enforces monotonic cc_version + attribution fingerprint + User-Agent sync,
// session_id alignment, ordered metadata.user_id rewriting, and final 5-hex CCH re-signing right
// before the request leaves for api.anthropic.com. It parses and marshals the body at most once
// and reports whether the payload requests the Auto Mode classifier without re-reading r.Body.
func applyClaudeExecution(r *http.Request, exec *ClaudeExecutionOptions, fallbackVer string) (*http.Request, bool) {
	if exec == nil {
		return r, false
	}
	r = r.Clone(r.Context())
	ua := getHeaderCI(r.Header, "User-Agent")
	clientVer := ExtractClaudeClientVersion(ua)
	ver := exec.PinnedVersion
	if ver == "" {
		ver = clientVer
	}
	if ver == "" {
		ver = fallbackVer
	}
	// Apply canonical headers & anthropic-beta union/canonical alignment before sending upstream.
	ApplyClaudeCanonicalHeaders(r.Header, exec.Config.HeaderMode, ver, exec.KeyMode != "claude_code")
	if ver != "" && clientVer != "" && ver != clientVer {
		setDedupHeader(r.Header, "User-Agent", RewriteClaudeUAVersion(ua, ver))
	}
	if exec.SessionID != "" {
		setDedupHeader(r.Header, "X-Claude-Code-Session-Id", exec.SessionID)
	}
	if r.Method != http.MethodPost || r.Body == nil || r.Body == http.NoBody {
		return r, false
	}
	if r.URL == nil || (r.URL.Path != "/v1/messages" && r.URL.Path != "/v1/messages/count_tokens") {
		return r, false
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return r, false
	}
	_ = r.Body.Close()

	askedClassifier := false
	if r.URL.Path == "/v1/messages" {
		if len(raw) > 0 {
			var root map[string]json.RawMessage
			if json.Unmarshal(raw, &root) == nil && root != nil {
				changed := applyClaudeAttributionRoot(root, ver, exec.Config.Entrypoint, exec.Config.AttributionHeader, exec.IsSubagent, exec.PrevRequestID)
				if rewriteClaudeUserIDRoot(root, ClaudeUserIDOptions{
					Mode:          exec.Config.RewriteUserID,
					DeviceID:      exec.DeviceID,
					AccountUUID:   exec.AccountUUID,
					SessionID:     exec.SessionID,
					fallbackCheck: exec.fallbackCheck,
				}) {
					changed = true
				}
				if changed {
					if out, marshalErr := json.Marshal(root); marshalErr == nil {
						raw = out
					}
				}
			}
		}
		// Always re-sign cch= whenever present because earlier gateway stages (stego stripping,
		// model prefix normalization, prompt_cache_key removal) may have already altered raw bytes.
		if bytes.Contains(raw, []byte("cch=")) {
			raw = resignClaudeCCHInPlace(raw)
		}
		askedClassifier = AskedForClaudeClassifier(raw)
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
	r.ContentLength = int64(len(raw))
	r.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(raw)), nil
	}
	return r, askedClassifier
}
