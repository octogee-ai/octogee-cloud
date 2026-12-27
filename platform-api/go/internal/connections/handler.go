package connections

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/connectors"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type Deps struct {
	identity              func(context.Context, identityRequest) (providerIdentity, error)
	TriggerCredentialSync func(context.Context, string) error
	ProductEvents         func(context.Context, string, map[string]any) error
	Store                 *platformstate.Store
	VerifyToken           middleware.TokenVerifier
	Secrets               secretstore.SecretStore
	Encryptor             secretstore.Encryptor
	Reader                *connectors.Reader
	Client                *http.Client
	Now                   func() time.Time
	Getenv                func(string) string
}

func NewHandler(d Deps) http.Handler {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Getenv == nil {
		d.Getenv = os.Getenv
	}
	if d.Client == nil {
		d.Client = &http.Client{Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	if d.Reader == nil && d.Store != nil {
		d.Reader = &connectors.Reader{Store: d.Store.Secrets, Encryptor: d.Encryptor, Client: d.Client, Now: d.Now, Getenv: d.Getenv}
	}
	if d.identity == nil {
		d.identity = d.defaultIdentity
	}
	mux := http.NewServeMux()
	d.mountModels(mux)
	mux.Handle("GET /api/connect/status", d.user(120, d.status))
	mux.Handle("GET /api/connect/availability", d.user(120, d.availability))
	mux.Handle("GET /api/connect/google/picker-token", d.user(60, d.picker))
	mux.Handle("POST /api/connect/google/picked-files", d.user(60, d.picked))
	mux.Handle("POST /api/connect/disconnect", d.user(30, d.disconnect))
	mux.Handle("POST /api/connect/{connector}/verify", d.user(30, d.verify))
	mux.Handle("POST /api/connect/{connector}/fields", d.user(30, d.register))
	mux.Handle("POST /api/connect/{connector}/pat", d.user(30, d.register))
	mux.Handle("GET /api/connect/{connector}/auth-url", d.user(60, d.authURL))
	mux.Handle("GET /api/connect/{connector}/callback", d.callback())
	mux.Handle("POST /api/connect/{connector}/device/start", d.user(30, d.deviceStart))
	mux.Handle("POST /api/connect/{connector}/device/poll", d.user(120, d.devicePoll))
	return mux
}

func jsonReply(w http.ResponseWriter, status int, val any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(val)
}
func problem(w http.ResponseWriter, status int, msg string) {
	jsonReply(w, status, map[string]any{"error": msg})
}
func str(v any) string { x, _ := v.(string); return x }
func bodyObject(w http.ResponseWriter, r *http.Request) (map[string]any, bool) {
	var b map[string]any
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	if dec.Decode(&b) != nil || b == nil || dec.Decode(new(any)) != io.EOF {
		problem(w, 400, "Invalid request")
		return nil, false
	}
	return b, true
}
func active(u *platformstate.PlatformUserRecord) bool {
	return u != nil && (u.AccountLifecycle == nil || u.AccountLifecycle.Status == "active")
}
func (d Deps) user(limit int, fn func(http.ResponseWriter, *http.Request, *platformstate.PlatformUserRecord)) http.Handler {
	ip := middleware.NewRateLimiter(1200, time.Minute, nil, nil, d.Now)
	user := middleware.NewRateLimiter(limit, time.Minute, nil, nil, d.Now)
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || claims.UID == "" {
			problem(w, 401, "Authentication required")
			return
		}
		if d.Store == nil {
			problem(w, 503, "Account service unavailable")
			return
		}
		u, err := d.Store.Users.Get(r.Context(), claims.UID)
		if err != nil {
			problem(w, 503, "Account service unavailable")
			return
		}
		if !active(u) {
			problem(w, 403, "Account is not active")
			return
		}
		fn(w, r, u)
	})
	return ip.Middleware("ip", middleware.RequireAuthenticatedUser(d.VerifyToken, user.Middleware("user", inner)))
}
func (d Deps) status(w http.ResponseWriter, r *http.Request, u *platformstate.PlatformUserRecord) {
	rows, err := d.Store.Users.ListConnectors(r.Context(), u.UID, "")
	if err != nil {
		problem(w, 503, "Cannot read integrations")
		return
	}
	out := map[string]any{}
	for _, row := range rows {
		id := str(row["connectorId"])
		v := map[string]any{"provider": id, "pickedFiles": []any{}}
		for _, k := range []string{"status", "scopes", "connectedAt", "updatedAt", "verifiedAt"} {
			v[k] = row[k]
		}
		for _, k := range []string{"accountLabel", "captureMethod", "error"} {
			if row[k] != nil {
				v[k] = row[k]
			}
		}
		detail, _ := row["detail"].(map[string]any)
		v["pickedFiles"] = files(detail["pickedFiles"])
		out[id] = v
	}
	jsonReply(w, 200, map[string]any{"integrations": out})
}
