package httpapi

import (
	"encoding/json"
	"math"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
)

const (
	rateWindow           = time.Minute
	waitRetryAfterHeader = "1"
)

type rateBucket struct {
	used    int
	resetAt time.Time
}

type CallerRequestLimiter struct {
	limit   int
	log     *logger.Logger
	now     func() time.Time
	mu      sync.Mutex
	buckets map[string]*rateBucket
}

func NewCallerRequestLimiter(requestsPerMinute int, log *logger.Logger, nowFn func() time.Time) *CallerRequestLimiter {
	if nowFn == nil {
		nowFn = time.Now
	}
	return &CallerRequestLimiter{
		limit:   requestsPerMinute,
		log:     log,
		now:     nowFn,
		buckets: make(map[string]*rateBucket),
	}
}

func (l *CallerRequestLimiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, ok := auth.CallerFromContext(r.Context())
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		now := l.now()
		l.mu.Lock()
		b, exists := l.buckets[caller.ServiceAccount]
		if !exists || !now.Before(b.resetAt) {
			b = &rateBucket{used: 0, resetAt: now.Add(rateWindow)}
			l.buckets[caller.ServiceAccount] = b
		}
		b.used++
		used := b.used
		resetAt := b.resetAt
		l.mu.Unlock()

		remaining := l.limit - used
		if remaining < 0 {
			remaining = 0
		}
		resetSeconds := int(math.Max(1, math.Ceil(resetAt.Sub(now).Seconds())))
		w.Header().Set("RateLimit-Policy", strconv.Itoa(l.limit)+";w=60")
		w.Header().Set("RateLimit", "limit="+strconv.Itoa(l.limit)+", remaining="+strconv.Itoa(remaining)+", reset="+strconv.Itoa(resetSeconds))

		if used > l.limit {
			if used == l.limit+1 && l.log != nil {
				l.log.Warn("caller exceeded its request limit", map[string]any{
					"serviceAccount": caller.ServiceAccount,
					"limit":          l.limit,
					"path":           r.URL.Path,
				})
			}
			w.Header().Set("Retry-After", strconv.Itoa(resetSeconds))
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_ = json.NewEncoder(w).Encode(types.ProvisioningErrorBody{
				Code:  "rate-limited",
				Error: "too many requests from this caller; retry later",
			})
			return
		}
		next.ServeHTTP(w, r)
	})
}

type CallerWaitLimiter struct {
	limit  int
	log    *logger.Logger
	mu     sync.Mutex
	active map[string]int
}

func NewCallerWaitLimiter(concurrentWaits int, log *logger.Logger) *CallerWaitLimiter {
	return &CallerWaitLimiter{
		limit:  concurrentWaits,
		log:    log,
		active: make(map[string]int),
	}
}

func (l *CallerWaitLimiter) Acquire(w http.ResponseWriter, r *http.Request) (func(), bool) {
	caller, ok := auth.CallerFromContext(r.Context())
	if !ok {
		return func() {}, true
	}
	l.mu.Lock()
	held := l.active[caller.ServiceAccount]
	if held >= l.limit {
		l.mu.Unlock()
		if l.log != nil {
			l.log.Warn("caller exceeded its concurrent waits", map[string]any{
				"serviceAccount": caller.ServiceAccount,
				"limit":          l.limit,
				"path":           r.URL.Path,
			})
		}
		w.Header().Set("Retry-After", waitRetryAfterHeader)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(types.ProvisioningErrorBody{
			Code:  "rate-limited",
			Error: "too many held requests from this caller; retry later",
		})
		return nil, false
	}
	l.active[caller.ServiceAccount] = held + 1
	l.mu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			l.mu.Lock()
			rem := l.active[caller.ServiceAccount] - 1
			if rem > 0 {
				l.active[caller.ServiceAccount] = rem
			} else {
				delete(l.active, caller.ServiceAccount)
			}
			l.mu.Unlock()
		})
	}
	return release, true
}
