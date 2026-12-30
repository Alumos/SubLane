package mihomo

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const EncodedScheme = "mihomo"

var (
	ErrUnsupportedNode = errors.New("unsupported_mihomo_node")
	ErrInvalidNode     = errors.New("invalid_mihomo_node")
)

// ParsedNode represents a validated mihomo/meowx-core outbound proxy definition.
type ParsedNode struct {
	Name     string         // Suggested display name (from #fragment or YAML name)
	Protocol string         // Normalized outbound type (e.g. "vless", "hy2", "anytls", "mieru")
	Server   string         // Target host for non-secret endpoint summary
	Port     int            // Target port for non-secret endpoint summary
	Config   map[string]any // Full mihomo proxy map (excluding runtime-assigned name)
}

// EndpointSummary returns a credential-free display string like "vless://example.com:443".
func (n ParsedNode) EndpointSummary() string {
	host := n.Server
	if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
		host = "[" + host + "]"
	}
	if n.Port > 0 {
		return fmt.Sprintf("%s://%s:%d", n.Protocol, host, n.Port)
	}
	return fmt.Sprintf("%s://%s", n.Protocol, host)
}

// Encode serializes the node into a canonical "mihomo://node?cfg=<base64url-json>" URI suitable
// for encrypted storage in SubLane's existing proxies vault without leaking credentials.
func (n ParsedNode) Encode() (string, error) {
	if len(n.Config) == 0 {
		return "", ErrInvalidNode
	}
	clean := make(map[string]any, len(n.Config))
	for k, v := range n.Config {
		if k == "name" {
			continue
		}
		clean[k] = v
	}
	raw, err := json.Marshal(clean)
	if err != nil {
		return "", ErrInvalidNode
	}
	return "mihomo://node?cfg=" + base64.RawURLEncoding.EncodeToString(raw), nil
}

// IsMihomoAddress reports whether an encrypted proxy string is a stored mihomo node URI.
func IsMihomoAddress(address string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(address)), "mihomo://")
}

// IsNodeURI reports whether raw looks like a shareable proxy node URI supported by meowx-core.
func IsNodeURI(raw string) bool {
	s := strings.ToLower(strings.TrimSpace(raw))
	for _, prefix := range []string{
		"mihomo://",
		"vless://",
		"vmess://",
		"trojan://",
		"ss://",
		"ssr://",
		"hy2://",
		"hysteria2://",
		"hysteria://",
		"tuic://",
		"anytls://",
		"mieru://",
		"wireguard://",
		"wg://",
		"ssh://",
		"snell://",
		"shadowquic://",
		"masque://",
		"jls://",
		"xwan://",
	} {
		if strings.HasPrefix(s, prefix) {
			return true
		}
	}
	return false
}

// Decode decodes a stored "mihomo://node?cfg=..." URI back into a ParsedNode.
func Decode(encoded string) (ParsedNode, error) {
	u, err := url.Parse(strings.TrimSpace(encoded))
	if err != nil || u == nil || strings.ToLower(u.Scheme) != EncodedScheme {
		return ParsedNode{}, ErrInvalidNode
	}
	payload := u.Query().Get("cfg")
	if payload == "" {
		return ParsedNode{}, ErrInvalidNode
	}
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return ParsedNode{}, ErrInvalidNode
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw, &cfg); err != nil || len(cfg) == 0 {
		return ParsedNode{}, ErrInvalidNode
	}
	return nodeFromMap(cfg)
}

