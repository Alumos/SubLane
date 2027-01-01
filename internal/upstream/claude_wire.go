package upstream

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/textproto"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/murongg/SubLane/internal/accounts"
)

// claudeCodeHeaderOrder matches real Claude Code 2.1.x wire header order on HTTP/1.1.
var claudeCodeHeaderOrder = []string{
	"accept",
	"authorization",
	"x-api-key",
	"content-type",
	"user-agent",
	"x-claude-code-session-id",
	"x-stainless-arch",
	"x-stainless-lang",
	"x-stainless-os",
	"x-stainless-package-version",
	"x-stainless-retry-count",
	"x-stainless-runtime",
	"x-stainless-runtime-version",
	"x-stainless-timeout",
	"anthropic-beta",
	"anthropic-dangerous-direct-browser-access",
	"anthropic-version",
	"x-app",
	"connection",
	"host",
	"accept-encoding",
	"content-length",
}

// claudeWireHeaderCasing restores exact casing expected on the wire by Anthropic / Cloudflare.
var claudeWireHeaderCasing = map[string]string{
	"accept":                                    "Accept",
	"authorization":                             "Authorization",
	"x-api-key":                                 "x-api-key",
	"content-type":                              "Content-Type",
	"user-agent":                                "User-Agent",
	"x-claude-code-session-id":                  "X-Claude-Code-Session-Id",
	"x-stainless-arch":                          "X-Stainless-Arch",
	"x-stainless-lang":                          "X-Stainless-Lang",
	"x-stainless-os":                            "X-Stainless-OS",
	"x-stainless-package-version":               "X-Stainless-Package-Version",
	"x-stainless-retry-count":                   "X-Stainless-Retry-Count",
	"x-stainless-runtime":                       "X-Stainless-Runtime",
	"x-stainless-runtime-version":               "X-Stainless-Runtime-Version",
	"x-stainless-timeout":                       "X-Stainless-Timeout",
	"anthropic-beta":                            "anthropic-beta",
	"anthropic-dangerous-direct-browser-access": "anthropic-dangerous-direct-browser-access",
	"anthropic-version":                         "anthropic-version",
	"x-app":                                     "x-app",
	"x-client-request-id":                       "x-client-request-id",
	"connection":                                "Connection",
	"host":                                      "Host",
	"accept-encoding":                           "Accept-Encoding",
	"content-length":                            "Content-Length",
}

var claudeHeaderRank = func() map[string]int {
	ranks := make(map[string]int, len(claudeCodeHeaderOrder))
	for i, name := range claudeCodeHeaderOrder {
		ranks[name] = i
	}
	return ranks
}()

// orderedRequestConn wraps a net.Conn and reorders HTTP/1.1 request headers into Claude Code's
// observed wire order and casing before transmitting them, while forwarding request bodies verbatim.
type orderedRequestConn struct {
	net.Conn
	mu         sync.Mutex
	order      map[string]int
	headerBuf  bytes.Buffer
	inBody     bool
	bodyRemain int64
	chunked    bool
	chunkState chunkTracker
}

type chunkTracker struct {
	lineBuf   []byte
	inData    bool
	dataLeft  int64
	needCRLF  int
	inTrailer bool
	done      bool
}

func newOrderedRequestConn(conn net.Conn, order []string) net.Conn {
	ranks := claudeHeaderRank
	if len(order) > 0 && !slices.Equal(order, claudeCodeHeaderOrder) {
		ranks = make(map[string]int, len(order))
		for i, name := range order {
			ranks[strings.ToLower(name)] = i
		}
	}
	return &orderedRequestConn{Conn: conn, order: ranks}
}

