package middleware

import (
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
)

const trustedProxyHops = 2

// Default trusted proxy CIDRs cover loopback, RFC1918 in-cluster/LB hops, and GFE.
// Deployments where octogee-computer builder VMs share RFC1918 space should set
// TRUSTED_PROXY_CIDRS to restrict X-Forwarded-For trust to GKE/GFE proxy subnets.
var defaultTrustedProxyPrefixes = []netip.Prefix{
	netip.MustParsePrefix("127.0.0.0/8"),
	netip.MustParsePrefix("::1/128"),
	netip.MustParsePrefix("10.0.0.0/8"),
	netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"),
	netip.MustParsePrefix("35.191.0.0/16"),
	netip.MustParsePrefix("130.211.0.0/22"),
}

var (
	trustedProxyMu       sync.RWMutex
	trustedProxyEnvRaw   string
	trustedProxyOverride []netip.Prefix

	untrustedProxyMu       sync.RWMutex
	untrustedProxyEnvRaw   string
	untrustedProxyOverride []netip.Prefix
)

func parseProxyPrefixes(raw string) []netip.Prefix {
	var parsed []netip.Prefix
	for _, entry := range strings.Split(raw, ",") {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		if p, err := netip.ParsePrefix(trimmed); err == nil {
			if p.Addr().Is4In6() && p.Bits() >= 96 {
				p = netip.PrefixFrom(p.Addr().Unmap(), p.Bits()-96)
			}
			parsed = append(parsed, p.Masked())
		} else if ip, err := netip.ParseAddr(trimmed); err == nil {
			ip = ip.WithZone("").Unmap()
			parsed = append(parsed, netip.PrefixFrom(ip, ip.BitLen()))
		}
	}
	if parsed == nil {
		parsed = []netip.Prefix{}
	}
	return parsed
}

func trustedProxyPrefixes() []netip.Prefix {
	raw := strings.TrimSpace(os.Getenv("TRUSTED_PROXY_CIDRS"))
	if raw == "" {
		return defaultTrustedProxyPrefixes
	}
	trustedProxyMu.RLock()
	if raw == trustedProxyEnvRaw && trustedProxyOverride != nil {
		out := trustedProxyOverride
		trustedProxyMu.RUnlock()
		return out
	}
	trustedProxyMu.RUnlock()

	parsed := parseProxyPrefixes(raw)

	trustedProxyMu.Lock()
	trustedProxyEnvRaw = raw
	trustedProxyOverride = parsed
	trustedProxyMu.Unlock()
	return parsed
}

func untrustedProxyPrefixes() []netip.Prefix {
	untrustedRaw := strings.TrimSpace(os.Getenv("UNTRUSTED_PROXY_CIDRS"))
	vmRaw := strings.TrimSpace(os.Getenv("OCTOGEE_COMPUTER_VM_CIDR"))
	if untrustedRaw == "" && vmRaw == "" {
		return nil
	}
	combinedKey := untrustedRaw + "\n" + vmRaw
	untrustedProxyMu.RLock()
	if combinedKey == untrustedProxyEnvRaw && untrustedProxyOverride != nil {
		out := untrustedProxyOverride
		untrustedProxyMu.RUnlock()
		return out
	}
	untrustedProxyMu.RUnlock()

	combinedCSV := untrustedRaw
	if vmRaw != "" {
		if combinedCSV != "" {
			combinedCSV += "," + vmRaw
		} else {
			combinedCSV = vmRaw
		}
	}
	parsed := parseProxyPrefixes(combinedCSV)

	untrustedProxyMu.Lock()
	untrustedProxyEnvRaw = combinedKey
	untrustedProxyOverride = parsed
	untrustedProxyMu.Unlock()
	return parsed
}

func isUntrustedProxyAddr(ip netip.Addr) bool {
	ip = ip.WithZone("").Unmap()
	for _, prefix := range untrustedProxyPrefixes() {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

func remoteAddrTrustedProxy(remote string) bool {
	trimmed := strings.TrimSpace(remote)
	if trimmed == "" {
		return true
	}
	host, _, err := net.SplitHostPort(trimmed)
	if err != nil {
		host = trimmed
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	ip = ip.WithZone("").Unmap()
	if isUntrustedProxyAddr(ip) {
		return false
	}
	for _, prefix := range trustedProxyPrefixes() {
		if prefix.Contains(ip) {
			return true
		}
	}
	return false
}

func clientAddress(r *http.Request) string {
	addr, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		addr = r.RemoteAddr
	}
	if !remoteAddrTrustedProxy(r.RemoteAddr) {
		return addr
	}
	var forwarded []string
	for _, header := range r.Header.Values("X-Forwarded-For") {
		for _, hop := range strings.Split(header, ",") {
			if trimmed := strings.TrimSpace(hop); trimmed != "" {
				forwarded = append(forwarded, trimmed)
			}
		}
	}
	for hop := 0; hop < trustedProxyHops && len(forwarded) > 0; hop++ {
		addr, forwarded = forwarded[len(forwarded)-1], forwarded[:len(forwarded)-1]
		if ip, err := netip.ParseAddr(addr); err == nil && isUntrustedProxyAddr(ip) {
			break
		}
	}
	return addr
}

func ClientAddressKey(r *http.Request) string {
	addr := clientAddress(r)
	ip, err := netip.ParseAddr(addr)
	if err != nil {
		return addr
	}
	if ip.Is6() && !ip.Is4In6() {
		prefix, _ := ip.WithZone("").Prefix(56)
		return prefix.String()
	}
	return ip.Unmap().String()
}