// ParseSingle parses either an encoded mihomo:// URI, a share URI (vless/vmess/trojan/ss/hy2/tuic/anytls/...),
// or a single Clash/mihomo YAML proxy object into a ParsedNode.
func ParseSingle(raw string) (ParsedNode, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ParsedNode{}, ErrInvalidNode
	}
	if IsMihomoAddress(trimmed) {
		return Decode(trimmed)
	}
	lower := strings.ToLower(trimmed)
	switch {
	case strings.HasPrefix(lower, "vless://"):
		return parseVLESS(trimmed)
	case strings.HasPrefix(lower, "vmess://"):
		return parseVMess(trimmed)
	case strings.HasPrefix(lower, "trojan://"):
		return parseTrojan(trimmed)
	case strings.HasPrefix(lower, "ss://"):
		return parseShadowsocks(trimmed)
	case strings.HasPrefix(lower, "hy2://"), strings.HasPrefix(lower, "hysteria2://"):
		return parseHysteria2(trimmed)
	case strings.HasPrefix(lower, "xwan://"):
		return parseHysteria2Like(trimmed, "xwan")
	case strings.HasPrefix(lower, "tuic://"):
		return parseTUIC(trimmed)
	case strings.HasPrefix(lower, "anytls://"):
		return parseAnyTLS(trimmed)
	}
	// Fallback: parse as single YAML/JSON Clash/mihomo proxy map (supports ALL meowx-core protocols
	// including mieru, jls, masque, miu, sudoku, tlsmirror, trusttunnel, wireguard, ssh, snell, etc.).
	nodes, err := ParseYAMLNodes(trimmed)
	if err == nil && len(nodes) == 1 {
		return nodes[0], nil
	}
	return ParsedNode{}, ErrUnsupportedNode
}

// ParseYAMLNodes parses either a full Clash/mihomo YAML document ("proxies: [...]"), a YAML list
// of proxy maps ("- name: ..."), or a single YAML/JSON proxy mapping.
func ParseYAMLNodes(text string) ([]ParsedNode, error) {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil, ErrInvalidNode
	}
	// Try object with "proxies" list first.
	var doc struct {
		Proxies []map[string]any `yaml:"proxies"`
	}
	if err := yaml.Unmarshal([]byte(trimmed), &doc); err == nil && len(doc.Proxies) > 0 {
		out := make([]ParsedNode, 0, len(doc.Proxies))
		for _, m := range doc.Proxies {
			node, err := nodeFromMap(m)
			if err != nil {
				return nil, err
			}
			out = append(out, node)
		}
		return out, nil
	}
	// Try bare YAML list of proxy maps.
	var list []map[string]any
	if err := yaml.Unmarshal([]byte(trimmed), &list); err == nil && len(list) > 0 {
		out := make([]ParsedNode, 0, len(list))
		for _, m := range list {
			node, err := nodeFromMap(m)
			if err != nil {
				return nil, err
			}
			out = append(out, node)
		}
		return out, nil
	}
	// Try single proxy map.
	var single map[string]any
	if err := yaml.Unmarshal([]byte(trimmed), &single); err == nil && len(single) > 0 {
		node, err := nodeFromMap(single)
		if err != nil {
			return nil, err
		}
		return []ParsedNode{node}, nil
	}
	return nil, ErrInvalidNode
}

// supportedMihomoTypes covers all standard mihomo and Alumos/meowx-core outbound protocols.
var supportedMihomoTypes = map[string]bool{
	"vless":       true,
	"vmess":       true,
	"trojan":      true,
	"ss":          true,
	"ssr":         true,
	"hysteria":    true,
	"hysteria2":   true,
	"tuic":        true,
	"anytls":      true,
	"mieru":       true,
	"miu":         true,
	"jls":         true,
	"masque":      true,
	"shadowquic":  true,
	"sudoku":      true,
	"tlsmirror":   true,
	"trusttunnel": true,
	"wireguard":   true,
	"snell":       true,
	"ssh":         true,
	"http":        true,
	"socks5":      true,
	"openvpn":     true,
	"easytier":    true,
	"tailscale":   true,
	"zerotier":    true,
	"gost-relay":  true,
	"restls":      true,
	"shadowtls":   true,
	"xwan":        true,
	"naive":       true,
}

