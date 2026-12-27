package edgeroutes

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/chatproxy"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawcontrol"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/vmroutes"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const (
	ToolsRPCPrefix                 = "/tools/ws/"
	ToolsStreamPrefix              = "/tools/stream/"
	maxToolMediaBytes              = 32 * 1024 * 1024
	maxToolBufferSize              = 8 * 1024 * 1024
	defaultDesktopNodeIdentityPath = "/home/node/.openclaw/desktop-node-identity.json"
	defaultDesktopNodeName         = "octogee-desktop"
)

var (
	browserTargetIDRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,256}$`)
	browserProfileRe  = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,128}$`)
	desktopTokenRe    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,256}$`)
	sha256HexRe       = regexp.MustCompile(`^[a-f0-9]{64}$`)
	base64URL43Re     = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	themeIDMax        = 256
)

const maxBrowserOperatorInputs = 100

type BrowserTabRef struct {
	Target   string `json:"target"`
	Profile  string `json:"profile"`
	TargetID string `json:"targetId"`
}

type NativeBrowserTab struct {
	Tab      BrowserTabRef `json:"tab"`
	Revision string        `json:"revision"`
}

type BrowserScope struct {
	SessionKey     string
	ReferencedTabs map[string]BrowserTabRef
}

func boundedSafeText(v any, max int) (string, bool) {
	s, ok := v.(string)
	return s, ok && len(s) > 0 && jstext.Length(s) <= max && !containsControlChars(s)
}

func boundedNum(v any, max float64) bool {
	switch n := v.(type) {
	case json.Number:
		f, err := n.Float64()
		return err == nil && f >= 0 && f <= max
	case float64:
		return n >= 0 && n <= max
	case int:
		f := float64(n)
		return f >= 0 && f <= max
	case int64:
		f := float64(n)
		return f >= 0 && f <= max
	default:
		return false
	}
}

func validBrowserAct(body map[string]any) bool {
	kind, ok := body["kind"].(string)
	if !ok {
		return false
	}
	switch kind {
	case "clickCoords":
		if !exactKeysAllowed(body, map[string]bool{"kind": true, "targetId": true, "x": true, "y": true, "doubleClick": true}) {
			return false
		}
		if !boundedNum(body["x"], 16384) || !boundedNum(body["y"], 16384) {
			return false
		}
		if dc, has := body["doubleClick"]; has && dc != nil {
			if _, ok := dc.(bool); !ok {
				return false
			}
		}
		return true
	case "press":
		if !exactKeysAllowed(body, map[string]bool{"kind": true, "targetId": true, "key": true}) {
			return false
		}
		_, ok := boundedSafeText(body["key"], 128)
		return ok
	case "insertText":
		if !exactKeysAllowed(body, map[string]bool{"kind": true, "targetId": true, "text": true}) {
			return false
		}
		s, ok := body["text"].(string)
		return ok && jstext.Length(s) <= 65536
	case "resize":
		if !exactKeysAllowed(body, map[string]bool{"kind": true, "targetId": true, "width": true, "height": true}) {
			return false
		}
		return boundedNum(body["width"], 16384) && boundedNum(body["height"], 16384)
	case "evaluate":
		if !exactKeysAllowed(body, map[string]bool{"kind": true, "targetId": true, "fn": true}) {
			return false
		}
		fn, ok := body["fn"].(string)
		return ok && len(fn) > 0 && jstext.Length(fn) <= 65536
	default:
		return false
	}
}

func validBrowserOperatorInput(value any) bool {
	input, ok := toMap(value)
	if !ok {
		return false
	}
	switch input["kind"] {
	case "clickCoords":
		return exactKeysAllowed(input, map[string]bool{"kind": true, "x": true, "y": true}) &&
			boundedNum(input["x"], 16384) && boundedNum(input["y"], 16384)
	case "press":
		_, ok := boundedSafeText(input["key"], 128)
		return ok && exactKeysAllowed(input, map[string]bool{"kind": true, "key": true})
	case "insertText":
		text, ok := input["text"].(string)
		return ok && jstext.Length(text) <= 65536 && exactKeysAllowed(input, map[string]bool{"kind": true, "text": true})
	case "selectOption":
		index, has := input["index"]
		_, ok := boundedSafeText(input["menuId"], 256)
		return ok && has && (index == nil || validOptionIndex(index)) &&
			exactKeysAllowed(input, map[string]bool{"kind": true, "menuId": true, "index": true})
	case "dismissPasskey":
		return len(input) == 1
	default:
		return false
	}
}

func validOptionIndex(value any) bool {
	const max = 1 << 20
	switch n := value.(type) {
	case json.Number:
		index, err := n.Int64()
		return err == nil && index >= 0 && index <= max
	case float64:
		return n >= 0 && n <= max && n == float64(int64(n))
	default:
		return false
	}
}

func validBrowserBody(p string, body map[string]any) bool {
	switch p {
	case "/start", "/prewarm":
		return len(body) == 0
	case "/tabs/open":
		if !exactKeysAllowed(body, map[string]bool{"url": true}) {
			return false
		}
		_, ok := boundedSafeText(body["url"], 8192)
		return ok
	case "/navigate":
		if !exactKeysAllowed(body, map[string]bool{"url": true, "targetId": true}) {
			return false
		}
		if _, ok := boundedSafeText(body["url"], 8192); !ok {
			return false
		}
		if tid, has := body["targetId"]; has && tid != nil {
			if _, ok := boundedSafeText(tid, 256); !ok {
				return false
			}
		}
		return true
	default:
		if _, ok := boundedSafeText(body["targetId"], 256); !ok {
			return false
		}
		switch p {
		case "/tabs/focus":
			return exactKeysAllowed(body, map[string]bool{"targetId": true})
		case "/tabs/mute":
			_, ok := body["muted"].(bool)
			return ok && exactKeysAllowed(body, map[string]bool{"targetId": true, "muted": true})
		case "/operator/input":
			inputs, ok := body["inputs"].([]any)
			if !ok || len(inputs) == 0 || len(inputs) > maxBrowserOperatorInputs || !exactKeysAllowed(body, map[string]bool{"targetId": true, "inputs": true}) {
				return false
			}
			for _, input := range inputs {
				if !validBrowserOperatorInput(input) {
					return false
				}
			}
			return true
		case "/screenshot":
			if !exactKeysAllowed(body, map[string]bool{"targetId": true, "type": true, "selectMenuId": true}) {
				return false
			}
			if menu, has := body["selectMenuId"]; has {
				if _, ok := boundedSafeText(menu, 256); !ok {
					return false
				}
			}
			if t, has := body["type"]; has && t != nil && t != "png" && t != "jpeg" {
				return false
			}
			return true
		case "/screencast":
			return exactKeysAllowed(body, map[string]bool{"targetId": true, "maxWidth": true, "maxHeight": true}) &&
				boundedNum(body["maxWidth"], 16384) && boundedNum(body["maxHeight"], 16384)
		case "/download":
			if !exactKeysAllowed(body, map[string]bool{"targetId": true, "currentDocument": true, "expectedUrl": true, "timeoutMs": true}) {
				return false
			}
			if body["currentDocument"] != true {
				return false
			}
			_, uok := boundedSafeText(body["expectedUrl"], 8192)
			return uok && boundedNum(body["timeoutMs"], 120000)
		case "/act":
			return validBrowserAct(body)
		default:
			return false
		}
	}
}

func BrowserRequestParams(val any, profile string, binding BrowserScope) (map[string]any, error) {
	p, ok := toMap(val)
	if !ok || !exactKeysAllowed(p, map[string]bool{"method": true, "path": true, "body": true, "query": true, "target": true, "timeoutMs": true, "tabScope": true}) {
		return nil, errors.New("Browser operation is unavailable")
	}
	if tgt, has := p["target"]; has && tgt != nil && tgt != "host" {
		return nil, errors.New("Browser operation is unavailable")
	}
	if tm, has := p["timeoutMs"]; has && tm != nil && !boundedNum(tm, 150000) {
		return nil, errors.New("Browser operation is unavailable")
	}
	query := map[string]any{"profile": profile}
	if rawQ, has := p["query"]; has && rawQ != nil {
		q, ok := toMap(rawQ)
		if !ok || !exactKeysAllowed(q, map[string]bool{"profile": true, "operatorInput": true}) {
			return nil, errors.New("Browser operation is unavailable")
		}
		if raw, has := q["operatorInput"]; has {
			operatorInput, ok := raw.(bool)
			if !ok {
				return nil, errors.New("Browser operation is unavailable")
			}
			query["operatorInput"] = operatorInput
		}
		if prof, hasP := q["profile"]; hasP && prof != nil && prof != profile {
			return nil, errors.New("Browser profile does not match")
		}
	}
	method, _ := p["method"].(string)
	pathStr, _ := p["path"].(string)
	switch method {
	case http.MethodGet:
		if (pathStr != "/tabs" && pathStr != "/control") || p["body"] != nil {
			return nil, errors.New("Browser operation is unavailable")
		}
	case http.MethodDelete:
		closesTab := strings.HasPrefix(pathStr, "/tabs/") && browserTargetIDRe.MatchString(strings.TrimPrefix(pathStr, "/tabs/"))
		if (pathStr != "/control" && !closesTab) || p["body"] != nil {
			return nil, errors.New("Browser operation is unavailable")
		}
	case http.MethodPost:
		if pathStr == "/control" {
			if p["body"] != nil {
				return nil, errors.New("Browser operation is unavailable")
			}
			break
		}
		body, ok := toMap(p["body"])
		if !ok || !validBrowserBody(pathStr, body) {
			return nil, errors.New("Browser operation is unavailable")
		}
	default:
		return nil, errors.New("Browser operation is unavailable")
	}

	listTabs := method == http.MethodGet && pathStr == "/tabs"
	var scope map[string]any
	if rawTS, has := p["tabScope"]; has && rawTS != nil {
		ts, ok := toMap(rawTS)
		if !ok {
			return nil, errors.New("Browser session does not match")
		}
		allowed := map[string]bool{"sessionKey": true}
		if listTabs {
			allowed["referencedTabs"] = true
		}
		if !exactKeysAllowed(ts, allowed) || ts["sessionKey"] != binding.SessionKey {
			return nil, errors.New("Browser session does not match")
		}
		scope = ts
	} else {
		scope = map[string]any{"sessionKey": binding.SessionKey}
	}
	tabScope := map[string]any{"sessionKey": binding.SessionKey}
	if listTabs {
		refsRaw, _ := scope["referencedTabs"].([]any)
		if scope["referencedTabs"] != nil && refsRaw == nil {
			return nil, errors.New("Invalid Browser tab references")
		}
		if len(refsRaw) > 64 {
			return nil, errors.New("Invalid Browser tab references")
		}
		admitted := make([]BrowserTabRef, 0, len(refsRaw))
		for _, item := range refsRaw {
			tm, ok := toMap(item)
			if !ok || !exactKeysAllowed(tm, map[string]bool{"target": true, "profile": true, "targetId": true}) || tm["target"] != "host" {
				return nil, errors.New("Invalid Browser tab reference")
			}
			if prof, has := tm["profile"]; has && prof != nil && prof != profile {
				return nil, errors.New("Invalid Browser tab reference")
			}
			tid, ok := boundedSafeText(tm["targetId"], 256)
			if !ok {
				return nil, errors.New("Invalid Browser tab reference")
			}
			ref, found := binding.ReferencedTabs[tid]
			if !found || ref.Profile != profile {
				return nil, errors.New("Browser tab is not referenced by this session")
			}
			admitted = append(admitted, ref)
		}
		tabScope["referencedTabs"] = admitted
	}

	out := make(map[string]any, len(p)+3)
	for k, v := range p {
		out[k] = v
	}
	out["target"] = "host"
	out["query"] = query
	out["tabScope"] = tabScope
	return out, nil
}

func BrowserStreamPath(val any) (string, error) {
	res, ok := toMap(val)
	if !ok {
		return "", errors.New("Invalid native Browser stream")
	}
	tok, tokOk := boundedSafeText(res["token"], 256)
	wsPath, pOk := res["wsPath"].(string)
	if !tokOk || !pOk || !strings.HasPrefix(wsPath, "/browser/screencast?") {
		return "", errors.New("Invalid native Browser stream")
	}
	u, err := url.Parse(wsPath)
	if err != nil || u.Path != "/browser/screencast" || u.Fragment != "" {
		return "", errors.New("Invalid native Browser stream")
	}
	q := u.Query()
	if len(q) != 1 || q.Get("token") != tok {
		return "", errors.New("Invalid native Browser stream")
	}
	return wsPath, nil
}

func DesktopObserveParams(val any, canControl bool, nodeID string) (map[string]any, error) {
	params, ok := toMap(val)
	if !ok || !exactKeysAllowed(params, map[string]bool{"source": true, "control": true}) {
		return nil, errors.New("Desktop operation is unavailable")
	}
	src, ok := toMap(params["source"])
	if !ok || !exactKeysAllowed(src, map[string]bool{"kind": true, "nodeId": true}) || src["kind"] != "node" || src["nodeId"] != nodeID {
		return nil, errors.New("Desktop operation is unavailable")
	}
	ctrl := false
	if rawC, has := params["control"]; has && rawC != nil {
		b, ok := rawC.(bool)
		if !ok {
			return nil, errors.New("Desktop operation is unavailable")
		}
		if b && !canControl {
			return nil, errors.New("Desktop operation is unavailable")
		}
		ctrl = b
	}
	return map[string]any{
		"source":  map[string]any{"kind": "node", "nodeId": nodeID},
		"control": ctrl,
	}, nil
}

func DesktopStreamPath(val any, kind string) (string, error) {
	raw, ok := val.(string)
	if !ok || !strings.HasPrefix(raw, "/desktop/") {
		return "", errors.New("Invalid native desktop stream")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Fragment != "" {
		return "", errors.New("Invalid native desktop stream")
	}
	expectedPath := "/desktop/observe"
	if kind != "rfb" {
		expectedPath = "/desktop/audio"
	}
	q := u.Query()
	tok := q.Get("token")
	if u.Path != expectedPath || len(q) != 1 || !desktopTokenRe.MatchString(tok) {
		return "", errors.New("Invalid native desktop stream")
	}
	return raw, nil
}

func ReadDesktopNodeIdentity(path string) (string, error) {
	if path == "" {
		path = defaultDesktopNodeIdentityPath
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("Native desktop identity unavailable: %w", err)
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || len(obj) != 2 {
		return "", errors.New("Native desktop identity unavailable")
	}
	devID, dok := obj["deviceId"].(string)
	pubKey, pok := obj["publicKey"].(string)
	if !dok || !pok || !sha256HexRe.MatchString(devID) || !base64URL43Re.MatchString(pubKey) {
		return "", errors.New("Native desktop identity unavailable")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(pubKey)
	if err != nil || base64.RawURLEncoding.EncodeToString(decoded) != pubKey {
		return "", errors.New("Native desktop identity unavailable")
	}
	sum := sha256.Sum256(decoded)
	if hex.EncodeToString(sum[:]) != devID {
		return "", errors.New("Native desktop identity unavailable")
	}
	return devID, nil
}

func DesktopNodeIdentity(val any, expectedNodeID, nodeName string) (string, error) {
	if nodeName == "" {
		nodeName = defaultDesktopNodeName
	}
	inv, ok := toMap(val)
	if !ok {
		return "", errors.New("Native desktop node inventory unavailable")
	}
	nodes, ok := inv["nodes"].([]any)
	if !ok {
		return "", errors.New("Native desktop node inventory unavailable")
	}
	if !sha256HexRe.MatchString(expectedNodeID) {
		return "", errors.New("Native desktop identity unavailable")
	}
	var matching []map[string]any
	for _, n := range nodes {
		nm, ok := toMap(n)
		if ok && nm["nodeId"] == expectedNodeID {
			matching = append(matching, nm)
		}
	}
	if len(matching) != 1 {
		return "", errors.New("The shared desktop node identity is unavailable or ambiguous")
	}
	node := matching[0]
	addr, _ := node["remoteIp"].(string)
	addr = strings.TrimPrefix(addr, "::ffff:")
	nid, nok := node["nodeId"].(string)
	cmds, cok := node["commands"].([]any)
	hasStreamCmd := false
	for _, c := range cmds {
		if c == "desktop.stream" {
			hasStreamCmd = true
			break
		}
	}
	if node["displayName"] != nodeName || node["paired"] != true || node["connected"] != true ||
		(addr != "" && addr != "127.0.0.1" && addr != "::1") ||
		!nok || !browserTargetIDRe.MatchString(nid) || !cok || !hasStreamCmd {
		return "", errors.New("The shared desktop node is not connected and approved")
	}
	return nid, nil
}

type DesktopEgressReport struct {
	Mode     string `json:"mode"`
	Shell    string `json:"shell"`
	Listener string `json:"listener"`
}

func DesktopEnvironment(val any, nodeID string, egress *DesktopEgressReport) (map[string]any, error) {
	entry, ok := toMap(val)
	if !ok || entry["id"] != "node:"+nodeID || entry["type"] != "node" || entry["status"] != "available" || entry["desktop"] != true {
		return nil, errors.New("Native shared desktop unavailable")
	}
	projected := make(map[string]any)
	for _, k := range []string{"id", "type", "label", "status", "platform", "desktop", "desktopAvailability", "desktopSetup"} {
		if v, has := entry[k]; has && v != nil {
			projected[k] = v
		}
	}
	if egress != nil {
		projected["egress"] = map[string]string{
			"mode":     egress.Mode,
			"shell":    egress.Shell,
			"listener": egress.Listener,
		}
	}
	return projected, nil
}

func LatestNativeBrowserTabFromMessages(messages []any, profile string) *NativeBrowserTab {
	for i := len(messages) - 1; i >= 0; i-- {
		msg, ok := toMap(messages[i])
		if !ok {
			continue
		}
		if tab := extractTabFromToolMessage(msg, profile); tab != nil {
			return tab
		}
	}
	return nil
}

func extractTabFromToolMessage(msg map[string]any, profile string) *NativeBrowserTab {
	var cards []any
	if tc, ok := msg["toolCards"].([]any); ok {
		cards = tc
	} else if c, ok := msg["content"].([]any); ok {
		cards = c
	} else if tabMap, ok := toMap(msg["browserTab"]); ok {
		if tabMap["target"] == "host" && tabMap["profile"] == profile {
			tid, _ := tabMap["targetId"].(string)
			if tid != "" {
				rev, _ := msg["messageId"].(string)
				if rev == "" {
					rev, _ = msg["callId"].(string)
				}
				if rev == "" {
					rev = "0:0"
				}
				return &NativeBrowserTab{
					Tab:      BrowserTabRef{Target: "host", Profile: profile, TargetID: tid},
					Revision: rev,
				}
			}
		}
	}
	for i := len(cards) - 1; i >= 0; i-- {
		card, ok := toMap(cards[i])
		if !ok {
			continue
		}
		tabMap, ok := toMap(card["browserTab"])
		if !ok || tabMap["target"] != "host" || tabMap["profile"] != profile {
			continue
		}
		tid, _ := tabMap["targetId"].(string)
		if tid == "" {
			continue
		}
		rev, _ := card["callId"].(string)
		if rev == "" {
			rev, _ = msg["messageId"].(string)
		}
		if rev == "" {
			rev = fmt.Sprintf("card:%d", i)
		}
		return &NativeBrowserTab{
			Tab:      BrowserTabRef{Target: "host", Profile: profile, TargetID: tid},
			Revision: rev,
		}
	}
	return nil
}

func NativeBrowserResource(frame map[string]any, agentID, sessionKey, profile string) *NativeBrowserTab {
	if frame["event"] != "session.message" {
		return nil
	}
	payload, ok := toMap(frame["payload"])
	if !ok || payload["sessionKey"] != sessionKey || payload["agentId"] != agentID {
		return nil
	}
	msg, ok := toMap(payload["message"])
	if !ok {
		return nil
	}
	copyMsg := make(map[string]any, len(msg)+1)
	for k, v := range msg {
		copyMsg[k] = v
	}
	if payload["messageId"] != nil {
		copyMsg["messageId"] = payload["messageId"]
	}
	return LatestNativeBrowserTabFromMessages([]any{copyMsg}, profile)
}

type ToolSession struct {
	Surface     string
	CanControl  bool
	Context     ToolConversation
	Reauthorize func(ctx context.Context) (bool, error)
}

type toolMediaEntry struct {
	source    string
	expiresAt time.Time
}

type streamGrant struct {
	live       *liveToolSession
	path       string
	publicPath string
	ticket     string
	kind       string
	active     bool
	audio      *streamGrant
	timer      *time.Timer
}

type liveToolSession struct {
	session      *ToolSession
	mu           sync.Mutex
	active       bool
	streams      map[*ws.Conn]bool
	media        map[string]toolMediaEntry
	mediaOrder   []string
	grants       map[string]*streamGrant
	observations map[string]time.Time
	obsPaths     map[string]string
}

type ToolSurfaceConfig struct {
	Getenv                func(string) string
	ResolveAccess         vmroutes.AdminAccessResolver
	ResolveChannel        func(ctx context.Context, uid, gatewayID, channelID string) (*ToolConversation, error)
	ResolveControl        func(ctx context.Context, uid, gatewayID, channelID string) (*ToolConversation, error)
	OpenUpstream          func(ctx context.Context, uid, gatewayID string) (*openclawrpc.NativeUserSocket, error)
	OpenStreamWS          func(ctx context.Context, rawURL string, headers http.Header) (*ws.Conn, error)
	HTTPClient            *http.Client
	AuthMW                func(http.Handler) http.Handler
	Log                   func(msg string, meta map[string]any)
	AuthorizationInterval time.Duration
	EgressReport          func() *DesktopEgressReport
	TokenPath             string
}

type ToolSurface struct {
	cfg           ToolSurfaceConfig
	getenv        func(string) string
	tickets       *chatproxy.WSTicketStore[*ToolSession]
	mu            sync.Mutex
	streamTickets map[string]*streamGrant
	mediaOwners   map[string]*liveToolSession
}

func NewToolSurface(cfg ToolSurfaceConfig) *ToolSurface {
	getenv := getenvOrDefault(cfg.Getenv)
	if cfg.ResolveAccess == nil {
		cfg.ResolveAccess = vmroutes.DefaultAdminAccessResolver(vmroutes.NativeAdminAccessOptions{
			Getenv:    getenv,
			TokenPath: cfg.TokenPath,
			Client:    cfg.HTTPClient,
		})
	}
	if cfg.ResolveChannel == nil {
		cfg.ResolveChannel = func(ctx context.Context, uid, gatewayID, channelID string) (*ToolConversation, error) {
			return ResolveToolChannelForUID(ctx, uid, gatewayID, channelID, "", getenv, cfg.HTTPClient, cfg.TokenPath)
		}
	}
	if cfg.ResolveControl == nil {
		cfg.ResolveControl = func(ctx context.Context, uid, gatewayID, channelID string) (*ToolConversation, error) {
			return ResolveToolControlForUID(ctx, uid, gatewayID, channelID, getenv, cfg.HTTPClient, cfg.TokenPath)
		}
	}
	if cfg.OpenUpstream == nil {
		cfg.OpenUpstream = func(ctx context.Context, uid, gatewayID string) (*openclawrpc.NativeUserSocket, error) {
			return openclawrpc.OpenNativeUserSocket(ctx, openclawrpc.NativeUserSocketOptions{
				UID:       uid,
				GatewayID: gatewayID,
				Getenv:    getenv,
			})
		}
	}
	if cfg.OpenStreamWS == nil {
		cfg.OpenStreamWS = func(ctx context.Context, rawURL string, headers http.Header) (*ws.Conn, error) {
			c, _, err := ws.Dial(ctx, rawURL, ws.DialOptions{
				Headers:          headers,
				MaxPayloadBytes:  maxToolBufferSize,
				HandshakeTimeout: 5 * time.Second,
			})
			return c, err
		}
	}
	if cfg.Log == nil {
		cfg.Log = func(string, map[string]any) {}
	}
	if cfg.AuthorizationInterval <= 0 {
		cfg.AuthorizationInterval = 10 * time.Second
	}
	return &ToolSurface{
		cfg:           cfg,
		getenv:        getenv,
		tickets:       chatproxy.NewWSTicketStore[*ToolSession](30*time.Second, time.Now),
		streamTickets: make(map[string]*streamGrant),
		mediaOwners:   make(map[string]*liveToolSession),
	}
}

func (ts *ToolSurface) retireGrant(g *streamGrant) {
	if g == nil {
		return
	}
	g.live.mu.Lock()
	if !g.active {
		g.live.mu.Unlock()
		return
	}
	if g.kind == "rfb" {
		if _, ok := g.live.observations[g.publicPath]; ok {
			g.live.observations[g.publicPath] = time.Now().Add(30 * time.Second)
		}
	}
	g.active = false
	if g.timer != nil {
		g.timer.Stop()
	}
	delete(g.live.grants, g.publicPath)
	g.live.mu.Unlock()

	ts.mu.Lock()
	delete(ts.streamTickets, g.ticket)
	ts.mu.Unlock()

	if g.audio != nil {
		ts.retireGrant(g.audio)
	}
}

func (ts *ToolSurface) registerMedia(live *liveToolSession, srcVal any) (string, error) {
	src, ok := srcVal.(string)
	if !ok || src == "" || jstext.Length(src) > 4096 || containsControlChars(src) {
		return "", errors.New("Invalid Browser media path")
	}
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	ref := fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])

	live.mu.Lock()
	defer live.mu.Unlock()
	if !live.active {
		return "", errors.New("Invalid Browser media path")
	}
	if len(live.mediaOrder) >= 64 {
		oldest := live.mediaOrder[0]
		live.mediaOrder = live.mediaOrder[1:]
		delete(live.media, oldest)
		ts.mu.Lock()
		delete(ts.mediaOwners, oldest)
		ts.mu.Unlock()
	}
	live.media[ref] = toolMediaEntry{source: src, expiresAt: time.Now().Add(120 * time.Second)}
	live.mediaOrder = append(live.mediaOrder, ref)
	ts.mu.Lock()
	ts.mediaOwners[ref] = live
	ts.mu.Unlock()
	return ref, nil
}

func (ts *ToolSurface) Handler() http.Handler {
	core := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gwID := GatewayIDFromContext(r)
		uid := uidFromRequest(r)

		if r.URL.Path == "/ticket" && r.Method == http.MethodPost {
			if !TerminalAvailable(ts.getenv) || gwID == "" || gwID != strings.TrimSpace(ts.getenv("GATEWAY_ID")) {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "tool_unavailable"})
				return
			}
			body, err := readJSONObject(r, 64*1024)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_conversation"})
				return
			}
			chID, _ := body["channelId"].(string)
			surface, _ := body["surface"].(string)
			if !isValidMattermostID(chID) || (surface != "browser" && surface != "computer" && surface != "themes") || len(body) != 2 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_conversation"})
				return
			}
			authHeader := r.Header.Get("Authorization")
			access, err := ts.cfg.ResolveAccess(r.Context(), gwID, authHeader)
			if err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "tool_unavailable"})
				return
			}
			if access.Kind != "allowed" {
				st := http.StatusForbidden
				if access.Kind == "unauthenticated" {
					st = http.StatusUnauthorized
				} else if access.Kind == "not_found" {
					st = http.StatusNotFound
				}
				writeJSON(w, st, map[string]string{"error": "tool_unavailable"})
				return
			}
			resolveFn := func(ctx context.Context) (*ToolConversation, error) {
				if surface == "browser" {
					return ts.cfg.ResolveChannel(ctx, uid, gwID, chID)
				}
				return ts.cfg.ResolveControl(ctx, uid, gwID, chID)
			}
			ctxConv, err := resolveFn(r.Context())
			if err != nil {
				st := http.StatusServiceUnavailable
				var ae *vmroutes.WorkspaceNativeAccessError
				if errors.As(err, &ae) {
					st = ae.Status
				}
				writeJSON(w, st, map[string]string{"error": "tool_unavailable"})
				return
			}
			if ctxConv.WorkspaceSlug != access.WorkspaceSlug {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			sess := &ToolSession{
				Surface:    surface,
				CanControl: access.CanControl,
				Context:    *ctxConv,
				Reauthorize: func(ctx context.Context) (bool, error) {
					cur, err := ts.cfg.ResolveAccess(ctx, gwID, authHeader)
					if err != nil {
						return false, err
					}
					if cur.Kind != "allowed" || cur.WorkspaceSlug != ctxConv.WorkspaceSlug || cur.CanControl != access.CanControl {
						return false, nil
					}
					next, err := resolveFn(ctx)
					if err != nil {
						var ae *vmroutes.WorkspaceNativeAccessError
						if errors.As(err, &ae) && ae.Status < 500 {
							return false, nil
						}
						return false, err
					}
					return next.WorkspaceSlug == ctxConv.WorkspaceSlug && next.SessionKey == ctxConv.SessionKey, nil
				},
			}
			ticket, expiresAt := ts.tickets.Issue(sess)
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusOK, map[string]any{
				"ticket":    ticket,
				"expiresAt": expiresAt.UTC().Format(time.RFC3339Nano),
			})
			return
		}

		if r.URL.Path == "/__openclaw__/assistant-media" && r.Method == http.MethodGet {
			q := r.URL.Query()
			ref := q.Get("source")
			if len(q) != 1 || ref == "" {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "media_unavailable"})
				return
			}
			ts.mu.Lock()
			live := ts.mediaOwners[ref]
			ts.mu.Unlock()
			if live == nil {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "media_unavailable"})
				return
			}
			live.mu.Lock()
			media, found := live.media[ref]
			isActive := live.active
			live.mu.Unlock()
			if !isActive || !found || time.Now().UnixMilli() > media.expiresAt.UnixMilli() || live.session.Context.UID != uid || live.session.Context.GatewayID != gwID {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "media_unavailable"})
				return
			}
			ctxT, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			okAuth, err := live.session.Reauthorize(ctxT)
			cancel()
			if err != nil || !okAuth {
				writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
				return
			}
			upBase, err := openclawcontrol.OpenClawControlUpstreamBase(ts.getenv)
			if err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": "media_unavailable"})
				return
			}
			targetURL := fmt.Sprintf("%s/g/%s/openclaw/__openclaw__/assistant-media?source=%s",
				strings.TrimRight(upBase.String(), "/"),
				url.PathEscape(live.session.Context.GatewayID),
				url.QueryEscape(media.source),
			)
			client := ts.cfg.HTTPClient
			if client == nil {
				client = &http.Client{Timeout: 30 * time.Second}
			}
			noRedir := *client
			noRedir.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
			reqUp, err := http.NewRequestWithContext(r.Context(), http.MethodGet, targetURL, nil)
			if err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": "media_unavailable"})
				return
			}
			hdr, err := openclawrpc.OpenClawProxyIdentityHeaders(live.session.Context.UID, openclawrpc.PodClientAddress(), "https", "")
			if err != nil {
				ts.cfg.Log("Tool media proxy identity headers invalid", map[string]any{"error": err.Error()})
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": "media_unavailable"})
				return
			}
			for k, vals := range hdr {
				for _, v := range vals {
					reqUp.Header.Add(k, v)
				}
			}
			if origin, err := openclawrpc.OpenClawProxyOrigin(ts.getenv); err == nil {
				reqUp.Header.Set("Origin", origin)
			}
			resp, err := noRedir.Do(reqUp)
			if err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": "media_unavailable"})
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": "media_unavailable"})
				return
			}
			body, err := io.ReadAll(io.LimitReader(resp.Body, maxToolMediaBytes+1))
			if err != nil || len(body) > maxToolMediaBytes {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": "media_unavailable"})
				return
			}
			ct := resp.Header.Get("Content-Type")
			if ct == "" {
				ct = "application/octet-stream"
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", ct)
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
			return
		}

		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
	})

	if ts.cfg.AuthMW != nil {
		return ts.cfg.AuthMW(core)
	}
	return core
}

func (ts *ToolSurface) FlushCaches() {
	if ts == nil {
		return
	}
	if ts.tickets != nil {
		ts.tickets.Flush()
	}
	ts.mu.Lock()
	for k, g := range ts.streamTickets {
		if g != nil && g.timer != nil {
			g.timer.Stop()
		}
		delete(ts.streamTickets, k)
	}
	ts.mu.Unlock()
}

func (ts *ToolSurface) RegisterWS(router *ws.UpgradeRouter, allowOrigin func(string, bool) bool) {
	var rpcMu sync.Mutex
	rpcRedeemed := make(map[*http.Request]*ToolSession)
	router.Add(ws.Route{
		Match: func(p string) bool { return strings.HasPrefix(p, ToolsRPCPrefix) },
		ExtractTicket: func(p string) (string, bool) {
			return chatproxy.WSTicketFromPath(p, ToolsRPCPrefix)
		},
		AllowOrigin:     allowOrigin,
		MaxPayloadBytes: 256 * 1024,
		Authorize: func(r *http.Request) error {
			ticket, ok := chatproxy.WSTicketFromPath(r.URL.Path, ToolsRPCPrefix)
			if !ok {
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "TOOL_ACCESS_DENIED"}
			}
			sess, found := ts.tickets.Redeem(ticket)
			if !found || sess == nil {
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "TOOL_ACCESS_DENIED"}
			}
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			okAuth, err := sess.Reauthorize(ctx)
			cancel()
			if err != nil || !okAuth {
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "TOOL_ACCESS_DENIED"}
			}
			rpcMu.Lock()
			rpcRedeemed[r] = sess
			rpcMu.Unlock()
			return nil
		},
		OnUpgrade: func(browser *ws.Conn, r *http.Request, _ string) {
			rpcMu.Lock()
			sess := rpcRedeemed[r]
			delete(rpcRedeemed, r)
			rpcMu.Unlock()
			if sess == nil {
				_ = browser.WriteClose(ws.ClosePolicyViolation, "Tool session missing")
				return
			}
			ts.bridgeToolRPC(browser, sess)
		},
	})

	var streamMu sync.Mutex
	streamRedeemed := make(map[*http.Request]*streamGrant)
	router.Add(ws.Route{
		Match: func(p string) bool { return strings.HasPrefix(p, ToolsStreamPrefix) },
		ExtractTicket: func(p string) (string, bool) {
			return chatproxy.WSTicketFromPath(p, ToolsStreamPrefix)
		},
		AllowOrigin:     allowOrigin,
		MaxPayloadBytes: 1024 * 1024,
		Authorize: func(r *http.Request) error {
			ticket, ok := chatproxy.WSTicketFromPath(r.URL.Path, ToolsStreamPrefix)
			if !ok {
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "TOOL_STREAM_DENIED"}
			}
			ts.mu.Lock()
			grant := ts.streamTickets[ticket]
			delete(ts.streamTickets, ticket)
			ts.mu.Unlock()
			if grant == nil || !grant.active {
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "TOOL_STREAM_DENIED"}
			}
			grant.live.mu.Lock()
			okLive := grant.live.active && len(grant.live.streams) < 8
			grant.live.mu.Unlock()
			if !okLive {
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "TOOL_STREAM_DENIED"}
			}
			ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
			okAuth, err := grant.live.session.Reauthorize(ctx)
			cancel()
			if err != nil || !okAuth {
				return &ws.AuthorizeError{StatusCode: http.StatusUnauthorized, ErrorCode: "TOOL_STREAM_DENIED"}
			}
			if grant.timer != nil {
				grant.timer.Stop()
			}
			streamMu.Lock()
			streamRedeemed[r] = grant
			streamMu.Unlock()
			return nil
		},
		OnUpgrade: func(browser *ws.Conn, r *http.Request, _ string) {
			streamMu.Lock()
			grant := streamRedeemed[r]
			delete(streamRedeemed, r)
			streamMu.Unlock()
			if grant == nil {
				_ = browser.WriteClose(ws.ClosePolicyViolation, "Tool stream ended")
				return
			}
			ts.bridgeToolStream(browser, grant)
		},
	})
}

func (ts *ToolSurface) bridgeToolRPC(browser *ws.Conn, sess *ToolSession) {
	live := &liveToolSession{
		session:      sess,
		active:       true,
		streams:      make(map[*ws.Conn]bool),
		media:        make(map[string]toolMediaEntry),
		grants:       make(map[string]*streamGrant),
		observations: make(map[string]time.Time),
		obsPaths:     make(map[string]string),
	}
	ctx, cancel := context.WithCancel(context.Background())
	var closeOnce sync.Once
	var sock *openclawrpc.NativeUserSocket
	var sockMu sync.Mutex

	closeAll := func(code uint16, reason string) {
		closeOnce.Do(func() {
			cancel()
			live.mu.Lock()
			live.active = false
			for _, ref := range live.mediaOrder {
				ts.mu.Lock()
				delete(ts.mediaOwners, ref)
				ts.mu.Unlock()
			}
			live.media = map[string]toolMediaEntry{}
			live.mediaOrder = nil
			grants := make([]*streamGrant, 0, len(live.grants))
			for _, g := range live.grants {
				grants = append(grants, g)
			}
			streams := make([]*ws.Conn, 0, len(live.streams))
			for sc := range live.streams {
				streams = append(streams, sc)
			}
			live.observations = map[string]time.Time{}
			live.obsPaths = map[string]string{}
			live.mu.Unlock()

			for _, g := range grants {
				ts.retireGrant(g)
			}
			for _, sc := range streams {
				_ = sc.WriteClose(ws.CloseNormalClosure, reason)
			}
			_ = browser.WriteClose(code, reason)
			sockMu.Lock()
			s := sock
			sockMu.Unlock()
			if s != nil {
				s.Close()
			}
		})
	}

	unavailable := func(err error) {
		ts.cfg.Log("Tool unavailable", map[string]any{"surface": sess.Surface, "error": openclawrpc.FormatRPCError(err)})
		closeAll(ws.CloseInternalServerErr, "Tool unavailable")
	}

	sockOpened, err := ts.cfg.OpenUpstream(ctx, sess.Context.UID, sess.Context.GatewayID)
	if err != nil {
		unavailable(err)
		return
	}
	sockMu.Lock()
	sock = sockOpened
	sockMu.Unlock()
	if !sockOpened.Scopes["operator.admin"] {
		closeAll(ws.ClosePolicyViolation, "Tool access changed")
		return
	}

	sendFrame := func(frame map[string]any) {
		live.mu.Lock()
		isAct := live.active
		live.mu.Unlock()
		if !isAct {
			return
		}
		b, err := json.Marshal(frame)
		if err != nil {
			return
		}
		if err := browser.WriteText(string(b)); err != nil {
			closeAll(ws.CloseInternalServerErr, "Tool write failed")
		}
	}

	rpcCall := func(method string, params map[string]any, timeout time.Duration) (any, error) {
		raw, err := sockOpened.RPC.Call(ctx, method, params, timeout)
		if err != nil {
			return nil, err
		}
		var out any
		if len(raw) > 0 {
			dec := json.NewDecoder(strings.NewReader(string(raw)))
			dec.UseNumber()
			if err := dec.Decode(&out); err != nil {
				return nil, err
			}
		}
		return out, nil
	}

	var profile string
	var desktopNodeID string
	var environments []map[string]any
	readEnvironment := func() (map[string]any, error) {
		expectedID, err := ReadDesktopNodeIdentity(ts.getenv("OCTOGEE_DESKTOP_NODE_IDENTITY_PATH"))
		if err != nil {
			return nil, err
		}
		nodesRes, err := rpcCall("node.list", map[string]any{}, 35*time.Second)
		if err != nil {
			return nil, err
		}
		nid, err := DesktopNodeIdentity(nodesRes, expectedID, ts.getenv("OCTOGEE_DESKTOP_NODE_NAME"))
		if err != nil {
			return nil, err
		}
		if desktopNodeID != "" && desktopNodeID != nid {
			return nil, errors.New("The shared desktop identity changed. Reconnect to continue.")
		}
		desktopNodeID = nid
		envRes, err := rpcCall("environments.status", map[string]any{"environmentId": "node:" + nid}, 35*time.Second)
		if err != nil {
			return nil, err
		}
		var egressRep *DesktopEgressReport
		if ts.cfg.EgressReport != nil {
			egressRep = ts.cfg.EgressReport()
		}
		return DesktopEnvironment(envRes, nid, egressRep)
	}

	if sess.Surface == "browser" {
		stRes, err := rpcCall("browser.request", map[string]any{"method": "GET", "path": "/", "target": "host"}, 35*time.Second)
		if err != nil {
			unavailable(err)
			return
		}
		stMap, _ := toMap(stRes)
		prof, _ := stMap["profile"].(string)
		if !browserProfileRe.MatchString(prof) {
			unavailable(errors.New("Native Browser returned no usable profile"))
			return
		}
		profile = prof
	} else if sess.Surface == "computer" {
		envObj, err := readEnvironment()
		if err != nil {
			unavailable(err)
			return
		}
		environments = []map[string]any{envObj}
	}

	mintStream := func(streamPath, kind string) (string, *streamGrant, error) {
		var b [16]byte
		_, _ = rand.Read(b[:])
		b[6] = (b[6] & 0x0f) | 0x40
		b[8] = (b[8] & 0x3f) | 0x80
		ticket := fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
		wsPath := fmt.Sprintf("/g/%s%s%s", url.PathEscape(sess.Context.GatewayID), ToolsStreamPrefix, ticket)
		live.mu.Lock()
		if !live.active || len(live.grants) >= 64 {
			live.mu.Unlock()
			return "", nil, errors.New("Too many tool streams")
		}
		grant := &streamGrant{
			live:       live,
			path:       streamPath,
			publicPath: wsPath,
			ticket:     ticket,
			kind:       kind,
			active:     true,
		}
		grant.timer = time.AfterFunc(30*time.Second, func() { ts.retireGrant(grant) })
		live.grants[wsPath] = grant
		live.mu.Unlock()

		ts.mu.Lock()
		ts.streamTickets[ticket] = grant
		ts.mu.Unlock()
		return wsPath, grant, nil
	}

	var refMu sync.Mutex
	browserRefs := make(map[string]BrowserTabRef)
	var browserRefOrder []string
	var latestTab *NativeBrowserTab
	rememberTab := func(res *NativeBrowserTab) {
		if res == nil {
			return
		}
		refMu.Lock()
		defer refMu.Unlock()
		if _, exists := browserRefs[res.Tab.TargetID]; !exists {
			if len(browserRefOrder) >= 64 {
				oldest := browserRefOrder[0]
				browserRefOrder = browserRefOrder[1:]
				delete(browserRefs, oldest)
			}
			browserRefOrder = append(browserRefOrder, res.Tab.TargetID)
		}
		browserRefs[res.Tab.TargetID] = res.Tab
		latestTab = res
	}

	unsub := sockOpened.RPC.SubscribeEvents(func(evName string, rawPayload json.RawMessage) {
		var payload any
		if len(rawPayload) > 0 {
			dec := json.NewDecoder(strings.NewReader(string(rawPayload)))
			dec.UseNumber()
			_ = dec.Decode(&payload)
		}
		if sess.Surface == "themes" && (evName == "plugins.changed" || evName == "users.prefs.changed") {
			sendFrame(map[string]any{"type": "event", "event": evName, "payload": payload})
			return
		}
		if profile != "" && sess.Context.SessionKey != "" && sess.Context.AgentID != "" {
			res := NativeBrowserResource(map[string]any{"event": evName, "payload": payload}, sess.Context.AgentID, sess.Context.SessionKey, profile)
			if res != nil {
				rememberTab(res)
				sendFrame(map[string]any{"type": "event", "event": "tools.browser-tab", "payload": res})
			}
		}
	})
	defer unsub()

	if profile != "" {
		subRes, err := rpcCall("sessions.messages.subscribe", map[string]any{
			"key":     sess.Context.SessionKey,
			"agentId": sess.Context.AgentID,
		}, 35*time.Second)
		if err == nil {
			subMap, _ := toMap(subRes)
			if subMap["subscribed"] == true && subMap["key"] == sess.Context.SessionKey {
				histRes, err := rpcCall("chat.history", map[string]any{
					"sessionKey": sess.Context.SessionKey,
					"agentId":    sess.Context.AgentID,
					"limit":      50,
					"maxBytes":   262144,
				}, 35*time.Second)
				if err == nil {
					if hm, ok := toMap(histRes); ok {
						if msgs, ok := hm["messages"].([]any); ok {
							for _, m := range msgs {
								if res := LatestNativeBrowserTabFromMessages([]any{m}, profile); res != nil {
									rememberTab(res)
								}
							}
						}
					}
				}
			}
		}
	}

	go func() {
		ticker := time.NewTicker(ts.cfg.AuthorizationInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				cCtx, cCancel := context.WithTimeout(ctx, 5*time.Second)
				ok, err := sess.Reauthorize(cCtx)
				cCancel()
				if err != nil || !ok {
					closeAll(ws.ClosePolicyViolation, "Tool authorization ended")
					return
				}
			}
		}
	}()

	readyPayload := map[string]any{
		"sessionKey": sess.Context.SessionKey,
		"userId":     sess.Context.UID,
		"canControl": sess.CanControl,
	}
	if latestTab != nil {
		readyPayload["browserTab"] = latestTab
	}
	if profile != "" {
		readyPayload["profile"] = profile
	}
	if environments != nil {
		readyPayload["environments"] = environments
		readyPayload["desktopSource"] = "node:" + desktopNodeID
	}
	sendFrame(map[string]any{"type": "event", "event": "tools.ready", "payload": readyPayload})

	var pendingMu sync.Mutex
	pending := make(map[string]bool)
	for {
		op, data, err := browser.ReadMessage()
		if err != nil {
			closeAll(ws.CloseNormalClosure, "Tool disconnected")
			return
		}
		if op == ws.OpcodeBinary {
			closeAll(ws.ClosePolicyViolation, "Invalid tool request")
			return
		}
		if op != ws.OpcodeText {
			continue
		}
		var frame map[string]any
		dec := json.NewDecoder(strings.NewReader(string(data)))
		dec.UseNumber()
		if err := dec.Decode(&frame); err != nil || frame == nil {
			closeAll(ws.ClosePolicyViolation, "Invalid tool request")
			return
		}
		id, _ := frame["id"].(string)
		method, _ := frame["method"].(string)
		pendingMu.Lock()
		if frame["type"] != "req" || id == "" || len(id) > 256 || method == "" || pending[id] || len(pending) >= 16 {
			pendingMu.Unlock()
			closeAll(ws.ClosePolicyViolation, "Invalid tool request")
			return
		}
		pending[id] = true
		pendingMu.Unlock()

		go func(reqID, reqMethod string, reqParams any) {
			defer func() {
				pendingMu.Lock()
				delete(pending, reqID)
				pendingMu.Unlock()
			}()

			var res any
			var opErr error
			switch {
			case sess.Surface == "browser" && reqMethod == "browser.request":
				if sess.Context.SessionKey == "" {
					opErr = errors.New("Browser conversation unavailable")
					break
				}
				refMu.Lock()
				refCopy := make(map[string]BrowserTabRef, len(browserRefs))
				for k, v := range browserRefs {
					refCopy[k] = v
				}
				refMu.Unlock()
				params, err := BrowserRequestParams(reqParams, profile, BrowserScope{
					SessionKey:     sess.Context.SessionKey,
					ReferencedTabs: refCopy,
				})
				if err != nil {
					opErr = err
					break
				}
				timeout := 35 * time.Second
				if params["path"] == "/download" {
					timeout = 155 * time.Second
				}
				res, opErr = rpcCall("browser.request", params, timeout)
				if opErr == nil {
					if payload, ok := toMap(res); ok {
						switch params["path"] {
						case "/screencast":
							sp, err := BrowserStreamPath(payload)
							if err != nil {
								opErr = err
								break
							}
							wsPath, _, err := mintStream(sp, "browser")
							if err != nil {
								opErr = err
								break
							}
							parts := strings.Split(wsPath, "/")
							payload["token"] = parts[len(parts)-1]
							payload["wsPath"] = wsPath
						case "/screenshot":
							if ref, err := ts.registerMedia(live, payload["path"]); err == nil {
								payload["path"] = ref
							} else {
								opErr = err
							}
						case "/download":
							if dl, ok := toMap(payload["download"]); ok {
								if ref, err := ts.registerMedia(live, dl["path"]); err == nil {
									dl["path"] = ref
								} else {
									opErr = err
								}
							}
						}
					}
				}

			case sess.Surface == "computer":
				switch reqMethod {
				case "desktop.observe":
					live.mu.Lock()
					now := time.Now()
					for k, exp := range live.observations {
						if !exp.After(now) {
							delete(live.observations, k)
							delete(live.obsPaths, k)
						}
					}
					if len(live.observations) >= 64 || len(live.grants) > 62 {
						live.mu.Unlock()
						opErr = errors.New("Too many desktop observations")
						break
					}
					live.mu.Unlock()
					if _, err := readEnvironment(); err != nil {
						opErr = err
						break
					}
					obsParams, err := DesktopObserveParams(reqParams, sess.CanControl, desktopNodeID)
					if err != nil {
						opErr = err
						break
					}
					res, opErr = rpcCall("desktop.observe", obsParams, 35*time.Second)
					if opErr == nil {
						obs, _ := toMap(res)
						if obs == nil || obs["transport"] != "rfb" {
							opErr = errors.New("Invalid native desktop observation")
							break
						}
						if _, ok := obs["control"].(bool); !ok {
							opErr = errors.New("Invalid native desktop observation")
							break
						}
						sp, err := DesktopStreamPath(obs["wsPath"], "rfb")
						if err != nil {
							opErr = err
							break
						}
						wsPath, grant, err := mintStream(sp, "rfb")
						if err != nil {
							opErr = err
							break
						}
						live.mu.Lock()
						live.observations[wsPath] = time.Now().Add(365 * 24 * time.Hour)
						live.obsPaths[wsPath] = grant.path
						live.mu.Unlock()
						obs["wsPath"] = wsPath
						if audio, ok := toMap(obs["audio"]); ok {
							ap, err := DesktopStreamPath(audio["wsPath"], "audio")
							if err != nil {
								opErr = err
								break
							}
							awsPath, agrant, err := mintStream(ap, "audio")
							if err != nil {
								opErr = err
								break
							}
							audio["wsPath"] = awsPath
							grant.audio = agrant
						}
					}
				case "desktop.release":
					pm, ok := toMap(reqParams)
					wsPath, sok := pm["wsPath"].(string)
					if !ok || len(pm) != 1 || !sok {
						opErr = errors.New("Desktop observation is unavailable")
						break
					}
					live.mu.Lock()
					exp, exists := live.observations[wsPath]
					rawPath := live.obsPaths[wsPath]
					grant := live.grants[wsPath]
					live.mu.Unlock()
					if !exists || !exp.After(time.Now()) {
						opErr = errors.New("Desktop observation is unavailable")
						break
					}
					res, opErr = rpcCall("desktop.release", map[string]any{"wsPath": rawPath}, 35*time.Second)
					if grant != nil {
						ts.retireGrant(grant)
					}
					live.mu.Lock()
					delete(live.observations, wsPath)
					delete(live.obsPaths, wsPath)
					live.mu.Unlock()
				case "environments.status", "environments.list":
					pm, ok := toMap(reqParams)
					if !ok {
						opErr = errors.New("Desktop inventory is unavailable")
						break
					}
					if reqMethod == "environments.status" {
						if len(pm) != 1 || pm["environmentId"] != "node:"+desktopNodeID {
							opErr = errors.New("Desktop inventory is unavailable")
							break
						}
					} else if len(pm) != 0 {
						opErr = errors.New("Desktop inventory is unavailable")
						break
					}
					envObj, err := readEnvironment()
					if err != nil {
						opErr = err
						break
					}
					if reqMethod == "environments.status" {
						res = envObj
					} else {
						res = map[string]any{"environments": []map[string]any{envObj}}
					}
				default:
					opErr = errors.New("Tool operation is unavailable")
				}

			case sess.Surface == "themes" && (reqMethod == "themes.list" || reqMethod == "themes.get"):
				pm, ok := toMap(reqParams)
				if !ok {
					opErr = errors.New("Theme operation is unavailable")
					break
				}
				if reqMethod == "themes.list" {
					if len(pm) != 0 {
						opErr = errors.New("Theme operation is unavailable")
						break
					}
				} else {
					if !exactKeysAllowed(pm, map[string]bool{"id": true}) {
						opErr = errors.New("Theme operation is unavailable")
						break
					}
					if idVal, has := pm["id"]; has && idVal != nil {
						s, ok := idVal.(string)
						if !ok || len(s) < 1 || len(s) > themeIDMax {
							opErr = errors.New("Theme operation is unavailable")
							break
						}
					}
				}
				res, opErr = rpcCall(reqMethod, pm, 35*time.Second)

			default:
				opErr = errors.New("Tool operation is unavailable")
			}

			if opErr != nil {
				var we *openclawrpc.WireError
				errObj := map[string]any{
					"code":    "TOOL_UNAVAILABLE",
					"message": opErr.Error(),
				}
				if errors.As(opErr, &we) {
					errObj = map[string]any{
						"code":    string(we.Code),
						"message": we.Message,
					}
					if we.Details != nil {
						errObj["details"] = we.Details
					}
				}
				sendFrame(map[string]any{"type": "res", "id": reqID, "ok": false, "error": errObj})
				return
			}
			sendFrame(map[string]any{"type": "res", "id": reqID, "ok": true, "payload": res})
		}(id, method, frame["params"])
	}
}

func (ts *ToolSurface) bridgeToolStream(browser *ws.Conn, grant *streamGrant) {
	upBase, err := openclawcontrol.OpenClawControlUpstreamBase(ts.getenv)
	if err != nil {
		ts.retireGrant(grant)
		_ = browser.WriteClose(ws.CloseInternalServerErr, "Tool stream unavailable")
		return
	}
	targetURL := strings.Replace(strings.TrimRight(upBase.String(), "/"), "http", "ws", 1) + grant.path
	hdr, err := openclawrpc.OpenClawProxyIdentityHeaders(grant.live.session.Context.UID, openclawrpc.PodClientAddress(), "https", "")
	if err != nil {
		ts.cfg.Log("Tool stream proxy identity headers invalid", map[string]any{"error": err.Error()})
		ts.retireGrant(grant)
		_ = browser.WriteClose(ws.CloseInternalServerErr, "Tool stream unavailable")
		return
	}
	if origin, err := openclawrpc.OpenClawProxyOrigin(ts.getenv); err == nil {
		hdr.Set("Origin", origin)
	}
	ctx, cancel := context.WithCancel(context.Background())
	native, err := ts.cfg.OpenStreamWS(ctx, targetURL, hdr)
	if err != nil {
		cancel()
		ts.retireGrant(grant)
		_ = browser.WriteClose(ws.CloseInternalServerErr, "Tool stream failed")
		return
	}

	grant.live.mu.Lock()
	if !grant.active || !grant.live.active || len(grant.live.streams) >= 8 {
		grant.live.mu.Unlock()
		cancel()
		ts.retireGrant(grant)
		_ = browser.WriteClose(ws.ClosePolicyViolation, "Tool stream ended")
		_ = native.Close()
		return
	}
	grant.live.streams[browser] = true
	grant.live.streams[native] = true
	grant.live.mu.Unlock()

	var once sync.Once
	closeStream := func() {
		once.Do(func() {
			cancel()
			ts.retireGrant(grant)
			grant.live.mu.Lock()
			delete(grant.live.streams, browser)
			delete(grant.live.streams, native)
			grant.live.mu.Unlock()
			_ = browser.Close()
			_ = native.Close()
		})
	}

	go func() {
		for {
			op, data, err := native.ReadMessage()
			if err != nil {
				closeStream()
				return
			}
			if op == ws.OpcodeBinary {
				if err := browser.WriteBinary(data); err != nil {
					closeStream()
					return
				}
			} else if op == ws.OpcodeText {
				if err := browser.WriteText(string(data)); err != nil {
					closeStream()
					return
				}
			}
		}
	}()

	for {
		op, data, err := browser.ReadMessage()
		if err != nil {
			closeStream()
			return
		}
		isBinary := op == ws.OpcodeBinary
		permitted := grant.kind == "rfb" && isBinary
		if grant.kind == "audio" && op == ws.OpcodeText {
			var cmd map[string]any
			if err := json.Unmarshal(data, &cmd); err == nil && len(cmd) == 1 {
				act, _ := cmd["action"].(string)
				if act == "start" || act == "stop" {
					permitted = true
				}
			}
		}
		if !permitted {
			_ = browser.WriteClose(ws.ClosePolicyViolation, "Tool stream input is unavailable")
			_ = native.Close()
			closeStream()
			return
		}
		if isBinary {
			if err := native.WriteBinary(data); err != nil {
				closeStream()
				return
			}
		} else {
			if err := native.WriteText(string(data)); err != nil {
				closeStream()
				return
			}
		}
	}
}

func SortStringsCopy(items []string) []string {
	out := append([]string(nil), items...)
	sort.Strings(out)
	return out
}
