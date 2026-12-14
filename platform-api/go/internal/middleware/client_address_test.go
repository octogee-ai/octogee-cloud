package middleware

import (
	"net/http/httptest"
	"testing"
)

func TestClientAddressKeyTrustsTwoProxyHops(t *testing.T) {
	for _, tc := range []struct {
		name, remote string
		forwarded    []string
		want         string
	}{
		{"direct caller", "192.0.2.10:4123", nil, "192.0.2.10"},
		{"one forwarded hop", "10.0.0.9:4123", []string{"203.0.113.7"}, "203.0.113.7"},
		{"load balancer hop", "10.0.0.9:4123", []string{"203.0.113.7, 198.51.100.1"}, "203.0.113.7"},
		{"spoofed leading hops", "10.0.0.9:4123", []string{"192.0.2.99, 203.0.113.7, 198.51.100.1"}, "203.0.113.7"},
		{"repeated headers", "10.0.0.9:4123", []string{"192.0.2.99, 203.0.113.7", "198.51.100.1"}, "203.0.113.7"},
		{"source port ignored", "10.0.0.9:6000", []string{"203.0.113.7, 198.51.100.1"}, "203.0.113.7"},
		{"IPv6 subnet", "10.0.0.9:4123", []string{"2001:db8:1234:56ff:1::1, 198.51.100.1"}, "2001:db8:1234:5600::/56"},
		{"IPv4-mapped IPv6", "[::ffff:192.0.2.10]:4123", nil, "192.0.2.10"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/", nil)
			r.RemoteAddr = tc.remote
			for _, v := range tc.forwarded {
				r.Header.Add("X-Forwarded-For", v)
			}
			if got := ClientAddressKey(r); got != tc.want {
				t.Errorf("ClientAddressKey = %q, want %q", got, tc.want)
			}
		})
	}
}
