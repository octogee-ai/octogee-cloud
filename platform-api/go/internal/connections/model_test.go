package connections

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/brokers"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

const codexFixture = `{"auth_mode":"fixture","tokens":{"access_token":"fixture","refresh_token":"fixture"}}`
const googleFixture = `{"access":"fixture","refresh":"fixture","expires":42,"dpop":{"jwk":{"kty":"EC","crv":"P-256","d":"d","x":"x","y":"y"}}}`

func TestModelValidation(t *testing.T) {
	for _, tc := range []struct {
		provider, payload string
		valid             bool
	}{
		{"openai", codexFixture, true}, {"openai", "{}", false}, {"openai", "[]", false},
		{"anthropic", "sk-ant-oat-fixture", true}, {"anthropic", "bad", false},
		{"anthropic", `{"claudeAiOauth":{"accessToken":"a","refreshToken":"r","expiresAt":3}}`, true},
		{"google", googleFixture, true}, {"google", strings.Replace(googleFixture, "P-256", "P-384", 1), false},
		{"google", strings.Repeat("x", 32769), false},
	} {
		if (subscriptionCredentialError(tc.provider, tc.payload) == "") != tc.valid {
			t.Errorf("%s expected valid=%t", tc.provider, tc.valid)
		}
	}
	for _, addr := range []string{"[::1]:443", "[::ffff:10.0.0.1]:443", "169.254.169.254:443", "100.64.0.1:443", "[fd00::1]:443"} {
		if !errors.Is(compatibleDial(t.Context(), "tcp", addr, nil), errProbeHost) {
			t.Errorf("accepted %s", addr)
		}
	}
	for _, m := range []string{"a/../b", "a//b", "a b", "/foo"} {
		if _, why := validateKey("grok", map[string]any{"model": m, "apiKey": "fixture"}); why == "" {
			t.Errorf("accepted %s", m)
		}
	}
}

