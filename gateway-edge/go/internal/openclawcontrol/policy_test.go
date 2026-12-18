package openclawcontrol

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/rollroster"
)

func TestSanitizeServerFrameKeepsAnEmptyOperatorScopeListAsAList(t *testing.T) {
	frame := map[string]any{
		"type": "res",
		"id":   "connect-1",
		"ok":   true,
		"payload": map[string]any{
			"type": "hello-ok",
			"auth": map[string]any{"role": "operator", "scopes": []any{}, "deviceToken": "device-secret"},
		},
	}

	var got struct {
		Payload struct {
			Auth map[string]json.RawMessage `json:"auth"`
		} `json:"payload"`
	}
	if err := json.Unmarshal([]byte(SanitizeServerFrame(frame, nil)), &got); err != nil {
		t.Fatal(err)
	}
	if scopes := string(got.Payload.Auth["scopes"]); scopes != "[]" {
		t.Fatalf("auth.scopes = %s, want []", scopes)
	}
	if _, ok := got.Payload.Auth["deviceToken"]; ok {
		t.Fatalf("auth kept deviceToken: %v", got.Payload.Auth)
	}
}

func TestSanitizeServerFrameMeasuresScopesInUTF16Units(t *testing.T) {
	cases := []struct {
		name  string
		scope string
		kept  bool
	}{
		{"128 two-byte characters", strings.Repeat("é", 128), true},
		{"129 two-byte characters", strings.Repeat("é", 129), false},
		{"64 astral characters", strings.Repeat("😀", 64), true},
		{"65 astral characters", strings.Repeat("😀", 65), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			frame := map[string]any{
				"type": "res",
				"id":   "connect-1",
				"ok":   true,
				"payload": map[string]any{
					"type": "hello-ok",
					"auth": map[string]any{"role": "operator", "scopes": []any{tc.scope}},
				},
			}
			var got struct {
				Payload map[string]json.RawMessage `json:"payload"`
			}
			if err := json.Unmarshal([]byte(SanitizeServerFrame(frame, nil)), &got); err != nil {
				t.Fatal(err)
			}
			if _, kept := got.Payload["auth"]; kept != tc.kept {
				t.Fatalf("auth kept = %v, want %v", kept, tc.kept)
			}
		})
	}
}

func TestResourceLimiterIsolationAndBounds(t *testing.T) {
	limiter := NewResourceLimiter()
	id := ResourceIdentity{UID: "uid-owner", GatewayID: "walter", SessionID: "session-1"}

	relSock1, ok := limiter.AcquireSocket(id)
	if !ok {
		t.Fatal("first socket refused")
	}
	relSock2, ok := limiter.AcquireSocket(id)
	if !ok {
		t.Fatal("second socket refused")
	}
	if _, ok := limiter.AcquireSocket(id); ok {
		t.Fatal("expected third socket refused")
	}

	var streamReleases []func()
	for i := 0; i < DefaultMaxDesktopStreams; i++ {
		rel, ok := limiter.AcquireDesktopStream(id)
		if !ok {
			t.Fatalf("desktop stream %d refused", i)
		}
		streamReleases = append(streamReleases, rel)
	}
	if _, ok := limiter.AcquireDesktopStream(id); ok {
		t.Fatal("expected 9th desktop stream refused")
	}
	relSock1()
	relSock2()
	if _, ok := limiter.AcquireDesktopStream(id); ok {
		t.Fatal("releasing sockets must not free desktop stream capacity")
	}
	streamReleases[0]()
	if rel, ok := limiter.AcquireDesktopStream(id); !ok {
		t.Fatal("expected desktop stream after release")
	} else {
		rel()
	}
	if rel, ok := limiter.AcquireSocket(id); !ok {
		t.Fatal("expected socket after release")
	} else {
		rel()
	}

	for _, other := range []ResourceIdentity{
		{UID: "other", GatewayID: "walter", SessionID: "session-1"},
		{UID: "uid-owner", GatewayID: "other", SessionID: "session-1"},
		{UID: "uid-owner", GatewayID: "walter", SessionID: "other"},
	} {
		var rels []func()
		for i := 0; i < DefaultMaxDesktopStreams; i++ {
			rel, ok := limiter.AcquireDesktopStream(other)
			if !ok {
				t.Fatalf("isolated identity %+v refused at %d", other, i)
			}
			rels = append(rels, rel)
		}
		for _, r := range rels {
			r()
		}
	}

	var reqReleases []func()
	for i := 0; i < DefaultMaxInFlight; i++ {
		rel, ok := limiter.AcquireRequest(id)
		if !ok {
			t.Fatalf("in-flight request %d refused", i)
		}
		reqReleases = append(reqReleases, rel)
	}
	if _, ok := limiter.AcquireRequest(id); ok {
		t.Fatal("expected 65th in-flight request refused")
	}
	for _, r := range reqReleases {
		r()
	}

	now := time.Unix(100, 0)
	mutLimiter := NewResourceLimiter()
	mutLimiter.now = func() time.Time { return now }
	mutLimiter.mutationLimit = 1
	mutLimiter.mutationWindow = time.Second
	if !mutLimiter.ConsumeMutation(id) || mutLimiter.ConsumeMutation(id) {
		t.Fatal("mutation window did not limit at 1")
	}
	now = now.Add(time.Second)
	if !mutLimiter.ConsumeMutation(id) {
		t.Fatal("mutation window did not reset after window elapsed")
	}
}