func (c *orderedRequestConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	total := len(p)
	rest := p
	for len(rest) > 0 {
		if c.inBody {
			if c.chunked {
				consumed := c.advanceChunked(rest)
				if _, err := writeAll(c.Conn, rest[:consumed]); err != nil {
					return 0, err
				}
				rest = rest[consumed:]
				if c.chunkState.done {
					c.inBody = false
					c.chunked = false
					c.chunkState = chunkTracker{}
				}
				continue
			}
			n := int64(len(rest))
			if n > c.bodyRemain {
				n = c.bodyRemain
			}
			if _, err := writeAll(c.Conn, rest[:n]); err != nil {
				return 0, err
			}
			c.bodyRemain -= n
			rest = rest[n:]
			if c.bodyRemain <= 0 {
				c.inBody = false
			}
			continue
		}

		// Accumulate header bytes until \r\n\r\n.
		c.headerBuf.Write(rest)
		raw := c.headerBuf.Bytes()
		idx := bytes.Index(raw, []byte("\r\n\r\n"))
		if idx < 0 {
			// Guard against non-HTTP traffic or absurdly large headers.
			if c.headerBuf.Len() > 256<<10 {
				data := append([]byte(nil), raw...)
				c.headerBuf.Reset()
				if _, err := writeAll(c.Conn, data); err != nil {
					return 0, err
				}
			}
			return total, nil
		}
		headerBlock := append([]byte(nil), raw[:idx+4]...)
		trailing := append([]byte(nil), raw[idx+4:]...)
		c.headerBuf.Reset()

		reordered, contentLen, chunked := reorderHTTP1Headers(headerBlock, c.order)
		if _, err := writeAll(c.Conn, reordered); err != nil {
			return 0, err
		}
		if chunked {
			c.inBody = true
			c.chunked = true
			c.chunkState = chunkTracker{}
		} else if contentLen > 0 {
			c.inBody = true
			c.bodyRemain = contentLen
		}
		rest = trailing
	}
	return total, nil
}

