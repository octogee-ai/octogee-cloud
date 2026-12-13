package edgeroutes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
)

const (
	openAICodexDefaultProfileID = "openai:octogee-chatgpt"
	claudeCLIDefaultProfileID   = "anthropic:claude-cli"
	googlePlanDefaultProfileID  = "google:octogee-gemini"
)

var byosubFlowIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type ByosubGatewayAssignment struct {
	Slug        string
	GatewayID   string
	RefProvider string
}

type ByosubFlowRecord struct {
	UID                     string
	GatewayID               string
	AgentID                 string
	Provider                string
	ModelCredentialProvider string
}

type byosubOAuthEntry struct {
	SubscriptionProvider    string
	ModelCredentialProvider string
	GatewayFlow             string
}

var byosubOAuthCatalog = map[string]byosubOAuthEntry{
	"openai": {
		SubscriptionProvider:    "openai",
		ModelCredentialProvider: "openai-codex",
		GatewayFlow:             "device-auth",
	},
	"anthropic": {
		SubscriptionProvider:    "anthropic",
		ModelCredentialProvider: "claude-cli",
		GatewayFlow:             "claude-sso",
	},
	"google": {
		SubscriptionProvider:    "google",
		ModelCredentialProvider: "google-plan",
		GatewayFlow:             "google-plan",
	},
}

func oauthEntryByProviderID(providerID string) (byosubOAuthEntry, bool) {
	switch providerID {
	case "openai-codex":
		return byosubOAuthCatalog["openai"], true
	case "claude-cli":
		return byosubOAuthCatalog["anthropic"], true
	case "google-plan":
		return byosubOAuthCatalog["google"], true
	default:
		return byosubOAuthEntry{}, false
	}
}

type ByosubBrokerClient interface {
	ResolveUserGateway(ctx context.Context, uid string) (*ByosubGatewayAssignment, error)
	ReadFlow(ctx context.Context, flowID string) (*ByosubFlowRecord, error)
	BrokerFlow(ctx context.Context, flowID, agentID, provider string) error
}

type ByosubGatewayFlowClient interface {
	Start(ctx context.Context, gatewayID, flow, agentID string) (map[string]any, error)
	Status(ctx context.Context, gatewayID, flow, flowID string) (map[string]any, error)
	Submit(ctx context.Context, gatewayID, flow, flowID, code string) (map[string]any, error)
}

type httpByosubBroker struct {
	getenv     func(string) string
	httpClient *http.Client
	tokenPath  string
}

func (b *httpByosubBroker) baseURL() (string, error) {
	base := strings.TrimSpace(b.getenv("FLEET_BROKER_URL"))
	if base == "" {
		base = strings.TrimSpace(b.getenv("OCTOGEE_API_URL"))
	}
	if base == "" {
		return "", errors.New("FLEET_BROKER_URL or OCTOGEE_API_URL is required")
	}
	return strings.TrimRight(base, "/"), nil
}

func (b *httpByosubBroker) postJSON(ctx context.Context, path string, payload any) (int, map[string]any, error) {
	base, err := b.baseURL()
	if err != nil {
		return 0, nil, err
	}
	raw, _ := json.Marshal(payload)
	ctxT, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	resp, err := doInternalRequest(ctxT, b.httpClient, http.MethodPost, base+path, map[string]string{"Content-Type": "application/json"}, raw, b.tokenPath, false, b.getenv)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if resp.StatusCode == http.StatusNotFound {
		return http.StatusNotFound, nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, nil, fmt.Errorf("byosub broker %d %s", resp.StatusCode, string(bodyBytes))
	}
	var out map[string]any
	if len(bodyBytes) > 0 {
		_ = json.Unmarshal(bodyBytes, &out)
	}
	return resp.StatusCode, out, nil
}