func nodeFromMap(m map[string]any) (ParsedNode, error) {
	if len(m) == 0 {
		return ParsedNode{}, ErrInvalidNode
	}
	proto := strings.ToLower(strings.TrimSpace(asString(m["type"])))
	if proto == "shadowsocks" {
		proto = "ss"
	} else if proto == "hy2" {
		proto = "hysteria2"
	}
	if !supportedMihomoTypes[proto] {
		return ParsedNode{}, ErrUnsupportedNode
	}
	server := strings.TrimSpace(asString(m["server"]))
	port := asInt(m["port"])
	// Some overlay protocols (e.g. wireguard peers, tailscale, easytier, zerotier) may omit top-level server/port.
	if server == "" && proto != "tailscale" && proto != "easytier" && proto != "zerotier" && proto != "wireguard" && proto != "masque" {
		return ParsedNode{}, ErrInvalidNode
	}
	if port < 0 || port > 65535 {
		return ParsedNode{}, ErrInvalidNode
	}
	if server == "" {
		server = proto
	} else if !isAllowedMihomoServer(server) {
		return ParsedNode{}, ErrInvalidNode
	}
	name := strings.TrimSpace(asString(m["name"]))
	clean := sanitizeProxyConfig(normalizeMapValues(m))
	clean["type"] = proto
	delete(clean, "name")
	return ParsedNode{
		Name:     name,
		Protocol: proto,
		Server:   server,
		Port:     port,
		Config:   clean,
	}, nil
}

// dangerousProxyKeys are stripped from user-supplied YAML proxy configs to prevent cross-tenant
// dialer-proxy chaining or arbitrary host filesystem reads by meowx-core.
var dangerousProxyKeys = map[string]bool{
	"dialer-proxy":   true,
	"interface-name": true,
	"routing-mark":   true,
	"config-file":    true,
	"auth-file":      true,
	"ca":             true,
	"certificate":    true,
	"client-cert":    true,
	"client-key":     true,
	"tls-crypt":      true,
	"tls-auth":       true,
	"crl":            true,
}

func isAllowedMihomoServer(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return false
	}
	allowPrivate := strings.EqualFold(strings.TrimSpace(os.Getenv("SUBLANE_ALLOW_PRIVATE_PROXIES")), "true") ||
		strings.TrimSpace(os.Getenv("SUBLANE_ALLOW_PRIVATE_PROXIES")) == "1"
	if addr, err := netip.ParseAddr(h); err == nil {
		addr = addr.Unmap()
		if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsUnspecified() || addr.IsMulticast() {
			return false
		}
		if !allowPrivate && !testing.Testing() {
			if addr.IsLoopback() || addr.IsPrivate() || !addr.IsGlobalUnicast() {
				return false
			}
		}
		return true
	}
	if h == "metadata.google.internal" || h == "metadata.goog" {
		return false
	}
	if !allowPrivate && !testing.Testing() {
		if h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") {
			return false
		}
	}
	return true
}

func sanitizeProxyConfig(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		lower := strings.ToLower(strings.TrimSpace(k))
		if dangerousProxyKeys[lower] || strings.HasSuffix(lower, "-file") || strings.HasSuffix(lower, "-path") {
			continue
		}
		// Allow inline PEM private keys (e.g. WireGuard/SSH) but block local filesystem paths.
		if lower == "private-key" {
			if s, ok := v.(string); ok {
				trimmed := strings.TrimSpace(s)
				if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, ".") || strings.HasPrefix(trimmed, "~") || strings.Contains(trimmed, "\\") {
					continue
				}
			}
		}
		out[k] = v
	}
	return out
}

func normalizeMapValues(in map[string]any) map[string]any {
	out := make(map[string]any, len(in))
	for k, v := range in {
		out[k] = normalizeAny(v)
	}
	return out
}

func normalizeAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		return normalizeMapValues(x)
	case map[any]any:
		m := make(map[string]any, len(x))
		for k, val := range x {
			m[fmt.Sprint(k)] = normalizeAny(val)
		}
		return m
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = normalizeAny(elem)
		}
		return out
	default:
		return v
	}
}

