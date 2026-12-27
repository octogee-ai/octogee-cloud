package connectors

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func xmlResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"text/xml"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestConnectorCatalogAndLookupParity(t *testing.T) {
	var ids []string
	for _, def := range ListConnectors() {
		ids = append(ids, def.Meta.ID)
		if !Implemented(def.Meta.ID) {
			t.Fatalf("connector %s not Implemented()", def.Meta.ID)
		}
	}
	sort.Strings(ids)
	want := []string{"aws", "azure", "cloudflare", "docker", "gcp", "gemini", "github", "google", "microsoft", "netlify", "npm", "obsidian", "vercel"}
	if !reflect.DeepEqual(ids, want) {
		t.Fatalf("implemented connectors = %v, want %v", ids, want)
	}
	if _, ok := GetConnector("yahoo"); ok {
		t.Fatal("yahoo stub should not be implemented")
	}
	if _, ok := GetConnector("unknown"); ok {
		t.Fatal("unknown should not be implemented")
	}

	if !IsConnectorTokenBrokerable("github") || IsConnectorTokenBrokerable("google") || IsConnectorTokenBrokerable("vercel") {
		t.Fatal("unexpected IsConnectorTokenBrokerable result")
	}
	for _, id := range []string{"github", "vercel", "netlify", "cloudflare", "npm", "gemini"} {
		if !IsConnectorAgentRuntimeTokenMaterializable(id) {
			t.Fatalf("%s should be agent-runtime token materializable", id)
		}
	}
	for _, id := range []string{"google", "microsoft", "obsidian", "docker", "aws", "gcp", "azure", "unknown"} {
		if IsConnectorAgentRuntimeTokenMaterializable(id) {
			t.Fatalf("%s should not be agent-runtime token materializable", id)
		}
	}

	gh, _ := GetConnector("github")
	if gh.OAuth == nil || gh.OAuth.AuthorizeURL != "https://github.com/login/oauth/authorize" || gh.Device == nil || gh.Device.CodeURL != "https://github.com/login/device/code" {
		t.Fatalf("unexpected github oauth/device config: %+v", gh)
	}
	uri, err := ConnectorRedirectURI(gh, func(k string) string {
		if k == "API_PUBLIC_URL" {
			return "https://api-test.example.com"
		}
		return ""
	})
	if err != nil || uri != "https://api-test.example.com/api/connect/github/callback" {
		t.Fatalf("ConnectorRedirectURI = %q, %v", uri, err)
	}
	uri, err = ConnectorRedirectURI(gh, func(string) string { return "" })
	if err != nil || uri != "https://api.octogee.com/api/connect/github/callback" {
		t.Fatalf("default ConnectorRedirectURI = %q, %v", uri, err)
	}
	uri, err = ConnectorRedirectURI(gh, func(k string) string {
		if k == "GITHUB_OAUTH_REDIRECT_URI" {
			return "https://example.com/cb"
		}
		return ""
	})
	if err != nil || uri != "https://example.com/cb" {
		t.Fatalf("override ConnectorRedirectURI = %q, %v", uri, err)
	}
	vercel, _ := GetConnector("vercel")
	if _, err := ConnectorRedirectURI(vercel, nil); err == nil {
		t.Fatal("expected error for connector without oauth-web config")
	}
}

