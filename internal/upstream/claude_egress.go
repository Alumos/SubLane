package upstream

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/murongg/SubLane/internal/accounts"
)

const (
	DefaultEgressProbeURL     = "https://api.anthropic.com/cdn-cgi/trace"
	egressProbeTimeout        = 8 * time.Second
	egressRecheckInterval     = 5 * time.Minute
	egressPreflightOKMaxAge   = 30 * time.Second
	egressPreflightFailMaxAge = 5 * time.Second
)

// EgressTrace holds fields parsed from Cloudflare's /cdn-cgi/trace response.
type EgressTrace struct {
	OK   bool   `json:"ok"`
	IP   string `json:"ip,omitempty"`
	Loc  string `json:"loc,omitempty"`
	Colo string `json:"colo,omitempty"`
	TLS  string `json:"tls,omitempty"`
	SNI  string `json:"sni,omitempty"`
	Warp string `json:"warp,omitempty"`
	Err  string `json:"err,omitempty"`
}

// EgressReport summarizes one dual-probe (proxied vs direct) egress verification result.
type EgressReport struct {
	ProxyKey        string      `json:"proxy_key"`
	ProxyID         string      `json:"proxy_id,omitempty"`
	ProxyName       string      `json:"proxy_name,omitempty"`
	ProxyConfigured bool        `json:"proxy_configured"`
	Direct          EgressTrace `json:"direct"`
	Proxied         EgressTrace `json:"proxied"`
	Observed        EgressTrace `json:"observed"`
	Conclusive      bool        `json:"conclusive"`
	ProxyIgnored    bool        `json:"proxy_ignored"`
	IPDrifted       bool        `json:"ip_drifted"`
	Verdict         string      `json:"verdict"` // "ok" | "warn" | "fatal" | "unknown"
	Reason          string      `json:"reason,omitempty"`
	CheckedAt       int64       `json:"checked_at"`
}

// ParseCloudflareTrace parses key=value lines from https://api.anthropic.com/cdn-cgi/trace.
func ParseCloudflareTrace(body string) EgressTrace {
	t := EgressTrace{}
	for line := range strings.SplitSeq(body, "\n") {
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		switch k {
		case "ip":
			t.IP = v
		case "loc":
			t.Loc = strings.ToUpper(v)
		case "colo":
			t.Colo = v
		case "tls":
			t.TLS = v
		case "sni":
			t.SNI = v
		case "warp":
			t.Warp = strings.ToLower(v)
		}
	}
	t.OK = t.IP != "" || t.Loc != ""
	return t
}

// EvaluateEgressVerdict applies ClaudeGate's 5-tier verdict rules plus custom allowed-region
// allowlisting. When allowedRegions is non-empty, any exit country outside allowedRegions (or an
// unconfirmed country on a proxied route) is marked "fatal" so upstream traffic is completely cut off.
func EvaluateEgressVerdict(r EgressReport, lastIP string, allowedRegions, blockedRegions []string) EgressReport {
	out := r
	out.Verdict = "ok"
	out.Reason = ""
	out.ProxyIgnored = false
	out.IPDrifted = false

	if out.ProxyConfigured {
		if out.Proxied.OK {
			out.Observed = out.Proxied
			out.Conclusive = true
		} else {
			// A configured proxy that cannot reach Cloudflare trace is down/broken: fail closed so
			// sessions and token refreshes never launch against a dead proxy.
			out.Observed = out.Proxied
			out.Conclusive = true
			out.Verdict = "fatal"
			out.Reason = "proxy_unreachable"
			return out
		}
	} else {
		if out.Direct.OK {
			out.Observed = out.Direct
			out.Conclusive = true
		} else {
			out.Observed = out.Direct
			out.Conclusive = false
			out.Verdict = "unknown"
			out.Reason = "probe_failed"
			return out
		}
	}

	// Rule 1 (fatal): proxy configured but exit IP equals direct IP -> proxy is not taking effect.
	if out.ProxyConfigured && out.Direct.OK && out.Proxied.OK && out.Proxied.IP != "" && out.Direct.IP == out.Proxied.IP {
		out.ProxyIgnored = true
		out.Verdict = "fatal"
		out.Reason = "proxy_ignored"
		return out
	}

	loc := strings.ToUpper(strings.TrimSpace(out.Observed.Loc))
	// Rule 2 (fatal): custom allowed region allowlist -> completely cut off if outside allowlist.
	if len(allowedRegions) > 0 {
		if loc == "" || !slices.Contains(allowedRegions, loc) {
			out.Verdict = "fatal"
			if loc == "" {
				out.Reason = "region_unknown"
			} else {
				out.Reason = "region_not_allowed:" + loc
			}
			return out
		}
	}

	// Rule 3 (fatal): high-risk blocked region list.
	if loc != "" && slices.Contains(blockedRegions, loc) {
		out.Verdict = "fatal"
		out.Reason = "risky_region:" + loc
		return out
	}

	// Rule 4 (warn): no proxy configured (direct egress).
	if !out.ProxyConfigured {
		out.Verdict = "warn"
		out.Reason = "no_proxy"
	}
	// Rule 5 (warn): Cloudflare WARP alters TLS/egress characteristics.
	if out.Observed.Warp == "on" && out.Verdict == "ok" {
		out.Verdict = "warn"
		out.Reason = "warp_enabled"
	}
	// Rule 6 (warn): exit IP drifted from previous observation.
	if lastIP != "" && out.Observed.IP != "" && lastIP != out.Observed.IP {
		out.IPDrifted = true
		if out.Verdict == "ok" {
			out.Verdict = "warn"
			out.Reason = "ip_drifted"
		}
	}
	return out
}

