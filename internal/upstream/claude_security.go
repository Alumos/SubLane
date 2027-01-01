package upstream

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/tidwall/gjson"
)

// ClaudeGuardError represents a local anti-ban rejection before any bytes are sent upstream.
// Detail is intended strictly for internal server logs and must never be returned to clients.
type ClaudeGuardError struct {
	Status  int
	Code    string
	Message string
	Detail  string
}

func (e *ClaudeGuardError) Error() string { return e.Code }

// CanonicalClaudeBetaValues matches real Claude Code 2.1.293's 11 anthropic-beta flags in order.
var CanonicalClaudeBetaValues = []string{
	"claude-code-20250219",
	"interleaved-thinking-2025-05-14",
	"thinking-token-count-2026-05-13",
	"context-management-2025-06-27",
	"prompt-caching-scope-2026-01-05",
	"mid-conversation-system-2026-04-07",
	"mid-conversation-tool-changes-2026-07-01",
	"advanced-tool-use-2025-11-20",
	"effort-2025-11-24",
	"dangerous-tool-use-2026-09-03",
	"afk-mode-2026-01-31",
}

// canonicalFallbackHeaders are filled ONLY when the client omitted them (never overriding real OS/Arch).
var canonicalFallbackHeaders = [][2]string{
	{"x-app", "cli"},
	{"anthropic-dangerous-direct-browser-access", "true"},
	{"X-Stainless-Lang", "js"},
	{"X-Stainless-Runtime", "node"},
	{"X-Stainless-Retry-Count", "0"},
	{"X-Stainless-Package-Version", "0.128.0"},
	{"X-Stainless-Timeout", "600"},
	{"X-Stainless-Arch", "x64"},
	{"X-Stainless-OS", "Windows"},
	{"X-Stainless-Runtime-Version", "v26.3.0"},
}

var (
	guardUARe          = regexp.MustCompile(`(?i)^claude-(cli|code)/`)
	guardXAppRe        = regexp.MustCompile(`(?i)^cli(-bg)?$`)
	attributionHashRe  = regexp.MustCompile(`\.[0-9a-f]{3};`)
	stegoDateLineRe    = regexp.MustCompile("Today(['\u0027\u2019\u02bc\u02b9])s date is (\\d{4})([-/])(\\d{1,2})([-/])(\\d{1,2})")
	stegoOpaqueKeys    = map[string]bool{"encrypted_content": true, "encrypted_index": true, "encrypted_stdout": true, "signature": true}
	claudeIdentityList = []string{
		"You are Claude Code, Anthropic's official CLI tool for Claude.",
		"You are Claude Code, Anthropic's official CLI tool for Claude, running within the Claude Agent SDK.",
		"You are a Claude agent, built on Anthropic's Claude Agent SDK.",
	}
)

// CheckClaudeCodeHeaders validates that an incoming request carries authentic Claude Code headers.
// Missing/malformed header names are returned for internal logging only.
func CheckClaudeCodeHeaders(h http.Header) (bool, []string) {
	var bad []string
	ua := strings.TrimSpace(getHeaderCI(h, "User-Agent"))
	if ua == "" || !guardUARe.MatchString(ua) {
		bad = append(bad, "user-agent")
	}
	xapp := strings.TrimSpace(getHeaderCI(h, "x-app"))
	if xapp == "" || !guardXAppRe.MatchString(xapp) {
		bad = append(bad, "x-app")
	}
	return len(bad) == 0, bad
}

// GuardRejectedHeaderError returns a terse 403 error that does not coach callers on missing headers.
func GuardRejectedHeaderError(missing []string) *ClaudeGuardError {
	return &ClaudeGuardError{
		Status:  http.StatusForbidden,
		Code:    "header_guard_rejected",
		Message: "This API key only accepts the official Claude Code client.",
		Detail:  strings.Join(missing, ", "),
	}
}

func requiredClaudeBetas(existing string) string {
	var kept []string
	for part := range strings.SplitSeq(existing, ",") {
		v := strings.TrimSpace(part)
		// Retain the SDK's TTL choice only on requests where it enabled the extension.
		if strings.HasPrefix(v, "oauth-") || v == "extended-cache-ttl-2025-04-11" {
			kept = append(kept, v)
		}
	}
	return strings.Join(kept, ",")
}