func TestGoogleCapabilityScopesAndDeepProbe(t *testing.T) {
	if got := GoogleCapabilityRequestScopes("drive-full"); !reflect.DeepEqual(got, []string{
		"https://www.googleapis.com/auth/drive.file",
		"https://www.googleapis.com/auth/drive.readonly",
		"https://www.googleapis.com/auth/userinfo.email",
	}) {
		t.Fatalf("drive-full scopes = %v", got)
	}
	if got := GoogleCapabilityRequestScopes("calendar,gmail,calendar"); !reflect.DeepEqual(got, []string{
		"https://www.googleapis.com/auth/calendar.events",
		"https://www.googleapis.com/auth/userinfo.email",
		"https://www.googleapis.com/auth/gmail.modify",
	}) {
		t.Fatalf("union scopes = %v", got)
	}
	for _, bad := range []string{"nope", "calendar,voice", "calendar,drive-full", "calendar,", ","} {
		if got := GoogleCapabilityRequestScopes(bad); got != nil {
			t.Fatalf("%q scopes = %v, want nil", bad, got)
		}
	}

	var calls atomic.Int32
	client := ProviderClient{
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.Header.Get("Authorization") != "Bearer g-tok" {
				t.Fatalf("missing bearer header on %s", r.URL.String())
			}
			calls.Add(1)
			return jsonResponse(200, `{}`), nil
		})},
	}
	probe, err := client.DeepProbe(t.Context(), "google", "g-tok", []string{
		"https://www.googleapis.com/auth/calendar.events",
		"https://www.googleapis.com/auth/gmail.modify",
		"https://www.googleapis.com/auth/drive.file",
		"https://www.googleapis.com/auth/tasks",
		"https://www.googleapis.com/auth/contacts.readonly",
		"https://www.googleapis.com/auth/userinfo.email",
	})
	if err != nil {
		t.Fatalf("DeepProbe failed: %v", err)
	}
	if calls.Load() != 5 || probe.Probe != "calendar.events+gmail.profile+drive.about+tasks.tasklists+people.connections" || probe.Detail != "calendar, gmail, drive, tasks, contacts" {
		t.Fatalf("unexpected probe: %+v (calls=%d)", probe, calls.Load())
	}

	emptyProbe, err := client.DeepProbe(t.Context(), "google", "g-tok", nil)
	if err != nil || emptyProbe.Probe != "identity" || emptyProbe.Detail != "no capability scopes granted" {
		t.Fatalf("empty DeepProbe = %+v, %v", emptyProbe, err)
	}

	failClient := ProviderClient{
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return jsonResponse(403, `{"error":"forbidden"}`), nil
		})},
	}
	if _, err := failClient.DeepProbe(t.Context(), "google", "g-tok", []string{"https://www.googleapis.com/auth/gmail.modify"}); err == nil {
		t.Fatal("expected 403 deep probe error")
	}
}

