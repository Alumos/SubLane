package upstream

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/bits"
	"regexp"
	"strings"
	"unicode/utf16"

	"github.com/tidwall/gjson"
)

const (
	claudeBillingSalt         = "59cf53e54c78"
	claudeBillingHeaderPrefix = "x-anthropic-billing-header:"
	claudeCCHSeed             = uint64(0x4D659218E32A3268)
)

var (
	claudeSampleIndexes = [3]int{4, 7, 20}
	claudeClientVerRe   = regexp.MustCompile(`(?i)^claude-(?:cli|code)/(\d+\.\d+\.\d+)`)
	claudeUAVerRe       = regexp.MustCompile(`(?i)^(claude-(?:cli|code)/)\d+\.\d+\.\d+`)
	claudeReqIDRe       = regexp.MustCompile(`^req_[A-Za-z0-9_-]{1,36}$`)
	claudeCCHValueRe    = regexp.MustCompile(`cch=[0-9a-fA-F]{5};`)
)

// ExtractClaudeClientVersion parses the semver portion from a Claude Code User-Agent.
func ExtractClaudeClientVersion(ua string) string {
	m := claudeClientVerRe.FindStringSubmatch(strings.TrimSpace(ua))
	if len(m) < 2 {
		return ""
	}
	return m[1]
}

// RewriteClaudeUAVersion replaces the semver in a Claude Code User-Agent while preserving suffixes
// such as "(external, sdk-cli)".
func RewriteClaudeUAVersion(ua, version string) string {
	if ua == "" || version == "" {
		return ua
	}
	return claudeUAVerRe.ReplaceAllString(ua, "${1}"+version)
}

// FirstClaudeUserText extracts the first non-meta user message's primary text block, matching
// Claude Code / ClaudeGate's exact sampling rule: once the first non-meta user message is found,
// it stops immediately even if that message has no text block.
func FirstClaudeUserText(messages json.RawMessage) string {
	if len(messages) == 0 {
		return ""
	}
	parsed := gjson.ParseBytes(messages)
	if !parsed.IsArray() {
		return ""
	}
	var found string
	parsed.ForEach(func(_, msg gjson.Result) bool {
		if msg.Get("role").Str != "user" || msg.Get("isMeta").Bool() {
			return true
		}
		content := msg.Get("content")
		if content.Type == gjson.String {
			found = content.Str
			return false
		}
		if content.IsArray() {
			content.ForEach(func(_, block gjson.Result) bool {
				if block.Get("type").Str == "text" {
					found = block.Get("text").Str
					return false
				}
				return true
			})
		}
		return false
	})
	return found
}

// ClaudeAttributionFingerprint computes the 3-hex-char attribution fingerprint:
// sha256("59cf53e54c78" + sample([4,7,20] UTF-16 code units, "0" if OOB) + version)[:3].
func ClaudeAttributionFingerprint(messages json.RawMessage, version string) string {
	text := FirstClaudeUserText(messages)
	units := utf16.Encode([]rune(text))
	var sample strings.Builder
	for _, idx := range claudeSampleIndexes {
		if idx < len(units) {
			sample.WriteRune(rune(units[idx]))
		} else {
			sample.WriteByte('0')
		}
	}
	sum := sha256.Sum256([]byte(claudeBillingSalt + sample.String() + version))
	return hex.EncodeToString(sum[:])[:3]
}

// BuildClaudeAttributionHeader formats the canonical Claude Code system[0] attribution header.
func BuildClaudeAttributionHeader(messages json.RawMessage, version, entrypoint string, isSubagent bool, prevReqID string) string {
	if entrypoint == "" {
		entrypoint = "cli"
	}
	fp := ClaudeAttributionFingerprint(messages, version)
	var b strings.Builder
	b.WriteString(claudeBillingHeaderPrefix)
	b.WriteString(" cc_version=")
	b.WriteString(version)
	b.WriteByte('.')
	b.WriteString(fp)
	b.WriteString("; cc_entrypoint=")
	b.WriteString(entrypoint)
	b.WriteString("; cch=00000;")
	if isSubagent {
		b.WriteString(" cc_is_subagent=true;")
	}
	if claudeReqIDRe.MatchString(prevReqID) {
		b.WriteString(" cc_prev_req=")
		b.WriteString(prevReqID)
		b.WriteByte(';')
	}
	return b.String()
}

// IsClaudeAttributionText identifies the request-specific Claude Code billing block.
func IsClaudeAttributionText(text string) bool {
	return strings.HasPrefix(strings.TrimLeft(text, " \t\r\n"), claudeBillingHeaderPrefix)
}