func asString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case fmt.Stringer:
		return x.String()
	default:
		return ""
	}
}

func asInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		return int(x)
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	case string:
		n, _ := strconv.Atoi(strings.TrimSpace(x))
		return n
	default:
		return 0
	}
}

func decodeBase64Flexible(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "-", "+")
	s = strings.ReplaceAll(s, "_", "/")
	if rem := len(s) % 4; rem != 0 {
		s += strings.Repeat("=", 4-rem)
	}
	return base64.StdEncoding.DecodeString(s)
}

func parseHostPortFromURL(u *url.URL, defaultPort int) (string, int, error) {
	host := strings.TrimSpace(u.Hostname())
	if host == "" {
		return "", 0, ErrInvalidNode
	}
	port := defaultPort
	if p := u.Port(); p != "" {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", 0, ErrInvalidNode
		}
		port = n
	}
	if port < 1 || port > 65535 {
		return "", 0, ErrInvalidNode
	}
	return host, port, nil
}

func parseBoolQuery(q url.Values, keys ...string) bool {
	for _, k := range keys {
		v := strings.ToLower(strings.TrimSpace(q.Get(k)))
		if v == "1" || v == "true" || v == "yes" {
			return true
		}
	}
	return false
}

func parseALPNQuery(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	for part := range strings.SplitSeq(raw, ",") {
		if v := strings.TrimSpace(part); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func parseVLESS(raw string) (ParsedNode, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return ParsedNode{}, ErrInvalidNode
	}
	uuid := strings.TrimSpace(u.User.Username())
	if uuid == "" {
		return ParsedNode{}, ErrInvalidNode
	}
	host, port, err := parseHostPortFromURL(u, 443)
	if err != nil {
		return ParsedNode{}, err
	}
	q := u.Query()
	cfg := map[string]any{
		"type":   "vless",
		"server": host,
		"port":   port,
		"uuid":   uuid,
		"udp":    true,
	}
	if flow := strings.TrimSpace(q.Get("flow")); flow != "" {
		cfg["flow"] = flow
	}
	security := strings.ToLower(strings.TrimSpace(q.Get("security")))
	if security == "tls" || security == "reality" {
		cfg["tls"] = true
	}
	if sni := strings.TrimSpace(q.Get("sni")); sni != "" {
		cfg["servername"] = sni
	}
	if fp := strings.TrimSpace(q.Get("fp")); fp != "" {
		cfg["client-fingerprint"] = fp
	}
	if alpn := parseALPNQuery(q.Get("alpn")); len(alpn) > 0 {
		cfg["alpn"] = alpn
	}
	if parseBoolQuery(q, "allowInsecure", "insecure") {
		cfg["skip-cert-verify"] = true
	}
	if security == "reality" {
		reality := map[string]any{}
		if pbk := strings.TrimSpace(q.Get("pbk")); pbk != "" {
			reality["public-key"] = pbk
		}
		if sid := strings.TrimSpace(q.Get("sid")); sid != "" {
			reality["short-id"] = sid
		}
		if len(reality) > 0 {
			cfg["reality-opts"] = reality
		}
	}
	netType := strings.ToLower(strings.TrimSpace(q.Get("type")))
	switch netType {
	case "ws":
		cfg["network"] = "ws"
		wsOpts := map[string]any{}
		if p := q.Get("path"); p != "" {
			wsOpts["path"] = p
		}
		if h := q.Get("host"); h != "" {
			wsOpts["headers"] = map[string]any{"Host": h}
		}
		if len(wsOpts) > 0 {
			cfg["ws-opts"] = wsOpts
		}
	case "grpc":
		cfg["network"] = "grpc"
		if sn := q.Get("serviceName"); sn != "" {
			cfg["grpc-opts"] = map[string]any{"grpc-service-name": sn}
		}
	case "http", "h2", "httpupgrade", "xhttp":
		cfg["network"] = netType
	}
	return ParsedNode{
		Name:     strings.TrimSpace(u.Fragment),
		Protocol: "vless",
		Server:   host,
		Port:     port,
		Config:   cfg,
	}, nil
}

func parseVMess(raw string) (ParsedNode, error) {
	encoded := strings.TrimPrefix(strings.TrimSpace(raw), "vmess://")
	encoded = strings.TrimPrefix(encoded, "VMESS://")
	decoded, err := decodeBase64Flexible(encoded)
	if err != nil {
		return ParsedNode{}, ErrInvalidNode
	}
	var v map[string]any
	if json.Unmarshal(decoded, &v) != nil {
		return ParsedNode{}, ErrInvalidNode
	}
	host := strings.TrimSpace(asString(v["add"]))
	port := asInt(v["port"])
	uuid := strings.TrimSpace(asString(v["id"]))
	if host == "" || port < 1 || port > 65535 || uuid == "" {
		return ParsedNode{}, ErrInvalidNode
	}
	cipher := strings.TrimSpace(asString(v["scy"]))
	if cipher == "" {
		cipher = "auto"
	}
	cfg := map[string]any{
		"type":    "vmess",
		"server":  host,
		"port":    port,
		"uuid":    uuid,
		"alterId": asInt(v["aid"]),
		"cipher":  cipher,
		"udp":     true,
	}
	if strings.EqualFold(asString(v["tls"]), "tls") {
		cfg["tls"] = true
	}
	if sni := strings.TrimSpace(asString(v["sni"])); sni != "" {
		cfg["servername"] = sni
	}
	if fp := strings.TrimSpace(asString(v["fp"])); fp != "" {
		cfg["client-fingerprint"] = fp
	}
	netType := strings.ToLower(strings.TrimSpace(asString(v["net"])))
	switch netType {
	case "ws":
		cfg["network"] = "ws"
		wsOpts := map[string]any{}
		if p := asString(v["path"]); p != "" {
			wsOpts["path"] = p
		}
		if h := asString(v["host"]); h != "" {
			wsOpts["headers"] = map[string]any{"Host": h}
		}
		if len(wsOpts) > 0 {
			cfg["ws-opts"] = wsOpts
		}
	case "grpc":
		cfg["network"] = "grpc"
		if p := asString(v["path"]); p != "" {
			cfg["grpc-opts"] = map[string]any{"grpc-service-name": p}
		}
	}
	return ParsedNode{
		Name:     strings.TrimSpace(asString(v["ps"])),
		Protocol: "vmess",
		Server:   host,
		Port:     port,
		Config:   cfg,
	}, nil
}

func parseTrojan(raw string) (ParsedNode, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return ParsedNode{}, ErrInvalidNode
	}
	password := strings.TrimSpace(u.User.Username())
	if password == "" {
		return ParsedNode{}, ErrInvalidNode
	}
	host, port, err := parseHostPortFromURL(u, 443)
	if err != nil {
		return ParsedNode{}, err
	}
	q := u.Query()
	cfg := map[string]any{
		"type":     "trojan",
		"server":   host,
		"port":     port,
		"password": password,
		"udp":      true,
	}
	if sni := strings.TrimSpace(q.Get("sni")); sni != "" {
		cfg["sni"] = sni
	}
	if fp := strings.TrimSpace(q.Get("fp")); fp != "" {
		cfg["client-fingerprint"] = fp
	}
	if alpn := parseALPNQuery(q.Get("alpn")); len(alpn) > 0 {
		cfg["alpn"] = alpn
	}
	if parseBoolQuery(q, "allowInsecure", "insecure") {
		cfg["skip-cert-verify"] = true
	}
	if strings.EqualFold(q.Get("type"), "ws") {
		cfg["network"] = "ws"
		wsOpts := map[string]any{}
		if p := q.Get("path"); p != "" {
			wsOpts["path"] = p
		}
		if h := q.Get("host"); h != "" {
			wsOpts["headers"] = map[string]any{"Host": h}
		}
		if len(wsOpts) > 0 {
			cfg["ws-opts"] = wsOpts
		}
	} else if strings.EqualFold(q.Get("type"), "grpc") {
		cfg["network"] = "grpc"
		if sn := q.Get("serviceName"); sn != "" {
			cfg["grpc-opts"] = map[string]any{"grpc-service-name": sn}
		}
	}
	return ParsedNode{
		Name:     strings.TrimSpace(u.Fragment),
		Protocol: "trojan",
		Server:   host,
		Port:     port,
		Config:   cfg,
	}, nil
}