func TestModelKeyBaseURLDialAndShortFingerprintHardening(t *testing.T) {
	// 1. Non-empty baseUrl MUST be rejected whenever provider != "openai-compatible".
	for _, provider := range []string{"openai", "anthropic", "openrouter", "grok", "minimax"} {
		key := "xai-" + strings.Repeat("k", 32)
		if provider == "openai" {
			key = "sk-" + strings.Repeat("k", 34)
		} else if provider == "anthropic" {
			key = "sk-ant-" + strings.Repeat("k", 34)
		}
		if _, why := validateKey(provider, map[string]any{"baseUrl": "https://evil.example.org/v1", "apiKey": key}); why == "" {
			t.Errorf("validateKey(%s) accepted non-empty baseUrl", provider)
		}
	}

	// 2. Plaintext http:// baseUrl MUST be rejected even for openai-compatible.
	compatKey := "compat-" + strings.Repeat("a", 24)
	if _, why := validateKey("openai-compatible", map[string]any{"baseUrl": "http://models.example.org/v1", "apiKey": compatKey}); why == "" {
		t.Error("validateKey(openai-compatible) accepted http:// baseUrl")
	}
	if got, why := validateKey("openai-compatible", map[string]any{"baseUrl": "https://models.example.org/v1", "apiKey": compatKey}); why != "" || got == "" {
		t.Errorf("validateKey(openai-compatible) rejected valid https:// baseUrl: %s", why)
	}

	// 3. GKE Service ClusterIP CIDR 34.118.224.0/20 MUST be rejected inside compatibleDial itself (preventing DNS-rebinding bypass).
	for _, clusterAddr := range []string{"34.118.224.1:443", "34.118.224.2:3002", "34.118.239.254:443", "[::ffff:34.118.224.2]:443"} {
		if !errors.Is(compatibleDial(t.Context(), "tcp", clusterAddr, nil), errProbeHost) {
			t.Errorf("compatibleDial accepted GKE Service CIDR address %s", clusterAddr)
		}
	}

	// 4. Short key fingerprints (len(key) < 20) MUST be masked as "••••" + last 4 chars through POST /api/model-credentials,
	//    connector grants/fields MUST bind per-user/connector/column AAD, and disconnect MUST emit "connector.disconnected".
	pool := newInMemoryConnectionsPool(t)
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: "platform"})
	enc, err := secretstore.NewRootKeyEncryptor("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	if err != nil {
		t.Fatal(err)
	}
	memSecrets := &inMemSecretWriter{values: map[string]string{}}
	var emittedEvent string
	var emittedPayload map[string]any
	deps := Deps{
		Store:     db,
		Secrets:   memSecrets,
		Encryptor: enc,
		Now:       func() time.Time { return time.UnixMilli(1700000000000) },
		ProductEvents: func(_ context.Context, event string, payload map[string]any) error {
			emittedEvent = event
			emittedPayload = payload
			return nil
		},
		Client: &http.Client{Transport: modelTransport(func(_ *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
		})},
	}

	slug := "alice"
	user := &platformstate.PlatformUserRecord{UID: "u1", Slug: &slug}
	for _, tc := range []struct {
		key, wantFP string
		noEcho      bool
	}{
		{"abc", "••••", true},
		{"shortkey88", "••••", true},
		{"elevenchars", "••••", true},
		{"xai-short-1234", "••••1234", true},
		{"xai-12345678901234567890", "xai-12…7890", true},
	} {
		body, _ := json.Marshal(map[string]any{"provider": "grok", "apiKey": tc.key})
		req := httptest.NewRequest(http.MethodPost, modelCredentials, bytes.NewReader(body))
		rec := httptest.NewRecorder()
		deps.modelKey(rec, req, user)
		if rec.Code != http.StatusOK {
			t.Fatalf("modelKey(%q) status = %d: %s", tc.key, rec.Code, rec.Body.String())
		}
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		fpStr, _ := out["fingerprint"].(string)
		if fpStr != tc.wantFP {
			t.Errorf("modelKey(%q) fingerprint = %q, want %q", tc.key, fpStr, tc.wantFP)
		}
		if tc.noEcho && strings.Contains(fpStr, tc.key) {
			t.Errorf("modelKey(%q) leaked full submitted key inside fingerprint %q", tc.key, fpStr)
		}
	}

	// Verify default encodeGrant writes AAD-bound v2 unless OCTOGEE_CONNECTOR_TOKEN_AAD_WRITE=false.
	deps.Getenv = func(string) string { return "" }
	defaultSec, err := deps.encodeGrant(t.Context(), "u1", "github", grant{Access: "gh-acc", Refresh: "gh-ref"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(*defaultSec.EncryptedAccessToken, "aes256gcm:v2:") || !strings.HasPrefix(*defaultSec.EncryptedRefreshToken, "aes256gcm:v2:") {
		t.Fatalf("expected default encodeGrant writes to use aes256gcm:v2:, got access=%q refresh=%q", *defaultSec.EncryptedAccessToken, *defaultSec.EncryptedRefreshToken)
	}

	// Verify explicit OCTOGEE_CONNECTOR_TOKEN_AAD_WRITE=false stays rollback-safe v1.
	deps.Getenv = func(k string) string {
		if k == "OCTOGEE_CONNECTOR_TOKEN_AAD_WRITE" {
			return "false"
		}
		return ""
	}
	legacySec, err := deps.encodeGrant(t.Context(), "u1", "github", grant{Access: "gh-acc", Refresh: "gh-ref"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(*legacySec.EncryptedAccessToken, "aes256gcm:v1:") || !strings.HasPrefix(*legacySec.EncryptedRefreshToken, "aes256gcm:v1:") {
		t.Fatalf("expected explicit false encodeGrant writes to stay aes256gcm:v1:, got access=%q refresh=%q", *legacySec.EncryptedAccessToken, *legacySec.EncryptedRefreshToken)
	}

	// Verify OCTOGEE_CONNECTOR_TOKEN_AAD_WRITE=true binds per-user/connector/column AAD on OAuth tokens and field secrets.
	deps.Getenv = func(k string) string {
		if k == "OCTOGEE_CONNECTOR_TOKEN_AAD_WRITE" {
			return "true"
		}
		return ""
	}
	oauthSec, err := deps.encodeGrant(t.Context(), "u1", "github", grant{Access: "gh-acc", Refresh: "gh-ref"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(*oauthSec.EncryptedAccessToken, "aes256gcm:v2:") || !strings.HasPrefix(*oauthSec.EncryptedRefreshToken, "aes256gcm:v2:") {
		t.Fatalf("expected aes256gcm:v2: grant ciphertexts, got access=%q refresh=%q", *oauthSec.EncryptedAccessToken, *oauthSec.EncryptedRefreshToken)
	}
	accAAD, _ := secretstore.SecretEncryptionContext("user_secrets", "u1", "connector:github:access_token")
	refAAD, _ := secretstore.SecretEncryptionContext("user_secrets", "u1", "connector:github:refresh_token")
	if got, err := enc.Decrypt(t.Context(), *oauthSec.EncryptedAccessToken, accAAD); err != nil || got != "gh-acc" {
		t.Fatalf("decrypt access with expected AAD failed: %q %v", got, err)
	}
	if _, err := enc.Decrypt(t.Context(), *oauthSec.EncryptedAccessToken, refAAD); err == nil {
		t.Fatal("expected cross-column AAD failure between access_token and refresh_token")
	}
	fieldSec, err := deps.encodeGrant(t.Context(), "u1", "docker", grant{}, map[string]string{"token": "dkr-pat"})
	if err != nil {
		t.Fatal(err)
	}
	fieldMap, _ := fieldSec.Detail["fields"].(map[string]string)
	fieldAAD, _ := secretstore.SecretEncryptionContext("user_secrets", "u1", "connector:docker:field:token")
	if !strings.HasPrefix(fieldMap["token"], "aes256gcm:v2:") {
		t.Fatalf("expected aes256gcm:v2: field ciphertext, got %q", fieldMap["token"])
	}
	if got, err := enc.Decrypt(t.Context(), fieldMap["token"], fieldAAD); err != nil || got != "dkr-pat" {
		t.Fatalf("decrypt field with expected AAD failed: %q %v", got, err)
	}

	// Verify disconnect emits "connector.disconnected" via d.ProductEvents.
	discReq := httptest.NewRequest(http.MethodPost, "/api/connect/disconnect", strings.NewReader(`{"connector":"github"}`))
	discRec := httptest.NewRecorder()
	deps.disconnect(discRec, discReq, user)
	if discRec.Code != http.StatusOK {
		t.Fatalf("disconnect status = %d: %s", discRec.Code, discRec.Body.String())
	}
	if emittedEvent != "connector.disconnected" || emittedPayload["uid"] != "u1" || emittedPayload["connectorId"] != "github" {
		t.Fatalf("expected connector.disconnected event for u1/github, got event=%q payload=%+v", emittedEvent, emittedPayload)
	}
}

type inMemSecretWriter struct {
	secretstore.SecretStore
	values map[string]string
}

func (m *inMemSecretWriter) WriteSecret(_ context.Context, in secretstore.SecretWrite) (string, error) {
	m.values[in.Name] = in.Value
	return "v1", nil
}
func (m *inMemSecretWriter) ArchiveSecret(_ context.Context, _ string) (int, error) { return 0, nil }

func newInMemoryConnectionsPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	cfg, err := pgxpool.ParseConfig("postgres://mock:mock@127.0.0.1:5432/mock?sslmode=disable&pool_max_conns=2")
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.DialFunc = func(_ context.Context, _, _ string) (net.Conn, error) {
		clientConn, serverConn := net.Pipe()
		go serveMockConnectionsPG(serverConn)
		return clientConn, nil
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func serveMockConnectionsPG(conn net.Conn) {
	defer conn.Close()
	backend := pgproto3.NewBackend(conn, conn)
	if _, err := backend.ReceiveStartupMessage(); err != nil {
		return
	}
	backend.Send(&pgproto3.AuthenticationOk{})
	backend.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	_ = backend.Flush()

	stmts := map[string]string{}
	lastSQL := ""
	txStatus := byte('I')

	describe := func(sql string) {
		up := strings.ToUpper(strings.TrimSpace(sql))
		switch {
		case strings.Contains(up, "PG_TRY_ADVISORY_XACT_LOCK"):
			backend.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
				{Name: []byte("pg_try_advisory_xact_lock"), DataTypeOID: 16, DataTypeSize: 1, TypeModifier: -1, Format: 1},
			}})
		case strings.HasPrefix(up, "SELECT"):
			backend.Send(&pgproto3.RowDescription{Fields: []pgproto3.FieldDescription{
				{Name: []byte("uid"), DataTypeOID: 25, DataTypeSize: -1, TypeModifier: -1, Format: 1},
			}})
		default:
			backend.Send(&pgproto3.NoData{})
		}
	}

	execute := func(sql string) {
		up := strings.ToUpper(strings.TrimSpace(sql))
		switch {
		case strings.HasPrefix(up, "BEGIN"):
			txStatus = 'T'
			backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("BEGIN")})
		case strings.HasPrefix(up, "COMMIT"), strings.HasPrefix(up, "ROLLBACK"):
			txStatus = 'I'
			backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("COMMIT")})
		case strings.Contains(up, "PG_TRY_ADVISORY_XACT_LOCK"):
			backend.Send(&pgproto3.DataRow{Values: [][]byte{{1}}})
			backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
		case strings.HasPrefix(up, "SELECT"):
			backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
		default:
			backend.Send(&pgproto3.CommandComplete{CommandTag: []byte("INSERT 0 1")})
		}
	}

	for {
		msg, err := backend.Receive()
		if err != nil {
			return
		}
		switch m := msg.(type) {
		case *pgproto3.Query:
			describe(m.String)
			execute(m.String)
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
			_ = backend.Flush()
		case *pgproto3.Parse:
			stmts[m.Name] = m.Query
			lastSQL = m.Query
			backend.Send(&pgproto3.ParseComplete{})
		case *pgproto3.Describe:
			sql := lastSQL
			if m.ObjectType == 'S' {
				sql = stmts[m.Name]
			}
			var params []uint32
			for i := 1; i <= 20; i++ {
				if strings.Contains(sql, fmt.Sprintf("$%d", i)) {
					params = append(params, 0)
				}
			}
			if m.ObjectType == 'S' {
				backend.Send(&pgproto3.ParameterDescription{ParameterOIDs: params})
			}
			describe(sql)
		case *pgproto3.Bind:
			if q, ok := stmts[m.PreparedStatement]; ok {
				lastSQL = q
			}
			backend.Send(&pgproto3.BindComplete{})
		case *pgproto3.Execute:
			execute(lastSQL)
		case *pgproto3.Sync:
			backend.Send(&pgproto3.ReadyForQuery{TxStatus: txStatus})
			_ = backend.Flush()
		case *pgproto3.Close:
			backend.Send(&pgproto3.CloseComplete{})
		case *pgproto3.Terminate:
			return
		}
	}
}

