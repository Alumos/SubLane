package mihomo

import "strings"

// AIRuleSet groups curated Claude / Anthropic and ChatGPT / OpenAI routing rules so mihomo
// kernels, proxy verification, and client exports share one authoritative domain/IP/ASN catalog.
type AIRuleSet struct {
	ClaudeCore      []string `json:"claude_core"`
	ClaudeContent   []string `json:"claude_content"`
	ClaudeTelemetry []string `json:"claude_telemetry"`
	ClaudeKeywords  []string `json:"claude_keywords"`
	ClaudeAuthThird []string `json:"claude_auth_third_party"`
	AnthropicCIDRs  []string `json:"anthropic_cidrs"`
	AnthropicASNs   []string `json:"anthropic_asns"`
	OpenAIDomains   []string `json:"openai_domains"`
	OpenAIExact     []string `json:"openai_exact"`
}

// DefaultAIRuleSet matches the curated Claude + Anthropic IP/ASN + ChatGPT/OpenAI routing list.
func DefaultAIRuleSet() AIRuleSet {
	return AIRuleSet{
		ClaudeCore: []string{
			"anthropic.com",
			"claude.ai",
			"claude.com",
			"clau.de",
			"claude.app",
			"claude.new",
			"claude.site",
			"claudepages.dev",
			"ant.dev",
			"antspace.dev",
			"anthropic.team",
			"claude.dev",
			"claudeacademy.com",
			"claudestudio.com",
			"chatbotclaude.com",
		},
		ClaudeContent: []string{
			"claudeusercontent.com",
			"claudemcpcontent.com",
			"claudemcpclient.com",
		},
		ClaudeTelemetry: []string{
			"http-intake.logs.us5.datadoghq.com",
			"browser-intake-us5-datadoghq.com",
			"sentry.io",
			"statsigapi.net",
			"cdn.usefathom.com",
		},
		ClaudeKeywords: []string{
			"datadog",
		},
		ClaudeAuthThird: []string{
			"intercom.io",
			"intercomcdn.com",
			"intercomassets.com",
			"accounts.google.com",
			"anthropic-com.ghost.io",
		},
		AnthropicCIDRs: []string{
			"160.79.104.0/21",
			"2607:6bc0::/32",
		},
		AnthropicASNs: []string{
			"399358",
		},
		OpenAIDomains: []string{
			"openai.com",
			"chatgpt.com",
			"oaistatic.com",
			"oaiusercontent.com",
			"sora.com",
			"openai.org",
			"chatgpt.site",
			"oaistatsig.com",
			"chatgpt.livekit.cloud",
		},
		OpenAIExact: []string{
			"openai.com.cdn.cloudflare.net",
			"openaiapi-site.azureedge.net",
			"openaiassets.blob.core.windows.net",
			"openaicom-api-bdcpf8c6d2e9atf6.z01.azurefd.net",
			"openaicom.imgix.net",
			"openaicomproductionae4b.blob.core.windows.net",
			"production-openaicom-storage.azureedge.net",
		},
	}
}

// RenderMihomoRules generates ready-to-use mihomo/meowx-core YAML rules routing Claude and
// ChatGPT/OpenAI domains, keywords, IP CIDRs, and ASNs to the chosen proxy groups.
func RenderMihomoRules(claudeTarget, openaiTarget string, includeSharedTelemetryAndLogin bool) []string {
	if claudeTarget == "" {
		claudeTarget = "CLAUDE"
	}
	if openaiTarget == "" {
		openaiTarget = "OPENAI"
	}
	rs := DefaultAIRuleSet()
	rules := make([]string, 0, 64)
	for _, d := range rs.ClaudeCore {
		rules = append(rules, "DOMAIN-SUFFIX,"+d+","+claudeTarget)
	}
	for _, d := range rs.ClaudeContent {
		rules = append(rules, "DOMAIN-SUFFIX,"+d+","+claudeTarget)
	}
	if includeSharedTelemetryAndLogin {
		for _, d := range rs.ClaudeTelemetry {
			if strings.Count(d, ".") >= 2 && strings.Contains(d, "datadoghq.com") {
				rules = append(rules, "DOMAIN,"+d+","+claudeTarget)
			} else {
				rules = append(rules, "DOMAIN-SUFFIX,"+d+","+claudeTarget)
			}
		}
		for _, kw := range rs.ClaudeKeywords {
			rules = append(rules, "DOMAIN-KEYWORD,"+kw+","+claudeTarget)
		}
		for _, d := range rs.ClaudeAuthThird {
			rules = append(rules, "DOMAIN-SUFFIX,"+d+","+claudeTarget)
		}
	}
	for _, cidr := range rs.AnthropicCIDRs {
		if strings.Contains(cidr, ":") {
			rules = append(rules, "IP-CIDR6,"+cidr+","+claudeTarget+",no-resolve")
		} else {
			rules = append(rules, "IP-CIDR,"+cidr+","+claudeTarget+",no-resolve")
		}
	}
	for _, asn := range rs.AnthropicASNs {
		rules = append(rules, "IP-ASN,"+asn+","+claudeTarget+",no-resolve")
	}
	for _, d := range rs.OpenAIDomains {
		rules = append(rules, "DOMAIN-SUFFIX,"+d+","+openaiTarget)
	}
	for _, d := range rs.OpenAIExact {
		rules = append(rules, "DOMAIN,"+d+","+openaiTarget)
	}
	return rules
}
