package upstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestProxyProbeReportsExitLocationAndFailure(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host != "geo.example.test" {
			t.Errorf("wrong probe target: %s", r.URL.Host)
		}
		fmt.Fprint(w, `{"ip":"203.0.113.8","city":"Test city","region":"Test region","country":"US"}`)
	}))
	defer proxy.Close()
	result, err := checkProxy(context.Background(), proxy.URL, "http://geo.example.test/json")
	if err != nil || !result.Reachable || result.ExitIP != "203.0.113.8" || result.City != "Test city" || result.Country != "US" {
		t.Fatalf("probe: %+v %v", result, err)
	}
	failure, err := checkProxy(context.Background(), "http://127.0.0.1:1", "http://geo.example.test/json")
	if err != nil || failure.Reachable || failure.ErrorCode == "" {
		t.Fatalf("failure: %+v %v", failure, err)
	}
}

func TestProxyProbeSeparatesRateLimitAndRejectsInvalidCountry(t *testing.T) {
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTooManyRequests) }))
	defer limited.Close()
	result, err := checkProxy(context.Background(), limited.URL, "http://geo.example.test/json")
	if err != nil || result.Reachable || result.ErrorCode != "lookup_rate_limited" {
		t.Fatalf("rate limit: %+v %v", result, err)
	}
	invalid := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{"ip":"203.0.113.8","country":"??"}`) }))
	defer invalid.Close()
	result, err = checkProxy(context.Background(), invalid.URL, "http://geo.example.test/json")
	if err != nil || !result.Reachable || result.Country != "" {
		t.Fatalf("invalid location: %+v %v", result, err)
	}
}

type stubProbeRoundTripper func(*http.Request) (*http.Response, error)

func (f stubProbeRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestProbeCloudflareDomainPrimaryFallbackAndErrors(t *testing.T) {
	var seen []string
	client := &http.Client{
		Transport: stubProbeRoundTripper(func(r *http.Request) (*http.Response, error) {
			seen = append(seen, r.URL.String())
			if strings.Contains(r.URL.Host, "api.anthropic.com") {
				return nil, errors.New("dial timeout")
			}
			body := "fl=123f\nh=claude.ai\nip=198.51.100.77\nloc=US\ncolo=SJC\nwarp=off\n"
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		}),
	}
	got := probeCloudflareDomain(context.Background(), client, claudeTracePrimary, claudeTraceFallback)
	if !got.Reachable || got.ExitIP != "198.51.100.77" || got.Country != "US" || got.Colo != "SJC" || got.Warp != "off" {
		t.Fatalf("fallback probe mismatch: %+v", got)
	}
	if len(seen) != 2 || seen[0] != claudeTracePrimary || seen[1] != claudeTraceFallback {
		t.Fatalf("unexpected probe sequence: %v", seen)
	}

	badClient := &http.Client{
		Transport: stubProbeRoundTripper(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader("ip=not-an-ip\nloc=US\n")),
				Header:     make(http.Header),
			}, nil
		}),
	}
	bad := probeCloudflareDomain(context.Background(), badClient, openaiTracePrimary)
	if bad.Reachable || bad.ErrorCode != "invalid_response" {
		t.Fatalf("expected invalid_response, got: %+v", bad)
	}
}

func TestBuildProxyProbeTransportSupportsSocks5h(t *testing.T) {
	u, err := url.Parse("socks5h://user:pass@127.0.0.1:1080")
	if err != nil {
		t.Fatal(err)
	}
	tr, err := buildProxyProbeTransport(u)
	if err != nil {
		t.Fatalf("buildProxyProbeTransport(socks5h) failed: %v", err)
	}
	if tr.Proxy != nil || tr.DialContext == nil {
		t.Fatalf("expected custom SOCKS5 DialContext without HTTP proxy func: Proxy=%v DialContext=%v", tr.Proxy != nil, tr.DialContext != nil)
	}
	cloned := cloneTransportWithProxy(http.DefaultTransport.(*http.Transport), u)
	if cloned.Proxy != nil || cloned.DialContext == nil {
		t.Fatalf("cloneTransportWithProxy(socks5h) must use custom SOCKS5 DialContext: Proxy=%v DialContext=%v", cloned.Proxy != nil, cloned.DialContext != nil)
	}
}
