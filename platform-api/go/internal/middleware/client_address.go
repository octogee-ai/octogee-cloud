package middleware

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

const trustedProxyHops = 2

func clientAddress(r *http.Request) string {
	addr, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		addr = r.RemoteAddr
	}
	var forwarded []string
	for _, header := range r.Header.Values("X-Forwarded-For") {
		for _, hop := range strings.Split(header, ",") {
			forwarded = append(forwarded, strings.TrimSpace(hop))
		}
	}
	for hop := 0; hop < trustedProxyHops && len(forwarded) > 0; hop++ {
		addr, forwarded = forwarded[len(forwarded)-1], forwarded[:len(forwarded)-1]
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
