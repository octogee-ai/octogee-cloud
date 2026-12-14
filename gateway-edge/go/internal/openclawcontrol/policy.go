package openclawcontrol

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
)

type RpcCategory string

const (
	CategoryRead              RpcCategory = "read"
	CategoryConfigMutation    RpcCategory = "config_mutation"
	CategoryApprovalRead      RpcCategory = "approval_read"
	CategoryApprovalMutation  RpcCategory = "approval_mutation"
	CategoryToolsInvoke       RpcCategory = "tools_invoke"
	CategoryForbiddenMutation RpcCategory = "forbidden_mutation"
	CategoryUnknown           RpcCategory = "unknown"
)

type ConfigSnapshot struct {
	Raw  map[string]any
	Hash string
}

type RpcDecision struct {
	Allowed        bool
	Category       RpcCategory
	Reason         string
	Outbound       map[string]any
	ProposedConfig map[string]any
}

type InvariantContext struct {
	GatewayClass    string
	GatewayID       string
	APIOrigin       string
	ControlIdentity string
	OwnerUID        string
	WorkspaceSlug   string
}

type RpcPolicyContext struct {
	InstalledMethods map[string]bool
	InvariantContext InvariantContext
	CurrentConfig    *ConfigSnapshot
	ConfigFrozen     bool
}

var (
	readMethods = map[string]bool{
		"octogee.broker.inspect": true, "health": true, "status": true, "system.info": true,
		"gateway.identity.get": true, "config.get": true, "config.schema": true, "config.schema.lookup": true,
		"models.list": true, "agents.list": true, "channels.status": true, "tools.catalog": true,
		"tools.effective": true, "skills.status": true,
		"sessions.list": true, "sessions.describe": true, "sessions.preview": true, "sessions.catalog": true,
		"sessions.files.get": true, "chat.history": true, "chat.startup": true, "board.get": true,
		"question.list": true, "models.authStatus": true, "taskSuggestions.list": true, "progressCard.get": true,
		"tasks.list": true, "talk.catalog": true, "terminal.list": true, "plugins.list": true,
		"plugins.controlUi.list": true,
	}
	configMutationMethods = map[string]bool{"config.set": true, "config.apply": true, "config.patch": true}
	approvalReadMethods   = map[string]bool{
		"approval.history": true, "approval.get": true,
		"exec.approval.list": true, "plugin.approval.list": true, "openclaw.approval.list": true,
	}
	approvalMutationMethods = map[string]bool{
		"approval.resolve": true, "exec.approval.resolve": true, "plugin.approval.resolve": true,
	}
	blockedObjectKeys = map[string]bool{"__proto__": true, "prototype": true, "constructor": true}
	approvalKinds     = map[string]bool{"exec": true, "plugin": true, "system-agent": true}
	approvalDecisions = map[string]bool{"allow-once": true, "allow-always": true, "deny": true}
	arrayIndexRe      = regexp.MustCompile(`\[\d+\]\.`)
)

func RpcCategoryOf(method string) RpcCategory {
	if readMethods[method] {
		return CategoryRead
	}
	if configMutationMethods[method] {
		return CategoryConfigMutation
	}
	if approvalReadMethods[method] {
		return CategoryApprovalRead
	}
	if approvalMutationMethods[method] {
		return CategoryApprovalMutation
	}
	if method == "tools.invoke" {
		return CategoryToolsInvoke
	}
	return CategoryUnknown
}

func IsMutationCategory(cat RpcCategory) bool {
	return cat == CategoryConfigMutation || cat == CategoryApprovalMutation
}

func ParseJSON5Object(raw string) (map[string]any, error) {
	if len(raw) > 1_048_576 {
		return nil, errors.New("json5 payload too large")
	}
	var out map[string]any
	if json.Unmarshal([]byte(raw), &out) == nil && out != nil {
		return out, nil
	}
	norm := normalizeJSON5(raw)
	if err := json.Unmarshal([]byte(norm), &out); err != nil || out == nil {
		return nil, errors.New("invalid json5 object")
	}
	return out, nil
}

