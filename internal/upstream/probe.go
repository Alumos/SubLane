package upstream

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/murongg/SubLane/internal/accounts"
	"golang.org/x/net/proxy"
)

const (
	proxyLocationURL    = "https://ipinfo.io/json"
	claudeTracePrimary  = "https://api.anthropic.com/cdn-cgi/trace"
	claudeTraceFallback = "https://claude.ai/cdn-cgi/trace"
	openaiTracePrimary  = "https://chatgpt.com/cdn-cgi/trace"
	openaiTraceFallback = "https://api.openai.com/cdn-cgi/trace"
)

// AIExitProbe holds the observed exit when reaching an AI provider's real edge domain.
type AIExitProbe struct {
	Reachable bool
	ExitIP    string
	Country   string
	Colo      string
	Warp      string
	LatencyMS int64
	ErrorCode string
}

var proxyProbeSlots = make(chan struct{}, 4)

type ProxyCheck struct {
	Reachable bool
	ExitIP    string
	Country   string
	Region    string
	City      string
	LatencyMS int64
	ErrorCode string
}

// CheckProxy sends one bounded request to a fixed destination through the
// selected proxy. It never retries through the host's default network route.
func CheckProxy(ctx context.Context, address string) (ProxyCheck, error) {
	return checkProxy(ctx, address, proxyLocationURL)
}

func isManagedMihomoLoopback(u *url.URL) bool {
	return u != nil && u.Scheme == "socks5h" && u.Hostname() == "127.0.0.1" && u.User != nil && strings.HasPrefix(u.User.Username(), "u")
}

func safeProbeDialContext(base *net.Dialer, allowLoopback bool) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if allowLoopback {
			return base.DialContext(ctx, network, addr)
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, ErrInput
		}
		if !accounts.ValidateOutboundHost(host) {
			return nil, ErrInput
		}
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil || len(ips) == 0 {
			return nil, err
		}
		for _, ip := range ips {
			if !accounts.ValidateOutboundHost(ip.IP.String()) {
				return nil, ErrInput
			}
		}
		return base.DialContext(ctx, network, net.JoinHostPort(ips[0].IP.String(), port))
	}
}

type funcContextDialer func(ctx context.Context, network, addr string) (net.Conn, error)

func (f funcContextDialer) Dial(network, addr string) (net.Conn, error) {
	return f(context.Background(), network, addr)
}

func (f funcContextDialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return f(ctx, network, addr)
}

func buildProxyProbeTransport(u *url.URL) (*http.Transport, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 7 * time.Second
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	managedLoopback := isManagedMihomoLoopback(u)
	checkedDial := safeProbeDialContext(dialer, managedLoopback)
	if u.Scheme == "socks5" || u.Scheme == "socks5h" {
		var auth *proxy.Auth
		if u.User != nil {
			pw, _ := u.User.Password()
			auth = &proxy.Auth{User: u.User.Username(), Password: pw}
		}
		socks, err := proxy.SOCKS5("tcp", u.Host, auth, funcContextDialer(checkedDial))
		if err != nil {
			return nil, err
		}
		cd, ok := socks.(proxy.ContextDialer)
		if !ok {
			return nil, ErrInput
		}
		transport.Proxy = nil
		transport.DialContext = cd.DialContext
		return transport, nil
	}
	transport.Proxy = http.ProxyURL(u)
	transport.DialContext = checkedDial
	return transport, nil
}

func checkProxy(parent context.Context, address, target string) (ProxyCheck, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	select {
	case proxyProbeSlots <- struct{}{}:
		defer func() { <-proxyProbeSlots }()
	case <-ctx.Done():
		return ProxyCheck{}, ctx.Err()
	}
	u, err := url.Parse(address)
	if err != nil || u == nil || u.Host == "" {
		return ProxyCheck{}, ErrInput
	}
	transport, err := buildProxyProbeTransport(u)
	if err != nil {
		return ProxyCheck{}, ErrInput
	}
	defer transport.CloseIdleConnections()
	return checkProxyWithTransport(ctx, parent, transport, target)
}

func checkProxyWithTransport(ctx, parent context.Context, transport *http.Transport, target string) (ProxyCheck, error) {
	client := &http.Client{Transport: transport, Timeout: 9 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return ProxyCheck{}, ErrInput
	}
	request.Header.Set("Accept", "application/json")
	started := time.Now()
	response, err := client.Do(request)
	result := ProxyCheck{LatencyMS: min(30000, max(0, time.Since(started).Milliseconds()))}
	if parent.Err() != nil {
		return ProxyCheck{}, parent.Err()
	}
	if err != nil {
		result.ErrorCode = "connection_failed"
		return result, nil
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		if response.StatusCode == http.StatusProxyAuthRequired {
			result.ErrorCode = "connection_failed"
		} else if response.StatusCode == http.StatusTooManyRequests {
			result.ErrorCode = "lookup_rate_limited"
		} else {
			result.ErrorCode = "lookup_unavailable"
		}
		return result, nil
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, 8193))
	result.LatencyMS = min(30000, max(0, time.Since(started).Milliseconds()))
	if err != nil || len(body) > 8192 {
		result.ErrorCode = "invalid_response"
		return result, nil
	}
	var value struct {
		IP      string `json:"ip"`
		City    string `json:"city"`
		Region  string `json:"region"`
		Country string `json:"country"`
	}
	if json.Unmarshal(body, &value) != nil || net.ParseIP(value.IP) == nil {
		result.ErrorCode = "invalid_response"
		return result, nil
	}
	result.Reachable = true
	result.ExitIP = value.IP
	result.Country = strings.ToUpper(cleanLocation(value.Country, 2))
	if result.Country != "" && (len(result.Country) != 2 || result.Country[0] < 'A' || result.Country[0] > 'Z' || result.Country[1] < 'A' || result.Country[1] > 'Z') {
		result.Country = ""
	}
	result.Region = cleanLocation(value.Region, 128)
	result.City = cleanLocation(value.City, 128)
	return result, nil
}