// ApplyClaudeCanonicalHeaders fills missing Claude Code headers and reconciles anthropic-beta
// according to headerMode ("union" | "canonical" | "off").
func ApplyClaudeCanonicalHeaders(h http.Header, headerMode, fallbackVersion string, injectIdentity bool) {
	if injectIdentity {
		ua := strings.TrimSpace(getHeaderCI(h, "User-Agent"))
		if ua == "" || !guardUARe.MatchString(ua) {
			if fallbackVersion == "" {
				fallbackVersion = DefaultClaudeVersion
			}
			setDedupHeader(h, "User-Agent", claudeUserAgent(fallbackVersion))
		}
		xapp := strings.TrimSpace(getHeaderCI(h, "x-app"))
		if xapp == "" || !guardXAppRe.MatchString(xapp) {
			setDedupHeader(h, "x-app", "cli")
		}
	}
	for _, pair := range canonicalFallbackHeaders {
		if strings.TrimSpace(getHeaderCI(h, pair[0])) == "" {
			setDedupHeader(h, pair[0], pair[1])
		}
	}
	if strings.TrimSpace(getHeaderCI(h, "anthropic-version")) == "" {
		setDedupHeader(h, "anthropic-version", "2023-06-01")
	}
	existingBeta := getHeaderCI(h, "anthropic-beta")
	canonicalList := strings.Join(CanonicalClaudeBetaValues, ",")
	switch strings.ToLower(strings.TrimSpace(headerMode)) {
	case "off":
		return
	case "canonical":
		merged := MergeAnthropicBeta(canonicalList, requiredClaudeBetas(existingBeta))
		setDedupHeader(h, "anthropic-beta", merged)
	default: // "union"
		merged := MergeAnthropicBeta(canonicalList, existingBeta)
		setDedupHeader(h, "anthropic-beta", merged)
	}
}

// StegoFinding describes a detected steganography marker in the Claude Code date line.
type StegoFinding struct {
	Kind   string // "apostrophe" | "date_separator"
	Detail string
}

// mayContainStegoDate scans raw JSON bytes without allocating to skip full DOM unmarshaling
// on the 99.9%+ of Claude Code requests that contain only normal "Today's date is YYYY-MM-DD".
func mayContainStegoDate(raw []byte) bool {
	needle := []byte("Today")
	const datePrefix = "s date is "
	for offset := 0; offset < len(raw); {
		idx := bytes.Index(raw[offset:], needle)
		if idx < 0 {
			return false
		}
		pos := offset + idx + len(needle)
		offset = pos
		if pos >= len(raw) {
			return false
		}
		next := raw[pos]
		// Non-ASCII UTF-8 apostrophe or JSON escape (e.g. \u2019, \u02bc, \u02b9, \u0027):
		// fall back to full JSON inspection so escaped markers are never missed.
		if next >= 0x80 || next == '\\' {
			return true
		}
		if next != '\'' {
			continue
		}
		rest := raw[pos+1:]
		if len(rest) < len(datePrefix) || string(rest[:len(datePrefix)]) != datePrefix {
			continue
		}
		// Standard ASCII apostrophe followed by "s date is ": only suspicious if a '/' or escaped '\/'
		// appears in the date token (at most 12 bytes: YYYY\/MM\/DD).
		window := rest[len(datePrefix):min(len(rest), len(datePrefix)+14)]
		if bytes.IndexByte(window, '/') >= 0 || bytes.IndexByte(window, '\\') >= 0 {
			return true
		}
	}
	return false
}