func normalizeJSON5(src string) string {
	var out bytes.Buffer
	n := len(src)
	i := 0
	for i < n {
		c := src[i]
		if c == '"' || c == '\'' {
			quote := c
			out.WriteByte('"')
			i++
			for i < n {
				ch := src[i]
				if ch == '\\' && i+1 < n {
					next := src[i+1]
					if next == '\n' {
						i += 2
						continue
					}
					if next == '\r' && i+2 < n && src[i+2] == '\n' {
						i += 3
						continue
					}
					if quote == '\'' && next == '\'' {
						out.WriteByte('\'')
						i += 2
						continue
					}
					out.WriteByte(ch)
					out.WriteByte(next)
					i += 2
					continue
				}
				if ch == quote {
					i++
					break
				}
				if quote == '\'' && ch == '"' {
					out.WriteString(`\"`)
					i++
					continue
				}
				out.WriteByte(ch)
				i++
			}
			out.WriteByte('"')
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '/' {
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			} else {
				i = n
			}
			continue
		}
		if c == ',' {
			j := i + 1
			for j < n && (src[j] == ' ' || src[j] == '\t' || src[j] == '\n' || src[j] == '\r') {
				j++
			}
			if j < n && (src[j] == '}' || src[j] == ']') {
				i++
				continue
			}
		}
		if isIdentStart(c) {
			j := i + 1
			for j < n && isIdentCont(src[j]) {
				j++
			}
			word := src[i:j]
			k := j
			for k < n && (src[k] == ' ' || src[k] == '\t' || src[k] == '\n' || src[k] == '\r') {
				k++
			}
			if k < n && src[k] == ':' {
				out.WriteByte('"')
				out.WriteString(word)
				out.WriteByte('"')
				i = j
				continue
			}
		}
		out.WriteByte(c)
		i++
	}
	return out.String()
}

func isIdentStart(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || c == '_' || c == '$'
}

func isIdentCont(c byte) bool {
	return isIdentStart(c) || (c >= '0' && c <= '9')
}

func cloneAny(v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, val := range x {
			m[k] = cloneAny(val)
		}
		return m
	case []any:
		arr := make([]any, len(x))
		for i, val := range x {
			arr[i] = cloneAny(val)
		}
		return arr
	default:
		return v
	}
}

func cloneMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	return cloneAny(m).(map[string]any)
}

func normalizedReplacePaths(val any) (map[string]bool, bool) {
	if val == nil {
		return map[string]bool{}, true
	}
	arr, ok := val.([]any)
	if !ok {
		return nil, false
	}
	out := make(map[string]bool, len(arr))
	for _, entry := range arr {
		s, ok := entry.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return nil, false
		}
		out[arrayIndexRe.ReplaceAllString(strings.TrimSpace(s), "[].")] = true
	}
	return out, true
}

func mergePatch(current, patch map[string]any, replacePaths map[string]bool, parentPath string) map[string]any {
	cand := cloneMap(current)
	if cand == nil {
		cand = make(map[string]any)
	}
	for k, v := range patch {
		if blockedObjectKeys[k] {
			continue
		}
		itemPath := k
		if parentPath != "" {
			itemPath = parentPath + "." + k
		}
		if v == nil {
			delete(cand, k)
			continue
		}
		cand[k] = mergePatchValue(cand[k], v, replacePaths, itemPath)
	}
	return cand
}

func mergePatchValue(current, value any, replacePaths map[string]bool, itemPath string) any {
	curArr, ok1 := current.([]any)
	valArr, ok2 := value.([]any)
	if ok1 && ok2 {
		if replacePaths[itemPath] || !allStringIDRecords(curArr) {
			return cloneAny(valArr)
		}
		return mergeIdentifiedArray(curArr, valArr, replacePaths, itemPath)
	}
	if nested, ok := value.(map[string]any); ok {
		curMap, _ := current.(map[string]any)
		return mergePatch(curMap, nested, replacePaths, itemPath)
	}
	return cloneAny(value)
}

func allStringIDRecords(arr []any) bool {
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			return false
		}
		id, ok := m["id"].(string)
		if !ok || strings.TrimSpace(id) == "" || len(id) > 256 {
			return false
		}
	}
	return true
}

func mergeIdentifiedArray(base, patch []any, replacePaths map[string]bool, itemPath string) []any {
	merged := cloneAny(base).([]any)
	indexes := make(map[string]int, len(merged))
	for i, entry := range merged {
		if m, ok := entry.(map[string]any); ok {
			if id, ok := m["id"].(string); ok && strings.TrimSpace(id) != "" {
				indexes[id] = i
			}
		}
	}
	for _, pe := range patch {
		pm, ok := pe.(map[string]any)
		id, hasID := "", false
		if ok {
			id, hasID = pm["id"].(string)
			hasID = hasID && strings.TrimSpace(id) != ""
		}
		idx, exists := indexes[id]
		if !hasID || !exists {
			merged = append(merged, cloneAny(pe))
			if hasID {
				indexes[id] = len(merged) - 1
			}
			continue
		}
		curMap, _ := merged[idx].(map[string]any)
		merged[idx] = mergePatch(curMap, pm, replacePaths, itemPath+"[]")
	}
	return merged
}

