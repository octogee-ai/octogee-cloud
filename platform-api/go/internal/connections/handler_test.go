package connections

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

func TestPostgresConnections(t *testing.T) {
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromOS()
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "connector-fixtures")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("connection_test_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	enc, err := secretstore.NewRootKeyEncryptor("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	check(err)
	for _, uid := range []string{"fixture", "other"} {
		check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	}
	now := time.Now()
	env := map[string]string{"APP_URL": "https://app.example.org", "API_PUBLIC_URL": "https://api.example.org", "CONNECT_STATE_SECRET": "fixture-state", "GOOGLE_CLIENT_ID": "fixture", "GOOGLE_CLIENT_SECRET": "fixture", "GOOGLE_PICKER_CLIENT_ID": "picker", "GOOGLE_PICKER_API_KEY": "public", "GOOGLE_PICKER_APP_ID": "app", "GITHUB_CLIENT_ID": "fixture", "GITHUB_CLIENT_SECRET": "fixture"}
	exchanges := 0
	client := &http.Client{Transport: modelTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		switch r.URL.String() {
		case "https://oauth2.googleapis.com/token":
			check(r.ParseForm())
			if r.Form.Get("code_verifier") == "" {
				t.Fatal("missing PKCE verifier")
			}
			exchanges++
			body = `{"access_token":"fixture-only","refresh_token":"refresh-only","scope":"https://www.googleapis.com/auth/drive.file"}`
		case "https://github.com/login/device/code":
			body = `{"device_code":"private-only","user_code":"public","verification_uri":"https://github.com/login/device","expires_in":900}`
		case "https://github.com/login/oauth/access_token":
			body = `{"access_token":"fixture-only"}`
		case "https://oauth2.googleapis.com/revoke":
			body = "{}"
		default:
			t.Fatal("unexpected provider")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	var events []map[string]any
	deps := Deps{ProductEvents: func(_ context.Context, event string, payload map[string]any) error {
		events = append(events, map[string]any{event: payload})
		return nil
	}, Store: db, Client: client, Encryptor: enc, Getenv: func(k string) string { return env[k] }, Now: func() time.Time { return now }, VerifyToken: func(_ context.Context, token string) (middleware.AuthUser, error) {
		return middleware.AuthUser{UID: token}, nil
	}, identity: func(_ context.Context, in identityRequest) (providerIdentity, error) {
		return providerIdentity{Label: "account"}, nil
	}}
	h := NewHandler(deps)
	callWithCookie := func(uid, path, body string, cookie *http.Cookie, want int) (map[string]any, *http.Response) {
		t.Helper()
		method := "GET"
		if body != "" {
			method = "POST"
		}
		req := httptest.NewRequest(method, "/api/connect/"+path, strings.NewReader(body))
		if uid != "" {
			req.Header.Set("Authorization", "Bearer "+uid)
		}
		if cookie != nil {
			req.AddCookie(cookie)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("%s %d want %d: %s", strings.Split(path, "?")[0], w.Code, want, w.Body)
		}
		if strings.Contains(w.Body.String(), "-only") {
			t.Fatal("connection material in public response")
		}
		resp := w.Result()
		if w.Code == 302 {
			return map[string]any{"location": w.Header().Get("Location")}, resp
		}
		var v map[string]any
		check(json.Unmarshal(w.Body.Bytes(), &v))
		return v, resp
	}
	call := func(uid, path, body string, want int) map[string]any {
		t.Helper()
		v, _ := callWithCookie(uid, path, body, nil, want)
		return v
	}
	call("", "status", "", 401)
	call("fixture", "availability", "", 200)
	call("fixture", "google/auth-url?capability=drive", "", 403)
	config := map[string]any{"googleAllowlistUids": []string{"fixture"}, "googleStages": map[string]any{"drive": "allowlist", "drive-full": "off", "calendar": "off", "contacts": "off", "gmail": "off", "tasks": "off"}}
	check(db.Config.PutPlatformConfig(ctx, "connect", config, "fixture", now.UnixMilli()))
	call("other", "google/auth-url?capability=drive", "", 403)
	auth := func() (string, *http.Cookie) {
		response, resp := callWithCookie("fixture", "google/auth-url?capability=drive,gmail&returnUrl=/settings%23files", "", nil, 200)
		uri, err := url.Parse(str(response["url"]))
		check(err)
		q := uri.Query()
		if q.Get("code_challenge") == "" || !strings.Contains(q.Get("scope"), "drive.file") || strings.Contains(q.Get("scope"), "gmail") || len(stringList(response["excluded"])) != 1 {
			t.Fatal("wrong scope or challenge")
		}
		var csrfCookie *http.Cookie
		for _, c := range resp.Cookies() {
			if c.Name == connectCSRFCookieSecure {
				csrfCookie = c
			}
		}
		if csrfCookie == nil || !csrfCookie.HttpOnly || !csrfCookie.Secure || csrfCookie.SameSite != http.SameSiteLaxMode || csrfCookie.Path != "/" || csrfCookie.MaxAge != connectCSRFMaxAgeSeconds {
			t.Fatalf("unexpected CSRF cookie: %+v", csrfCookie)
		}
		return "google/callback?code=fixture&state=" + url.QueryEscape(q.Get("state")), csrfCookie
	}
	path, csrfCookie := auth()
	if !strings.Contains(str(call("", path+"x", "", 302)["location"]), "invalid_state") {
		t.Fatal("invalid state accepted")
	}
	callWithCookie("", path, "", nil, 403)
	callWithCookie("", path, "", &http.Cookie{Name: connectCSRFCookieSecure, Value: "wrong-nonce"}, 403)
	if exchanges != 0 {
		t.Fatal("code exchanged without valid CSRF cookie")
	}
	res, cbResp := callWithCookie("", path, "", csrfCookie, 302)
	if dest := res["location"]; dest != "https://app.example.org/settings?google_connected=true#files" {
		t.Fatal(dest)
	}
	cleared := false
	for _, c := range cbResp.Cookies() {
		if c.Name == connectCSRFCookieSecure && c.MaxAge < 0 {
			cleared = true
		}
	}
	if !cleared {
		t.Fatal("CSRF cookie not cleared on completion")
	}
	replayRes, _ := callWithCookie("", path, "", csrfCookie, 302)
	if !strings.Contains(str(replayRes["location"]), "invalid_state") || exchanges != 1 {
		t.Fatal("replayed state")
	}
	call("fixture", "google/picker-token", "", 200)
	call("fixture", "google/picked-files", `{"add":[{"id":"id","name":"n","mimeType":"text/plain","secret":"fixture-only"}]}`, 200)
	if !strings.Contains(fmt.Sprint(call("fixture", "status", "", 200)), "text/plain") {
		t.Fatal("missing selection")
	}
	call("fixture", "google/verify", "{}", 200)
	call("fixture", "google/picked-files", `{"remove":["id"]}`, 200)
	events = nil
	call("fixture", "disconnect", `{"connector":"google"}`, 200)
	if want := []map[string]any{{"connector.disconnected": map[string]any{"uid": "fixture", "connectorId": "google"}}}; !reflect.DeepEqual(events, want) {
		t.Fatalf("events after disconnecting %v, want %v", events, want)
	}
	events = nil
	call("other", "disconnect", `{"connector":"github"}`, 200)
	if want := []map[string]any{{"connector.disconnected": map[string]any{"uid": "other", "connectorId": "github"}}}; !reflect.DeepEqual(events, want) {
		t.Fatalf("events after disconnecting a connector that was never connected %v, want %v", events, want)
	}
	call("fixture", "google/verify", "{}", 422)
	call("fixture", "docker/fields", `{"fields":{"username":"name"}}`, 400)
	call("fixture", "docker/fields", `{"fields":{"username":"name","token":"fixture-only"}}`, 200)
	call("fixture", "docker/verify", "{}", 200)
	call("fixture", "vercel/pat", `{"token":"fixture-only"}`, 200)
	call("fixture", "vercel/verify", "{}", 200)
	device := call("fixture", "github/device/start", "{}", 200)
	poll := fmt.Sprintf(`{"flowId":%q}`, device["flowId"])
	call("other", "github/device/poll", poll, 404)
	call("fixture", "github/device/poll", poll, 200)
	call("fixture", "github/device/poll", poll, 404)
	path, csrfCookie = auth()
	now = now.Add(11 * time.Minute)
	expiredRes, _ := callWithCookie("", path, "", csrfCookie, 302)
	if !strings.Contains(str(expiredRes["location"]), "invalid_state") {
		t.Fatal("expired callback")
	}
	deps.ProductEvents = nil
	h = NewHandler(deps)
	call("fixture", "disconnect", `{"connector":"docker"}`, 200)
	call("fixture", "docker/verify", "{}", 422)
	err = db.Users.Patch(ctx, "fixture", map[string]any{"accountLifecycle": map[string]any{"status": "suspended", "suspendedAt": now.UnixMilli()}}, nil)
	check(err)
	call("fixture", "status", "", 403)
}