func TestWorkspaceServingResolverAndDenial(t *testing.T) {
	if WorkspaceServingDenial(ServingStateServing) != "" ||
		WorkspaceServingDenial(ServingStateNotServing) != "workspace-not-serving" ||
		WorkspaceServingDenial(ServingStateRosterLoading) != "roster-loading" {
		t.Fatal("unexpected WorkspaceServingDenial mapping")
	}

	if got := NewWorkspaceServingResolver("shared", func() string { return "" }, nil)(); got != ServingStateServing {
		t.Fatalf("shared gateway state = %q, want serving", got)
	}
	if got := NewWorkspaceServingResolver("isolated", func() string { return "owner" }, nil)(); got != ServingStateRosterLoading {
		t.Fatalf("nil store state = %q, want roster-loading", got)
	}

	var push func([]rollroster.RosterEntry)
	unloadedStore := rollroster.NewStore(rollroster.StoreOptions{
		Subscribe: func(onDocs func([]rollroster.RosterEntry), _ func(error)) func() {
			push = onDocs
			return func() {}
		},
	})
	defer unloadedStore.Stop()

	owner := "owner"
	resolve := NewWorkspaceServingResolver("isolated", func() string { return owner }, unloadedStore)
	if got := resolve(); got != ServingStateRosterLoading {
		t.Fatalf("unloaded store state = %q, want roster-loading", got)
	}

	push([]rollroster.RosterEntry{{UID: "owner", State: rollroster.StateServing, Epoch: 1}})
	if got := resolve(); got != ServingStateServing {
		t.Fatalf("serving owner state = %q, want serving", got)
	}
	push([]rollroster.RosterEntry{{UID: "owner", State: rollroster.StateQuiescing, Epoch: 2}})
	if got := resolve(); got != ServingStateNotServing {
		t.Fatalf("quiescing owner state = %q, want not-serving", got)
	}
	push([]rollroster.RosterEntry{{UID: "owner", State: rollroster.StateMigrating, Epoch: 3}})
	if got := resolve(); got != ServingStateNotServing {
		t.Fatalf("migrating owner state = %q, want not-serving", got)
	}
	owner = ""
	push([]rollroster.RosterEntry{{UID: "owner", State: rollroster.StateServing, Epoch: 4}})
	if got := resolve(); got != ServingStateNotServing {
		t.Fatalf("unclaimed owner state = %q, want not-serving", got)
	}
}

