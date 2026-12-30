package middleware

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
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

func TestClientAddressKeyRejectsUntrustedPublicXFFAndHonorsTrustedProxyOverride(t *testing.T) {
	for _, tc := range []struct {
		name, remote, xff, env, want string
	}{
		{"untrusted public IPv4 spoofing XFF", "198.51.100.77:4123", "203.0.113.7", "", "198.51.100.77"},
		{"untrusted public IPv6 spoofing XFF", "[2001:db8:abcd:1234::9]:4123", "203.0.113.7", "", "2001:db8:abcd:1200::/56"},
		{"empty RemoteAddr in-process test trusts XFF", "", "203.0.113.7", "", "203.0.113.7"},
		{"loopback IPv4 trusts XFF", "127.0.0.1:8080", "203.0.113.7", "", "203.0.113.7"},
		{"loopback IPv6 trusts XFF", "[::1]:8080", "203.0.113.7", "", "203.0.113.7"},
		{"GFE 35.191.0.0/16 trusts XFF", "35.191.12.34:443", "203.0.113.7", "", "203.0.113.7"},
		{"GFE 130.211.0.0/22 trusts XFF", "130.211.2.9:443", "203.0.113.7", "", "203.0.113.7"},
		{"RFC1918 172.16/12 trusts XFF by default", "172.20.1.5:8080", "203.0.113.7", "", "203.0.113.7"},
		{"RFC1918 192.168/16 trusts XFF by default", "192.168.4.9:8080", "203.0.113.7", "", "203.0.113.7"},
		{"TRUSTED_PROXY_CIDRS override excludes untrusted VM RFC1918 subnet", "10.200.4.12:4123", "203.0.113.7", "35.191.0.0/16, 130.211.0.0/22", "10.200.4.12"},
		{"TRUSTED_PROXY_CIDRS override trusts configured GFE subnet", "35.191.12.34:443", "203.0.113.7", "35.191.0.0/16, 130.211.0.0/22", "203.0.113.7"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TRUSTED_PROXY_CIDRS", tc.env)
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tc.remote
			if tc.xff != "" {
				r.Header.Set("X-Forwarded-For", tc.xff)
			}
			if got := ClientAddressKey(r); got != tc.want {
				t.Fatalf("ClientAddressKey = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRateLimiterIPScopeUsesClientAddressKeyAndEvictsAtMaxBuckets(t *testing.T) {
	now := time.Unix(1700000000, 0)
	rl := NewRateLimiter(1, time.Minute, nil, nil, func() time.Time { return now })
	h := rl.Middleware("ip", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))

	// Behind a trusted proxy (10.0.0.9), distinct client XFF IPs get separate buckets.
	for _, clientIP := range []string{"203.0.113.10", "203.0.113.11"} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "10.0.0.9:5000"
		req.Header.Set("X-Forwarded-For", clientIP)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("first request for %s behind proxy got %d, want 204", clientIP, rec.Code)
		}
	}

	// Direct untrusted caller rotating XFF cannot bypass IP rate limiting.
	for i, spoof := range []string{"1.1.1.1", "2.2.2.2"} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "198.51.100.88:5000"
		req.Header.Set("X-Forwarded-For", spoof)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		want := http.StatusNoContent
		if i == 1 {
			want = http.StatusTooManyRequests
		}
		if rec.Code != want {
			t.Fatalf("untrusted caller attempt %d got %d, want %d", i+1, rec.Code, want)
		}
	}

	// Hard bounded map size (65536) with O(1) oldest-entry eviction.
	bounded := NewRateLimiter(1, time.Minute, nil, nil, func() time.Time { return now })
	for i := range 65536 {
		allowed, _, _, _ := bounded.Allow(fmt.Sprintf("k-%d", i))
		if !allowed {
			t.Fatalf("initial insert %d unexpectedly denied", i)
		}
	}
	// Inserting the 65537th distinct key evicts k-0 while keeping k-65535.
	if allowed, _, _, _ := bounded.Allow("k-65536"); !allowed {
		t.Fatal("65537th distinct key unexpectedly denied")
	}
	if allowed, _, _, _ := bounded.Allow("k-65535"); allowed {
		t.Fatal("recent key k-65535 should still be rate-limited before eviction")
	}
	if allowed, _, _, _ := bounded.Allow("k-0"); !allowed {
		t.Fatal("oldest key k-0 should have been evicted once map exceeded 65536 buckets")
	}
}

