package mobilegateway

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"
)

type transport struct {
	mu        sync.Mutex
	broker    Broker
	rpc       RPC
	now       func() time.Time
	binding   *Binding
	proof     *ConnectProof
	handoff   bool
	connected bool
	basePath  string
	publicURL string
	closeConn func(reason string)
	timer     *time.Timer
}

func newTransport(binding *Binding, broker Broker, rpc RPC, now func() time.Time, origin, basePath string, closeConn func(string)) *transport {
	t := &transport{broker: broker, rpc: rpc, now: now, binding: binding, basePath: basePath, publicURL: origin + basePath, closeConn: closeConn}
	t.timer = time.AfterFunc(10*time.Second, func() { closeConn("mobile-handshake-timeout") })
	return t
}

func (t *transport) stop() { t.timer.Stop() }

func (t *transport) Role() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.proof == nil {
		return "node"
	}
	return t.proof.Role
}

func (t *transport) PrepareConnect(ctx context.Context, frame map[string]any, nonce string) (string, error) {
	proof, err := VerifyConnect(frame, nonce, t.now())
	if err != nil {
		return "", err
	}
	binding, err := t.broker.Call(ctx, "authorize", t.binding.ID, nil)
	if err != nil {
		return "", err
	}
	if binding.DeviceID != "" && !(proof.BootstrapToken != "" && binding.State == "reserved") {
		if proof.DeviceID != binding.DeviceID || proof.PublicKey != binding.PublicKey {
			return "", errors.New("mobile-key-mismatch")
		}
		if err := checkNative(ctx, t.broker, t.rpc, binding, proof.Role); err != nil {
			return "", err
		}
	} else {
		if proof.Role != "node" || proof.BootstrapToken == "" || binding.BootstrapHash != Digest(proof.BootstrapToken) {
			return "", errors.New("invalid-mobile-bootstrap")
		}
		if binding, err = t.broker.Call(ctx, "reserve", binding.ID, map[string]any{
			"deviceId": proof.DeviceID, "publicKey": proof.PublicKey, "bootstrapHash": Digest(proof.BootstrapToken),
		}); err != nil {
			return "", err
		}
	}
	t.mu.Lock()
	t.proof, t.binding, t.handoff = proof, binding, proof.BootstrapToken != ""
	t.mu.Unlock()
	raw, err := json.Marshal(frame)
	return string(raw), err
}

func (t *transport) AcceptFrame(ctx context.Context, frame map[string]any) (map[string]any, error) {
	payload, _ := frame["payload"].(map[string]any)
	t.mu.Lock()
	proof := t.proof
	t.mu.Unlock()
	if payload == nil || payload["type"] != "hello-ok" || proof == nil {
		return frame, nil
	}
	return t.hello(ctx, frame, payload, proof)
}

func operatorTokens(auth map[string]any) ([]HTTPToken, error) {
	candidates, _ := auth["deviceTokens"].([]any)
	if auth["role"] == "operator" && auth["deviceToken"] != nil {
		candidates = append(append([]any(nil), candidates...), auth)
	}
	tokens := []HTTPToken{}
	for _, c := range candidates {
		token, _ := c.(map[string]any)
		secret, isSecret := token["deviceToken"].(string)
		rawScopes, hasScopes := token["scopes"].([]any)
		if token["role"] != "operator" || !isSecret || !hasScopes {
			continue
		}
		issued, ok := integer(token["issuedAtMs"])
		if !ok || issued <= 0 {
			return nil, errors.New("Invalid native token issuance")
		}
		scopes := make([]string, 0, len(rawScopes))
		for _, s := range rawScopes {
			if str, ok := s.(string); ok {
				scopes = append(scopes, str)
			}
		}
		tokens = append(tokens, HTTPToken{Hash: Digest(secret), Scopes: scopes, IssuedAtMs: issued})
	}
	return tokens, nil
}

func (t *transport) hello(ctx context.Context, frame, payload map[string]any, proof *ConnectProof) (map[string]any, error) {
	auth, _ := payload["auth"].(map[string]any)
	if auth == nil {
		return nil, errors.New("Invalid native mobile hello")
	}
	tokens, err := operatorTokens(auth)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	binding, handoff := t.binding, t.handoff
	t.mu.Unlock()
	if _, hasDeviceToken := auth["deviceToken"].(string); handoff && (!hasDeviceToken || len(tokens) == 0) {
		time.AfterFunc(25*time.Millisecond, func() { t.closeConn("mobile-setup-interrupted") })
		return map[string]any{"type": "res", "id": frame["id"], "ok": false, "error": map[string]any{
			"code": "INVALID_REQUEST", "message": "Phone setup was interrupted. Create a new QR code.",
			"details": map[string]any{"code": "AUTH_BOOTSTRAP_TOKEN_INVALID"},
		}}, nil
	}
	if binding.State == "reserved" {
		issued, _ := integer(auth["issuedAtMs"])
		if binding, err = t.broker.Call(ctx, "commit", binding.ID, map[string]any{
			"deviceId": proof.DeviceID, "publicKey": proof.PublicKey, "httpTokens": tokens, "nodeTokenIssuedAtMs": issued,
		}); err != nil {
			return nil, err
		}
	}
	if proof.Role == "operator" {
		if binding, err = t.broker.Call(ctx, "active", binding.ID, map[string]any{"deviceId": proof.DeviceID}); err != nil {
			return nil, err
		}
	}
	t.mu.Lock()
	t.binding, t.connected = binding, true
	t.mu.Unlock()
	t.timer.Stop()
	projected := make(map[string]any, len(payload)+2)
	for k, v := range payload {
		projected[k] = v
	}
	projected["controlUiBasePath"] = t.basePath
	projected["controlUiUrl"] = t.publicURL
	out := make(map[string]any, len(frame))
	for k, v := range frame {
		out[k] = v
	}
	out["payload"] = projected
	return out, nil
}

func (t *transport) Authorize(ctx context.Context) error {
	t.mu.Lock()
	id, proof, connected := t.binding.ID, t.proof, t.connected
	t.mu.Unlock()
	binding, err := t.broker.Call(ctx, "authorize", id, nil)
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.binding = binding
	t.mu.Unlock()
	if proof != nil && connected {
		return checkNative(ctx, t.broker, t.rpc, binding, proof.Role)
	}
	return nil
}
