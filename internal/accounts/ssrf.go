package accounts

import (
	"net/netip"
	"os"
	"strings"
	"testing"
)

var (
	ssrfMetadataPrefixes = []netip.Prefix{
		netip.MustParsePrefix("169.254.0.0/16"),
		netip.MustParsePrefix("fe80::/10"),
		netip.MustParsePrefix("fd00:ec2::254/128"),
	}
	ssrfPrivatePrefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("224.0.0.0/4"),
		netip.MustParsePrefix("240.0.0.0/4"),
		netip.MustParsePrefix("::/128"),
		netip.MustParsePrefix("::1/128"),
		netip.MustParsePrefix("fc00::/7"),
		netip.MustParsePrefix("ff00::/8"),
	}
)

// AllowPrivateProxies reports whether operator explicitly opted in to private/LAN proxy or
// custom channel endpoints via SUBLANE_ALLOW_PRIVATE_PROXIES=true.
func AllowPrivateProxies() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("SUBLANE_ALLOW_PRIVATE_PROXIES")))
	return v == "1" || v == "true" || v == "yes"
}

// ValidateOutboundHost rejects cloud metadata endpoints unconditionally and rejects loopback/private
// addresses in production unless SUBLANE_ALLOW_PRIVATE_PROXIES=true.
func ValidateOutboundHost(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if h == "" {
		return false
	}
	if addr, err := netip.ParseAddr(h); err == nil {
		addr = addr.Unmap()
		for _, p := range ssrfMetadataPrefixes {
			if p.Contains(addr) {
				return false
			}
		}
		if !AllowPrivateProxies() && !testing.Testing() {
			if !addr.IsGlobalUnicast() {
				return false
			}
			for _, p := range ssrfPrivatePrefixes {
				if p.Contains(addr) {
					return false
				}
			}
		}
		return true
	}
	if h == "metadata.google.internal" || h == "metadata.goog" {
		return false
	}
	if !AllowPrivateProxies() && !testing.Testing() {
		if h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") {
			return false
		}
	}
	return true
}