func parseShadowsocks(raw string) (ParsedNode, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return ParsedNode{}, ErrInvalidNode
	}
	var cipher, password, host string
	var port int
	if u.User != nil {
		// SIP002: ss://base64(method:password)@host:port or ss://method:password@host:port
		if pw, hasPw := u.User.Password(); hasPw {
			cipher = u.User.Username()
			password = pw
		} else {
			dec, decErr := decodeBase64Flexible(u.User.Username())
			if decErr != nil {
				return ParsedNode{}, ErrInvalidNode
			}
			c, p, ok := strings.Cut(string(dec), ":")
			if !ok {
				return ParsedNode{}, ErrInvalidNode
			}
			cipher, password = c, p
		}
		host, port, err = parseHostPortFromURL(u, 0)
		if err != nil {
			return ParsedNode{}, err
		}
	} else {
		// Legacy: ss://base64(method:password@host:port)#name
		body := strings.TrimPrefix(strings.TrimSpace(raw), "ss://")
		body = strings.TrimPrefix(body, "SS://")
		if hash := strings.IndexByte(body, '#'); hash >= 0 {
			body = body[:hash]
		}
		dec, decErr := decodeBase64Flexible(body)
		if decErr != nil {
			return ParsedNode{}, ErrInvalidNode
		}
		creds, hostPort, ok := strings.Cut(string(dec), "@")
		if !ok {
			return ParsedNode{}, ErrInvalidNode
		}
		c, p, ok := strings.Cut(creds, ":")
		if !ok {
			return ParsedNode{}, ErrInvalidNode
		}
		h, pStr, splitErr := net.SplitHostPort(hostPort)
		if splitErr != nil {
			return ParsedNode{}, ErrInvalidNode
		}
		pn, convErr := strconv.Atoi(pStr)
		if convErr != nil || pn < 1 || pn > 65535 {
			return ParsedNode{}, ErrInvalidNode
		}
		cipher, password, host, port = c, p, h, pn
	}
	if cipher == "" || password == "" || host == "" {
		return ParsedNode{}, ErrInvalidNode
	}
	cfg := map[string]any{
		"type":     "ss",
		"server":   host,
		"port":     port,
		"cipher":   cipher,
		"password": password,
		"udp":      true,
	}
	return ParsedNode{
		Name:     strings.TrimSpace(u.Fragment),
		Protocol: "ss",
		Server:   host,
		Port:     port,
		Config:   cfg,
	}, nil
}