func readConfigPath(root map[string]any, dotted string) (any, bool) {
	var cur any = root
	for _, part := range strings.Split(dotted, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		val, exists := m[part]
		if !exists {
			return nil, false
		}
		cur = val
	}
	return cur, true
}

func PlatformInvariantViolations(proposed map[string]any, ctx InvariantContext) []string {
	var violations []string
	isolated := ctx.GatewayClass == "isolated"
	if isolated && (strings.TrimSpace(ctx.GatewayID) == "" || strings.TrimSpace(ctx.APIOrigin) == "") {
		return []string{"missing_isolated_context"}
	}
	checkExact := func(path string, expected any) {
		val, exists := readConfigPath(proposed, path)
		if !exists || fmt.Sprintf("%v", val) != fmt.Sprintf("%v", expected) {
			violations = append(violations, path)
		}
	}
	checkAbsent := func(path string) {
		if _, exists := readConfigPath(proposed, path); exists {
			violations = append(violations, path)
		}
	}
	checkExact("discovery.mdns.mode", "off")
	checkExact("gateway.port", float64(18789))
	checkExact("gateway.mode", "local")
	checkExact("gateway.bind", "lan")
	checkAbsent("gateway.auth.token")
	checkAbsent("gateway.auth.password")
	checkAbsent("gateway.auth.allowTailscale")
	checkAbsent("gateway.controlUi.allowInsecureAuth")
	checkAbsent("gateway.controlUi.dangerouslyDisableDeviceAuth")
	checkExact("gateway.controlUi.dangerouslyAllowHostHeaderOriginFallback", false)
	if !isolated {
		checkExact("tools.elevated.enabled", false)
		checkExact("tools.fs.workspaceOnly", true)
		checkExact("gateway.terminal.enabled", false)
		checkExact("commands.bash", false)
		checkExact("commands.config", false)
		checkExact("commands.restart", false)
	}
	return violations
}

func boundedStr(v any, max int) (string, bool) {
	s, ok := v.(string)
	return s, ok && strings.TrimSpace(s) != "" && len(s) <= max
}

func exactKeys(m map[string]any, allowed map[string]bool) bool {
	for k := range m {
		if !allowed[k] || blockedObjectKeys[k] {
			return false
		}
	}
	return true
}

func validApprovalID(v any) bool {
	s, ok := boundedStr(v, 4096)
	return ok && s != "." && s != ".."
}

