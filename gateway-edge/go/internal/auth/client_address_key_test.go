package auth

import (
	"net/http/httptest"
	"testing"
)

func TestClientAddressKeyGroupsIPv6ByFiftySixBitPrefix(t *testing.T) {
	cases := []struct {
		remote, forwarded string
		hops              int
		want              string
	}{
		{"10.0.0.1:40000", "", 0, "10.0.0.1"},
		{"[2001:db8:1:2ab:1:2:3:4]:40000", "", 0, "2001:db8:1:200::/56"},
		{"[::ffff:10.0.0.1]:40000", "", 0, "10.0.0.1"},
		{"10.0.0.1:40000", "2001:db8:1:2ab::9, 10.0.0.2", 2, "2001:db8:1:200::/56"},
		{"10.0.0.1:40000", "2001:db8:1:2ab::9, 10.0.0.2", 0, "10.0.0.1"},
	}
	for _, tc := range cases {
		r := httptest.NewRequest("GET", "/", nil)
		r.RemoteAddr = tc.remote
		if tc.forwarded != "" {
			r.Header.Set("X-Forwarded-For", tc.forwarded)
		}
		if got := ClientAddressKey(r, tc.hops); got != tc.want {
			t.Errorf("ClientAddressKey(%s, %q, %d) = %q, want %q", tc.remote, tc.forwarded, tc.hops, got, tc.want)
		}
	}
}
