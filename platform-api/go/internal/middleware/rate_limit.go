package middleware

import (
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type RateLimitWindow struct {
	count int
	reset time.Time
}

type RateLimiter struct {
	limit   int
	window  time.Duration
	now     func() time.Time
	message map[string]any
	logger  *servicelogger.Logger

	mu      sync.Mutex
	buckets map[string]RateLimitWindow
}

func NewRateLimiter(limit int, window time.Duration, message map[string]any, logger *servicelogger.Logger, now ...func() time.Time) *RateLimiter {
	if window <= 0 {
		window = time.Minute
	}
	clock := time.Now
	if len(now) > 0 && now[0] != nil {
		clock = now[0]
	}
	if message == nil {
		message = map[string]any{"error": "rate_limited"}
	}
	return &RateLimiter{
		limit:   limit,
		window:  window,
		now:     clock,
		message: message,
		logger:  logger,
		buckets: make(map[string]RateLimitWindow),
	}
}

func (rl *RateLimiter) Allow(key string) (allowed bool, remaining int, retryAfterSec int, hitLimitNow bool) {
	if rl == nil || rl.limit <= 0 {
		return true, 0, 0, false
	}
	t := rl.now()
	rl.mu.Lock()
	defer rl.mu.Unlock()

	if len(rl.buckets) > 10000 {
		for k, v := range rl.buckets {
			if !t.Before(v.reset) {
				delete(rl.buckets, k)
			}
		}
	}

	b, ok := rl.buckets[key]
	if !ok || !t.Before(b.reset) {
		b = RateLimitWindow{count: 0, reset: t.Add(rl.window)}
	}
	b.count++
	rl.buckets[key] = b

	if b.count > rl.limit {
		retrySec := int(b.reset.Sub(t).Seconds())
		if retrySec < 1 {
			retrySec = 1
		}
		return false, 0, retrySec, b.count == rl.limit+1
	}
	return true, rl.limit - b.count, int(b.reset.Sub(t).Seconds()), false
}

func (rl *RateLimiter) release(key string) {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	if b, ok := rl.buckets[key]; ok && b.count > 0 && rl.now().Before(b.reset) {
		b.count--
		rl.buckets[key] = b
	}
}

func (rl *RateLimiter) Middleware(scope string, next http.Handler) http.Handler {
	if rl == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key, skip := rl.keyForRequest(r, scope)
		if skip {
			next.ServeHTTP(w, r)
			return
		}
		allowed, remaining, retryAfter, firstOver := rl.Allow(key)
		w.Header().Set("RateLimit-Limit", strconv.Itoa(rl.limit))
		w.Header().Set("RateLimit-Remaining", strconv.Itoa(remaining))
		if !allowed {
			w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
			if firstOver && rl.logger != nil {
				rl.logger.WarnContext(r.Context(), "[broker-request-limit] refused caller over limit", servicelogger.Fields{
					"scope": scope,
					"limit": rl.limit,
					"path":  r.URL.Path,
				})
			}
			server.WriteJSON(w, http.StatusTooManyRequests, rl.message)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (rl *RateLimiter) keyForRequest(r *http.Request, scope string) (string, bool) {
	switch scope {
	case "gateway":
		bound, ok := BoundTenantFromContext(r.Context())
		if !ok {
			return "", true
		}
		if bound.Kind == "gateway" {
			return "gateway:" + bound.GatewayID, false
		}
		return "platform:" + bound.Actor, false
	case "user":
		user, ok := AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			return "", true
		}
		if bound, hasTenant := BoundTenantFromContext(r.Context()); hasTenant {
			if bound.Kind == "gateway" {
				return "gateway:" + bound.GatewayID + ":user:" + user.UID, false
			}
			return "platform:" + bound.Actor + ":user:" + user.UID, false
		}
		return "user:" + user.UID, false
	case "user-gateway":
		user, ok := AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			return "", true
		}
		return "user:" + user.UID + ":gateway:" + r.PathValue("gatewayId"), false
	case "ip":
		host, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil || host == "" {
			host = r.RemoteAddr
		}
		if host == "" {
			host = "unknown"
		}
		return "ip:" + host, false
	default:
		return "global:" + scope, false
	}
}