// EgressGuard caches per-proxy Cloudflare trace probes and enforces fail-closed blocking when
// proxy exit verification fails or leaves allowed regions.
type EgressGuard struct {
	probeURL          string
	http              *http.Client
	now               func() time.Time
	preflightLive     bool
	preflightOKMaxAge time.Duration
	preflightFailAge  time.Duration

	mu       sync.Mutex
	reports  map[string]EgressReport
	lastIPs  map[string]string
	inFlight map[string]chan struct{}
}

func NewEgressGuard(client *http.Client, probeURL string) *EgressGuard {
	if probeURL == "" {
		probeURL = DefaultEgressProbeURL
	}
	return &EgressGuard{
		probeURL:          probeURL,
		http:              client,
		now:               time.Now,
		preflightOKMaxAge: egressPreflightOKMaxAge,
		preflightFailAge:  egressPreflightFailMaxAge,
		reports:           make(map[string]EgressReport),
		lastIPs:           make(map[string]string),
		inFlight:          make(map[string]chan struct{}),
	}
}

// SetPreflightLive toggles synchronous pre-flight probing before dispatching Claude upstream
// requests when the cached egress report is missing or stale. Production transports enable this by
// default; synthetic unit tests keep it disabled unless explicitly enabled.
func (g *EgressGuard) SetPreflightLive(enabled bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.preflightLive = enabled
	g.mu.Unlock()
}

func (g *EgressGuard) probeOnce(ctx context.Context, proxyURL string) EgressTrace {
	pctx, cancel := context.WithTimeout(ctx, egressProbeTimeout)
	defer cancel()
	if proxyURL != "" {
		pctx = WithProxyURL(pctx, proxyURL)
	}
	req, err := http.NewRequestWithContext(pctx, http.MethodGet, g.probeURL, nil)
	if err != nil {
		return EgressTrace{Err: err.Error()}
	}
	req.Header.Set("User-Agent", claudeUserAgent(DefaultClaudeVersion))
	req.Header.Set("Accept", "text/plain")
	resp, err := g.http.Do(req)
	if err != nil {
		return EgressTrace{Err: err.Error()}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if err != nil || resp.StatusCode != http.StatusOK {
		return EgressTrace{Err: fmt.Sprintf("http_%d", resp.StatusCode)}
	}
	return ParseCloudflareTrace(string(raw))
}

// Probe runs a single-flight dual probe (direct + proxied if proxyURL != "") and caches the report.
func (g *EgressGuard) Probe(ctx context.Context, proxyKey, proxyURL string, allowedRegions, blockedRegions []string) EgressReport {
	if proxyKey == "" {
		proxyKey = "direct"
	}
	g.mu.Lock()
	if wait, busy := g.inFlight[proxyKey]; busy {
		g.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
		}
		g.mu.Lock()
		rep := g.reports[proxyKey]
		lastIP := g.lastIPs[proxyKey]
		g.mu.Unlock()
		return EvaluateEgressVerdict(rep, lastIP, allowedRegions, blockedRegions)
	}
	done := make(chan struct{})
	g.inFlight[proxyKey] = done
	lastIP := g.lastIPs[proxyKey]
	g.mu.Unlock()

	defer func() {
		g.mu.Lock()
		delete(g.inFlight, proxyKey)
		close(done)
		g.mu.Unlock()
	}()

	var directTrace, proxiedTrace EgressTrace
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		directTrace = g.probeOnce(ctx, "")
	}()
	if proxyURL != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			proxiedTrace = g.probeOnce(ctx, proxyURL)
		}()
	}
	wg.Wait()

	base := EgressReport{
		ProxyKey:        proxyKey,
		ProxyConfigured: proxyURL != "",
		Direct:          directTrace,
		Proxied:         proxiedTrace,
		CheckedAt:       g.now().Unix(),
	}
	evaluated := EvaluateEgressVerdict(base, lastIP, allowedRegions, blockedRegions)

	g.mu.Lock()
	g.reports[proxyKey] = evaluated
	if evaluated.Conclusive && evaluated.Observed.IP != "" {
		g.lastIPs[proxyKey] = evaluated.Observed.IP
	}
	g.mu.Unlock()
	return evaluated
}