func cleanLocation(value string, limit int) string {
	value = strings.TrimSpace(value)
	if !utf8.ValidString(value) || len(value) > limit || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return ""
	}
	return strings.Map(func(r rune) rune { return r }, value)
}

func probeCloudflareDomain(ctx context.Context, client *http.Client, endpoints ...string) AIExitProbe {
	var lastErr string
	for _, endpoint := range endpoints {
		started := time.Now()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			lastErr = "invalid_request"
			continue
		}
		req.Header.Set("User-Agent", claudeUserAgent(DefaultClaudeVersion))
		req.Header.Set("Accept", "text/plain")
		resp, err := client.Do(req)
		latency := min(30000, max(0, time.Since(started).Milliseconds()))
		if err != nil {
			lastErr = "connection_failed"
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
		_ = resp.Body.Close()
		if readErr != nil || resp.StatusCode != http.StatusOK {
			lastErr = "lookup_unavailable"
			continue
		}
		trace := ParseCloudflareTrace(string(raw))
		if !trace.OK || (trace.IP != "" && net.ParseIP(trace.IP) == nil) {
			lastErr = "invalid_response"
			continue
		}
		return AIExitProbe{
			Reachable: true,
			ExitIP:    trace.IP,
			Country:   trace.Loc,
			Colo:      trace.Colo,
			Warp:      trace.Warp,
			LatencyMS: latency,
		}
	}
	return AIExitProbe{ErrorCode: lastErr}
}

// CheckProxyWithAI probes the proxy concurrently against:
//  1. General exit lookup (ipinfo.io/json)
//  2. Claude edge domain (api.anthropic.com/cdn-cgi/trace, fallback claude.ai/cdn-cgi/trace)
//  3. ChatGPT/OpenAI edge domain (chatgpt.com/cdn-cgi/trace, fallback api.openai.com/cdn-cgi/trace)
//
// All three probes strictly traverse the proxy and never fall back to host direct routing.
func CheckProxyWithAI(parent context.Context, address string) (ProxyCheck, AIExitProbe, AIExitProbe, error) {
	ctx, cancel := context.WithTimeout(parent, 12*time.Second)
	defer cancel()
	select {
	case proxyProbeSlots <- struct{}{}:
		defer func() { <-proxyProbeSlots }()
	case <-ctx.Done():
		return ProxyCheck{}, AIExitProbe{}, AIExitProbe{}, ctx.Err()
	}
	u, err := url.Parse(address)
	if err != nil || u == nil || u.Host == "" {
		return ProxyCheck{}, AIExitProbe{}, AIExitProbe{}, ErrInput
	}
	transport, err := buildProxyProbeTransport(u)
	if err != nil {
		return ProxyCheck{}, AIExitProbe{}, AIExitProbe{}, ErrInput
	}
	defer transport.CloseIdleConnections()
	aiClient := &http.Client{
		Transport:     transport,
		Timeout:       9 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}

	var general ProxyCheck
	var generalErr error
	var claudeExit, openaiExit AIExitProbe
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		general, generalErr = checkProxyWithTransport(ctx, parent, transport, proxyLocationURL)
	}()
	go func() {
		defer wg.Done()
		claudeExit = probeCloudflareDomain(ctx, aiClient, claudeTracePrimary, claudeTraceFallback)
	}()
	go func() {
		defer wg.Done()
		openaiExit = probeCloudflareDomain(ctx, aiClient, openaiTracePrimary, openaiTraceFallback)
	}()
	wg.Wait()
	if generalErr != nil {
		return ProxyCheck{}, claudeExit, openaiExit, generalErr
	}
	// If ipinfo.io was rate-limited or unreachable while Claude/OpenAI edge succeeded through the
	// proxy, promote the verified AI exit IP & country so the proxy card still reflects reachability.
	if !general.Reachable {
		if claudeExit.Reachable {
			general.Reachable = true
			general.ExitIP = claudeExit.ExitIP
			general.Country = claudeExit.Country
			general.LatencyMS = claudeExit.LatencyMS
			general.ErrorCode = ""
		} else if openaiExit.Reachable {
			general.Reachable = true
			general.ExitIP = openaiExit.ExitIP
			general.Country = openaiExit.Country
			general.LatencyMS = openaiExit.LatencyMS
			general.ErrorCode = ""
		}
	}
	return general, claudeExit, openaiExit, nil
}
