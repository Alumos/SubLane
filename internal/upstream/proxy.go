package upstream

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/murongg/SubLane/internal/accounts"
	"golang.org/x/net/proxy"
)

type proxyContextKey struct{}

// WithProxyURL selects an already validated, workspace-owned proxy for an OAuth exchange.
func WithProxyURL(ctx context.Context, address string) context.Context {
	if address == "" {
		return ctx
	}
	return context.WithValue(ctx, proxyContextKey{}, address)
}

type tlsFingerprintKey struct{}
type accountRouteKey struct{}

// WithTLSFingerprint opts an outbound HTTPS request into Claude Code's uTLS handshake.
// Synthetic test transports and plain HTTP requests automatically ignore this flag.
func WithTLSFingerprint(ctx context.Context) context.Context {
	return context.WithValue(ctx, tlsFingerprintKey{}, true)
}

// WithAccountRouteKey scopes a TLS-fingerprinted HTTP/1.1 connection pool and TLS 1.3 session
// ticket cache to one upstream account so distinct accounts sharing a proxy never correlate.
func WithAccountRouteKey(ctx context.Context, accountKey string) context.Context {
	if accountKey == "" {
		return ctx
	}
	return context.WithValue(ctx, accountRouteKey{}, accountKey)
}

func hasTLSFingerprint(ctx context.Context) bool {
	fingerprint, _ := ctx.Value(tlsFingerprintKey{}).(bool)
	return fingerprint
}

// usesTLSFingerprint reports whether the account opted in to Claude Code's TLS handshake.
func usesTLSFingerprint(credential accounts.Credential) bool {
	return credential.Kind() == "claude" && credential.Identity.TLS
}

func credentialContext(ctx context.Context, credential accounts.Credential) context.Context {
	if usesTLSFingerprint(credential) {
		ctx = context.WithValue(ctx, tlsFingerprintKey{}, true)
		if credential.AccountID != "" {
			ctx = WithAccountRouteKey(ctx, credential.AccountID)
		}
	}
	return WithProxyURL(ctx, credential.ProxyURL)
}

// Some SDK paths create a fresh request context. The per-call transport keeps
// the account's selected exit and TLS identity even when the SDK does not preserve context values.
type boundTransport struct {
	base        http.RoundTripper
	address     string
	fingerprint bool
	accountKey  string
}

func (t *boundTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if t.address == "" && !t.fingerprint {
		return t.base.RoundTrip(request)
	}
	ctx := WithProxyURL(request.Context(), t.address)
	if t.fingerprint {
		ctx = context.WithValue(ctx, tlsFingerprintKey{}, true)
		if t.accountKey != "" {
			ctx = WithAccountRouteKey(ctx, t.accountKey)
		}
	}
	return t.base.RoundTrip(request.Clone(ctx))
}

// proxyTransport keeps a separate connection pool per proxy (and per Claude TLS-fingerprinted
// account) with LRU eviction. A request takes one snapshot of the binding; an in-flight stream is
// never moved or replayed.
const maxCachedProxyRoutes = 64

type proxyRouteEntry struct {
	key       string
	transport *http.Transport
	lastUsed  atomic.Int64
}

type proxyTransport struct {
	base   http.RoundTripper
	mu     sync.RWMutex
	routes map[string]*proxyRouteEntry
	clock  atomic.Int64
}

func (t *proxyTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	address, _ := request.Context().Value(proxyContextKey{}).(string)
	fingerprint, _ := request.Context().Value(tlsFingerprintKey{}).(bool)
	accountKey, _ := request.Context().Value(accountRouteKey{}).(string)
	base, real := t.base.(*http.Transport)
	// Only HTTPS through a real transport can carry a custom handshake; synthetic test transports
	// and plain HTTP keep the ordinary route.
	fingerprint = fingerprint && real && request.URL.Scheme == "https"
	if address == "" && !fingerprint {
		return t.base.RoundTrip(request)
	}
	key := address
	if fingerprint {
		if accountKey != "" {
			key = "tls|" + accountKey + "|" + address
		} else {
			key = "tls|" + address
		}
	}
	// Fast path: check cached route before paying url.Parse overhead on every request.
	t.mu.RLock()
	entry := t.routes[key]
	t.mu.RUnlock()
	if entry != nil {
		entry.lastUsed.Store(t.clock.Add(1))
		return entry.transport.RoundTrip(request)
	}
	var u *url.URL
	if address != "" {
		var err error
		u, err = url.Parse(address)
		if err != nil || u == nil || u.Host == "" {
			return nil, ErrUpstream
		}
	}

	t.mu.Lock()
	if t.routes == nil {
		t.routes = make(map[string]*proxyRouteEntry)
	}
	entry = t.routes[key]
	if entry == nil {
		// Evict the least-recently-used idle pool without disturbing active requests.
		if len(t.routes) >= maxCachedProxyRoutes {
			var oldestKey string
			var oldestTick int64
			first := true
			for k, e := range t.routes {
				lu := e.lastUsed.Load()
				if first || lu < oldestTick {
					oldestKey = k
					oldestTick = lu
					first = false
				}
			}
			if oldestKey != "" {
				t.routes[oldestKey].transport.CloseIdleConnections()
				delete(t.routes, oldestKey)
			}
		}
		if !real {
			base = http.DefaultTransport.(*http.Transport)
		}
		var transport *http.Transport
		if fingerprint {
			transport = fingerprintTransport(base, u)
		} else {
			transport = cloneTransportWithProxy(base, u)
		}
		entry = &proxyRouteEntry{key: key, transport: transport}
		entry.lastUsed.Store(t.clock.Add(1))
		t.routes[key] = entry
	} else {
		entry.lastUsed.Store(t.clock.Add(1))
	}
	t.mu.Unlock()
	return entry.transport.RoundTrip(request)
}

func cloneTransportWithProxy(base *http.Transport, u *url.URL) *http.Transport {
	transport := base.Clone()
	if u == nil {
		return transport
	}
	if u.Scheme == "socks5" || u.Scheme == "socks5h" {
		var auth *proxy.Auth
		if u.User != nil {
			pw, _ := u.User.Password()
			auth = &proxy.Auth{User: u.User.Username(), Password: pw}
		}
		dialer := &net.Dialer{Timeout: 12 * time.Second, KeepAlive: 30 * time.Second}
		if socks, err := proxy.SOCKS5("tcp", u.Host, auth, dialer); err == nil {
			if cd, ok := socks.(proxy.ContextDialer); ok {
				transport.Proxy = nil
				transport.DialContext = cd.DialContext
				return transport
			}
		}
	}
	transport.Proxy = http.ProxyURL(u)
	return transport
}

func (t *proxyTransport) CloseIdleConnections() {
	if base, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		base.CloseIdleConnections()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, entry := range t.routes {
		entry.transport.CloseIdleConnections()
	}
}
