package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
)

func pipeHTTPClient(handler http.Handler) (*http.Client, func()) {
	srv := &http.Server{Handler: handler}
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				c1, c2 := net.Pipe()
				go func() {
					_ = srv.Serve(&singleConnListener{conn: c2})
				}()
				return c1, nil
			},
		},
		Timeout: 5 * time.Second,
	}, func() {
		_ = srv.Close()
	}
}

type singleConnListener struct {
	conn net.Conn
	used atomic.Bool
}

func (l *singleConnListener) Accept() (net.Conn, error) {
	if l.used.Swap(true) {
		return nil, net.ErrClosed
	}
	return l.conn, nil
}

func (l *singleConnListener) Close() error {
	return nil
}

func (l *singleConnListener) Addr() net.Addr {
	return &net.UnixAddr{Name: "pipe", Net: "unix"}
}

func TestTokenReviewerCachingAndValidation(t *testing.T) {
	var calls atomic.Int32
	var tokenReads atomic.Int32
	nowVal := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

	client, cleanup := pipeHTTPClient(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "Bearer reviewer-secret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			Spec struct {
				Token     string   `json:"token"`
				Audiences []string `json:"audiences"`
			} `json:"spec"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		switch req.Spec.Token {
		case "good-token":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": map[string]any{
					"authenticated": true,
					"audiences":     []string{types.ServiceAudience},
					"user":          map[string]any{"username": "system:serviceaccount:platform:glm-controller"},
				},
			})
		case "wrong-aud":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": map[string]any{
					"authenticated": true,
					"audiences":     []string{"other-audience"},
					"user":          map[string]any{"username": "system:serviceaccount:platform:glm-controller"},
				},
			})
		case "server-error":
			w.WriteHeader(http.StatusInternalServerError)
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"status": map[string]any{"authenticated": false},
			})
		}
	}))
	defer cleanup()

	reviewer, err := NewTokenReviewer(TokenReviewerOptions{
		URL:      "http://k8s.invalid/apis/authentication.k8s.io/v1/tokenreviews",
		Audience: types.ServiceAudience,
		ReviewerToken: func(_ context.Context) (string, error) {
			tokenReads.Add(1)
			return "reviewer-secret", nil
		},
		Now:        func() time.Time { return nowVal },
		CacheTTL:   30 * time.Second,
		HTTPClient: client,
	})
	if err != nil {
		t.Fatalf("NewTokenReviewer failed: %v", err)
	}

	res, err := reviewer(context.Background(), "good-token")
	if err != nil || !res.Authenticated || res.Namespace != "platform" || res.ServiceAccount != "glm-controller" {
		t.Fatalf("unexpected review result: %+v, err=%v", res, err)
	}
	res2, err := reviewer(context.Background(), "good-token")
	if err != nil || !res2.Authenticated || calls.Load() != 1 {
		t.Fatalf("expected cached token review, calls=%d err=%v", calls.Load(), err)
	}

	nowVal = nowVal.Add(31 * time.Second)
	if _, err := reviewer(context.Background(), "good-token"); err != nil || calls.Load() != 2 {
		t.Fatalf("expected cache expiry refresh, calls=%d err=%v", calls.Load(), err)
	}
	if tokenReads.Load() != 2 {
		t.Fatalf("expected fresh reviewer token read on cache miss, got %d", tokenReads.Load())
	}

	wrongAud, err := reviewer(context.Background(), "wrong-aud")
	if err != nil || wrongAud.Authenticated {
		t.Fatalf("expected unauthenticated for wrong audience, got %+v err=%v", wrongAud, err)
	}
	if _, err := reviewer(context.Background(), "server-error"); err == nil {
		t.Fatalf("expected error on 500 from TokenReview")
	}
}

func TestAuthenticateMiddlewareAndRoles(t *testing.T) {
	roleTable := map[string][]string{
		"glm-controller": {"writer", "key-retirer", "credential-reader"},
		"octogee-api":    {"key-writer", "reader", "credential-reader"},
	}
	reviewer := func(_ context.Context, token string) (ReviewResult, error) {
		switch token {
		case "writer":
			return ReviewResult{Authenticated: true, Namespace: "platform", ServiceAccount: "glm-controller"}, nil
		case "foreign":
			return ReviewResult{Authenticated: true, Namespace: "elsewhere", ServiceAccount: "glm-controller"}, nil
		case "stranger":
			return ReviewResult{Authenticated: true, Namespace: "platform", ServiceAccount: "octogee-gateway"}, nil
		case "down":
			return ReviewResult{}, errors.New("connection refused")
		default:
			return ReviewResult{Authenticated: false}, nil
		}
	}

	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		caller, ok := CallerFromContext(r.Context())
		if !ok || !HasAnyRole(caller, "writer") {
			ForbiddenRoleError(w, "writer")
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	wrapped := Authenticate(reviewer, "platform", roleTable, logger.NewWithWriters("test", logger.LevelError, nil, nil), okHandler)

	cases := []struct {
		name   string
		header string
		status int
		code   string
	}{
		{"missing", "", http.StatusUnauthorized, "unauthenticated"},
		{"invalid", "Bearer bad", http.StatusUnauthorized, "unauthenticated"},
		{"unavailable", "Bearer down", http.StatusServiceUnavailable, "unavailable"},
		{"foreign_ns", "Bearer foreign", http.StatusForbidden, "forbidden"},
		{"unknown_sa", "Bearer stranger", http.StatusForbidden, "forbidden"},
		{"valid_writer", "Bearer writer", http.StatusOK, ""},
	}
	for _, tc := range cases {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("GET", "/v1/provisionings", nil)
		if tc.header != "" {
			req.Header.Set("Authorization", tc.header)
		}
		wrapped.ServeHTTP(rec, req)
		if rec.Code != tc.status {
			t.Fatalf("%s: expected status %d, got %d (%s)", tc.name, tc.status, rec.Code, rec.Body.String())
		}
		if tc.code != "" {
			var body types.ProvisioningErrorBody
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Code != tc.code {
				t.Fatalf("%s: expected error code %q, got %+v (%v)", tc.name, tc.code, body, err)
			}
		}
		if tc.status == http.StatusServiceUnavailable && rec.Header().Get("Retry-After") != "5" {
			t.Fatalf("%s: expected Retry-After: 5", tc.name)
		}
	}
}