func writeAll(w io.Writer, data []byte) (int, error) {
	written := 0
	for written < len(data) {
		n, err := w.Write(data[written:])
		written += n
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

// advanceChunked tracks chunked transfer-encoding framing on keep-alive connections so subsequent
// HTTP/1.1 requests on the same socket are reordered too.
func (c *orderedRequestConn) advanceChunked(data []byte) int {
	t := &c.chunkState
	i := 0
	for i < len(data) && !t.done {
		if t.inTrailer {
			b := data[i]
			i++
			t.lineBuf = append(t.lineBuf, b)
			if len(t.lineBuf) >= 2 && t.lineBuf[len(t.lineBuf)-2] == '\r' && t.lineBuf[len(t.lineBuf)-1] == '\n' {
				if len(t.lineBuf) == 2 {
					t.done = true
				}
				t.lineBuf = t.lineBuf[:0]
			}
			continue
		}
		if t.needCRLF > 0 {
			take := min(t.needCRLF, len(data)-i)
			t.needCRLF -= take
			i += take
			continue
		}
		if t.inData {
			take := int64(len(data) - i)
			if take > t.dataLeft {
				take = t.dataLeft
			}
			t.dataLeft -= take
			i += int(take)
			if t.dataLeft == 0 {
				t.inData = false
				t.needCRLF = 2
			}
			continue
		}
		b := data[i]
		i++
		t.lineBuf = append(t.lineBuf, b)
		if len(t.lineBuf) >= 2 && t.lineBuf[len(t.lineBuf)-2] == '\r' && t.lineBuf[len(t.lineBuf)-1] == '\n' {
			line := string(bytes.TrimSpace(t.lineBuf))
			t.lineBuf = t.lineBuf[:0]
			if semi := strings.IndexByte(line, ';'); semi >= 0 {
				line = strings.TrimSpace(line[:semi])
			}
			size, err := strconv.ParseInt(line, 16, 64)
			if err != nil || size < 0 {
				t.done = true
				return len(data)
			}
			if size == 0 {
				t.inTrailer = true
			} else {
				t.inData = true
				t.dataLeft = size
			}
		}
	}
	return i
}

func reorderHTTP1Headers(block []byte, ranks map[string]int) ([]byte, int64, bool) {
	firstCRLF := bytes.Index(block, []byte("\r\n"))
	if firstCRLF <= 0 {
		return block, 0, false
	}
	requestLine := block[:firstCRLF]
	if !bytes.Contains(requestLine, []byte(" HTTP/1.")) {
		return block, 0, false
	}
	headerSection := block[firstCRLF+2 : len(block)-4]
	type headerLine struct {
		lower string
		key   string
		val   string
		rank  int
		index int
	}
	var lines []headerLine
	var contentLen int64
	chunked := false
	scanner := bufio.NewScanner(bytes.NewReader(headerSection))
	scanner.Buffer(make([]byte, 0, 4096), 256<<10)
	idx := 0
	for scanner.Scan() {
		line := scanner.Text()
		colon := strings.IndexByte(line, ':')
		if colon <= 0 {
			continue
		}
		key := strings.TrimSpace(line[:colon])
		val := strings.TrimSpace(line[colon+1:])
		lower := strings.ToLower(key)
		if canonical, ok := claudeWireHeaderCasing[lower]; ok {
			key = canonical
		}
		rank, ok := ranks[lower]
		if !ok {
			rank = len(ranks) + 100
		}
		if lower == "content-length" {
			if parsed, err := strconv.ParseInt(val, 10, 64); err == nil && parsed > 0 {
				contentLen = parsed
			}
		} else if lower == "transfer-encoding" && strings.Contains(strings.ToLower(val), "chunked") {
			chunked = true
		}
		lines = append(lines, headerLine{lower: lower, key: key, val: val, rank: rank, index: idx})
		idx++
	}
	sort.SliceStable(lines, func(i, j int) bool {
		if lines[i].rank != lines[j].rank {
			return lines[i].rank < lines[j].rank
		}
		return lines[i].index < lines[j].index
	})
	var out bytes.Buffer
	out.Grow(len(block) + 32)
	out.Write(requestLine)
	out.WriteString("\r\n")
	for _, h := range lines {
		out.WriteString(h.key)
		out.WriteString(": ")
		out.WriteString(h.val)
		out.WriteString("\r\n")
	}
	out.WriteString("\r\n")
	return out.Bytes(), contentLen, chunked
}

// setWireHeader sets a header with its exact Anthropic wire casing while removing any
// canonical/case-variant duplicates (preventing bugs like dual X-Stainless-OS / X-Stainless-Os).
func setWireHeader(h http.Header, wireKey, value string) {
	lower := strings.ToLower(wireKey)
	for existing := range h {
		if strings.ToLower(existing) == lower && existing != wireKey {
			delete(h, existing)
		}
	}
	h[wireKey] = []string{value}
}

// getHeaderCI reads a header value case-insensitively even when non-canonical keys exist in the map.
func getHeaderCI(h http.Header, name string) string {
	if v := h.Get(name); v != "" {
		return v
	}
	lower := strings.ToLower(name)
	for k, vals := range h {
		if strings.ToLower(k) == lower && len(vals) > 0 && vals[0] != "" {
			return vals[0]
		}
	}
	return ""
}

// deleteHeaderCI deletes all case variants of a header key.
func deleteHeaderCI(h http.Header, name string) {
	lower := strings.ToLower(name)
	for k := range h {
		if strings.ToLower(k) == lower {
			delete(h, k)
		}
	}
}

// setDedupHeader updates an existing case-variant key in place (preferring exact wireKey if
// present or no variant exists) while deleting any other case duplicates so the wire never
// carries duplicate headers like both X-Stainless-OS and X-Stainless-Os.
func setDedupHeader(h http.Header, wireKey, value string) {
	lower := strings.ToLower(wireKey)
	target := ""
	if _, ok := h[wireKey]; ok {
		target = wireKey
	} else {
		for existing := range h {
			if strings.ToLower(existing) == lower {
				target = existing
				break
			}
		}
	}
	if target == "" {
		target = wireKey
	}
	for existing := range h {
		if strings.ToLower(existing) == lower && existing != target {
			delete(h, existing)
		}
	}
	h[target] = []string{value}
}

// applyClaudeWireHeaders fixes duplicate header casing bugs, enforces ?beta=true on Claude
// Messages endpoints, and guarantees explicit Content-Length framing instead of chunked encoding.
func applyClaudeWireHeaders(r *http.Request, profile accounts.ClientProfile) *http.Request {
	cloned := false
	ensureClone := func() {
		if !cloned {
			r, cloned = r.Clone(r.Context()), true
		}
	}
	// Apply account-level Stainless profile without creating duplicate canonical/wire keys.
	values := [][2]string{
		{"X-Stainless-OS", profile.OS},
		{"X-Stainless-Arch", profile.Arch},
		{"X-Stainless-Runtime-Version", profile.RuntimeVersion},
		{"X-Stainless-Package-Version", profile.PackageVersion},
	}
	for _, value := range values {
		if value[1] == "" {
			continue
		}
		ensureClone()
		setDedupHeader(r.Header, value[0], value[1])
	}
	// Ensure /v1/messages and /v1/messages/count_tokens always carry ?beta=true without duplicating it.
	if r.URL != nil && (r.URL.Path == "/v1/messages" || r.URL.Path == "/v1/messages/count_tokens") {
		q := r.URL.Query()
		if q.Get("beta") != "true" {
			ensureClone()
			q.Set("beta", "true")
			r.URL.RawQuery = q.Encode()
		}
	}
	// Real Claude Code sends explicit Content-Length rather than Transfer-Encoding: chunked.
	if r.Method == http.MethodPost && r.Body != nil && r.Body != http.NoBody && r.ContentLength < 0 {
		if raw, err := io.ReadAll(r.Body); err == nil {
			_ = r.Body.Close()
			ensureClone()
			r.Body = io.NopCloser(bytes.NewReader(raw))
			r.ContentLength = int64(len(raw))
			r.GetBody = func() (io.ReadCloser, error) {
				return io.NopCloser(bytes.NewReader(raw)), nil
			}
		}
	}
	return r
}

// claudeInboundPassHeaders lists Claude Code native request headers forwarded into the SDK so
// native client detection, Stainless stabilization, and session/subagent attribution stay intact.
var claudeInboundPassHeaders = []string{
	"User-Agent",
	"X-App",
	"Accept",
	"Accept-Encoding",
	"Anthropic-Version",
	"Anthropic-Beta",
	"Anthropic-Dangerous-Direct-Browser-Access",
	"X-Claude-Code-Session-Id",
	"X-Claude-Code-Agent-Id",
	"X-Claude-Code-Parent-Agent-Id",
	"X-Stainless-Arch",
	"X-Stainless-Lang",
	"X-Stainless-Os",
	"X-Stainless-OS",
	"X-Stainless-Package-Version",
	"X-Stainless-Retry-Count",
	"X-Stainless-Runtime",
	"X-Stainless-Runtime-Version",
	"X-Stainless-Timeout",
	"X-Client-Request-Id",
	"Session_id",
}

// Anthropic-Beta is a list. Dropping later lines can change native request
// detection and cause the SDK to rewrite an otherwise identical prompt prefix.
func claudeInboundHeader(headers http.Header, key string) string {
	if key == "Anthropic-Beta" {
		if values := headers.Values(key); len(values) > 1 {
			return MergeAnthropicBeta(values...)
		}
	}
	return getHeaderCI(headers, key)
}

// CopyClaudeResponseHeaders forwards Anthropic ratelimit, retry, and request-id headers to the
// client while stripping hop-by-hop headers, cookies, and internal organization headers.
func CopyClaudeResponseHeaders(dst, src http.Header) {
	if dst == nil || src == nil {
		return
	}
	for k, vals := range src {
		if len(vals) == 0 {
			continue
		}
		lower := strings.ToLower(k)
		switch {
		case strings.HasPrefix(lower, "anthropic-ratelimit-"),
			lower == "retry-after",
			lower == "x-should-retry",
			lower == "request-id",
			lower == "anthropic-priority-input-tokens-limit",
			lower == "anthropic-priority-input-tokens-remaining",
			lower == "anthropic-priority-output-tokens-limit",
			lower == "anthropic-priority-output-tokens-remaining":
			key := textproto.CanonicalMIMEHeaderKey(k)
			dst[key] = append([]string(nil), vals...)
		}
	}
}

// MergeAnthropicBeta returns a deduplicated, order-preserving comma-separated union of beta flags.
func MergeAnthropicBeta(lists ...string) string {
	seen := make(map[string]struct{}, 16)
	out := make([]string, 0, 16)
	for _, list := range lists {
		for part := range strings.SplitSeq(list, ",") {
			v := strings.TrimSpace(part)
			if v == "" {
				continue
			}
			if _, ok := seen[v]; ok {
				continue
			}
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return strings.Join(out, ",")
}

// ValidateCountTokens validates a POST /v1/messages/count_tokens request body.
func ValidateCountTokens(raw []byte, maxRequestBody ...int64) error {
	var request struct {
		Model    string          `json:"model"`
		Messages json.RawMessage `json:"messages"`
	}
	if int64(len(raw)) > requestBodyLimit(maxRequestBody...) || json.Unmarshal(raw, &request) != nil || request.Model == "" || len(request.Messages) == 0 {
		return ErrInput
	}
	return nil
}

// CountTokens forwards POST /v1/messages/count_tokens?beta=true directly to Anthropic using the
// Claude account's proxy, TLS fingerprint, wire header casing/order, and OAuth/API credentials.
func (c *Client) CountTokens(ctx context.Context, credential accounts.Credential, raw []byte, headers http.Header) (*http.Response, error) {
	if err := ValidateCountTokens(raw, c.MaxRequestBody()); err != nil {
		return nil, err
	}
	if credential.Kind() != "claude" {
		return nil, ErrInput
	}
	endpoint := "https://api.anthropic.com/v1/messages/count_tokens?beta=true"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
	if err != nil {
		return nil, ErrInput
	}
	req.ContentLength = int64(len(raw))
	req.GetBody = func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(raw)), nil
	}
	// Preserve native client headers, inject canonical defaults where absent.
	for _, key := range claudeInboundPassHeaders {
		if val := claudeInboundHeader(headers, key); val != "" && len(val) <= 4096 {
			lower := strings.ToLower(key)
			if wire, ok := claudeWireHeaderCasing[lower]; ok {
				setWireHeader(req.Header, wire, val)
			}
		}
	}
	if getHeaderCI(req.Header, "Accept") == "" {
		setWireHeader(req.Header, "Accept", "application/json")
	}
	setWireHeader(req.Header, "Content-Type", "application/json")
	if getHeaderCI(req.Header, "User-Agent") == "" {
		setWireHeader(req.Header, "User-Agent", claudeUserAgent(c.currentClaudeVersion()))
	}
	if getHeaderCI(req.Header, "x-app") == "" {
		setWireHeader(req.Header, "x-app", "cli")
	}
	if getHeaderCI(req.Header, "anthropic-version") == "" {
		setWireHeader(req.Header, "anthropic-version", "2023-06-01")
	}
	if getHeaderCI(req.Header, "anthropic-dangerous-direct-browser-access") == "" {
		setWireHeader(req.Header, "anthropic-dangerous-direct-browser-access", "true")
	}
	setWireHeader(req.Header, "Authorization", "Bearer "+credential.AccessToken)
	beta := MergeAnthropicBeta(getHeaderCI(req.Header, "anthropic-beta"), "claude-code-20250219", "oauth-2025-04-20")
	setWireHeader(req.Header, "anthropic-beta", beta)

	transport := c.executionTransport(credential, headers, raw)
	transport.maxResponseBytes = MaxBody
	transport.claudeDefaultVer = c.currentClaudeVersion()
	if execOpts, ok := ClaudeExecutionFromContext(ctx); ok {
		transport.claudeExec = &execOpts
	}
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if resp.Body != nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16<<10))
			_ = resp.Body.Close()
		}
		h := make(http.Header)
		CopyClaudeResponseHeaders(h, resp.Header)
		return &http.Response{StatusCode: resp.StatusCode, Header: h, Body: io.NopCloser(bytes.NewReader(nil))}, nil
	}
	return resp, nil
}

// ErrOAuthEgressBlocked indicates Anthropic's /v1/oauth/token returned 403 (Cloudflare egress IP
// block). Callers must not automatically retry, as retries widen the block across /oauth/*.
var ErrOAuthEgressBlocked = errors.New("oauth_egress_blocked")