func TestClientAddressKeyBlocksUntrustedVMCIDRSpoofingWhilePreservingGKEAndGFEProxies(t *testing.T) {
	for _, tc := range []struct {
		name         string
		remote       string
		forwarded    []string
		trustedEnv   string
		untrustedEnv string
		vmCIDREnv    string
		want         string
	}{
		{
			name:         "customer GCE VM direct peer cannot spoof XFF under default trusted 10/8",
			remote:       "10.128.0.5:41234",
			forwarded:    []string{"203.0.113.7"},
			untrustedEnv: "10.128.0.0/20",
			want:         "10.128.0.5",
		},
		{
			name:         "customer GCE VM IPv4-mapped IPv6 peer cannot spoof XFF",
			remote:       "[::ffff:10.128.15.254]:41234",
			forwarded:    []string{"203.0.113.7"},
			untrustedEnv: "10.128.0.0/20",
			want:         "10.128.15.254",
		},
		{
			name:         "customer GCE VM hop behind one in-cluster proxy is never trusted as a second proxy hop",
			remote:       "10.4.1.9:8080",
			forwarded:    []string{"203.0.113.7, 10.128.0.9"},
			untrustedEnv: "10.128.0.0/20",
			want:         "10.128.0.9",
		},
		{
			name:         "untrusted CIDR carve-out overrides explicit TRUSTED_PROXY_CIDRS 10/8",
			remote:       "10.128.4.42:5000",
			forwarded:    []string{"203.0.113.7"},
			trustedEnv:   "10.0.0.0/8, 35.191.0.0/16",
			untrustedEnv: "10.128.0.0/20",
			want:         "10.128.4.42",
		},
		{
			name:      "OCTOGEE_COMPUTER_VM_CIDR blocks VM XFF spoofing",
			remote:    "10.128.2.19:5000",
			forwarded: []string{"203.0.113.7"},
			vmCIDREnv: "10.128.0.0/20",
			want:      "10.128.2.19",
		},
		{
			name:         "GKE in-cluster proxy and GCLB hop still resolve real external client IP",
			remote:       "10.4.1.9:8080",
			forwarded:    []string{"192.0.2.99, 203.0.113.7, 198.51.100.1"},
			untrustedEnv: "10.128.0.0/20",
			want:         "203.0.113.7",
		},
		{
			name:         "GFE proxy hop still resolves real external client IP",
			remote:       "35.191.12.34:443",
			forwarded:    []string{"203.0.113.7"},
			untrustedEnv: "10.128.0.0/20",
			want:         "203.0.113.7",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TRUSTED_PROXY_CIDRS", tc.trustedEnv)
			t.Setenv("UNTRUSTED_PROXY_CIDRS", tc.untrustedEnv)
			t.Setenv("OCTOGEE_COMPUTER_VM_CIDR", tc.vmCIDREnv)
			r := httptest.NewRequest(http.MethodPost, "/", nil)
			r.RemoteAddr = tc.remote
			for _, v := range tc.forwarded {
				r.Header.Add("X-Forwarded-For", v)
			}
			if got := ClientAddressKey(r); got != tc.want {
				t.Fatalf("ClientAddressKey = %q, want %q", got, tc.want)
			}
		})
	}

	// Behavioral rate-limit check: customer VM in 10.128.0.0/20 rotating X-Forwarded-For cannot evade IP rate limiting.
	t.Setenv("TRUSTED_PROXY_CIDRS", "")
	t.Setenv("UNTRUSTED_PROXY_CIDRS", "10.128.0.0/20")
	now := time.Unix(1700000000, 0)
	rl := NewRateLimiter(1, time.Minute, nil, nil, func() time.Time { return now })
	h := rl.Middleware("ip", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	for i, spoof := range []string{"198.51.100.10", "198.51.100.11"} {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = "10.128.0.5:49152"
		req.Header.Set("X-Forwarded-For", spoof)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		want := http.StatusNoContent
		if i == 1 {
			want = http.StatusTooManyRequests
		}
		if rec.Code != want {
			t.Fatalf("VM caller attempt %d got %d, want %d", i+1, rec.Code, want)
		}
	}
}