func EvaluateOpenClawControlRPC(frame map[string]any, ctx RpcPolicyContext, canAdminister bool) RpcDecision {
	if frame == nil {
		return RpcDecision{Allowed: false, Category: CategoryUnknown, Reason: "invalid-frame"}
	}
	typ, _ := frame["type"].(string)
	id, okID := boundedStr(frame["id"], 256)
	method, okMethod := boundedStr(frame["method"], 256)
	if typ != "req" || !okID || !okMethod {
		return RpcDecision{Allowed: false, Category: CategoryUnknown, Reason: "invalid-frame"}
	}
	_ = id
	var params map[string]any
	if rawParams, has := frame["params"]; has && rawParams != nil {
		p, ok := rawParams.(map[string]any)
		if !ok {
			return RpcDecision{Allowed: false, Category: CategoryUnknown, Reason: "invalid-frame"}
		}
		params = p
	} else {
		params = map[string]any{}
	}
	reqCopy := cloneMap(frame)
	reqCopy["params"] = cloneMap(params)

	if approvalReadMethods[method] || approvalMutationMethods[method] {
		cat := CategoryApprovalRead
		if approvalMutationMethods[method] {
			cat = CategoryApprovalMutation
		}
		valid := false
		switch method {
		case "approval.history":
			valid = exactKeys(params, map[string]bool{"cursor": true, "limit": true, "kind": true})
			if valid && params["cursor"] != nil {
				_, valid = boundedStr(params["cursor"], 512)
			}
			if valid && params["limit"] != nil {
				f, ok := params["limit"].(float64)
				valid = ok && f == float64(int(f)) && f >= 1 && f <= 100
			}
			if valid && params["kind"] != nil {
				k, ok := params["kind"].(string)
				valid = ok && approvalKinds[k]
			}
		case "approval.get":
			valid = exactKeys(params, map[string]bool{"id": true}) && validApprovalID(params["id"])
		case "exec.approval.list", "plugin.approval.list", "openclaw.approval.list":
			valid = len(params) == 0
		case "approval.resolve":
			k, okK := params["kind"].(string)
			d, okD := params["decision"].(string)
			valid = exactKeys(params, map[string]bool{"id": true, "kind": true, "decision": true}) &&
				validApprovalID(params["id"]) && okK && approvalKinds[k] && okD && approvalDecisions[d]
		default:
			d, okD := params["decision"].(string)
			valid = exactKeys(params, map[string]bool{"id": true, "decision": true}) &&
				validApprovalID(params["id"]) && okD && approvalDecisions[d]
		}
		if !valid {
			return RpcDecision{Allowed: false, Category: cat, Reason: "approval-schema-invalid"}
		}
		return RpcDecision{Allowed: true, Category: cat, Outbound: reqCopy}
	}

	cat := RpcCategoryOf(method)
	if cat == CategoryConfigMutation {
		if !canAdminister {
			return RpcDecision{Allowed: false, Category: cat, Reason: "method-unavailable"}
		}
		if ctx.ConfigFrozen {
			return RpcDecision{Allowed: false, Category: cat, Reason: "config-frozen"}
		}
		rawStr, okRaw := params["raw"].(string)
		if !okRaw {
			return RpcDecision{Allowed: false, Category: cat, Reason: "config-invalid"}
		}
		parsedRaw, err := ParseJSON5Object(rawStr)
		if err != nil {
			return RpcDecision{Allowed: false, Category: cat, Reason: "config-invalid"}
		}
		replacePaths, okRP := normalizedReplacePaths(params["replacePaths"])
		if !okRP || (method == "config.patch" && ctx.CurrentConfig == nil) {
			return RpcDecision{Allowed: false, Category: cat, Reason: "config-invalid"}
		}
		var proposed map[string]any
		if method == "config.patch" {
			proposed = mergePatch(ctx.CurrentConfig.Raw, parsedRaw, replacePaths, "")
		} else {
			proposed = cloneMap(parsedRaw)
		}
		if len(PlatformInvariantViolations(proposed, ctx.InvariantContext)) > 0 {
			return RpcDecision{Allowed: false, Category: cat, Reason: "platform-invariant"}
		}
		return RpcDecision{Allowed: true, Category: cat, ProposedConfig: proposed, Outbound: reqCopy}
	}

	return RpcDecision{Allowed: true, Category: cat, Outbound: reqCopy}
}

func ConfigSnapshotFromGetResponse(frame map[string]any, requestedMethod string) *ConfigSnapshot {
	if requestedMethod != "config.get" {
		return nil
	}
	if typ, _ := frame["type"].(string); typ != "res" {
		return nil
	}
	if ok, _ := frame["ok"].(bool); !ok {
		return nil
	}
	payload, _ := frame["payload"].(map[string]any)
	if payload == nil {
		return nil
	}
	rawStr, _ := payload["raw"].(string)
	hash, okHash := boundedStr(payload["hash"], 512)
	if !okHash || rawStr == "" {
		return nil
	}
	parsed, err := ParseJSON5Object(rawStr)
	if err != nil {
		return nil
	}
	return &ConfigSnapshot{Raw: parsed, Hash: hash}
}

func InstalledMethodsFromHello(frame map[string]any) map[string]bool {
	if typ, _ := frame["type"].(string); typ != "res" {
		return nil
	}
	if ok, _ := frame["ok"].(bool); !ok {
		return nil
	}
	payload, _ := frame["payload"].(map[string]any)
	if payload == nil {
		return nil
	}
	if pType, _ := payload["type"].(string); pType != "hello-ok" {
		return nil
	}
	features, _ := payload["features"].(map[string]any)
	if features == nil {
		return nil
	}
	rawMethods, ok := features["methods"].([]any)
	if !ok {
		return nil
	}
	out := make(map[string]bool, len(rawMethods))
	for _, entry := range rawMethods {
		s, ok := entry.(string)
		if !ok {
			return nil
		}
		out[s] = true
	}
	return out
}

func NativeAdminFromConnectResponse(frame map[string]any) bool {
	if ok, _ := frame["ok"].(bool); !ok {
		return false
	}
	payload, _ := frame["payload"].(map[string]any)
	authBlock, _ := payload["auth"].(map[string]any)
	scopes, _ := authBlock["scopes"].([]any)
	for _, scope := range scopes {
		if scope == "operator.admin" {
			return true
		}
	}
	return false
}

