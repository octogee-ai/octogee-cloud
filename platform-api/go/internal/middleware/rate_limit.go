package middleware

import (
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const maxBuckets = 65536

type RateLimitWindow struct {
	key   string
	count int
	reset time.Time
	prev  *RateLimitWindow
	next  *RateLimitWindow
}

type RateLimiter struct {
	limit   int
	window  time.Duration
	now     func() time.Time
	message map[string]any
	logger  *servicelogger.Logger

	mu      sync.Mutex
	buckets map[string]*RateLimitWindow
	head    *RateLimitWindow
	tail    *RateLimitWindow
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
		buckets: make(map[string]*RateLimitWindow),
	}
}

func (rl *RateLimiter) unlink(b *RateLimitWindow) {
	if b.prev != nil {
		b.prev.next = b.next
	} else {
		rl.head = b.next
	}
	if b.next != nil {
		b.next.prev = b.prev
	} else {
		rl.tail = b.prev
	}
	b.prev = nil
	b.next = nil
}

func (rl *RateLimiter) pushBack(b *RateLimitWindow) {
	b.prev = rl.tail
	b.next = nil
	if rl.tail != nil {
		rl.tail.next = b
	} else {
		rl.head = b
	}
	rl.tail = b
}

func (rl *RateLimiter) Allow(key string) (allowed bool, remaining int, retryAfterSec int, hitLimitNow bool) {
	if rl == nil || rl.limit <= 0 {
		return true, 0, 0, false
	}
	t := rl.now()
	rl.mu.Lock()
	defer rl.mu.Unlock()

	b, ok := rl.buckets[key]
	if ok {
		if !t.Before(b.reset) {
			b.count = 0
			b.reset = t.Add(rl.window)
		}
		b.count++
		if b != rl.tail {
			rl.unlink(b)
			rl.pushBack(b)
		}
	} else {
		if len(rl.buckets) >= maxBuckets && rl.head != nil {
			oldest := rl.head
			rl.unlink(oldest)
			delete(rl.buckets, oldest.key)
		}
		b = &RateLimitWindow{key: key, count: 1, reset: t.Add(rl.window)}
		rl.buckets[key] = b
		rl.pushBack(b)
	}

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
		host := ClientAddressKey(r)
		if host == "" {
			host = "unknown"
		}
		return "ip:" + host, false
	default:
		return "global:" + scope, false
	}
}
