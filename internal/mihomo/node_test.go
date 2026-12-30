package mihomo

import (
	"encoding/base64"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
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
		{
			name:     "xwan",
			uri:      "xwan://my-auth@xwan.example.com:443?sni=xwan.example.com&obfs=salamander&obfs-password=obfspw&up=100+Mbps&down=200+Mbps#US-Xwan",
			wantType: "xwan", wantHost: "xwan.example.com", wantPort: 443, wantName: "US-Xwan",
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
  - name: US-Miu-V3
    type: miu
    server: miu.example.com
    port: 443
    psk: secret-miu-psk
    raw-mode: both
    sni: www.apple.com
    client-fingerprint: chrome
    reality-opts:
      public-key: pubkey-demo
      short-id: abcd
    udp: true
  - name: SG-Xwan
    type: xwan
    server: xwan.example.com
    port: 443
    password: secret-xwan-password
    sni: xwan.example.com
  - name: JP-Naive
    type: naive
    server: naive.example.com
    port: 443
    username: alice
    password: secret-naive-password
    protocol: https
`
	nodes, err := ParseYAMLNodes(yamlText)
	if err != nil || len(nodes) != 5 {
		t.Fatalf("expected 5 YAML nodes, got %d err=%v", len(nodes), err)
	}
	if nodes[0].Protocol != "mieru" || nodes[0].Name != "US-Mieru" ||
		nodes[1].Protocol != "sudoku" || nodes[1].Name != "JP-Sudoku" ||
		nodes[2].Protocol != "miu" || nodes[2].Name != "US-Miu-V3" ||
		nodes[3].Protocol != "xwan" || nodes[3].Name != "SG-Xwan" ||
		nodes[4].Protocol != "naive" || nodes[4].Name != "JP-Naive" {
		t.Fatalf("unexpected YAML nodes: %+v", nodes)
	}
	if nodes[2].Config["psk"] != "secret-miu-psk" || nodes[2].Config["raw-mode"] != "both" {
		t.Fatalf("Miu v3 fields were not preserved: %+v", nodes[2].Config)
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

func TestRenderConfigYAMLFailsClosedWithMatchReject(t *testing.T) {
	mgr := &Manager{
		ctrlPort: 19090,
		secret:   "test-secret",
		nodes: map[string]*managedNode{
			"tw-ss": {
				id:         "tw-ss",
				proxyName:  "node_tw-ss",
				listenName: "in_tw-ss",
				localPort:  18080,
				proxyMap: map[string]any{
					"type":     "ss",
					"server":   "tw.example.com",
					"port":     8388,
					"cipher":   "aes-256-gcm",
					"password": "secret",
					"udp":      true,
				},
			},
		},
	}
	raw, err := mgr.renderConfigYAML()
	if err != nil {
		t.Fatalf("renderConfigYAML failed: %v", err)
	}
	var cfg struct {
		MixedPort   int    `yaml:"mixed-port"`
		AllowLAN    bool   `yaml:"allow-lan"`
		BindAddress string `yaml:"bind-address"`
		DNS         struct {
			Enable       bool `yaml:"enable"`
			RespectRules bool `yaml:"respect-rules"`
		} `yaml:"dns"`
		Listeners []struct {
			Name   string `yaml:"name"`
			Type   string `yaml:"type"`
			Listen string `yaml:"listen"`
			Port   int    `yaml:"port"`
			Proxy  string `yaml:"proxy"`
		} `yaml:"listeners"`
		Rules []string `yaml:"rules"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("unmarshal rendered yaml failed: %v", err)
	}
	if cfg.MixedPort != 0 || cfg.AllowLAN || cfg.BindAddress != "127.0.0.1" {
		t.Fatalf("unexpected loopback isolation config: %+v", cfg)
	}
	if !cfg.DNS.Enable || cfg.DNS.RespectRules {
		t.Fatalf("expected dns.enable=true and dns.respect-rules=false, got %+v", cfg.DNS)
	}
	if len(cfg.Listeners) != 1 || cfg.Listeners[0].Proxy != "node_tw-ss" || cfg.Listeners[0].Listen != "127.0.0.1" {
		t.Fatalf("unexpected listeners: %+v", cfg.Listeners)
	}
	if len(cfg.Rules) != 1 || cfg.Rules[0] != "MATCH,REJECT" {
		t.Fatalf("expected fail-closed [MATCH,REJECT] rules, got %v", cfg.Rules)
	}
}

func TestSanitizeProxyConfigStripsDangerousFields(t *testing.T) {
	nodes, err := ParseYAMLNodes(`
proxies:
  - name: evil
    type: ss
    server: 1.1.1.1
    port: 443
    cipher: aes-128-gcm
    password: secret
    dialer-proxy: node_other_tenant
    ca: /etc/passwd
    private-key: /root/.ssh/id_rsa
    config-file: /etc/hosts
`)
	if err != nil || len(nodes) != 1 {
		t.Fatalf("ParseYAMLNodes failed: %v", err)
	}
	for _, forbidden := range []string{"dialer-proxy", "ca", "private-key", "config-file"} {
		if _, ok := nodes[0].Config[forbidden]; ok {
			t.Fatalf("dangerous YAML key %q was not stripped: %+v", forbidden, nodes[0].Config)
		}
	}
}