func PolicyErrorJSON(id, reason string) string {
	if id == "" {
		id = "policy"
	}
	b, _ := json.Marshal(map[string]any{
		"type": "res",
		"id":   id,
		"ok":   false,
		"error": map[string]any{
			"code":    "POLICY_DENIED",
			"message": fmt.Sprintf("Octogee policy denied this operation (%s)", reason),
		},
	})
	return string(b)
}

func TimeoutErrorJSON(id string) string {
	if id == "" {
		id = "timeout"
	}
	b, _ := json.Marshal(map[string]any{
		"type": "res",
		"id":   id,
		"ok":   false,
		"error": map[string]any{
			"code":    "UPSTREAM_TIMEOUT",
			"message": "OpenClaw did not respond before the request deadline",
		},
	})
	return string(b)
}

type ConnectIdentity struct {
	Mode         string
	GatewayToken string
	Device       openclawrpc.DeviceIdentity
	Scopes       []string
}

var instanceIDRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,256}$`)

func ChallengeNonce(frame map[string]any) string {
	if frame == nil {
		return ""
	}
	typ, _ := frame["type"].(string)
	ev, _ := frame["event"].(string)
	if typ != "event" || ev != "connect.challenge" {
		return ""
	}
	payload, _ := frame["payload"].(map[string]any)
	if payload == nil {
		return ""
	}
	nonce, _ := payload["nonce"].(string)
	return nonce
}

func RewriteTrustedConnect(frame map[string]any, nonce string, identity ConnectIdentity, platform string) (string, bool) {
	if frame == nil || nonce == "" {
		return "", false
	}
	typ, _ := frame["type"].(string)
	method, _ := frame["method"].(string)
	id, _ := frame["id"].(string)
	if typ != "req" || method != "connect" || id == "" {
		return "", false
	}
	shared := map[string]any{
		"displayName": "octogee-control-ui",
		"version":     "1.0.0",
		"platform":    platform,
	}
	params := map[string]any{
		"minProtocol": openclawrpc.OpenClawProtocolVersion,
		"maxProtocol": openclawrpc.OpenClawProtocolVersion,
		"role":        "operator",
	}
	if identity.Mode == "shared-operator" {
		client := map[string]any{"id": "gateway-client", "mode": "backend"}
		for k, v := range shared {
			client[k] = v
		}
		params["client"] = client
		params["scopes"] = openclawrpc.FullOperatorScopes
		params["auth"] = map[string]any{"token": identity.GatewayToken}
	} else {
		client := map[string]any{
			"id":   openclawrpc.OpenClawControlUIClientID,
			"mode": openclawrpc.OpenClawControlUIClientMode,
		}
		for k, v := range shared {
			client[k] = v
		}
		if origParams, ok := frame["params"].(map[string]any); ok {
			if origClient, ok := origParams["client"].(map[string]any); ok {
				if inst, ok := origClient["instanceId"].(string); ok && instanceIDRe.MatchString(inst) {
					client["instanceId"] = inst
				}
			}
		}
		signed, err := openclawrpc.SignConnectDevice(openclawrpc.SignConnectDeviceParams{
			Identity:   identity.Device,
			ClientID:   openclawrpc.OpenClawControlUIClientID,
			ClientMode: openclawrpc.OpenClawControlUIClientMode,
			Role:       "operator",
			Scopes:     identity.Scopes,
			Nonce:      nonce,
			Platform:   platform,
		})
		if err != nil {
			return "", false
		}
		params["client"] = client
		params["scopes"] = identity.Scopes
		params["device"] = signed
	}
	b, err := json.Marshal(map[string]any{
		"type":   "req",
		"id":     id,
		"method": "connect",
		"params": params,
	})
	if err != nil {
		return "", false
	}
	return string(b), true
}

var recoveryScopeRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{43}$`)

func scrubValue(v any, credentials []string) any {
	switch x := v.(type) {
	case string:
		out := x
		for _, cred := range credentials {
			if cred != "" {
				out = strings.ReplaceAll(out, cred, "[redacted]")
			}
		}
		return out
	case []any:
		arr := make([]any, len(x))
		for i, item := range x {
			arr[i] = scrubValue(item, credentials)
		}
		return arr
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, item := range x {
			m[k] = scrubValue(item, credentials)
		}
		return m
	default:
		return v
	}
}

