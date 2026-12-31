package upstream

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/murongg/SubLane/internal/accounts"
	"github.com/tidwall/gjson"
)

const (
	defaultImageMaxTokens = 1600
	pixelsPerImageToken   = 750
	compactRequestMarker  = "create a detailed summary of the conversation so far"
)

var (
	modelDateSuffixRe = regexp.MustCompile(`-\d{8}$`)
	model1MSuffixRe   = regexp.MustCompile(`\[1m\]$`)
)

// ReadImageSize decodes at most the first 2KB of base64 image data to extract dimensions
// for PNG, GIF, and JPEG images without external dependencies.
func ReadImageSize(b64 string) (width, height int, ok bool) {
	if b64 == "" {
		return 0, 0, false
	}
	prefix := b64
	if len(prefix) > 2048 {
		prefix = prefix[:2048]
	}
	// Trim trailing bytes so base64 length is a multiple of 4 for strict StdEncoding.
	prefix = strings.TrimSpace(prefix)
	if rem := len(prefix) % 4; rem != 0 {
		prefix = prefix[:len(prefix)-rem]
	}
	if len(prefix) < 16 {
		return 0, 0, false
	}
	head, err := base64.StdEncoding.DecodeString(prefix)
	if err != nil {
		head, err = base64.RawStdEncoding.DecodeString(strings.TrimRight(prefix, "="))
		if err != nil {
			return 0, 0, false
		}
	}
	if len(head) < 10 {
		return 0, 0, false
	}
	// PNG: 8-byte signature + IHDR with width/height at offsets 16/20 (big-endian).
	if head[0] == 0x89 && head[1] == 0x50 && head[2] == 0x4e && head[3] == 0x47 {
		if len(head) < 24 {
			return 0, 0, false
		}
		w := int(binary.BigEndian.Uint32(head[16:20]))
		h := int(binary.BigEndian.Uint32(head[20:24]))
		if w > 0 && h > 0 {
			return w, h, true
		}
		return 0, 0, false
	}
	// GIF: GIF87a / GIF89a with width/height at offsets 6/8 (little-endian).
	if head[0] == 0x47 && head[1] == 0x49 && head[2] == 0x46 {
		w := int(binary.LittleEndian.Uint16(head[6:8]))
		h := int(binary.LittleEndian.Uint16(head[8:10]))
		if w > 0 && h > 0 {
			return w, h, true
		}
		return 0, 0, false
	}
	// JPEG: scan segments starting after SOI (0xFF 0xD8) for SOFn (excluding C4/C8/CC).
	if head[0] == 0xff && head[1] == 0xd8 {
		i := 2
		for i+9 < len(head) {
			if head[i] != 0xff {
				i++
				continue
			}
			marker := head[i+1]
			if marker == 0xff {
				i++
				continue
			}
			if marker >= 0xc0 && marker <= 0xcf && marker != 0xc4 && marker != 0xc8 && marker != 0xcc {
				h := int(binary.BigEndian.Uint16(head[i+5 : i+7]))
				w := int(binary.BigEndian.Uint16(head[i+7 : i+9]))
				if w > 0 && h > 0 {
					return w, h, true
				}
				return 0, 0, false
			}
			segLen := int(binary.BigEndian.Uint16(head[i+2 : i+4]))
			if segLen < 2 {
				break
			}
			i += 2 + segLen
		}
	}
	return 0, 0, false
}

// EstimateImageTokens converts image pixel area into Anthropic tokens (w*h/750), clamped to [1, cap].
func EstimateImageTokens(b64 string, imageCap int) int {
	if imageCap <= 0 {
		imageCap = defaultImageMaxTokens
	}
	if b64 == "" {
		return imageCap
	}
	w, h, ok := ReadImageSize(b64)
	if !ok {
		return imageCap
	}
	byPixels := int(math.Ceil((float64(w) * float64(h)) / pixelsPerImageToken))
	if byPixels < 1 {
		return 1
	}
	if byPixels > imageCap {
		return imageCap
	}
	return byPixels
}

func countTextTokens(s string) int {
	ascii := 0
	wide := 0
	for i := 0; i < len(s); {
		if s[i] < 0x80 {
			ascii++
			i++
		} else {
			_, size := utf8.DecodeRuneInString(s[i:])
			wide++
			i += size
		}
	}
	return int(math.Ceil(float64(ascii)/4.0 + float64(wide)/1.5))
}

func isImageBlockGJSON(obj gjson.Result) bool {
	if t := obj.Get("type").Str; t == "image" || t == "image_url" {
		return true
	}
	if st := obj.Get("source.type").Str; st == "base64" || st == "url" {
		return true
	}
	return false
}

// base64PrefixFromGJSON extracts at most the first 2KB of base64 image data directly from
// raw JSON slices without decoding or copying multi-megabyte inline image payloads.
func base64PrefixFromGJSON(obj gjson.Result) string {
	var rawField string
	if obj.Get("type").Str == "image_url" {
		u := obj.Get("image_url.url")
		if u.Type != gjson.String {
			return ""
		}
		rawVal := u.Raw
		if len(rawVal) >= 2 && rawVal[0] == '"' && rawVal[len(rawVal)-1] == '"' {
			rawVal = rawVal[1 : len(rawVal)-1]
		}
		idx := strings.Index(rawVal, "base64,")
		if idx < 0 {
			return ""
		}
		rawField = rawVal[idx+7:]
	} else if obj.Get("source.type").Str == "base64" {
		d := obj.Get("source.data")
		if d.Type != gjson.String {
			return ""
		}
		rawVal := d.Raw
		if len(rawVal) >= 2 && rawVal[0] == '"' && rawVal[len(rawVal)-1] == '"' {
			rawVal = rawVal[1 : len(rawVal)-1]
		}
		rawField = rawVal
	} else {
		return ""
	}
	// Take a generous prefix before unescaping "\/" so ReadImageSize still receives up to 2048 base64 chars.
	if len(rawField) > 4096 {
		rawField = rawField[:4096]
	}
	if strings.IndexByte(rawField, '\\') >= 0 {
		rawField = strings.ReplaceAll(rawField, `\/`, "/")
	}
	if len(rawField) > 2048 {
		rawField = rawField[:2048]
	}
	return rawField
}

