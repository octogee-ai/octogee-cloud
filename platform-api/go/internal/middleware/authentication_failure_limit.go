package middleware

import (
	"context"
	"net/http"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const maxAuthenticationFailuresPerClientPerMinute = 1200

var authenticationFailures = NewRateLimiter(maxAuthenticationFailuresPerClientPerMinute, time.Minute, map[string]any{"error": "Too many authentication attempts, please try again later."}, nil)

type authenticationOutcome struct{ authenticated bool }

type authenticationOutcomeKey struct{}

func LimitAuthenticationFailures(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := ClientAddressKey(r)
		if allowed, _, _, _ := authenticationFailures.Allow(key); !allowed {
			server.WriteJSON(w, http.StatusTooManyRequests, authenticationFailures.message)
			return
		}
		outcome := &authenticationOutcome{}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), authenticationOutcomeKey{}, outcome)))
		if outcome.authenticated {
			authenticationFailures.release(key)
		}
	})
}

func markAuthenticated(ctx context.Context) {
	if outcome, ok := ctx.Value(authenticationOutcomeKey{}).(*authenticationOutcome); ok {
		outcome.authenticated = true
	}
}