// RecordReport injects a pre-computed report (used by tests or external proxy checks).
func (g *EgressGuard) RecordReport(proxyKey string, report EgressReport) {
	if proxyKey == "" {
		proxyKey = "direct"
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.reports[proxyKey] = report
	if report.Conclusive && report.Observed.IP != "" {
		g.lastIPs[proxyKey] = report.Observed.IP
	}
}

// Report returns the latest cached report re-evaluated under current region rules.
func (g *EgressGuard) Report(proxyKey string, allowedRegions, blockedRegions []string) (EgressReport, bool) {
	if proxyKey == "" {
		proxyKey = "direct"
	}
	g.mu.Lock()
	rep, ok := g.reports[proxyKey]
	lastIP := g.lastIPs[proxyKey]
	g.mu.Unlock()
	if !ok {
		return EgressReport{}, false
	}
	return EvaluateEgressVerdict(rep, lastIP, allowedRegions, blockedRegions), true
}

// HasReports reports whether at least one egress probe result is currently cached.
func (g *EgressGuard) HasReports() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.reports) > 0
}

// AllReports returns a snapshot of all cached egress reports.
func (g *EgressGuard) AllReports() map[string]EgressReport {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := make(map[string]EgressReport, len(g.reports))
	for k, v := range g.reports {
		out[k] = v
	}
	return out
}

// Check evaluates cached egress status for a Claude account's proxy and returns a 503
// ClaudeGuardError ("egress_blocked") when mode is "block" and the verdict is "fatal".
// Unprobed routes (no cached report yet) remain non-blocking unless allowedRegions is explicitly
// configured and a probe has completed with a mismatch/failure.
func (g *EgressGuard) Check(proxyKey string, cfg accounts.ClaudeAntiBanConfig, profile accounts.ClientProfile) error {
	if g == nil || strings.EqualFold(cfg.EgressGuardMode, "off") {
		return nil
	}
	allowed, blocked := accounts.EffectiveClaudeRegions(cfg, profile)
	rep, ok := g.Report(proxyKey, allowed, blocked)
	if !ok {
		return nil
	}
	if strings.EqualFold(cfg.EgressGuardMode, "block") && rep.Verdict == "fatal" {
		return &ClaudeGuardError{
			Status:  http.StatusServiceUnavailable,
			Code:    "egress_blocked",
			Message: "Upstream traffic blocked by egress guard: proxy exit failed verification or is outside allowed regions.",
			Detail:  fmt.Sprintf("proxy=%s reason=%s loc=%s ip=%s", proxyKey, rep.Reason, rep.Observed.Loc, rep.Observed.IP),
		}
	}
	return nil
}

// EnsureFreshCheck performs a real-time synchronous /cdn-cgi/trace check before establishing a
// Claude session or OAuth refresh whenever pre-flight probing is enabled and the cached report is
// absent or older than its freshness window (30s for ok/warn, 5s for fatal/unknown so recovered
// nodes unblock promptly). Concurrent callers share one single-flight probe per proxy.
func (g *EgressGuard) EnsureFreshCheck(ctx context.Context, proxyKey, proxyURL string, cfg accounts.ClaudeAntiBanConfig, profile accounts.ClientProfile) error {
	if g == nil || strings.EqualFold(cfg.EgressGuardMode, "off") {
		return nil
	}
	allowed, blocked := accounts.EffectiveClaudeRegions(cfg, profile)
	rep, ok := g.Report(proxyKey, allowed, blocked)

	g.mu.Lock()
	live := g.preflightLive
	okMaxAge := g.preflightOKMaxAge
	failMaxAge := g.preflightFailAge
	g.mu.Unlock()

	if live {
		maxAge := okMaxAge
		if ok && (rep.Verdict == "fatal" || rep.Verdict == "unknown") {
			maxAge = failMaxAge
		}
		stale := !ok || rep.CheckedAt <= 0 || g.now().Unix()-rep.CheckedAt >= int64(maxAge/time.Second)
		if stale {
			rep = g.Probe(ctx, proxyKey, proxyURL, allowed, blocked)
			ok = true
		}
	}
	if !ok {
		return nil
	}
	if strings.EqualFold(cfg.EgressGuardMode, "block") && rep.Verdict == "fatal" {
		return &ClaudeGuardError{
			Status:  http.StatusServiceUnavailable,
			Code:    "egress_blocked",
			Message: "Upstream traffic blocked by egress guard: proxy exit failed verification or is outside allowed regions.",
			Detail:  fmt.Sprintf("proxy=%s reason=%s loc=%s ip=%s", proxyKey, rep.Reason, rep.Observed.Loc, rep.Observed.IP),
		}
	}
	return nil
}

// EgressProxyKey derives a stable cache key for an account's proxy binding.
func EgressProxyKey(proxyURL string) string {
	if strings.TrimSpace(proxyURL) == "" {
		return "direct"
	}
	return proxyURL
}
