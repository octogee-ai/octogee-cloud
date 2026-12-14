package mobilegateway

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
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
	enroll    *Enrollments
	aliases   map[string]string
	routes    map[string]string
	mutations map[string]*mutation
}

type mutation struct {
	method string
	params map[string]any
	finish func()
}

func newTransport(binding *Binding, broker Broker, rpc RPC, enroll *Enrollments, now func() time.Time, origin, basePath string, closeConn func(string)) *transport {
	t := &transport{broker: broker, rpc: rpc, enroll: enroll, now: now, binding: binding, basePath: basePath, publicURL: origin + basePath,
		closeConn: closeConn, aliases: map[string]string{}, routes: map[string]string{}, mutations: map[string]*mutation{}}
	t.timer = time.AfterFunc(10*time.Second, func() { closeConn("mobile-handshake-timeout") })
	return t
}

func (t *transport) stop() {
	t.timer.Stop()
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, m := range t.mutations {
		if m.finish != nil {
			m.finish()
		}
	}
}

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
		if err := checkNative(ctx, t.broker, t.rpc, t.enroll, binding, proof.Role); err != nil {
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
	id, _ := frame["id"].(string)
	t.mu.Lock()
	proof := t.proof
	m := t.mutations[id]
	delete(t.mutations, id)
	t.mu.Unlock()
	if m != nil {
		err := t.acceptMutation(ctx, m, frame, payload)
		if m.finish != nil {
			m.finish()
		}
		if err != nil {
			return nil, err
		}
	}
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
	t.routes = map[string]string{}
	t.mu.Unlock()
	if proof != nil && connected {
		return checkNative(ctx, t.broker, t.rpc, t.enroll, binding, proof.Role)
	}
	return nil
}

func (t *transport) acceptMutation(ctx context.Context, m *mutation, frame, payload map[string]any) error {
	t.mu.Lock()
	binding := t.binding
	t.mu.Unlock()
	if frame["ok"] != true || m.params["deviceId"] != binding.DeviceID {
		return nil
	}
	if m.method != "device.token.rotate" {
		return t.enroll.revoke(ctx, t.broker, binding.ID, 0)
	}
	token, isToken := payload["token"].(string)
	if payload["tokenDelivery"] == "withheld-cross-device" && payload["token"] == nil {
		return t.enroll.revoke(ctx, t.broker, binding.ID, 25*time.Millisecond)
	}
	rotatedAt, _ := integer(payload["rotatedAtMs"])
	if !isToken {
		return errors.New("Invalid native token rotation")
	}
	fields := map[string]any{"deviceId": binding.DeviceID}
	if m.params["role"] == "node" {
		fields["nodeTokenIssuedAtMs"] = rotatedAt
	} else {
		scopes := []string{}
		raw, _ := payload["scopes"].([]any)
		for _, s := range raw {
			if str, ok := s.(string); ok {
				scopes = append(scopes, str)
			}
		}
		fields["httpTokens"] = []HTTPToken{{Hash: Digest(token), Scopes: scopes, IssuedAtMs: rotatedAt}}
	}
	updated, err := t.broker.Call(ctx, "tokens", binding.ID, fields)
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.binding = updated
	t.mu.Unlock()
	return nil
}

func (t *transport) ObserveRequest(frame map[string]any) error {
	id, _ := frame["id"].(string)
	method, _ := frame["method"].(string)
	if id == "" || (method != "device.pair.remove" && method != "device.token.revoke" && method != "device.token.rotate") {
		return nil
	}
	params, _ := frame["params"].(map[string]any)
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.mutations) >= 64 {
		return errors.New("mobile-mutation-limit")
	}
	m := &mutation{method: method, params: params}
	if method == "device.token.rotate" && params["deviceId"] == t.binding.DeviceID {
		done := t.enroll.beginRotation(t.binding.ID)
		timer := time.AfterFunc(30*time.Second, func() {
			t.closeConn("mobile-rotation-timeout")
			done()
		})
		m.finish = func() {
			timer.Stop()
			done()
		}
	}
	if previous := t.mutations[id]; previous != nil && previous.finish != nil {
		previous.finish()
	}
	t.mutations[id] = m
	return nil
}