type modelTransport func(*http.Request) (*http.Response, error)

func (f modelTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPostgresModelRoutes(t *testing.T) {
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
	pool, err := platformstate.NewPool(ctx, settings, "model-fixture")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("model_test_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	s := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	t.Run("gateway rotation", func(t *testing.T) { testGatewayRotation(t, s) })
	ring, err := secretstore.NewKeyRing("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	check(err)
	secrets := secretstore.NewPostgresSecretStore(pool, ring, schema)
	const uid = "User1"
	const gateway = "fixture-1"
	const agent = "octogee-alice-coach"
	check(s.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: int64(1)}))
	check(s.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: "alice", Persona: map[string]any{}, CreatedAt: int64(1), ProvisioningStartedAt: int64(2)}))
	check(s.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": gateway, "createdAt": int64(1), "createdBy": "op", "updatedAt": int64(1), "updatedBy": "op", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "standard", "ownerUid": uid, "builderSlug": "alice"}))
	check(s.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: gateway, UID: uid, Slug: "alice", Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 3, UpdatedAt: 3}); err != nil {
			return err
		}
		return tx.Users.SetGatewayMirror(ctx, uid, map[string]any{"gatewayId": gateway, "gatewayAssignedAt": int64(3)}, nil)
	}))
	check(s.Users.AddAgents(ctx, uid, []string{agent}))
	broker := brokers.NewByokBrokerHandler(brokers.ByokBrokerDeps{Store: &brokers.PlatformStateByokStore{Store: s}, Secrets: secrets, TokenStore: &brokers.PlatformStateTokenStore{Store: s}, Now: func() time.Time { return time.UnixMilli(500) }})
	status, syncs := 200, 0
	handler := NewHandler(Deps{
		Store: s, Secrets: secrets, Now: func() time.Time { return time.UnixMilli(1000) },
		VerifyToken: func(context.Context, string) (middleware.AuthUser, error) { return middleware.AuthUser{UID: uid}, nil },
		TriggerCredentialSync: func(_ context.Context, id string) error {
			if id != uid {
				t.Fatalf("wrong sync owner")
			}
			syncs++
			return nil
		},
		Client: &http.Client{Transport: modelTransport(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() != staticEndpoints["openai"] || req.Header.Get("Authorization") == "" {
				t.Fatal("unexpected probe")
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		})},
	})
	type obj = map[string]any
	request := func(method, path, g string, b obj, want int) obj {
		t.Helper()
		body, err := json.Marshal(b)
		check(err)
		req := httptest.NewRequest(method, path, bytes.NewReader(body))
		if g == "" {
			req.Header.Set("Authorization", "Bearer fixture")
		} else {
			req = req.WithContext(middleware.WithBoundTenant(req.Context(), middleware.BoundTenant{Kind: "gateway", GatewayID: g}))
		}
		rec := httptest.NewRecorder()
		if strings.HasPrefix(path, modelCredentials) {
			handler.ServeHTTP(rec, req)
		} else {
			broker.ServeHTTP(rec, req)
		}
		if rec.Code != want {
			t.Fatalf("%s %s: want %d, got %d %s", method, path, want, rec.Code, rec.Body.String())
		}
		var out obj
		check(json.Unmarshal(rec.Body.Bytes(), &out))
		return out
	}
	sub := func(op string, b obj, want int) obj {
		t.Helper()
		return request("POST", subscriptionPath+op, "", b, want)
	}
	callback := func(op string, b obj, want int) obj {
		t.Helper()
		return request("POST", subscriptionPath+op, gateway, b, want)
	}
	key := obj{"provider": "openai", "apiKey": "sk-" + strings.Repeat("x", 34), "model": "openai/fixture"}
	for _, tc := range []struct{ up, want int }{{401, 400}, {429, 503}, {200, 200}} {
		status = tc.up
		request("POST", modelCredentials, "", key, tc.want)
	}
	cred, err := s.Secrets.GetModelCredential(ctx, uid)
	check(err)
	if cred == nil || cred.KeyHash == nil || len(*cred.KeyHash) != 12 || cred.SecretName != "byok-alice-openai" || syncs != 1 {
		t.Fatalf("static credential: %+v", cred)
	}
	lookup := obj{"id": "byok-alice-openai"}
	request("POST", "/api-key", "other", lookup, 403)
	if out := request("POST", "/api-key", gateway, lookup, 200); out["value"] != key["apiKey"] {
		t.Fatal("broker static key mismatch")
	}
	for _, provider := range []string{"anthropic", "openai", "openrouter", "meta", "vertex"} {
		out := request("POST", "/agent-model-token", gateway, obj{"agentId": agent, "provider": provider}, 200)
		if out["purpose"] != "model" || out["expiresAt"] != float64(86400500) {
			t.Fatalf("incorrect token contract for %s", provider)
		}
		value, _ := out["value"].(string)
		grant, err := s.Access.GetModelBrokerToken(ctx, fmt.Sprintf("%x", sha256.Sum256([]byte(value))))
		check(err)
		if grant == nil || grant.Revoked || grant.GatewayID != gateway || grant.Provider != provider {
			t.Fatalf("the %s key does not work: %+v", provider, grant)
		}
	}
	request("DELETE", modelCredentials+"/", "", nil, 200)
	token := obj{"token": "sk-ant-oat-fixture"}
	check(s.WithSubscriptionOwner(ctx, uid, false, func() error { sub("token", token, 409); return nil }))
	sub("token", token, 200)
	anthropic := obj{"provider": "anthropic"}
	if out := sub("verify", anthropic, 200); out["stored"] != true || out["linked"] != true {
		t.Fatalf("verify: %+v", out)
	}
	request("POST", "/byosub-flow", gateway, obj{"flowId": "fixture-flow", "agentId": agent, "provider": "openai"}, 200)
	capture := obj{"flowId": "fixture-flow", "credential": codexFixture}
	request("POST", subscriptionPath+"capture", "other", capture, 403)
	callback("capture", obj{"flowId": "fixture-flow", "credential": "{}"}, 400)
	callback("capture", capture, 200)
	lookup = obj{"agentId": agent}
	request("POST", "/byosub-cred", gateway, obj{"agentId": "octogee-alice-proj-unlisted-coach"}, 403)
	if creds := request("POST", "/byosub-cred", gateway, lookup, 200)["credentials"].([]any); len(creds) != 2 || creds[0].(obj)["credential"] != codexFixture || creds[1].(obj)["provider"] != "anthropic" {
		t.Fatal("broker subscription lookup mismatch")
	}
	if ref := request("POST", "/byosub-user", gateway, obj{"uid": uid}, 200)["user"].(obj)["refProvider"]; ref != "openai" {
		t.Fatal(ref)
	}
	rotation := obj{"agentId": agent, "provider": "openai", "credential": strings.Replace(codexFixture, "{", "{\"last_refresh\":\"2026-02-01T00:00:00Z\",", 1)}
	for _, changed := range []bool{true, false} {
		if out := request("POST", "/byosub-cred-syncback", gateway, rotation, 200); out["changed"] != changed {
			t.Fatal("wrong rotation outcome")
		}
	}
	flow, err := s.Users.GetSubscriptionFlow(ctx, "fixture-flow")
	check(err)
	if flow["captureClaimId"] != nil || flow["consumedAt"] == nil || flow["modelPinnedAt"] == nil {
		t.Fatalf("flow %+v", flow)
	}
	check(s.Users.PinSubscriptionModel(ctx, uid, []string{agent}, "custom", false, 1000))
	_, err = pool.Exec(ctx, "UPDATE "+schema+".subscription_flows SET model_pinned_at=NULL")
	check(err)
	if out := callback("capture", capture, 200); out["alreadyConsumed"] != true {
		t.Fatal(out)
	}
	models, err := s.Users.SnapshotAgentModels(ctx, uid)
	check(err)
	if models[agent].(obj)["primary"] != "custom" {
		t.Fatal(models)
	}
	refresh := obj{"provider": "openai", "gatewayId": gateway, "agentId": agent, "credential": codexFixture}
	if out := callback("sync-back", refresh, 200); out["secretName"] != "byosub-User1-openai" {
		t.Fatal(out)
	}
	refresh["state"] = "needs_reauth"
	for _, observed := range []int{999, 1001} {
		refresh["observedAt"] = observed
		if out := callback("auth-state", refresh, 200); (out["noop"] == true) != (observed < 1000) {
			t.Fatal(out)
		}
	}
	if out := callback("sync-back", refresh, 200); out["noop"] != true {
		t.Fatal(out)
	}
	if out := request("GET", subscriptionPath+"connection", "", nil, 200); out["runtime"] != "ready" || out["providers"].(obj)["openai"].(obj)["status"] != "needs_reauth" {
		t.Fatal(out)
	}
	if out := sub("revoke", obj{"provider": "openai"}, 200); out["linked"] != false || out["stored"] != false {
		t.Fatal(out)
	}
	callback("capture", capture, 400)
	cred, err = s.Secrets.GetModelCredential(ctx, uid)
	check(err)
	if cred == nil || cred.Provider != "claude-cli" {
		t.Fatalf("unexpected fallback: %+v", cred)
	}
	sub("disconnect", anthropic, 200)
	request("POST", "/byosub-cred", gateway, lookup, 404)
	request("POST", "/byosub-cred-syncback", gateway, rotation, 404)
	if out := sub("verify", anthropic, 200); out["stored"] != true || out["linked"] != false {
		t.Fatal(out)
	}
	sub("revoke", anthropic, 200)
}