func (b *httpByosubBroker) ResolveUserGateway(ctx context.Context, uid string) (*ByosubGatewayAssignment, error) {
	status, payload, err := b.postJSON(ctx, "/internal/byok/byosub-user", map[string]string{"uid": uid})
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound || payload == nil {
		return nil, nil
	}
	user, ok := toMap(payload["user"])
	if !ok || user["uid"] != uid {
		return nil, nil
	}
	slug, _ := user["slug"].(string)
	gwID, _ := user["gatewayId"].(string)
	if slug == "" || !isValidGatewayID(gwID) {
		return nil, nil
	}
	var refProvider string
	if rawRP := user["refProvider"]; rawRP != nil {
		s, ok := rawRP.(string)
		if !ok || (s != "openai" && s != "anthropic" && s != "google") {
			return nil, nil
		}
		refProvider = s
	}
	return &ByosubGatewayAssignment{
		Slug:        slug,
		GatewayID:   gwID,
		RefProvider: refProvider,
	}, nil
}

func (b *httpByosubBroker) ReadFlow(ctx context.Context, flowID string) (*ByosubFlowRecord, error) {
	status, payload, err := b.postJSON(ctx, "/internal/byok/byosub-flow-read", map[string]string{"flowId": flowID})
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound || payload == nil {
		return nil, nil
	}
	flow, ok := toMap(payload["flow"])
	if !ok {
		return nil, nil
	}
	uid, uok := flow["uid"].(string)
	gwID, gok := flow["gatewayId"].(string)
	agentID, aok := flow["agentId"].(string)
	provider, pok := flow["provider"].(string)
	if !uok || !gok || !isValidGatewayID(gwID) || !aok || !pok {
		return nil, nil
	}
	mcp, _ := flow["modelCredentialProvider"].(string)
	return &ByosubFlowRecord{
		UID:                     uid,
		GatewayID:               gwID,
		AgentID:                 agentID,
		Provider:                provider,
		ModelCredentialProvider: mcp,
	}, nil
}

func (b *httpByosubBroker) BrokerFlow(ctx context.Context, flowID, agentID, provider string) error {
	_, _, err := b.postJSON(ctx, "/internal/byok/byosub-flow", map[string]string{
		"flowId":   flowID,
		"agentId":  agentID,
		"provider": provider,
	})
	return err
}

type httpByosubGatewayClient struct {
	getenv     func(string) string
	httpClient *http.Client
}

func (c *httpByosubGatewayClient) call(ctx context.Context, gatewayID, method, path string, body any) (map[string]any, error) {
	local := strings.TrimSpace(c.getenv("GATEWAY_ID"))
	if local == "" || gatewayID != local {
		return nil, errors.New("Subscription auth must run on the assigned gateway")
	}
	port := strings.TrimSpace(c.getenv("FLEET_CONTROLLER_PORT"))
	if port == "" {
		port = "3003"
	}
	base := "http://127.0.0.1:" + port
	var raw []byte
	if body != nil {
		raw, _ = json.Marshal(body)
	}
	client := c.httpClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	var reader io.Reader
	if raw != nil {
		reader = strings.NewReader(string(raw))
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	key := strings.TrimSpace(c.getenv("OPENCLAW_GATEWAY_TOKEN"))
	if key == "" {
		key = strings.TrimSpace(c.getenv("INTERNAL_SERVICE_KEY"))
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("x-internal-service-key", key)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512*1024))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("gateway %d %s", resp.StatusCode, string(b))
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *httpByosubGatewayClient) Start(ctx context.Context, gatewayID, flow, agentID string) (map[string]any, error) {
	return c.call(ctx, gatewayID, http.MethodPost, "/internal/byosub/"+flow+"/start", map[string]string{"agentId": agentID})
}

func (c *httpByosubGatewayClient) Status(ctx context.Context, gatewayID, flow, flowID string) (map[string]any, error) {
	return c.call(ctx, gatewayID, http.MethodGet, "/internal/byosub/"+flow+"/status/"+url.PathEscape(flowID), nil)
}

func (c *httpByosubGatewayClient) Submit(ctx context.Context, gatewayID, flow, flowID, code string) (map[string]any, error) {
	return c.call(ctx, gatewayID, http.MethodPost, "/internal/byosub/"+flow+"/submit", map[string]string{"flowId": flowID, "code": code})
}