func estimateGJSONTokens(v gjson.Result, imageCap int) int {
	switch v.Type {
	case gjson.String:
		return countTextTokens(v.Str)
	case gjson.Number, gjson.True, gjson.False:
		return 1
	case gjson.JSON:
		if v.IsArray() {
			sum := 0
			v.ForEach(func(_, elem gjson.Result) bool {
				sum += estimateGJSONTokens(elem, imageCap)
				return true
			})
			return sum
		}
		if v.IsObject() {
			if isImageBlockGJSON(v) {
				return EstimateImageTokens(base64PrefixFromGJSON(v), imageCap)
			}
			sum := 0
			v.ForEach(func(k, val gjson.Result) bool {
				sum += countTextTokens(k.Str) + estimateGJSONTokens(val, imageCap)
				return true
			})
			return sum
		}
	}
	return 0
}

// EstimateClaudeInputTokens structurally estimates input tokens without building a full DOM tree
// or copying multi-megabyte base64 images.
func EstimateClaudeInputTokens(raw []byte, imageCap int) int {
	if imageCap <= 0 {
		imageCap = defaultImageMaxTokens
	}
	if !gjson.ValidBytes(raw) {
		return countTextTokens(string(raw))
	}
	return estimateGJSONTokens(gjson.ParseBytes(raw), imageCap)
}

// IsClaudeCompactionRequest detects Claude Code's /compact summarization prompt so context
// pre-flight checks always let users recover from an oversized conversation.
func IsClaudeCompactionRequest(raw []byte) bool {
	if !bytes.Contains(raw, []byte(compactRequestMarker)) {
		return false
	}
	var body struct {
		System json.RawMessage `json:"system"`
	}
	if json.Unmarshal(raw, &body) != nil || len(body.System) == 0 {
		return false
	}
	var s string
	if json.Unmarshal(body.System, &s) == nil {
		return strings.Contains(s, compactRequestMarker)
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(body.System, &blocks) == nil {
		for _, b := range blocks {
			if strings.Contains(b.Text, compactRequestMarker) {
				return true
			}
		}
	}
	return false
}

func normalizeClaudeModelLimitKey(model string) string {
	s := strings.ToLower(strings.TrimSpace(model))
	s = model1MSuffixRe.ReplaceAllString(s, "")
	s = modelDateSuffixRe.ReplaceAllString(s, "")
	return strings.TrimSpace(s)
}

func lookupClaudeModelLimit(limits map[string]accounts.ClaudeModelLimit, model string) (accounts.ClaudeModelLimit, bool) {
	if len(limits) == 0 || strings.TrimSpace(model) == "" {
		return accounts.ClaudeModelLimit{}, false
	}
	key := normalizeClaudeModelLimitKey(model)
	if lim, ok := limits[key]; ok && lim.Context > 0 {
		return lim, true
	}
	if lim, ok := limits[strings.ToLower(strings.TrimSpace(model))]; ok && lim.Context > 0 {
		return lim, true
	}
	// Longest prefix match (e.g. "claude-sonnet-4" matches "claude-sonnet-4-5").
	bestLen := 0
	var best accounts.ClaudeModelLimit
	for k, lim := range limits {
		nk := normalizeClaudeModelLimitKey(k)
		if nk != "" && strings.HasPrefix(key, nk) && len(nk) > bestLen && lim.Context > 0 {
			bestLen = len(nk)
			best = lim
		}
	}
	if bestLen > 0 {
		return best, true
	}
	if lim, ok := limits["*"]; ok && lim.Context > 0 {
		return lim, true
	}
	return accounts.ClaudeModelLimit{}, false
}

// CheckClaudeContextLimit validates estimated input tokens against any configured model context
// window before hitting Anthropic, always letting /compact requests pass.
func CheckClaudeContextLimit(cfg accounts.ClaudeAntiBanConfig, model string, raw []byte) error {
	lim, ok := lookupClaudeModelLimit(cfg.ModelLimits, model)
	if !ok {
		return nil
	}
	if IsClaudeCompactionRequest(raw) {
		return nil
	}
	estimated := EstimateClaudeInputTokens(raw, cfg.ImageMaxTokens)
	ceiling := int(math.Floor(float64(lim.Context) * (1.0 + cfg.ContextHeadroom)))
	if estimated <= ceiling {
		return nil
	}
	pct := 0
	if lim.Context > 0 {
		pct = int(math.Round(float64(estimated) * 100.0 / float64(lim.Context)))
	}
	return &ClaudeGuardError{
		Status: http.StatusBadRequest,
		Code:   "context_window_exceeded",
		Message: fmt.Sprintf("Estimated input (%d tokens) exceeds %s context window (%d, ~%d%%, headroom %d%%). Run /compact or start a new session.",
			estimated, model, lim.Context, pct, int(math.Round(cfg.ContextHeadroom*100))),
		Detail: fmt.Sprintf("model=%s estimated=%d ceiling=%d", model, estimated, ceiling),
	}
}