func TestCompatibleProviderResolvesOnce(t *testing.T) {
	ips := []netip.Addr{netip.MustParseAddr("2001:db8::25"), netip.MustParseAddr("192.0.2.25")}
	resolve := func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		if host != "models.example.org" || network != "ip" {
			t.Fatal("unexpected DNS name")
		}
		return ips, nil
	}
	base := "https://models.example.org:8443/v1"
	got, authority, host, err := compatibleEndpoint(t.Context(), base, resolve)
	if err != nil || got.String() != "https://192.0.2.25:8443/v1/models" || authority != "models.example.org:8443" || host != "models.example.org" {
		t.Fatal("provider binding failed")
	}
	ips = append(ips, netip.MustParseAddr("10.1.1.2"))
	if _, _, _, err := compatibleEndpoint(t.Context(), base, resolve); !errors.Is(err, errProbeHost) {
		t.Fatal("mixed destinations accepted")
	}
}

func testGatewayRotation(t *testing.T, s *platformstate.Store) {
	ctx := t.Context()
	store := brokers.PlatformStateTokenStore{Store: s}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const id, alias, agent = "gw-rotate", "gateway-model-key:gw-rotate:anthropic", "agent-model-token:gw-rotate:u1:anthropic:model"
	issue := func(key, secret string) string {
		t.Helper()
		token, err := store.IssueToken(ctx, brokers.IssueModelTokenInput{GatewayID: id, Provider: "anthropic", SecretName: secret, PointerKey: key, NowMs: 100, Policy: brokers.PendingHostedGrant().Policy})
		check(err)
		return token.Record.TokenHash
	}
	revoked := func(hash string, want bool) {
		t.Helper()
		grant, err := s.Access.GetModelBrokerToken(ctx, hash)
		check(err)
		if grant == nil || grant.Revoked != want {
			t.Fatalf("expected revoked=%v", want)
		}
	}
	pointer := func(key, hash string) {
		t.Helper()
		ptr, err := s.Access.GetModelBrokerGatewayToken(ctx, key)
		check(err)
		if hash == "" && ptr != nil || hash != "" && (ptr == nil || ptr.TokenHash != hash) {
			t.Fatalf("unexpected %s pointer", key)
		}
	}
	agentGrant := issue(agent, "agent-specific")
	const name = "gateway-model-key-" + id
	old, early := issue(id, name), issue(alias, name)
	current := issue(id, name)
	revoked(old, true)
	revoked(early, true)
	revoked(current, false)
	pointer(alias, "")
	pointer(id, current)
	early = issue(alias, name)
	for _, want := range []bool{true, false} {
		got, err := store.RevokeGatewayToken(ctx, id, "anthropic", 200)
		check(err)
		if got != want {
			t.Fatalf("revoked=%v want %v", got, want)
		}
	}
	revoked(current, true)
	revoked(early, true)
	revoked(agentGrant, false)
	pointer(alias, "")
	pointer(id, "")
	pointer(agent, agentGrant)
}
