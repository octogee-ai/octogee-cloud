package mobilegateway

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
)

const (
	enrollmentID = "2b7d671e-180d-4dab-a486-5224ad783155"
	setupPath    = "/api/g/walter/openclaw/mobile/" + enrollmentID + "/setup"
	setupURL     = "wss://api.example.test/g/walter/openclaw/mobile/" + enrollmentID
	bootstrap    = "native-setup-bootstrap-token"
)

type fakeBroker struct {
	mu      sync.Mutex
	binding Binding
	calls   []string
	fields  []map[string]any
	failure string
}

func (b *fakeBroker) Call(_ context.Context, op, id string, fields map[string]any) (*Binding, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.calls = append(b.calls, op)
	b.fields = append(b.fields, fields)
	if b.failure != "" {
		return nil, errors.New(b.failure)
	}
	if id != b.binding.ID {
		return nil, errors.New("mobile-broker-404")
	}
	out := b.binding
	if op == "issued" {
		out.BootstrapHash = fields["bootstrapHash"].(string)
		out.SetupExpiresAt = fields["setupExpiresAt"].(int64)
	}
	return &out, nil
}

type setupFixture struct {
	broker   *fakeBroker
	reply    map[string]any
	payload  map[string]any
	rpcCalls []map[string]any
	env      map[string]string
	now      time.Time
}

func newSetupFixture() *setupFixture {
	now := time.Now()
	expires := float64(now.Add(5 * time.Minute).UnixMilli())
	return &setupFixture{
		broker:  &fakeBroker{binding: Binding{ID: enrollmentID, UID: "owner", GatewayID: "walter", WorkspaceSlug: "walter", State: "pending", HTTPTokens: []HTTPToken{}}},
		payload: map[string]any{"url": setupURL, "bootstrapToken": bootstrap, "expiresAtMs": expires},
		reply:   map[string]any{"qrDataUrl": "data:image/png;base64,AAAA", "expiresAtMs": expires, "access": "full"},
		env: map[string]string{
			"GATEWAY_CLASS": "isolated", "OPENCLAW_CONTROL_IDENTITY": "per-user", "API_PUBLIC_URL": "https://api.example.test/",
		},
		now: now,
	}
}