func SanitizeServerFrame(frame map[string]any, credentials []string) string {
	cleaned, _ := scrubValue(cloneMap(frame), credentials).(map[string]any)
	if payload, ok := cleaned["payload"].(map[string]any); ok {
		if pType, _ := payload["type"].(string); pType == "hello-ok" {
			if authMap, ok := payload["auth"].(map[string]any); ok {
				role, _ := authMap["role"].(string)
				rawScopes, okScopes := authMap["scopes"].([]any)
				var scopes []string
				validScopes := okScopes
				if validScopes {
					for _, s := range rawScopes {
						str, ok := s.(string)
						if !ok || len(str) == 0 || len(str) > 128 {
							validScopes = false
							break
						}
						scopes = append(scopes, str)
					}
				}
				if role == "operator" && validScopes {
					nextAuth := map[string]any{
						"role":   "operator",
						"scopes": scopes,
					}
					if rs, ok := authMap["recoveryScope"].(string); ok && recoveryScopeRe.MatchString(rs) {
						nextAuth["recoveryScope"] = rs
					}
					payload["auth"] = nextAuth
				} else {
					delete(payload, "auth")
				}
			} else {
				delete(payload, "auth")
			}
		}
	}
	b, _ := json.Marshal(cleaned)
	return string(b)
}

type MutationLease struct {
	OwnerToken string
	lockPath   string
	ownerPath  string
	stopCh     chan struct{}
	doneCh     chan struct{}
	mu         sync.Mutex
	released   bool
}

var ownerTokenRe = regexp.MustCompile(`^[0-9a-f-]{36}$`)

func AcquireSystemConfigMutationLease(openclawDir string, now func() time.Time) (*MutationLease, bool, error) {
	if now == nil {
		now = time.Now
	}
	lockPath := filepath.Join(openclawDir, "system_config.sync.lock")
	if err := os.MkdirAll(openclawDir, 0o755); err != nil {
		return nil, false, err
	}
	staleAfter := 120 * time.Second
	for attempt := 0; attempt < 3; attempt++ {
		err := os.Mkdir(lockPath, 0o700)
		if err == nil {
			ownerToken := newUUID()
			ownerPath := filepath.Join(lockPath, ownerToken)
			if err := os.WriteFile(ownerPath, []byte(ownerToken+"\n"), 0o600); err != nil {
				_ = os.RemoveAll(lockPath)
				return nil, false, err
			}
			lease := &MutationLease{
				OwnerToken: ownerToken,
				lockPath:   lockPath,
				ownerPath:  ownerPath,
				stopCh:     make(chan struct{}),
				doneCh:     make(chan struct{}),
			}
			go lease.heartbeatLoop()
			return lease, true, nil
		}
		if !os.IsExist(err) {
			return nil, false, err
		}
		mtime, ok := lockHeartbeatMtime(lockPath)
		if !ok {
			continue
		}
		if now().Sub(mtime) <= staleAfter {
			return nil, false, nil
		}
		quarantine := lockPath + ".stale." + newUUID()
		if err := os.Rename(lockPath, quarantine); err == nil {
			_ = os.RemoveAll(quarantine)
		}
	}
	return nil, false, nil
}

func lockHeartbeatMtime(lockPath string) (time.Time, bool) {
	st, err := os.Stat(lockPath)
	if err != nil {
		return time.Time{}, false
	}
	if !st.IsDir() {
		return st.ModTime(), true
	}
	entries, err := os.ReadDir(lockPath)
	if err != nil {
		return time.Time{}, false
	}
	if len(entries) == 1 && ownerTokenRe.MatchString(entries[0].Name()) {
		if fst, err := os.Stat(filepath.Join(lockPath, entries[0].Name())); err == nil {
			return fst.ModTime(), true
		}
	}
	return st.ModTime(), true
}

func (l *MutationLease) heartbeatLoop() {
	defer close(l.doneCh)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-l.stopCh:
			return
		case <-ticker.C:
			t := time.Now()
			_ = os.Chtimes(l.ownerPath, t, t)
		}
	}
}

func (l *MutationLease) Release() error {
	if l == nil {
		return nil
	}
	l.mu.Lock()
	if l.released {
		l.mu.Unlock()
		return nil
	}
	l.released = true
	close(l.stopCh)
	l.mu.Unlock()
	<-l.doneCh
	if err := os.Remove(l.ownerPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Remove(l.lockPath); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}