func TestAllTokenConnectorIdentities(t *testing.T) {
	cases := []struct {
		id         string
		token      string
		wantURL    string
		checkReq   func(*testing.T, *http.Request)
		respStatus int
		respBody   string
		wantLabel  string
		wantErr    bool
	}{
		{
			id:      "github",
			token:   "gho_tok",
			wantURL: "https://api.github.com/user",
			checkReq: func(t *testing.T, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer gho_tok" || r.Header.Get("Accept") != "application/vnd.github.v3+json" || r.Header.Get("User-Agent") != "octogee-connect" {
					t.Fatalf("bad github headers: %v", r.Header)
				}
			},
			respStatus: 200,
			respBody:   `{"login":"chris-e"}`,
			wantLabel:  "chris-e",
		},
		{id: "github", token: "bad", wantURL: "https://api.github.com/user", respStatus: 401, respBody: `{}`, wantErr: true},
		{id: "github", token: "tok", wantURL: "https://api.github.com/user", respStatus: 200, respBody: `{}`, wantErr: true},
		{id: "google", token: "g-tok", wantURL: "https://www.googleapis.com/oauth2/v2/userinfo", respStatus: 200, respBody: `{"email":"a@example.com"}`, wantLabel: "a@example.com"},
		{id: "google", token: "g-tok", wantURL: "https://www.googleapis.com/oauth2/v2/userinfo", respStatus: 200, respBody: `{}`, wantErr: true},
		{id: "microsoft", token: "m-tok", wantURL: "https://graph.microsoft.com/v1.0/me", respStatus: 200, respBody: `{"mail":"m@example.com","userPrincipalName":"upn@example.com"}`, wantLabel: "m@example.com"},
		{id: "microsoft", token: "m-tok", wantURL: "https://graph.microsoft.com/v1.0/me", respStatus: 200, respBody: `{"userPrincipalName":"upn@example.com"}`, wantLabel: "upn@example.com"},
		{id: "microsoft", token: "m-tok", wantURL: "https://graph.microsoft.com/v1.0/me", respStatus: 401, respBody: `{}`, wantErr: true},
		{id: "vercel", token: "vc-tok", wantURL: "https://api.vercel.com/v2/user", respStatus: 200, respBody: `{"user":{"username":"ada","email":"ada@example.com"}}`, wantLabel: "ada"},
		{id: "vercel", token: "vc-tok", wantURL: "https://api.vercel.com/v2/user", respStatus: 200, respBody: `{"user":{"email":"ada@example.com"}}`, wantLabel: "ada@example.com"},
		{id: "vercel", token: "vc-tok", wantURL: "https://api.vercel.com/v2/user", respStatus: 500, respBody: `{}`, wantErr: true},
		{id: "cloudflare", token: "cf-tok", wantURL: "https://api.cloudflare.com/client/v4/user/tokens/verify", respStatus: 200, respBody: `{"success":true,"result":{"id":"abc123def456","status":"active"}}`, wantLabel: "token …def456"},
		{id: "cloudflare", token: "cf-tok", wantURL: "https://api.cloudflare.com/client/v4/user/tokens/verify", respStatus: 200, respBody: `{"success":true,"result":{"id":"x","status":"disabled"}}`, wantErr: true},
		{
			id:      "gemini",
			token:   "AIza-key",
			wantURL: "https://generativelanguage.googleapis.com/v1beta/models",
			checkReq: func(t *testing.T, r *http.Request) {
				if r.Header.Get("x-goog-api-key") != "AIza-key" {
					t.Fatalf("missing x-goog-api-key header")
				}
			},
			respStatus: 200,
			respBody:   `{"models":[{"name":"gemini"}]}`,
			wantLabel:  "AI Studio key",
		},
		{id: "gemini", token: "bad", wantURL: "https://generativelanguage.googleapis.com/v1beta/models", respStatus: 200, respBody: `{"models":[]}`, wantErr: true},
		{id: "netlify", token: "nf-tok", wantURL: "https://api.netlify.com/api/v1/user", respStatus: 200, respBody: `{"email":"c@example.com"}`, wantLabel: "c@example.com"},
		{id: "netlify", token: "nf-tok", wantURL: "https://api.netlify.com/api/v1/user", respStatus: 200, respBody: `{"full_name":"Ada Lovelace"}`, wantLabel: "Ada Lovelace"},
		{id: "netlify", token: "nf-tok", wantURL: "https://api.netlify.com/api/v1/user", respStatus: 401, respBody: `{}`, wantErr: true},
		{id: "npm", token: "npm-tok", wantURL: "https://registry.npmjs.org/-/whoami", respStatus: 200, respBody: `{"username":"octogee"}`, wantLabel: "octogee"},
		{id: "npm", token: "npm-tok", wantURL: "https://registry.npmjs.org/-/whoami", respStatus: 401, respBody: `{}`, wantErr: true},
	}

	for _, tc := range cases {
		client := ProviderClient{
			HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.String() != tc.wantURL {
					t.Fatalf("%s hit %s, want %s", tc.id, r.URL.String(), tc.wantURL)
				}
				if tc.checkReq != nil {
					tc.checkReq(t, r)
				}
				return jsonResponse(tc.respStatus, tc.respBody), nil
			})},
		}
		res, err := client.Execute(t.Context(), ProviderRequest{Action: "identity", ID: tc.id, Token: tc.token})
		if tc.wantErr {
			if err == nil {
				t.Fatalf("%s expected error, got %+v", tc.id, res)
			}
			continue
		}
		if err != nil || res.AccountLabel != tc.wantLabel || res.Probe != nil {
			t.Fatalf("%s got (%+v, %v), want %q", tc.id, res, err, tc.wantLabel)
		}
	}
}