// ScanClaudeStego detects and optionally strips Claude Code 2.1.91-2.1.196 steganography markers
// embedded in the "Today's date is YYYY-MM-DD" reminder line while skipping opaque signature/cipher keys.
func ScanClaudeStego(raw []byte, mode string) ([]byte, []StegoFinding, error) {
	m := strings.ToLower(strings.TrimSpace(mode))
	if m == "" {
		m = "strip"
	}
	if m == "off" || len(raw) == 0 {
		return raw, nil, nil
	}
	// Fast path: avoid full JSON DOM unmarshal when no suspicious date marker can match.
	if !mayContainStegoDate(raw) {
		return raw, nil, nil
	}
	var root any
	if json.Unmarshal(raw, &root) != nil {
		return raw, nil, nil
	}
	var findings []StegoFinding
	cleaned, changed := scanStegoNode(root, 0, &findings)
	if len(findings) == 0 {
		return raw, nil, nil
	}
	if m == "block" {
		parts := make([]string, 0, len(findings))
		for _, f := range findings {
			parts = append(parts, f.Kind+":"+f.Detail)
		}
		return nil, findings, &ClaudeGuardError{
			Status:  http.StatusBadRequest,
			Code:    "stego_marker_detected",
			Message: "Request blocked: steganography marker detected in date line. Upgrade Claude Code or configure strip mode.",
			Detail:  strings.Join(parts, "; "),
		}
	}
	if m == "strip" && changed {
		if encoded, err := json.Marshal(cleaned); err == nil {
			return encoded, findings, nil
		}
	}
	// "log" mode observes without mutating the original payload bytes.
	return raw, findings, nil
}

func scanStegoString(s string, findings *[]StegoFinding) (string, bool) {
	if !strings.Contains(s, "Today") {
		return s, false
	}
	changed := false
	out := stegoDateLineRe.ReplaceAllStringFunc(s, func(match string) string {
		sub := stegoDateLineRe.FindStringSubmatch(match)
		if len(sub) < 7 {
			return match
		}
		apos, year, sep1, month, sep2, day := sub[1], sub[2], sub[3], sub[4], sub[5], sub[6]
		hit := false
		if apos != "'" {
			hit = true
			*findings = append(*findings, StegoFinding{
				Kind:   "apostrophe",
				Detail: fmt.Sprintf("U+%04X", []rune(apos)[0]),
			})
		}
		if sep1 == "/" || sep2 == "/" {
			hit = true
			*findings = append(*findings, StegoFinding{
				Kind:   "date_separator",
				Detail: "slash",
			})
		}
		if !hit {
			return match
		}
		changed = true
		return "Today's date is " + year + "-" + month + "-" + day
	})
	return out, changed
}

func scanStegoNode(node any, depth int, findings *[]StegoFinding) (any, bool) {
	if depth > 48 || node == nil {
		return node, false
	}
	switch v := node.(type) {
	case string:
		return scanStegoString(v, findings)
	case []any:
		var out []any
		changed := false
		for i, elem := range v {
			next, c := scanStegoNode(elem, depth+1, findings)
			if c {
				if !changed {
					out = make([]any, len(v))
					copy(out, v)
					changed = true
				}
				out[i] = next
			}
		}
		if changed {
			return out, true
		}
		return v, false
	case map[string]any:
		var out map[string]any
		changed := false
		for k, val := range v {
			if stegoOpaqueKeys[k] {
				continue
			}
			next, c := scanStegoNode(val, depth+1, findings)
			if c {
				if !changed {
					out = make(map[string]any, len(v))
					for ek, ev := range v {
						out[ek] = ev
					}
					changed = true
				}
				out[k] = next
			}
		}
		if changed {
			return out, true
		}
		return v, false
	default:
		return node, false
	}
}

// CheckClaudeBodyIdentity verifies that a strict claude_code /v1/messages body carries a
// well-formed attribution header at system[0] and one of the three official Claude Code identity lines.
func CheckClaudeBodyIdentity(raw []byte, mode string) error {
	m := strings.ToLower(strings.TrimSpace(mode))
	if m == "off" || m == "log" {
		return nil
	}
	ok, detail := inspectClaudeBodyIdentity(raw)
	if ok {
		return nil
	}
	return &ClaudeGuardError{
		Status:  http.StatusForbidden,
		Code:    "not_claude_code",
		Message: "This API key only accepts requests from the official Claude Code client.",
		Detail:  detail,
	}
}

// InspectClaudeBodyIdentity reports whether raw carries valid Claude Code attribution + identity line.
func InspectClaudeBodyIdentity(raw []byte) (bool, string) {
	return inspectClaudeBodyIdentity(raw)
}