func replaceCCVersionInHeader(headerText, version, fp string) (string, bool) {
	idx := strings.Index(headerText, "cc_version=")
	if idx < 0 {
		return headerText, false
	}
	valStart := idx + len("cc_version=")
	semi := strings.IndexByte(headerText[valStart:], ';')
	valEnd := len(headerText)
	if semi >= 0 {
		valEnd = valStart + semi
	}
	want := version + "." + fp
	if headerText[valStart:valEnd] == want {
		return headerText, false
	}
	return headerText[:valStart] + want + headerText[valEnd:], true
}

// ApplyClaudeAttribution either injects a canonical attribution header at system[0] (when inject
// is true and none exists) or rewrites an existing header's cc_version + 3-char fingerprint in
// place so pinned monotonic versions stay consistent with User-Agent and first-user-message sampling.
func ApplyClaudeAttribution(body []byte, version, entrypoint string, inject bool, isSubagent bool, prevReqID string) ([]byte, bool) {
	if version == "" || len(body) == 0 {
		return body, false
	}
	var root map[string]json.RawMessage
	if json.Unmarshal(body, &root) != nil || root == nil {
		return body, false
	}
	if !applyClaudeAttributionRoot(root, version, entrypoint, inject, isSubagent, prevReqID) {
		return body, false
	}
	if out, err := json.Marshal(root); err == nil {
		return out, true
	}
	return body, false
}

func applyClaudeAttributionRoot(root map[string]json.RawMessage, version, entrypoint string, inject bool, isSubagent bool, prevReqID string) bool {
	if version == "" || root == nil {
		return false
	}
	_, hasMessages := root["messages"]
	_, hasSystem := root["system"]
	if !hasMessages && !hasSystem {
		return false
	}
	messagesRaw := root["messages"]
	fp := ClaudeAttributionFingerprint(messagesRaw, version)

	// Inspect existing system field (string, array of blocks, or single block object).
	if rawSys, ok := root["system"]; ok && len(rawSys) > 0 && string(rawSys) != "null" {
		var sysStr string
		if json.Unmarshal(rawSys, &sysStr) == nil {
			if IsClaudeAttributionText(sysStr) {
				if updated, changed := replaceCCVersionInHeader(sysStr, version, fp); changed {
					root["system"], _ = json.Marshal(updated)
					return true
				}
				return false
			}
			if !inject {
				return false
			}
			headerBlock := map[string]string{"type": "text", "text": BuildClaudeAttributionHeader(messagesRaw, version, entrypoint, isSubagent, prevReqID)}
			origBlock := map[string]string{"type": "text", "text": sysStr}
			root["system"], _ = json.Marshal([]map[string]string{headerBlock, origBlock})
			return true
		}

		var blocks []map[string]json.RawMessage
		if json.Unmarshal(rawSys, &blocks) == nil {
			for i := range blocks {
				var t string
				if json.Unmarshal(blocks[i]["text"], &t) == nil && IsClaudeAttributionText(t) {
					if updated, changed := replaceCCVersionInHeader(t, version, fp); changed {
						blocks[i]["text"], _ = json.Marshal(updated)
						root["system"], _ = json.Marshal(blocks)
						return true
					}
					return false
				}
			}
			if !inject {
				return false
			}
			headerBlock := map[string]json.RawMessage{
				"type": json.RawMessage(`"text"`),
				"text": mustMarshalJSON(BuildClaudeAttributionHeader(messagesRaw, version, entrypoint, isSubagent, prevReqID)),
			}
			blocks = append([]map[string]json.RawMessage{headerBlock}, blocks...)
			root["system"], _ = json.Marshal(blocks)
			return true
		}

		var single map[string]json.RawMessage
		if json.Unmarshal(rawSys, &single) == nil && single != nil {
			var t string
			if json.Unmarshal(single["text"], &t) == nil && IsClaudeAttributionText(t) {
				if updated, changed := replaceCCVersionInHeader(t, version, fp); changed {
					single["text"], _ = json.Marshal(updated)
					root["system"], _ = json.Marshal(single)
					return true
				}
				return false
			}
			if !inject {
				return false
			}
			headerBlock := map[string]json.RawMessage{
				"type": json.RawMessage(`"text"`),
				"text": mustMarshalJSON(BuildClaudeAttributionHeader(messagesRaw, version, entrypoint, isSubagent, prevReqID)),
			}
			root["system"], _ = json.Marshal([]map[string]json.RawMessage{headerBlock, single})
			return true
		}
	}

	if !inject {
		return false
	}
	headerBlock := []map[string]string{{"type": "text", "text": BuildClaudeAttributionHeader(messagesRaw, version, entrypoint, isSubagent, prevReqID)}}
	root["system"], _ = json.Marshal(headerBlock)
	return true
}

func mustMarshalJSON(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}

var claudeBillingHeaderBytes = []byte(claudeBillingHeaderPrefix)

