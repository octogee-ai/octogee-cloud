// Package netaddr classifies IP addresses for outbound destination checks.
package netaddr

import "net/netip"

var (
	sixToFour     = netip.MustParsePrefix("2002::/16")
	localUseNAT64 = netip.MustParsePrefix("64:ff9b:1::/48")
	ipv4Suffix    = []netip.Prefix{
		netip.MustParsePrefix("::/96"),           // IPv4-compatible
		netip.MustParsePrefix("::ffff:0:0:0/96"), // IPv4-translated
		netip.MustParsePrefix("64:ff9b::/96"),    // NAT64
	}
)

// Destination returns the address that range checks apply to: the IPv4 address
// an IPv6 address carries, or the address itself. Local-use NAT64 addresses
// return the zero Addr, which is not global unicast.
func Destination(ip netip.Addr) netip.Addr {
	ip = ip.Unmap()
	if !ip.Is6() {
		return ip
	}
	plain, raw := ip.WithZone(""), ip.As16()
	if localUseNAT64.Contains(plain) {
		return netip.Addr{}
	}
	if sixToFour.Contains(plain) {
		return netip.AddrFrom4([4]byte(raw[2:6]))
	}
	for _, prefix := range ipv4Suffix {
		if prefix.Contains(plain) {
			return netip.AddrFrom4([4]byte(raw[12:]))
		}
	}
	return ip
}