func sessionField(params map[string]any) string {
	if _, ok := params["sessionKey"].(string); ok {
		return "sessionKey"
	}
	if _, ok := params["key"].(string); ok {
		return "key"
	}
	return ""
}

func defaultAgent(sessionKey, deviceID, workspaceSlug string) string {
	if sessionKey == "main" {
		return "octogee-" + workspaceSlug + "-coach"
	}
	parts := strings.Split(sessionKey, ":")
	if len(parts) != 3 || parts[0] != "agent" || (parts[2] != "main" && parts[2] != "node-"+deviceID[:12]) {
		return ""
	}
	if parts[1] == "main" {
		return "octogee-" + workspaceSlug + "-coach"
	}
	return parts[1]
}

func (t *transport) PrepareRequest(ctx context.Context, frame map[string]any) (map[string]any, error) {
	params, _ := frame["params"].(map[string]any)
	t.mu.Lock()
	proof, binding := t.proof, t.binding
	t.mu.Unlock()
	field := sessionField(params)
	if params == nil || proof == nil || field == "" {
		return frame, nil
	}
	key := params[field].(string)
	agentID := defaultAgent(key, proof.DeviceID, binding.WorkspaceSlug)
	if agentID == "" {
		t.mu.Lock()
		if _, aliased := t.aliases[key]; aliased {
			t.aliases[key] = key
		}
		t.mu.Unlock()
		return frame, nil
	}
	t.mu.Lock()
	route, cached := t.routes[agentID]
	t.mu.Unlock()
	if !cached {
		resolved, err := t.broker.Call(ctx, "session", binding.ID, map[string]any{"agentId": agentID})
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(resolved.ResolvedSessionKey, "agent:"+agentID+":mattermost:") {
			return nil, errors.New("Invalid mobile conversation route")
		}
		route = resolved.ResolvedSessionKey
	}
	t.mu.Lock()
	if _, known := t.aliases[route]; len(t.aliases) >= 64 && !known {
		t.mu.Unlock()
		return nil, errors.New("Mobile conversation limit exceeded")
	}
	t.aliases[route] = key
	t.routes[agentID] = route
	t.mu.Unlock()
	nextParams := make(map[string]any, len(params)+1)
	for k, v := range params {
		nextParams[k] = v
	}
	nextParams[field] = route
	if params["agentId"] == "main" {
		nextParams["agentId"] = agentID
	}
	out := make(map[string]any, len(frame))
	for k, v := range frame {
		out[k] = v
	}
	out["params"] = nextParams
	return out, nil
}

func (t *transport) BasePath() string {
	return t.basePath
}

func (t *transport) ProjectFrame(frame map[string]any) map[string]any {
	payload, _ := frame["payload"].(map[string]any)
	t.mu.Lock()
	defer t.mu.Unlock()
	if payload == nil || len(t.aliases) == 0 {
		return frame
	}
	project := func(value map[string]any) map[string]any {
		out := make(map[string]any, len(value))
		for k, v := range value {
			out[k] = v
		}
		for _, field := range []string{"key", "sessionKey"} {
			if key, ok := value[field].(string); ok {
				if alias, aliased := t.aliases[key]; aliased {
					out[field] = alias
				}
			}
		}
		return out
	}
	result := project(payload)
	for _, field := range []string{"session", "sessionInfo"} {
		if info, ok := payload[field].(map[string]any); ok {
			result[field] = project(info)
		}
	}
	if sessions, ok := payload["sessions"].([]any); ok {
		projected := make([]any, len(sessions))
		for i, entry := range sessions {
			if session, ok := entry.(map[string]any); ok {
				projected[i] = project(session)
			} else {
				projected[i] = entry
			}
		}
		result["sessions"] = projected
	}
	out := make(map[string]any, len(frame))
	for k, v := range frame {
		out[k] = v
	}
	out["payload"] = result
	return out
}
