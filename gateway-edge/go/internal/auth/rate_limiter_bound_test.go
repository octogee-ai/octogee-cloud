package auth

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"
)

func TestRateLimiterKeyTableStaysBounded(t *testing.T) {
	now := time.Unix(1700000000, 0)
	rl := NewRateLimiter(2, time.Minute)
	rl.maxKeys = 100
	rl.now = func() time.Time { return now }

	if !rl.Allow("tracked") || !rl.Allow("tracked") || rl.Allow("tracked") {
		t.Fatal("tracked key not limited")
	}
	sweep := rl.nextSweepAtMs
	for i := 0; i < 10*rl.maxKeys; i++ {
		if !rl.Allow("10.0." + strconv.Itoa(i)) {
			t.Fatalf("untracked key %d refused at capacity", i)
		}
	}
	if len(rl.windows) > rl.maxKeys {
		t.Fatalf("key table grew to %d past its bound %d", len(rl.windows), rl.maxKeys)
	}
	if rl.nextSweepAtMs != sweep {
		t.Fatal("swept the table more than once per window")
	}
	if rl.Allow("tracked") || !rl.Exhausted("tracked") {
		t.Fatal("a tracked key escaped its limit at capacity")
	}
	if rl.Exhausted("10.0.999") {
		t.Fatal("an untracked key reported exhausted")
	}

	now = now.Add(time.Minute)
	if !rl.Allow("fresh") || len(rl.windows) != 1 {
		t.Fatalf("expired windows were not swept: %d keys", len(rl.windows))
	}
}

func TestClientIPPicksTheTrustedHop(t *testing.T) {
	for _, tc := range []struct {
		xff  string
		hops int
		want string
	}{
		{"203.0.113.9, 10.0.0.1", 1, "10.0.0.1"},
		{"203.0.113.9, 10.0.0.1", 2, "203.0.113.9"},
		{"203.0.113.9, 10.0.0.1", 5, "203.0.113.9"},
		{"203.0.113.9", 1, "203.0.113.9"},
		{"203.0.113.9, , 10.0.0.1", 2, "10.0.0.2"},
	} {
		r := forwardedRequest(tc.xff)
		if got := ClientIP(r, tc.hops); got != tc.want {
			t.Fatalf("ClientIP(%q, %d) = %q, want %q", tc.xff, tc.hops, got, tc.want)
		}
	}
}

func forwardedRequest(xff string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.RemoteAddr = "10.0.0.2:4000"
	r.Header.Set("X-Forwarded-For", xff)
	return r
}