func (f *setupFixture) serve(uid, path string) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(f.payload)
	f.reply["setupCode"] = base64.RawURLEncoding.EncodeToString(raw)
	h := NewSetupHandler(Options{
		GatewayID: "walter",
		Getenv:    func(k string) string { return f.env[k] },
		Broker:    f.broker,
		RPC: func(_ context.Context, method string, params map[string]any) (json.RawMessage, error) {
			if method != "device.pair.setupCode" {
				return nil, errors.New("unexpected " + method)
			}
			f.rpcCalls = append(f.rpcCalls, params)
			return json.Marshal(f.reply)
		},
		Now: func() time.Time { return f.now },
	})
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader("{}"))
	if uid != "" {
		req = req.WithContext(auth.WithAuthenticatedUser(req.Context(), uid, nil))
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func (f *setupFixture) issued() bool {
	for _, op := range f.broker.calls {
		if op == "issued" {
			return true
		}
	}
	return false
}

func TestSetupIssuesANativeSetupCodeForTheEnrollmentOwner(t *testing.T) {
	f := newSetupFixture()
	rec := f.serve("owner", setupPath)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status %d headers %v body %s", rec.Code, rec.Header(), rec.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	want := map[string]any{"id": enrollmentID, "gatewayId": "walter", "setupCode": f.reply["setupCode"], "qrDataUrl": "data:image/png;base64,AAAA", "expiresAt": f.reply["expiresAtMs"]}
	if !reflect.DeepEqual(body, want) {
		t.Fatalf("body %v, want %v", body, want)
	}
	if !reflect.DeepEqual(f.rpcCalls, []map[string]any{{"publicUrl": setupURL, "includeQr": true}}) {
		t.Fatalf("setup code request %v", f.rpcCalls)
	}
	sum := sha256.Sum256([]byte(bootstrap))
	if !reflect.DeepEqual(f.broker.calls, []string{"inspect", "issued"}) ||
		!reflect.DeepEqual(f.broker.fields[1], map[string]any{"bootstrapHash": hex.EncodeToString(sum[:]), "setupExpiresAt": int64(f.reply["expiresAtMs"].(float64))}) {
		t.Fatalf("broker calls %v %v", f.broker.calls, f.broker.fields)
	}
}

func TestSetupRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		uid    string
		path   string
		mutate func(f *setupFixture)
		status int
		error  string
	}{
		"unauthenticated":               {path: setupPath, status: 401},
		"another user's enrollment":     {uid: "intruder", path: setupPath, status: 403, error: "mobile-setup-forbidden"},
		"enrollment already set up":     {uid: "owner", path: setupPath, mutate: func(f *setupFixture) { f.broker.binding.BootstrapHash = strings.Repeat("a", 64) }, status: 403, error: "mobile-setup-forbidden"},
		"enrollment already paired":     {uid: "owner", path: setupPath, mutate: func(f *setupFixture) { f.broker.binding.State = "active" }, status: 403, error: "mobile-setup-forbidden"},
		"enrollment reserved by device": {uid: "owner", path: setupPath, mutate: func(f *setupFixture) { f.broker.binding.State = "reserved" }, status: 403, error: "mobile-setup-forbidden"},
		"another gateway":               {uid: "owner", path: "/api/g/other/openclaw/mobile/" + enrollmentID + "/setup", status: 404, error: "mobile-unavailable"},
		"malformed enrollment":          {uid: "owner", path: "/api/g/walter/openclaw/mobile/not-an-id/setup", status: 404, error: "mobile-unavailable"},
		"shared gateway":                {uid: "owner", path: setupPath, mutate: func(f *setupFixture) { f.env["GATEWAY_CLASS"] = "shared" }, status: 404, error: "mobile-unavailable"},
		"no per-user identity":          {uid: "owner", path: setupPath, mutate: func(f *setupFixture) { delete(f.env, "OPENCLAW_CONTROL_IDENTITY") }, status: 404, error: "mobile-unavailable"},
		"plain HTTP public origin":      {uid: "owner", path: setupPath, mutate: func(f *setupFixture) { f.env["API_PUBLIC_URL"] = "http://api.example.test" }, status: 500},
		"expired setup":                 {uid: "owner", path: setupPath, mutate: func(f *setupFixture) { f.reply["expiresAtMs"] = float64(1); f.payload["expiresAtMs"] = float64(1) }, status: 500},
		"mismatched expiry":             {uid: "owner", path: setupPath, mutate: func(f *setupFixture) { f.reply["expiresAtMs"] = f.reply["expiresAtMs"].(float64) + 1 }, status: 500},
		"limited access":                {uid: "owner", path: setupPath, mutate: func(f *setupFixture) { f.reply["access"] = "limited" }, status: 500},
		"downgraded access":             {uid: "owner", path: setupPath, mutate: func(f *setupFixture) { f.reply["accessDowngraded"] = true }, status: 500},
		"code for another url":          {uid: "owner", path: setupPath, mutate: func(f *setupFixture) { f.payload["url"] = "wss://elsewhere.test/" }, status: 500},
		"short bootstrap token":         {uid: "owner", path: setupPath, mutate: func(f *setupFixture) { f.payload["bootstrapToken"] = "short" }, status: 500},
		"qr that is not a png":          {uid: "owner", path: setupPath, mutate: func(f *setupFixture) { f.reply["qrDataUrl"] = "https://elsewhere.test/qr" }, status: 500},
		"broker unavailable":            {uid: "owner", path: setupPath, mutate: func(f *setupFixture) { f.broker.failure = "dial tcp 10.0.0.7:3001: connection refused" }, status: 500},
	} {
		t.Run(name, func(t *testing.T) {
			f := newSetupFixture()
			if tc.mutate != nil {
				tc.mutate(f)
			}
			rec := f.serve(tc.uid, tc.path)
			if rec.Code != tc.status {
				t.Fatalf("status %d, want %d: %s", rec.Code, tc.status, rec.Body)
			}
			if tc.status == 500 && strings.TrimSpace(rec.Body.String()) != `{"error":"mobile-setup-failed"}` {
				t.Fatalf("body %s", rec.Body)
			}
			if tc.error != "" && !strings.Contains(rec.Body.String(), `"error":"`+tc.error+`"`) {
				t.Fatalf("body %s, want error %s", rec.Body, tc.error)
			}
			if f.issued() {
				t.Fatal("setup was recorded as issued")
			}
			if tc.status != 500 && len(f.rpcCalls) != 0 {
				t.Fatalf("setup code requested: %v", f.rpcCalls)
			}
		})
	}
}

func TestHTTPBrokerSendsTheEnrollmentAndValidatesTheAnswer(t *testing.T) {
	var got struct {
		path string
		body map[string]any
	}
	answer := `{"id":"` + enrollmentID + `","uid":"owner","gatewayId":"walter","state":"pending","httpTokens":[]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got.path = r.URL.Path
		_ = json.Unmarshal(raw, &got.body)
		_, _ = io.WriteString(w, answer)
	}))
	defer srv.Close()
	env := map[string]string{"OPENCLAW_CONTROL_BROKER_URL": srv.URL, "GATEWAY_REVISION_ID": "rev-1", "OCTOGEE_API_SA_TOKEN_PATH": "/nonexistent"}
	broker := NewHTTPBroker("walter", func(k string) string { return env[k] })

	binding, err := broker.Call(context.Background(), "issued", enrollmentID, map[string]any{"bootstrapHash": "h", "setupExpiresAt": int64(5)})
	if err != nil || binding.UID != "owner" {
		t.Fatalf("binding %+v err %v", binding, err)
	}
	if got.path != "/internal/mobile-devices/issued" || !reflect.DeepEqual(got.body, map[string]any{"gatewayId": "walter", "revisionId": "rev-1", "id": enrollmentID, "bootstrapHash": "h", "setupExpiresAt": float64(5)}) {
		t.Fatalf("request %s %v", got.path, got.body)
	}
	for _, bad := range []string{
		`{"id":"` + enrollmentID + `","uid":"owner","gatewayId":"other","httpTokens":[]}`,
		`{"id":"3b7d671e-180d-4dab-a486-5224ad783155","uid":"owner","gatewayId":"walter","httpTokens":[]}`,
		`{"id":"` + enrollmentID + `","uid":"","gatewayId":"walter","httpTokens":[]}`,
		`{"id":"` + enrollmentID + `","uid":"owner","gatewayId":"walter"}`,
	} {
		answer = bad
		if _, err := broker.Call(context.Background(), "inspect", enrollmentID, nil); err == nil {
			t.Fatalf("accepted %s", bad)
		}
	}
}