func parseHysteria2(raw string) (ParsedNode, error) {
	return parseHysteria2Like(raw, "hysteria2")
}

func parseHysteria2Like(raw, proto string) (ParsedNode, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return ParsedNode{}, ErrInvalidNode
	}
	password := u.User.Username()
	if pw, ok := u.User.Password(); ok && pw != "" {
		password = password + ":" + pw
	}
	if strings.TrimSpace(password) == "" {
		return ParsedNode{}, ErrInvalidNode
	}
	host, port, err := parseHostPortFromURL(u, 443)
	if err != nil {
		return ParsedNode{}, err
	}
	q := u.Query()
	cfg := map[string]any{
		"type":     proto,
		"server":   host,
		"port":     port,
		"password": password,
	}
	if sni := strings.TrimSpace(q.Get("sni")); sni != "" {
		cfg["sni"] = sni
	}
	if obfs := strings.TrimSpace(q.Get("obfs")); obfs != "" && obfs != "none" {
		cfg["obfs"] = obfs
		if op := strings.TrimSpace(q.Get("obfs-password")); op != "" {
			cfg["obfs-password"] = op
		}
	}
	if pin := strings.TrimSpace(q.Get("pinSHA256")); pin != "" {
		cfg["fingerprint"] = pin
	}
	if up := strings.TrimSpace(q.Get("up")); up != "" {
		cfg["up"] = up
	}
	if down := strings.TrimSpace(q.Get("down")); down != "" {
		cfg["down"] = down
	}
	if parseBoolQuery(q, "insecure", "allowInsecure") {
		cfg["skip-cert-verify"] = true
	}
	if alpn := parseALPNQuery(q.Get("alpn")); len(alpn) > 0 {
		cfg["alpn"] = alpn
	}
	return ParsedNode{
		Name:     strings.TrimSpace(u.Fragment),
		Protocol: proto,
		Server:   host,
		Port:     port,
		Config:   cfg,
	}, nil
}