// findBillingCCHSpan locates the cch=xxxxx; span inside the x-anthropic-billing-header block.
// Anchoring on the billing header prevents corrupting user message text that contains "cch=xxxxx;"
// (especially after map serialization places "messages" before "system").
func findBillingCCHSpan(body []byte) (int, int, bool) {
	offset := 0
	for offset < len(body) {
		idx := bytes.Index(body[offset:], claudeBillingHeaderBytes)
		if idx < 0 {
			break
		}
		start := offset + idx + len(claudeBillingHeaderBytes)
		end := min(len(body), start+512)
		if quote := bytes.IndexByte(body[start:end], '"'); quote >= 0 {
			end = start + quote
		}
		if loc := claudeCCHValueRe.FindIndex(body[start:end]); loc != nil {
			return start + loc[0], start + loc[1], true
		}
		offset = start
	}
	// Fallback only when no billing header prefix exists in synthetic snippets.
	if bytes.Contains(body, claudeBillingHeaderBytes) {
		return 0, 0, false
	}
	if loc := claudeCCHValueRe.FindIndex(body); loc != nil {
		return loc[0], loc[1], true
	}
	return 0, 0, false
}

// ResignClaudeCCH recomputes the 5-hex-char xxHash64 CCH signature inside body if a cch=xxxxx;
// field is present, matching CLIProxyAPI's claude_signing.go seed (0x4D659218E32A3268 & 0xFFFFF).
// This keeps CCH valid whenever gateway-level attribution or metadata.user_id rewrites touch body.
func ResignClaudeCCH(body []byte) []byte {
	start, end, ok := findBillingCCHSpan(body)
	if !ok {
		return body
	}
	placeholder := bytes.Clone(body)
	copy(placeholder[start:end], "cch=00000;")
	hash := xxHash64WithSeed(placeholder, claudeCCHSeed) & 0xFFFFF
	sig := fmt.Sprintf("cch=%05x;", hash)
	copy(placeholder[start:end], sig)
	return placeholder
}

// resignClaudeCCHInPlace updates the CCH signature without cloning when the caller owns body.
func resignClaudeCCHInPlace(body []byte) []byte {
	start, end, ok := findBillingCCHSpan(body)
	if !ok {
		return body
	}
	copy(body[start:end], "cch=00000;")
	hash := xxHash64WithSeed(body, claudeCCHSeed) & 0xFFFFF
	sig := fmt.Sprintf("cch=%05x;", hash)
	copy(body[start:end], sig)
	return body
}

// xxHash64WithSeed computes the standard 64-bit xxHash with an arbitrary seed (zero dependencies).
func xxHash64WithSeed(data []byte, seed uint64) uint64 {
	const (
		prime1 uint64 = 11400714785074694791
		prime2 uint64 = 14029467366897019727
		prime3 uint64 = 1609587929392839161
		prime4 uint64 = 9650029242287828579
		prime5 uint64 = 2870177450012600261
	)
	round := func(acc, input uint64) uint64 {
		acc += input * prime2
		acc = bits.RotateLeft64(acc, 31)
		return acc * prime1
	}
	mergeRound := func(acc, val uint64) uint64 {
		val = round(0, val)
		acc ^= val
		return acc*prime1 + prime4
	}

	n := len(data)
	var h uint64
	i := 0
	if n >= 32 {
		v1 := seed + prime1 + prime2
		v2 := seed + prime2
		v3 := seed
		v4 := seed - prime1
		for i <= n-32 {
			v1 = round(v1, binary.LittleEndian.Uint64(data[i:i+8]))
			v2 = round(v2, binary.LittleEndian.Uint64(data[i+8:i+16]))
			v3 = round(v3, binary.LittleEndian.Uint64(data[i+16:i+24]))
			v4 = round(v4, binary.LittleEndian.Uint64(data[i+24:i+32]))
			i += 32
		}
		h = bits.RotateLeft64(v1, 1) + bits.RotateLeft64(v2, 7) + bits.RotateLeft64(v3, 12) + bits.RotateLeft64(v4, 18)
		h = mergeRound(h, v1)
		h = mergeRound(h, v2)
		h = mergeRound(h, v3)
		h = mergeRound(h, v4)
	} else {
		h = seed + prime5
	}
	h += uint64(n)
	for i <= n-8 {
		k1 := round(0, binary.LittleEndian.Uint64(data[i:i+8]))
		h ^= k1
		h = bits.RotateLeft64(h, 27)*prime1 + prime4
		i += 8
	}
	if i <= n-4 {
		h ^= uint64(binary.LittleEndian.Uint32(data[i:i+4])) * prime1
		h = bits.RotateLeft64(h, 23)*prime2 + prime3
		i += 4
	}
	for i < n {
		h ^= uint64(data[i]) * prime5
		h = bits.RotateLeft64(h, 11) * prime1
		i++
	}
	h ^= h >> 33
	h *= prime2
	h ^= h >> 29
	h *= prime3
	h ^= h >> 32
	return h
}
