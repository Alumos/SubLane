package mihomo

import (
	"encoding/base64"
	"strings"
	"testing"
)

func TestParseShareURIsAndEncodeRoundTrip(t *testing.T) {
	vmessJSON := `{"v":"2","ps":"US-VMess","add":"vmess.example.com","port":"443","id":"11111111-2222-3333-4444-555555555555","aid":"0","net":"ws","path":"/ws","host":"cdn.example.com","tls":"tls"}`
	vmessURI := "vmess://" + base64.StdEncoding.EncodeToString([]byte(vmessJSON))
	ssCred := base64.RawURLEncoding.EncodeToString([]byte("aes-256-gcm:secret-pass"))

	cases := []struct {
		name     string
		uri      string
		wantType string
		wantHost string
		wantPort int
		wantName string
	}{
		{
			name:     "vless reality",
			uri:      "vless://11111111-2222-3333-4444-555555555555@vless.example.com:443?security=reality&sni=www.apple.com&fp=chrome&pbk=pubKey123&sid=abcd&flow=xtls-rprx-vision#US-Reality",
			wantType: "vless", wantHost: "vless.example.com", wantPort: 443, wantName: "US-Reality",
		},
		{
			name:     "vmess ws tls",
			uri:      vmessURI,
			wantType: "vmess", wantHost: "vmess.example.com", wantPort: 443, wantName: "US-VMess",
		},
		{
			name:     "trojan",
			uri:      "trojan://pass123@trojan.example.com:8443?sni=trojan.example.com#JP-Trojan",
			wantType: "trojan", wantHost: "trojan.example.com", wantPort: 8443, wantName: "JP-Trojan",
		},
		{
			name:     "shadowsocks sip002",
			uri:      "ss://" + ssCred + "@ss.example.com:8388#SG-SS",
			wantType: "ss", wantHost: "ss.example.com", wantPort: 8388, wantName: "SG-SS",
		},
		{
			name:     "hysteria2",
			uri:      "hy2://my-auth@hy2.example.com:443?sni=hy2.example.com&obfs=salamander&obfs-password=obfspw#US-HY2",
			wantType: "hysteria2", wantHost: "hy2.example.com", wantPort: 443, wantName: "US-HY2",
		},
		{
			name:     "tuic",
			uri:      "tuic://11111111-2222-3333-4444-555555555555:tuicpass@tuic.example.com:443?congestion_control=bbr&alpn=h3#US-TUIC",
			wantType: "tuic", wantHost: "tuic.example.com", wantPort: 443, wantName: "US-TUIC",
		},
		{
			name:     "anytls",
			uri:      "anytls://secret@anytls.example.com:443?sni=anytls.example.com&fp=chrome#JP-AnyTLS",
			wantType: "anytls", wantHost: "anytls.example.com", wantPort: 443, wantName: "JP-AnyTLS",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node, err := ParseSingle(tc.uri)
			if err != nil {
				t.Fatalf("ParseSingle failed: %v", err)
			}
			if node.Protocol != tc.wantType || node.Server != tc.wantHost || node.Port != tc.wantPort || node.Name != tc.wantName {
				t.Fatalf("unexpected parsed node: %+v", node)
			}
			encoded, err := node.Encode()
			if err != nil || !IsMihomoAddress(encoded) {
				t.Fatalf("Encode failed: encoded=%q err=%v", encoded, err)
			}
			// Endpoint summary must never contain credentials.
			summary := node.EndpointSummary()
			if strings.Contains(summary, "secret") || strings.Contains(summary, "my-auth") || strings.Contains(summary, "pass123") {
				t.Fatalf("summary leaked credential: %q", summary)
			}
			decoded, err := Decode(encoded)
			if err != nil || decoded.Protocol != tc.wantType || decoded.Server != tc.wantHost || decoded.Port != tc.wantPort {
				t.Fatalf("Decode round-trip mismatch: %+v err=%v", decoded, err)
			}
		})
	}
}

func TestParseYAMLNodesSupportsMeowxCoreCustomProtocols(t *testing.T) {
	yamlText := `
proxies:
  - name: US-Mieru
    type: mieru
    server: mieru.example.com
    port: 443
    transport: TCP
    username: alice
    password: secret
  - name: JP-Sudoku
    type: sudoku
    server: sudoku.example.com
    port: 8443
    key: test-key
`
	nodes, err := ParseYAMLNodes(yamlText)
	if err != nil || len(nodes) != 2 {
		t.Fatalf("expected 2 YAML nodes, got %d err=%v", len(nodes), err)
	}
	if nodes[0].Protocol != "mieru" || nodes[0].Name != "US-Mieru" || nodes[1].Protocol != "sudoku" || nodes[1].Name != "JP-Sudoku" {
		t.Fatalf("unexpected YAML nodes: %+v", nodes)
	}
}

func TestRenderMihomoRulesIncludesClaudeOpenAIAndAnthropicIPs(t *testing.T) {
	rules := RenderMihomoRules("CLAUDE_OUT", "GPT_OUT", true)
	joined := strings.Join(rules, "\n")
	for _, want := range []string{
		"DOMAIN-SUFFIX,anthropic.com,CLAUDE_OUT",
		"DOMAIN-SUFFIX,claude.ai,CLAUDE_OUT",
		"DOMAIN-SUFFIX,claudeusercontent.com,CLAUDE_OUT",
		"DOMAIN-KEYWORD,datadog,CLAUDE_OUT",
		"IP-CIDR,160.79.104.0/21,CLAUDE_OUT,no-resolve",
		"IP-CIDR6,2607:6bc0::/32,CLAUDE_OUT,no-resolve",
		"IP-ASN,399358,CLAUDE_OUT,no-resolve",
		"DOMAIN-SUFFIX,openai.com,GPT_OUT",
		"DOMAIN-SUFFIX,chatgpt.com,GPT_OUT",
		"DOMAIN,openaicom.imgix.net,GPT_OUT",
	} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing expected rule %q", want)
		}
	}
}