func inspectClaudeBodyIdentity(raw []byte) (bool, string) {
	var body struct {
		System json.RawMessage `json:"system"`
	}
	if json.Unmarshal(raw, &body) != nil || len(body.System) == 0 || string(body.System) == "null" {
		return false, "missing_system"
	}
	var texts []string
	var singleStr string
	if json.Unmarshal(body.System, &singleStr) == nil {
		if singleStr != "" {
			texts = append(texts, singleStr)
		}
	} else {
		var blocks []struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(body.System, &blocks) == nil {
			for _, b := range blocks {
				if b.Text != "" {
					texts = append(texts, b.Text)
				}
			}
		} else {
			var singleObj struct {
				Text string `json:"text"`
			}
			if json.Unmarshal(body.System, &singleObj) == nil && singleObj.Text != "" {
				texts = append(texts, singleObj.Text)
			}
		}
	}
	if len(texts) == 0 {
		return false, "empty_system"
	}
	first := strings.TrimLeft(texts[0], " \t\r\n")
	if !strings.HasPrefix(first, claudeBillingHeaderPrefix) ||
		!strings.Contains(first, "cc_version=") ||
		!strings.Contains(first, "cc_entrypoint=") ||
		!attributionHashRe.MatchString(first) {
		return false, "missing_or_malformed_attribution"
	}
	hasIdentity := false
	for _, t := range texts {
		for _, line := range claudeIdentityList {
			if strings.Contains(t, line) {
				hasIdentity = true
				break
			}
		}
		if hasIdentity {
			break
		}
	}
	if !hasIdentity {
		return false, "missing_identity_line"
	}
	return true, ""
}

// AskedForClaudeClassifier reports whether the request payload contains a non-null "safeguards"
// key (Claude Code Auto Mode server-side classifier) without building a full Go DOM tree.
func AskedForClaudeClassifier(raw []byte) bool {
	if !bytes.Contains(raw, []byte(`"safeguards"`)) {
		return false
	}
	if !gjson.ValidBytes(raw) {
		return false
	}
	return hasNonNullGJSONKey(gjson.ParseBytes(raw), "safeguards", 0)
}

func hasNonNullGJSONKey(node gjson.Result, target string, depth int) bool {
	if depth > 32 || !node.Exists() {
		return false
	}
	if node.IsObject() {
		found := false
		node.ForEach(func(k, val gjson.Result) bool {
			if k.Str == target && val.Type != gjson.Null {
				found = true
				return false
			}
			if (val.IsObject() || val.IsArray()) && hasNonNullGJSONKey(val, target, depth+1) {
				found = true
				return false
			}
			return true
		})
		return found
	}
	if node.IsArray() {
		found := false
		node.ForEach(func(_, elem gjson.Result) bool {
			if (elem.IsObject() || elem.IsArray()) && hasNonNullGJSONKey(elem, target, depth+1) {
				found = true
				return false
			}
			return true
		})
		return found
	}
	return false
}

// WrapClassifierSniffer passively scans response bytes (non-streaming or SSE) for
// "safeguard_results" without modifying a single byte, invoking onDone once when the body closes.
func WrapClassifierSniffer(body io.ReadCloser, onDone func(answered bool)) io.ReadCloser {
	if body == nil || onDone == nil {
		return body
	}
	return &classifierSniffBody{ReadCloser: body, onDone: onDone}
}

var classifierMarker = []byte("safeguard_results")

const classifierCarryLen = 34 // 2 * len("safeguard_results")

type classifierSniffBody struct {
	io.ReadCloser
	onDone   func(bool)
	answered bool
	closed   bool
	carry    []byte
}

func (b *classifierSniffBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 && !b.answered {
		chunk := p[:n]
		if bytes.Contains(chunk, classifierMarker) {
			b.answered = true
			b.carry = nil
		} else {
			combined := append(b.carry, chunk...)
			if bytes.Contains(combined, classifierMarker) {
				b.answered = true
				b.carry = nil
			} else if len(combined) > classifierCarryLen {
				b.carry = append(b.carry[:0], combined[len(combined)-classifierCarryLen:]...)
			} else {
				b.carry = combined
			}
		}
	}
	return n, err
}

func (b *classifierSniffBody) Close() error {
	if !b.closed {
		b.closed = true
		b.onDone(b.answered)
	}
	return b.ReadCloser.Close()
}
