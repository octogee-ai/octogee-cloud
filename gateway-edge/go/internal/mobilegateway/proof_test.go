package mobilegateway

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
)

type phoneKey struct {
	priv     ed25519.PrivateKey
	deviceID string
	public   string
}

func newPhoneKey(t *testing.T) phoneKey {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(pub)
	return phoneKey{priv: priv, deviceID: hex.EncodeToString(sum[:]), public: base64.RawURLEncoding.EncodeToString(pub)}
}

func (k phoneKey) sign(payload string) string {
	return base64.RawURLEncoding.EncodeToString(ed25519.Sign(k.priv, []byte(payload)))
}

func connectFrame(k phoneKey, role, nonce string, signedAt time.Time) map[string]any {
	mode := "node"
	if role == "operator" {
		mode = "ui"
	}
	client := map[string]any{"id": "openclaw-ios", "version": "test", "mode": mode, "platform": "ios", "deviceFamily": "iPhone"}
	payload := openclawrpc.BuildDeviceAuthPayloadV3(openclawrpc.DeviceAuthPayloadV3Params{
		DeviceID: k.deviceID, ClientID: "openclaw-ios", ClientMode: mode, Role: role, SignedAtMs: signedAt.UnixMilli(),
		Token: "bootstrap", Nonce: nonce, Platform: "ios", DeviceFamily: "iPhone",
	})
	return map[string]any{
		"type": "req", "id": "connect", "method": "connect",
		"params": map[string]any{
			"minProtocol": float64(4), "maxProtocol": float64(4), "client": client, "role": role, "scopes": []any{},
			"auth": map[string]any{"bootstrapToken": "bootstrap"},
			"device": map[string]any{
				"id": k.deviceID, "publicKey": k.public, "signature": k.sign(payload),
				"signedAt": float64(signedAt.UnixMilli()), "nonce": nonce,
			},
		},
	}
}

func params(f map[string]any) map[string]any { return f["params"].(map[string]any) }
func device(f map[string]any) map[string]any { return params(f)["device"].(map[string]any) }

func TestVerifyConnectAcceptsTheSignedPhoneKey(t *testing.T) {
	k := newPhoneKey(t)
	now := time.Now()
	proof, err := VerifyConnect(connectFrame(k, "node", "challenge", now), "challenge", now)
	if err != nil {
		t.Fatal(err)
	}
	if proof.DeviceID != k.deviceID || proof.PublicKey != k.public || proof.Role != "node" || proof.BootstrapToken != "bootstrap" || proof.Token != "" {
		t.Fatalf("proof %+v", proof)
	}
}

func TestVerifyConnectAcceptsTheCompatibilitySignatureOnlyForItsSignedRole(t *testing.T) {
	k := newPhoneKey(t)
	now := time.Now()
	f := connectFrame(k, "node", "challenge", now)
	device(f)["signature"] = k.sign(strings.Join([]string{"v2", k.deviceID, "openclaw-ios", "node", "node", "", strconv.FormatInt(now.UnixMilli(), 10), "bootstrap", "challenge"}, "|"))
	if _, err := VerifyConnect(f, "challenge", now); err != nil {
		t.Fatal(err)
	}
	params(f)["role"] = "operator"
	params(f)["client"].(map[string]any)["mode"] = "ui"
	if _, err := VerifyConnect(f, "challenge", now); err == nil {
		t.Fatal("a signature for the node role admitted an operator")
	}
}

func TestVerifyConnectRefusesForgedOrOutOfContractProofs(t *testing.T) {
	now := time.Now()
	other := newPhoneKey(t)
	for name, mutate := range map[string]func(f map[string]any){
		"forged signature":         func(f map[string]any) { device(f)["signature"] = strings.Repeat("A", 86) },
		"device id of another key": func(f map[string]any) { device(f)["id"] = strings.Repeat("a", 64) },
		"another key's public key": func(f map[string]any) { device(f)["publicKey"] = other.public },
		"signed by another device": func(f map[string]any) {
			device(f)["signature"] = connectFrame(other, "node", "challenge", now)["params"].(map[string]any)["device"].(map[string]any)["signature"]
		},
		"replayed challenge":       func(f map[string]any) { device(f)["nonce"] = "earlier" },
		"expired signature":        func(f map[string]any) { device(f)["signedAt"] = float64(now.Add(-3 * time.Minute).UnixMilli()) },
		"unsupported protocol":     func(f map[string]any) { params(f)["maxProtocol"] = float64(3) },
		"node with scopes":         func(f map[string]any) { params(f)["scopes"] = []any{"operator.admin"} },
		"unknown role":             func(f map[string]any) { params(f)["role"] = "service" },
		"desktop client as a node": func(f map[string]any) { params(f)["client"].(map[string]any)["id"] = "openclaw-control-ui" },
		"android id on ios":        func(f map[string]any) { params(f)["client"].(map[string]any)["id"] = "openclaw-android" },
		"null credential": func(f map[string]any) {
			params(f)["auth"] = map[string]any{"bootstrapToken": "bootstrap", "token": nil}
		},
		"credential with separator": func(f map[string]any) { params(f)["auth"] = map[string]any{"bootstrapToken": "boot|strap"} },
		"not a connect request":     func(f map[string]any) { f["method"] = "health" },
	} {
		t.Run(name, func(t *testing.T) {
			k := newPhoneKey(t)
			f := connectFrame(k, "node", "challenge", now)
			mutate(f)
			if _, err := VerifyConnect(f, "challenge", now); err == nil {
				t.Fatal("accepted")
			}
		})
	}
	k := newPhoneKey(t)
	if _, err := VerifyConnect(connectFrame(k, "node", "", now), "", now); err == nil {
		t.Fatal("accepted a connect without a challenge")
	}
}