func TestRewriteTrustedConnectAndSanitizeServerFrame(t *testing.T) {
	if got := ChallengeNonce(map[string]any{"type": "event", "event": "connect.challenge", "payload": map[string]any{"nonce": "n"}}); got != "n" {
		t.Fatalf("ChallengeNonce = %q, want n", got)
	}
	if got := ChallengeNonce(map[string]any{"type": "event", "event": "other", "payload": map[string]any{"nonce": "n"}}); got != "" {
		t.Fatalf("ChallengeNonce non-challenge = %q, want empty", got)
	}

	browserConnect := map[string]any{
		"type":   "req",
		"id":     "browser-connect",
		"method": "connect",
		"params": map[string]any{
			"client": map[string]any{"id": "untrusted-browser", "mode": "cli", "instanceId": "5adcb01f-bef1-4b3a-9dd9-b11951926f30"},
			"role":   "node",
			"scopes": []any{"stolen.scope"},
			"auth":   map[string]any{"token": "browser-token"},
			"device": map[string]any{"id": "browser-device", "signature": "browser-signature"},
		},
	}

	sharedRaw, ok := RewriteTrustedConnect(browserConnect, "nonce-1", ConnectIdentity{Mode: "shared-operator", GatewayToken: "server-gateway-token"}, "linux")
	if !ok || strings.Contains(sharedRaw, "browser-token") || strings.Contains(sharedRaw, `"device"`) {
		t.Fatalf("unexpected shared connect rewrite: ok=%v raw=%s", ok, sharedRaw)
	}
	var sharedObj struct {
		Params struct {
			Client map[string]any `json:"client"`
			Role   string         `json:"role"`
			Scopes []string       `json:"scopes"`
			Auth   map[string]any `json:"auth"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(sharedRaw), &sharedObj); err != nil {
		t.Fatal(err)
	}
	if sharedObj.Params.Client["id"] != "gateway-client" || sharedObj.Params.Client["mode"] != "backend" ||
		sharedObj.Params.Role != "operator" || !reflect.DeepEqual(sharedObj.Params.Scopes, openclawrpc.FullOperatorScopes) ||
		sharedObj.Params.Auth["token"] != "server-gateway-token" {
		t.Fatalf("unexpected shared params: %+v", sharedObj.Params)
	}

	dev, err := openclawrpc.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	perUserRaw, ok := RewriteTrustedConnect(browserConnect, "nonce-1", ConnectIdentity{Mode: "per-user", Device: dev, Scopes: []string{"operator.read", "operator.write"}}, "linux")
	if !ok || strings.Contains(perUserRaw, "browser-token") || strings.Contains(perUserRaw, "stolen.scope") || strings.Contains(perUserRaw, "browser-device") || strings.Contains(perUserRaw, `"auth"`) {
		t.Fatalf("unexpected per-user connect rewrite: ok=%v raw=%s", ok, perUserRaw)
	}
	var perUserObj struct {
		Params struct {
			Client map[string]any                  `json:"client"`
			Device openclawrpc.SignedDevicePayload `json:"device"`
		} `json:"params"`
	}
	if err := json.Unmarshal([]byte(perUserRaw), &perUserObj); err != nil {
		t.Fatal(err)
	}
	if perUserObj.Params.Client["instanceId"] != "5adcb01f-bef1-4b3a-9dd9-b11951926f30" {
		t.Fatalf("lost valid instanceId: %+v", perUserObj.Params.Client)
	}
	payload := openclawrpc.BuildDeviceAuthPayloadV3(openclawrpc.DeviceAuthPayloadV3Params{
		DeviceID:   perUserObj.Params.Device.ID,
		ClientID:   openclawrpc.OpenClawControlUIClientID,
		ClientMode: openclawrpc.OpenClawControlUIClientMode,
		Role:       "operator",
		Scopes:     []string{"operator.read", "operator.write"},
		SignedAtMs: perUserObj.Params.Device.SignedAt,
		Nonce:      "nonce-1",
		Platform:   "linux",
	})
	block, _ := pem.Decode([]byte(dev.PublicKeyPEM))
	pubAny, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(perUserObj.Params.Device.Signature)
	if err != nil || !ed25519.Verify(pubAny.(ed25519.PublicKey), []byte(payload), sigBytes) {
		t.Fatalf("per-user device signature invalid: err=%v", err)
	}

	for _, badID := range []any{nil, map[string]any{}, "", strings.Repeat("x", 257), "browser\ninstance"} {
		badFrame := map[string]any{
			"type": "req", "id": "c1", "method": "connect",
			"params": map[string]any{"client": map[string]any{"instanceId": badID}},
		}
		raw, ok := RewriteTrustedConnect(badFrame, "nonce-1", ConnectIdentity{Mode: "per-user", Device: dev, Scopes: []string{}}, "linux")
		if !ok {
			t.Fatal("expected rewrite success with dropped malformed instanceId")
		}
		var out map[string]any
		_ = json.Unmarshal([]byte(raw), &out)
		if _, has := out["params"].(map[string]any)["client"].(map[string]any)["instanceId"]; has {
			t.Fatalf("kept malformed instanceId %v", badID)
		}
	}

	recoveryScope := strings.Repeat("r", 41) + "_-"
	sanitized := SanitizeServerFrame(map[string]any{
		"type": "res", "id": "connect", "ok": true,
		"payload": map[string]any{
			"type":   "hello-ok",
			"nested": "prefix-server-gateway-token-suffix",
			"auth": map[string]any{
				"role":                     "operator",
				"scopes":                   []any{"operator.read", "operator.write"},
				"recoveryScope":            recoveryScope,
				"recoveryMigrationAllowed": true,
				"token":                    "server-gateway-token",
				"deviceToken":              "private-device-token",
			},
		},
	}, []string{"server-gateway-token", "private-device-token"})
	if strings.Contains(sanitized, "server-gateway-token") || strings.Contains(sanitized, "private-device-token") || !strings.Contains(sanitized, "[redacted]") {
		t.Fatalf("credentials leaked in sanitized frame: %s", sanitized)
	}
	var sanObj map[string]any
	_ = json.Unmarshal([]byte(sanitized), &sanObj)
	authOut := sanObj["payload"].(map[string]any)["auth"].(map[string]any)
	if authOut["recoveryScope"] != recoveryScope || authOut["recoveryMigrationAllowed"] != nil {
		t.Fatalf("unexpected sanitized auth: %v", authOut)
	}

	for _, badScope := range []any{nil, 42, "", "private\nidentity", strings.Repeat("x", 257), strings.Repeat("x", 42), strings.Repeat("x", 42) + "!"} {
		out := SanitizeServerFrame(map[string]any{
			"payload": map[string]any{
				"type": "hello-ok",
				"auth": map[string]any{"role": "operator", "scopes": []any{"operator.read"}, "recoveryScope": badScope},
			},
		}, nil)
		var parsed map[string]any
		_ = json.Unmarshal([]byte(out), &parsed)
		if _, has := parsed["payload"].(map[string]any)["auth"].(map[string]any)["recoveryScope"]; has {
			t.Fatalf("kept malformed recoveryScope %v", badScope)
		}
	}
}

func TestDesktopObserverTicketsValidation(t *testing.T) {
	now := time.Unix(1_000, 0)
	tickets := NewDesktopObserverTickets(func() time.Time { return now })
	sess := Session{SessionID: "session-a", GatewayID: "walter", RevisionID: "r1"}
	frame, err := tickets.Project(map[string]any{
		"type": "res", "ok": true,
		"payload": map[string]any{"transport": "rfb", "wsPath": "/desktop/observe?token=upstream-token", "expiresAtMs": float64(20_000 * 1000)},
	}, sess)
	if err != nil {
		t.Fatal(err)
	}
	wsPath := frame["payload"].(map[string]any)["wsPath"].(string)
	tok := strings.SplitN(wsPath, "?token=", 2)[1]

	if _, ok := tickets.Redeem(tok, Session{SessionID: "other", GatewayID: "walter", RevisionID: "r1"}); ok {
		t.Fatal("redeemed with mismatched sessionId")
	}
	if _, ok := tickets.Redeem(tok, Session{SessionID: "session-a", GatewayID: "other", RevisionID: "r1"}); ok {
		t.Fatal("redeemed with mismatched gatewayId")
	}
	if _, ok := tickets.Redeem(tok, Session{SessionID: "session-a", GatewayID: "walter", RevisionID: "r2"}); ok {
		t.Fatal("redeemed with mismatched revisionId")
	}
	if got, ok := tickets.Redeem(tok, sess); !ok || got != "/desktop/observe?token=upstream-token" {
		t.Fatalf("expected valid redemption, got %q %v", got, ok)
	}
	if _, ok := tickets.Redeem(tok, sess); ok {
		t.Fatal("expected single-use ticket")
	}

	for _, badWSPath := range []string{
		"https://evil.test/desktop/observe?token=x",
		"/other?token=x",
		"/desktop/observe?token=x&extra=y",
	} {
		_, err := tickets.Project(map[string]any{
			"type": "res", "ok": true,
			"payload": map[string]any{"transport": "rfb", "wsPath": badWSPath, "expiresAtMs": float64(20_000 * 1000)},
		}, sess)
		if err == nil {
			t.Fatalf("expected invalid wsPath %q to fail", badWSPath)
		}
	}
}
