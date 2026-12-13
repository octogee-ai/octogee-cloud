package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
)

type Caller struct {
	ServiceAccount string
	Roles          []string
}

type callerContextKey struct{}

var bearerRe = regexp.MustCompile(`^Bearer (\S+)$`)

func WithCaller(ctx context.Context, caller Caller) context.Context {
	return context.WithValue(ctx, callerContextKey{}, caller)
}

func CallerFromContext(ctx context.Context) (Caller, bool) {
	c, ok := ctx.Value(callerContextKey{}).(Caller)
	return c, ok
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(types.ProvisioningErrorBody{Code: code, Error: message})
}

func Authenticate(
	reviewer Reviewer,
	namespace string,
	roleTable map[string][]string,
	log *logger.Logger,
	next http.Handler,
) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		matches := bearerRe.FindStringSubmatch(r.Header.Get("Authorization"))
		if matches == nil {
			writeJSONError(w, http.StatusUnauthorized, "unauthenticated", "a bearer service account token is required")
			return
		}
		review, err := reviewer(r.Context(), matches[1])
		if err != nil {
			if log != nil {
				log.Error("token review failed", map[string]any{"error": err.Error()})
			}
			w.Header().Set("Retry-After", "5")
			writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "token review is unavailable")
			return
		}
		if !review.Authenticated {
			writeJSONError(w, http.StatusUnauthorized, "unauthenticated", "the token is not valid for this audience")
			return
		}
		var roles []string
		if review.Namespace == namespace {
			roles = roleTable[review.ServiceAccount]
		}
		if len(roles) == 0 {
			if log != nil {
				log.Warn("caller has no role", map[string]any{
					"namespace":      review.Namespace,
					"serviceAccount": review.ServiceAccount,
				})
			}
			writeJSONError(w, http.StatusForbidden, "forbidden", "this service account has no role here")
			return
		}
		ctx := WithCaller(r.Context(), Caller{
			ServiceAccount: review.ServiceAccount,
			Roles:          roles,
		})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func HasAnyRole(caller Caller, allowed ...string) bool {
	for _, role := range caller.Roles {
		for _, candidate := range allowed {
			if role == candidate {
				return true
			}
		}
	}
	return false
}

func ForbiddenRoleError(w http.ResponseWriter, allowed ...string) {
	writeJSONError(w, http.StatusForbidden, "forbidden", "this route needs one of: "+strings.Join(allowed, ", "))
}