func TestFieldsConnectorsDockerAWSGCPAzure(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	saJSON, _ := json.Marshal(map[string]string{
		"type":         "service_account",
		"client_email": "svc@example.iam.gserviceaccount.com",
		"private_key":  pemKey,
	})

	dockerClient := ProviderClient{
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != "https://hub.docker.com/v2/users/login" || r.Method != http.MethodPost {
				t.Fatalf("unexpected docker call: %s %s", r.Method, r.URL.String())
			}
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body["username"] != "octo" || body["password"] != "dckr_pat" {
				t.Fatalf("unexpected docker payload: %+v", body)
			}
			return jsonResponse(200, `{"token":"docker-session"}`), nil
		})},
	}
	res, err := dockerClient.Execute(t.Context(), ProviderRequest{
		Action: "fields",
		ID:     "docker",
		Fields: map[string]string{"username": "octo", "token": "dckr_pat"},
	})
	if err != nil || res.AccountLabel != "octo" {
		t.Fatalf("docker got (%+v, %v)", res, err)
	}

	awsClient := ProviderClient{
		Now: func() time.Time { return time.Date(2026, 12, 18, 12, 0, 0, 0, time.UTC) },
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != "https://sts.us-east-1.amazonaws.com/" || r.Method != http.MethodPost {
				t.Fatalf("unexpected aws call: %s %s", r.Method, r.URL.String())
			}
			auth := r.Header.Get("Authorization")
			if !strings.HasPrefix(auth, "AWS4-HMAC-SHA256 Credential=AKIA123/20261218/us-east-1/sts/aws4_request, SignedHeaders=content-type;host;x-amz-date, Signature=") {
				t.Fatalf("bad sigv4 header: %s", auth)
			}
			return xmlResponse(200, `<GetCallerIdentityResponse xmlns="https://sts.amazonaws.com/doc/2011-06-15/"><GetCallerIdentityResult><Arn>arn:aws:iam::123456789012:user/octo</Arn><Account>123456789012</Account><UserId>AIDA123</UserId></GetCallerIdentityResult></GetCallerIdentityResponse>`), nil
		})},
	}
	res, err = awsClient.Execute(t.Context(), ProviderRequest{
		Action: "fields",
		ID:     "aws",
		Fields: map[string]string{"accessKeyId": "AKIA123", "secretAccessKey": "secret"},
	})
	if err != nil || res.AccountLabel != "123456789012 · octo" {
		t.Fatalf("aws got (%+v, %v)", res, err)
	}

	gcpClient := ProviderClient{
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != "https://oauth2.googleapis.com/token" || r.Method != http.MethodPost {
				t.Fatalf("unexpected gcp token url: %s", r.URL.String())
			}
			raw, _ := io.ReadAll(r.Body)
			vals, _ := url.ParseQuery(string(raw))
			if vals.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" || strings.Count(vals.Get("assertion"), ".") != 2 {
				t.Fatalf("bad jwt-bearer form: %v", vals)
			}
			return jsonResponse(200, `{"access_token":"gcp-tok"}`), nil
		})},
	}
	if _, err := gcpClient.Execute(t.Context(), ProviderRequest{Action: "fields", ID: "gcp", Fields: map[string]string{"serviceAccountJson": "not-json"}}); err == nil {
		t.Fatal("expected error for invalid JSON")
	}
	if _, err := gcpClient.Execute(t.Context(), ProviderRequest{Action: "fields", ID: "gcp", Fields: map[string]string{"serviceAccountJson": `{"type":"authorized_user"}`}}); err == nil {
		t.Fatal("expected error for non-service-account")
	}
	res, err = gcpClient.Execute(t.Context(), ProviderRequest{
		Action: "fields",
		ID:     "gcp",
		Fields: map[string]string{"serviceAccountJson": string(saJSON)},
	})
	if err != nil || res.AccountLabel != "svc@example.iam.gserviceaccount.com" {
		t.Fatalf("gcp got (%+v, %v)", res, err)
	}

	var azCalls int
	azureClient := ProviderClient{
		HTTPClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			azCalls++
			raw, _ := io.ReadAll(r.Body)
			vals, _ := url.ParseQuery(string(raw))
			if vals.Get("grant_type") != "client_credentials" || vals.Get("scope") != "https://management.azure.com/.default" {
				t.Fatalf("bad azure form: %v", vals)
			}
			return jsonResponse(200, `{"access_token":"az-tok"}`), nil
		})},
	}
	if _, err := azureClient.Execute(t.Context(), ProviderRequest{
		Action: "fields",
		ID:     "azure",
		Fields: map[string]string{"tenantId": "not a tenant", "clientId": "c", "clientSecret": "s"},
	}); err == nil || azCalls != 0 {
		t.Fatalf("expected invalid tenantId rejection without HTTP call, azCalls=%d", azCalls)
	}
	res, err = azureClient.Execute(t.Context(), ProviderRequest{
		Action: "fields",
		ID:     "azure",
		Fields: map[string]string{"tenantId": "11111111-2222-3333-4444-555555555555", "clientId": "abcd1234-app", "clientSecret": "shh"},
	})
	if err != nil || res.AccountLabel != "app abcd1234…" {
		t.Fatalf("azure GUID got (%+v, %v)", res, err)
	}
	res, err = azureClient.Execute(t.Context(), ProviderRequest{
		Action: "fields",
		ID:     "azure",
		Fields: map[string]string{"tenantId": "contoso.onmicrosoft.com", "clientId": "abcd1234", "clientSecret": "s"},
	})
	if err != nil || res.AccountLabel != "app abcd1234…" {
		t.Fatalf("azure domain got (%+v, %v)", res, err)
	}
}