type ByosubAuthConfig struct {
	Broker        ByosubBrokerClient
	GatewayClient ByosubGatewayFlowClient
	AuthMW        func(http.Handler) http.Handler
	Getenv        func(string) string
	HTTPClient    *http.Client
	TokenPath     string
}

func NewByosubAuthHandler(cfg ByosubAuthConfig) http.Handler {
	getenv := getenvOrDefault(cfg.Getenv)
	broker := cfg.Broker
	if broker == nil {
		broker = &httpByosubBroker{getenv: getenv, httpClient: cfg.HTTPClient, tokenPath: cfg.TokenPath}
	}
	gwClient := cfg.GatewayClient
	if gwClient == nil {
		gwClient = &httpByosubGatewayClient{getenv: getenv, httpClient: cfg.HTTPClient}
	}

	core := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		uid := uidFromRequest(r)
		if uid == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Unauthenticated"})
			return
		}
		p := r.URL.Path
		localGW := strings.TrimSpace(getenv("GATEWAY_ID"))

		if p == "/connect" && r.Method == http.MethodPost {
			body, _ := readJSONObject(r, 64*1024)
			provider := "openai"
			if body != nil {
				if rawProv, ok := body["provider"]; ok && rawProv != nil {
					provider = fmt.Sprint(rawProv)
				}
			}
			entry, ok := byosubOAuthCatalog[provider]
			if !ok {
				writeJSON(w, http.StatusBadRequest, map[string]any{
					"error":     "Unsupported provider: " + provider,
					"supported": []string{"openai", "anthropic", "google"},
				})
				return
			}
			resolved, err := broker.ResolveUserGateway(r.Context(), uid)
			if err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
				return
			}
			if resolved == nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "No provisioned workspace/gateway for this user"})
				return
			}
			if localGW == "" || resolved.GatewayID != localGW {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "not_on_this_pod"})
				return
			}
			if !auth.IsIsolatedGatewayClassValue(getenv("GATEWAY_CLASS")) {
				writeJSON(w, http.StatusConflict, map[string]string{
					"code":  "subscription-runtime-required",
					"error": "A private isolated runtime is required before connecting a personal subscription",
				})
				return
			}
			agentID := "octogee-" + resolved.Slug + "-coach"
			out, err := gwClient.Start(r.Context(), resolved.GatewayID, entry.GatewayFlow, agentID)
			if err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Gateway auth flow unavailable: " + err.Error()})
				return
			}
			flowID, _ := out["flowId"].(string)
			if err := broker.BrokerFlow(r.Context(), flowID, agentID, entry.SubscriptionProvider); err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Gateway auth flow unavailable: " + err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, out)
			return
		}

		if strings.HasPrefix(p, "/status/") && r.Method == http.MethodGet {
			flowID := strings.TrimPrefix(p, "/status/")
			flow, err := broker.ReadFlow(r.Context(), flowID)
			if err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
				return
			}
			if flow == nil || flow.UID != uid {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "flow not found"})
				return
			}
			if localGW == "" || flow.GatewayID != localGW {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "not_on_this_pod"})
				return
			}
			entry, ok := func() (byosubOAuthEntry, bool) {
				if flow.ModelCredentialProvider != "" {
					return oauthEntryByProviderID(flow.ModelCredentialProvider)
				}
				e, ok := byosubOAuthCatalog[flow.Provider]
				return e, ok
			}()
			if !ok {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Unsupported provider: " + flow.Provider})
				return
			}
			out, err := gwClient.Status(r.Context(), flow.GatewayID, entry.GatewayFlow, flowID)
			if err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Gateway status unavailable: " + err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, out)
			return
		}

		if p == "/sso/submit" && r.Method == http.MethodPost {
			body, err := readJSONObject(r, 64*1024)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "flowId and code required"})
				return
			}
			flowID, fok := body["flowId"].(string)
			code, cok := body["code"].(string)
			if !fok || !byosubFlowIDRe.MatchString(flowID) || !cok || code == "" {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "flowId and code required"})
				return
			}
			flow, err := broker.ReadFlow(r.Context(), flowID)
			if err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
				return
			}
			if flow == nil || flow.UID != uid {
				writeJSON(w, http.StatusNotFound, map[string]string{"error": "flow not found"})
				return
			}
			if localGW == "" || flow.GatewayID != localGW {
				writeJSON(w, http.StatusConflict, map[string]string{"error": "not_on_this_pod"})
				return
			}
			entry, ok := func() (byosubOAuthEntry, bool) {
				if flow.ModelCredentialProvider != "" {
					return oauthEntryByProviderID(flow.ModelCredentialProvider)
				}
				e, ok := byosubOAuthCatalog[flow.Provider]
				return e, ok
			}()
			if !ok || (entry.GatewayFlow != "claude-sso" && entry.GatewayFlow != "google-plan") {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "flow does not accept a pasted authorization code"})
				return
			}
			out, err := gwClient.Submit(r.Context(), flow.GatewayID, entry.GatewayFlow, flowID, code)
			if err != nil {
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Gateway SSO unavailable: " + err.Error()})
				return
			}
			writeJSON(w, http.StatusOK, out)
			return
		}

		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
	})

	if cfg.AuthMW != nil {
		return cfg.AuthMW(core)
	}
	return core
}

