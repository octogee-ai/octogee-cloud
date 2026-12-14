package auth

import (
	"context"
	"net/http"
	"strings"
	"time"
)

type authSucceededKey struct{}

type AuthenticationFailureLimit struct {
	failures  *RateLimiter
	trustHops int
}

func NewAuthenticationFailureLimit(limit int, window time.Duration, trustHops int) *AuthenticationFailureLimit {
	return &AuthenticationFailureLimit{failures: NewRateLimiter(limit, window), trustHops: trustHops}
}

func (l *AuthenticationFailureLimit) Wrap(authenticate func(http.Handler) http.Handler, next http.Handler) http.Handler {
	authenticated := authenticate(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if succeeded, ok := r.Context().Value(authSucceededKey{}).(*bool); ok {
			*succeeded = true
		}
		next.ServeHTTP(w, r)
	}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		client := ClientIP(r, l.trustHops)
		if l.failures.Exhausted(client) {
			WriteJSONError(w, http.StatusTooManyRequests, "Too many authentication attempts, please try again later.")
			return
		}
		succeeded := false
		authenticated.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), authSucceededKey{}, &succeeded)))
		if !succeeded {
			l.failures.Allow(client)
		}
	})
}

type UserRequestLimit struct {
	Method string
	Path   string
	Bucket string
	Limit  int
}

type userRequestRule struct {
	method   string
	segments []string
	limiter  *RateLimiter
}

type UserRequestLimits struct {
	rules []userRequestRule
}

func NewUserRequestLimits(limits ...UserRequestLimit) *UserRequestLimits {
	buckets := map[string]*RateLimiter{}
	out := &UserRequestLimits{}
	for _, l := range limits {
		limiter := buckets[l.Bucket]
		if l.Bucket == "" || limiter == nil {
			limiter = NewRateLimiter(l.Limit, time.Minute)
			if l.Bucket != "" {
				buckets[l.Bucket] = limiter
			}
		}
		var segments []string
		if l.Path != "" {
			segments = strings.Split(strings.Trim(l.Path, "/"), "/")
		}
		out.rules = append(out.rules, userRequestRule{method: l.Method, segments: segments, limiter: limiter})
	}
	return out
}

func (rule userRequestRule) matches(r *http.Request) bool {
	if rule.method != "" && rule.method != r.Method {
		return false
	}
	if rule.segments == nil {
		return true
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	if len(parts) != len(rule.segments) {
		return false
	}
	for i, segment := range rule.segments {
		if segment != "*" && segment != parts[i] {
			return false
		}
	}
	return true
}

func (l *UserRequestLimits) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid, _ := UIDFromContext(r.Context())
		for _, rule := range l.rules {
			if !rule.matches(r) {
				continue
			}
			if !rule.limiter.Allow(uid) {
				WriteJSONError(w, http.StatusTooManyRequests, "Too many requests, please try again later.")
				return
			}
			break
		}
		next.ServeHTTP(w, r)
	})
}