func TestObsidianConnectorStoredAndRevoke(t *testing.T) {
	derivedKey := strings.Repeat("A", 43) + "="
	validConn, _ := json.Marshal(map[string]any{
		"schemaVersion": 1,
		"vaultId":       "vault_1",
		"vaultName":     "Robert Notes",
		"headlessConfig": map[string]any{
			"vaultId":           "vault_1",
			"vaultName":         "Robert Notes",
			"host":              "sync-1.obsidian.md",
			"encryptionVersion": 3,
			"encryptionKey":     derivedKey,
			"encryptionSalt":    "salt",
			"conflictStrategy":  "merge",
		},
	})
	badHostConn, _ := json.Marshal(map[string]any{
		"schemaVersion": 1,
		"vaultId":       "vault_1",
		"vaultName":     "Robert Notes",
		"headlessConfig": map[string]any{
			"vaultId":           "vault_1",
			"vaultName":         "Robert Notes",
			"host":              "metadata.google.internal",
			"encryptionVersion": 3,
			"encryptionKey":     derivedKey,
			"encryptionSalt":    "salt",
			"conflictStrategy":  "merge",
		},
	})

	var lastArgs []string
	var lastToken string
	client := ProviderClient{
		ObsidianRunner: func(_ context.Context, args []string, authToken string, _ time.Duration) (ObsidianCommandResult, error) {
			lastArgs = args
			lastToken = authToken
			if len(args) > 0 && args[0] == "sync-list-remote" {
				return ObsidianCommandResult{Stdout: "Vaults:\n  vault_1  \"Robert Notes\"  (us)\nShared vaults:\n  vault_2  \"Friends\"  (eu)\n"}, nil
			}
			if len(args) > 0 && args[0] == "logout" {
				return ObsidianCommandResult{Stdout: "Logged out."}, nil
			}
			return ObsidianCommandResult{}, errors.New("unexpected command")
		},
	}

	idRes, err := client.Execute(t.Context(), ProviderRequest{Action: "identity", ID: "obsidian", Token: "tok"})
	if err != nil || idRes.AccountLabel != "2 vaults" {
		t.Fatalf("obsidian identity = (%+v, %v)", idRes, err)
	}

	storedRes, err := client.Execute(t.Context(), ProviderRequest{
		Action: "stored",
		ID:     "obsidian",
		Fields: map[string]string{"authToken": "tok", "connection": string(validConn)},
	})
	if err != nil || storedRes.AccountLabel != "Robert Notes" {
		t.Fatalf("obsidian stored = (%+v, %v)", storedRes, err)
	}

	if _, err := client.Execute(t.Context(), ProviderRequest{
		Action: "stored",
		ID:     "obsidian",
		Fields: map[string]string{"authToken": "tok", "connection": string(badHostConn)},
	}); err == nil {
		t.Fatal("expected untrusted obsidian sync host to fail")
	}

	if _, err := client.Execute(t.Context(), ProviderRequest{
		Action: "revoke",
		ID:     "obsidian",
		Fields: map[string]string{"authToken": "dedicated-token"},
	}); err != nil || !reflect.DeepEqual(lastArgs, []string{"logout"}) || lastToken != "dedicated-token" {
		t.Fatalf("obsidian revoke args=%v token=%q err=%v", lastArgs, lastToken, err)
	}
}