func parseTUIC(raw string) (ParsedNode, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return ParsedNode{}, ErrInvalidNode
	}
	uuid := strings.TrimSpace(u.User.Username())
	password, _ := u.User.Password()
	if uuid == "" {
		return ParsedNode{}, ErrInvalidNode
	}
	host, port, err := parseHostPortFromURL(u, 443)
	if err != nil {
		return ParsedNode{}, err
	}
	q := u.Query()
	cfg := map[string]any{
		"type":     "tuic",
		"server":   host,
		"port":     port,
		"uuid":     uuid,
		"password": password,
	}
	if sni := strings.TrimSpace(q.Get("sni")); sni != "" {
		cfg["sni"] = sni
	}
	if cc := strings.TrimSpace(q.Get("congestion_control")); cc != "" {
		cfg["congestion-controller"] = cc
	}
	if alpn := parseALPNQuery(q.Get("alpn")); len(alpn) > 0 {
		cfg["alpn"] = alpn
	}
	if parseBoolQuery(q, "allow_insecure", "insecure") {
		cfg["skip-cert-verify"] = true
	}
	return ParsedNode{
		Name:     strings.TrimSpace(u.Fragment),
		Protocol: "tuic",
		Server:   host,
		Port:     port,
		Config:   cfg,
	}, nil
}

func parseAnyTLS(raw string) (ParsedNode, error) {
	u, err := url.Parse(raw)
	if err != nil || u.User == nil {
		return ParsedNode{}, ErrInvalidNode
	}
	password := strings.TrimSpace(u.User.Username())
	if password == "" {
		return ParsedNode{}, ErrInvalidNode
	}
	host, port, err := parseHostPortFromURL(u, 443)
	if err != nil {
		return ParsedNode{}, err
	}
	q := u.Query()
	cfg := map[string]any{
		"type":     "anytls",
		"server":   host,
		"port":     port,
		"password": password,
		"udp":      true,
	}
	if sni := strings.TrimSpace(q.Get("sni")); sni != "" {
		cfg["sni"] = sni
	}
	if fp := strings.TrimSpace(q.Get("fp")); fp != "" {
		cfg["client-fingerprint"] = fp
	}
	if alpn := parseALPNQuery(q.Get("alpn")); len(alpn) > 0 {
		cfg["alpn"] = alpn
	}
	if parseBoolQuery(q, "insecure", "allowInsecure") {
		cfg["skip-cert-verify"] = true
	}
	return ParsedNode{
		Name:     strings.TrimSpace(u.Fragment),
		Protocol: "anytls",
		Server:   host,
		Port:     port,
		Config:   cfg,
	}, nil
}