type ByosubHealthConfig struct {
	ResolveUserGateway   func(ctx context.Context, uid string) (*ByosubGatewayAssignment, error)
	LocalGatewayID       func() string
	IsMounted            func(slug string) bool
	ReadStorePresent     func(agentID, profileID string) (bool, error)
	ReadProfileExpiresAt func(agentID, profileID string) (*int64, error)
	ReadAuthStateText    func(agentID string) (string, error)
	Now                  func() int64
	AuthMW               func(http.Handler) http.Handler
	Getenv               func(string) string
	HTTPClient           *http.Client
	TokenPath            string
}

func subscriptionProfileIDFor(refProvider string) string {
	switch refProvider {
	case "anthropic":
		return claudeCLIDefaultProfileID
	case "google":
		return googlePlanDefaultProfileID
	default:
		return openAICodexDefaultProfileID
	}
}

func DeriveCodexAuthHealth(authStateText, profileID string, nowMs int64) string {
	if strings.TrimSpace(authStateText) == "" {
		return "ok"
	}
	var parsed map[string]any
	dec := json.NewDecoder(strings.NewReader(authStateText))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil {
		return "ok"
	}
	usageStats, ok := toMap(parsed["usageStats"])
	if !ok {
		return "ok"
	}
	stats, ok := toMap(usageStats[profileID])
	if !ok || stats["disabledReason"] != "auth_permanent" {
		return "ok"
	}
	if until, ok := jsonInt(stats["disabledUntil"], 0, 1<<53-1); ok && until <= nowMs {
		return "ok"
	}
	return "needs_reauth"
}

func DeriveByosubHealth(mountedHere bool, refProvider string, storePresent bool, profileExpiresAt *int64, authStateText, profileID string, nowMs int64) map[string]any {
	if !mountedHere {
		return map[string]any{"connected": false, "status": "not_on_this_pod"}
	}
	if refProvider == "" {
		return map[string]any{"connected": false, "status": "not_connected"}
	}
	if !storePresent {
		return map[string]any{"connected": false, "status": "missing", "provider": refProvider}
	}
	if profileExpiresAt != nil && *profileExpiresAt <= nowMs {
		return map[string]any{"connected": false, "status": "needs_reauth", "provider": refProvider}
	}
	if DeriveCodexAuthHealth(authStateText, profileID, nowMs) == "needs_reauth" {
		return map[string]any{"connected": false, "status": "needs_reauth", "provider": refProvider}
	}
	return map[string]any{"connected": true, "status": "healthy", "provider": refProvider}
}

func readProfileRecord(openclawDir, agentID, profileID string) map[string]any {
	p := filepath.Join(openclawDir, "agents", agentID, "agent", "auth-profiles.json")
	b, err := os.ReadFile(p)
	if err != nil {
		return nil
	}
	var store map[string]any
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.UseNumber()
	if err := dec.Decode(&store); err != nil {
		return nil
	}
	profiles, ok := toMap(store["profiles"])
	if !ok {
		return nil
	}
	prof, _ := toMap(profiles[profileID])
	return prof
}

