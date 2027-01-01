package middleware

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestClientAddressKey(t *testing.T) {
	const client, balancers, computers = "203.0.113.7", "35.191.0.0/16, 130.211.0.0/22", "10.128.0.0/20"
	for _, tc := range []struct {
		name, remote string
		forwarded    []string
		env          map[string]string
		want         string
	}{
		{"direct caller", "192.0.2.10:4123", nil, nil, "192.0.2.10"},
		{"direct caller over mapped IPv6", "[::ffff:192.0.2.10]:4123", nil, nil, "192.0.2.10"},
		{"one forwarded hop", "10.0.0.9:4123", []string{client}, nil, client},
		{"load balancer hop", "10.0.0.9:4123", []string{"203.0.113.7, 198.51.100.1"}, nil, client},
		{"another source port", "10.0.0.9:6000", []string{"203.0.113.7, 198.51.100.1"}, nil, client},
		{"spoofed leading hops", "10.0.0.9:4123", []string{"192.0.2.99, 203.0.113.7, 198.51.100.1"}, nil, client},
		{"repeated headers", "10.0.0.9:4123", []string{"192.0.2.99, 203.0.113.7", "198.51.100.1"}, nil, client},
		{"IPv6 client is keyed by its subnet", "10.0.0.9:4123", []string{"2001:db8:1234:56ff:1::1, 198.51.100.1"}, nil, "2001:db8:1234:5600::/56"},

		{"public IPv4 caller forging the header", "198.51.100.77:4123", []string{client}, nil, "198.51.100.77"},
		{"public IPv6 caller forging the header", "[2001:db8:abcd:1234::9]:4123", []string{client}, nil, "2001:db8:abcd:1200::/56"},
		{"no remote address", "", []string{client}, nil, client},
		{"loopback IPv4", "127.0.0.1:8080", []string{client}, nil, client},
		{"loopback IPv6", "[::1]:8080", []string{client}, nil, client},
		{"load balancer in 35.191.0.0/16", "35.191.12.34:443", []string{client}, nil, client},
		{"load balancer in 130.211.0.0/22", "130.211.2.9:443", []string{client}, nil, client},
		{"private 172.16.0.0/12", "172.20.1.5:8080", []string{client}, nil, client},
		{"private 192.168.0.0/16", "192.168.4.9:8080", []string{client}, nil, client},

		{"private address outside the configured proxies", "10.200.4.12:4123", []string{client}, map[string]string{"TRUSTED_PROXY_CIDRS": balancers}, "10.200.4.12"},
		{"configured proxy", "35.191.12.34:443", []string{client}, map[string]string{"TRUSTED_PROXY_CIDRS": balancers}, client},
		{"customer machine in a trusted private range", "10.128.0.5:41234", []string{client}, map[string]string{"UNTRUSTED_PROXY_CIDRS": computers}, "10.128.0.5"},
		{"customer machine over mapped IPv6", "[::ffff:10.128.15.254]:41234", []string{client}, map[string]string{"UNTRUSTED_PROXY_CIDRS": computers}, "10.128.15.254"},
		{"customer machine behind one proxy is not a second proxy", "10.4.1.9:8080", []string{"203.0.113.7, 10.128.0.9"}, map[string]string{"UNTRUSTED_PROXY_CIDRS": computers}, "10.128.0.9"},
		{"an untrusted range inside a configured one", "10.128.4.42:5000", []string{client}, map[string]string{"TRUSTED_PROXY_CIDRS": "10.0.0.0/8, 35.191.0.0/16", "UNTRUSTED_PROXY_CIDRS": computers}, "10.128.4.42"},
		{"customer machine named by the computer range", "10.128.2.19:5000", []string{client}, map[string]string{"OCTOGEE_COMPUTER_VM_CIDR": computers}, "10.128.2.19"},
		{"cluster proxy and load balancer beside an untrusted range", "10.4.1.9:8080", []string{"192.0.2.99, 203.0.113.7, 198.51.100.1"}, map[string]string{"UNTRUSTED_PROXY_CIDRS": computers}, client},
		{"load balancer beside an untrusted range", "35.191.12.34:443", []string{client}, map[string]string{"UNTRUSTED_PROXY_CIDRS": computers}, client},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, name := range []string{"TRUSTED_PROXY_CIDRS", "UNTRUSTED_PROXY_CIDRS", "OCTOGEE_COMPUTER_VM_CIDR"} {
				t.Setenv(name, tc.env[name])
			}
			r := httptest.NewRequest(http.MethodPost, "/", nil)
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

// A customer machine that rotates the header stays in one bucket.
func TestRateLimiterIPScopeIgnoresAnUntrustedProxyRange(t *testing.T) {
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