func NewByosubHealthHandler(cfg ByosubHealthConfig) http.Handler {
	getenv := getenvOrDefault(cfg.Getenv)
	customersDir := strings.TrimSpace(getenv("CUSTOMERS_DIR"))
	if customersDir == "" {
		customersDir = "/home/node/.openclaw/customers"
	}
	openclawDir := strings.TrimSpace(getenv("OPENCLAW_DIR"))
	if openclawDir == "" {
		openclawDir = filepath.Dir(customersDir)
	}
	broker := &httpByosubBroker{getenv: getenv, httpClient: cfg.HTTPClient, tokenPath: cfg.TokenPath}
	resolveGW := cfg.ResolveUserGateway
	if resolveGW == nil {
		resolveGW = broker.ResolveUserGateway
	}
	localGW := cfg.LocalGatewayID
	if localGW == nil {
		localGW = func() string { return strings.TrimSpace(getenv("GATEWAY_ID")) }
	}
	isMounted := cfg.IsMounted
	if isMounted == nil {
		isMounted = func(slug string) bool {
			info, err := os.Stat(filepath.Join(customersDir, slug))
			return err == nil && info.IsDir()
		}
	}
	readPresent := cfg.ReadStorePresent
	if readPresent == nil {
		readPresent = func(agentID, profileID string) (bool, error) {
			return readProfileRecord(openclawDir, agentID, profileID) != nil, nil
		}
	}
	readExpires := cfg.ReadProfileExpiresAt
	if readExpires == nil {
		readExpires = func(agentID, profileID string) (*int64, error) {
			rec := readProfileRecord(openclawDir, agentID, profileID)
			if rec == nil {
				return nil, nil
			}
			if v, ok := jsonInt(rec["expires"], 0, 1<<53-1); ok {
				return &v, nil
			}
			return nil, nil
		}
	}
	readState := cfg.ReadAuthStateText
	if readState == nil {
		readState = func(agentID string) (string, error) {
			p := filepath.Join(openclawDir, "agents", agentID, "agent", "auth-state.json")
			b, err := os.ReadFile(p)
			if err != nil {
				return "", nil
			}
			return string(b), nil
		}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() int64 { return time.Now().UnixMilli() }
	}

	core := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" || r.Method != http.MethodGet {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		pathGW := GatewayIDFromContext(r)
		local := localGW()
		if !isValidGatewayID(pathGW) || local == "" || local != pathGW {
			writeJSON(w, http.StatusOK, map[string]any{"connected": false, "status": "not_on_this_pod"})
			return
		}
		uid := uidFromRequest(r)
		resolved, err := resolveGW(r.Context(), uid)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		if resolved == nil {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"connected": false, "status": "not_provisioned"})
			return
		}
		if resolved.GatewayID != local {
			writeJSON(w, http.StatusOK, map[string]any{"connected": false, "status": "not_on_this_pod"})
			return
		}
		agentID := "octogee-" + resolved.Slug + "-coach"
		if !safeAgentIDRe.MatchString(agentID) {
			writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"connected": false, "status": "not_provisioned"})
			return
		}
		mountedHere := isMounted(resolved.Slug)
		profileID := subscriptionProfileIDFor(resolved.RefProvider)
		if resolved.RefProvider == "" {
			writeJSON(w, http.StatusOK, DeriveByosubHealth(mountedHere, "", false, nil, "", profileID, nowFn()))
			return
		}
		present, err := readPresent(agentID, profileID)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		var expiresAt *int64
		if profileID == claudeCLIDefaultProfileID {
			expiresAt, err = readExpires(agentID, profileID)
			if err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
				return
			}
		}
		stateText, err := readState(agentID)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, DeriveByosubHealth(mountedHere, resolved.RefProvider, present, expiresAt, stateText, profileID, nowFn()))
	})

	if cfg.AuthMW != nil {
		return cfg.AuthMW(core)
	}
	return core
}
