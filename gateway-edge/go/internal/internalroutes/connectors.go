package internalroutes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/vmroutes"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

const (
	connectorApprovalPlugin    = "octogee-connector-tools"
	connectorApprovalTimeoutMs = 600_000
)

var materializableConnectors = map[string]bool{
	"github":     true,
	"vercel":     true,
	"netlify":    true,
	"cloudflare": true,
	"npm":        true,
	"gemini":     true,
}

func IsConnectorAgentRuntimeTokenMaterializable(id string) bool {
	return materializableConnectors[id]
}

type ConnectorTokenReadError struct {
	Status    int
	ErrorCode string
}

func (e *ConnectorTokenReadError) Error() string {
	return fmt.Sprintf("connector token read failed (%d): %s", e.Status, e.ErrorCode)
}

type GithubProjectCloneAccess struct {
	AccessToken string
	Owner       string
	Repo        string
}

type ConnectorsDeps struct {
	Getenv             func(string) string
	Logger             *logging.Logger
	Client             *http.Client
	AuthMW             func(http.Handler) http.Handler
	Reviewer           auth.Reviewer
	ClaimedOwnerSlug   func() string
	ReadRuntimeToken   func(ctx context.Context, connectorID string) (string, bool, error)
	ReadGithubCloneAcc func(ctx context.Context, projectSlug string) (*GithubProjectCloneAccess, error)
	CloneGithub        func(ctx context.Context, usersRoot, builderSlug, projectSlug, owner, repo, token string) (string, error)
}

func NewInternalConnectorsHandler(deps ConnectorsDeps) http.Handler {
	getenv := deps.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	authMW := deps.AuthMW
	if authMW == nil {
		authMW = func(next http.Handler) http.Handler {
			return auth.RequireGatewayInternalAuth(auth.InternalAuthOptions{
				Reviewer: deps.Reviewer,
				Getenv:   getenv,
			}, next)
		}
	}
	claimedSlug := deps.ClaimedOwnerSlug
	if claimedSlug == nil {
		claimedSlug = func() string { return "" }
	}
	readToken := deps.ReadRuntimeToken
	if readToken == nil {
		readToken = func(ctx context.Context, connectorID string) (string, bool, error) {
			base := strings.TrimRight(strings.TrimSpace(getenv("CONNECTOR_TOKEN_BROKER_URL")), "/")
			gwID := strings.TrimSpace(getenv("GATEWAY_ID"))
			slug := claimedSlug()
			if base == "" || gwID == "" || slug == "" {
				return "", false, errors.New("CONNECTOR_TOKEN_BROKER_URL, GATEWAY_ID and claimed owner are required")
			}
			hdrs, err := auth.SidecarBrokerHeaders("", getenv)
			if err != nil {
				return "", false, &ConnectorTokenReadError{Status: 503, ErrorCode: "sidecar_broker_credential_unavailable"}
			}
			hdrs.Set("Content-Type", "application/json")
			payload, _ := json.Marshal(map[string]any{
				"gatewayId":   gwID,
				"connectorId": connectorID,
				"access": map[string]string{
					"kind":        "owner-runtime",
					"builderSlug": slug,
				},
			})
			resp, err := auth.InternalFetch(ctx, http.MethodPost, base+"/internal/connectors/access-token", hdrs, payload, auth.InternalFetchOptions{
				Client:  deps.Client,
				Timeout: 15 * time.Second,
				Getenv:  getenv,
			})
			if err != nil {
				return "", false, err
			}
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusNotFound {
				return "", false, nil
			}
			var body map[string]any
			_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body)
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				errCode, _ := body["error"].(string)
				if errCode == "" {
					errCode = fmt.Sprintf("broker HTTP %d", resp.StatusCode)
				}
				return "", false, &ConnectorTokenReadError{Status: resp.StatusCode, ErrorCode: errCode}
			}
			tok, _ := body["accessToken"].(string)
			if tok == "" {
				return "", false, errors.New("connector token broker returned malformed response")
			}
			return tok, true, nil
		}
	}
	readClone := deps.ReadGithubCloneAcc
	if readClone == nil {
		readClone = func(ctx context.Context, projectSlug string) (*GithubProjectCloneAccess, error) {
			base := strings.TrimRight(strings.TrimSpace(getenv("CONNECTOR_TOKEN_BROKER_URL")), "/")
			gwID := strings.TrimSpace(getenv("GATEWAY_ID"))
			slug := claimedSlug()
			if base == "" || gwID == "" || slug == "" {
				return nil, errors.New("CONNECTOR_TOKEN_BROKER_URL, GATEWAY_ID and claimed owner are required")
			}
			hdrs, err := auth.SidecarBrokerHeaders("", getenv)
			if err != nil {
				return nil, &ConnectorTokenReadError{Status: 503, ErrorCode: "sidecar_broker_credential_unavailable"}
			}
			hdrs.Set("Content-Type", "application/json")
			payload, _ := json.Marshal(map[string]any{
				"gatewayId":   gwID,
				"connectorId": "github",
				"access": map[string]string{
					"kind":        "project-clone",
					"builderSlug": slug,
					"projectSlug": projectSlug,
				},
			})
			resp, err := auth.InternalFetch(ctx, http.MethodPost, base+"/internal/connectors/github-project-clone-access", hdrs, payload, auth.InternalFetchOptions{
				Client:  deps.Client,
				Timeout: 15 * time.Second,
				Getenv:  getenv,
			})
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusNotFound {
				return nil, nil
			}
			var body map[string]any
			_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body)
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				errCode, _ := body["error"].(string)
				if errCode == "" {
					errCode = fmt.Sprintf("broker HTTP %d", resp.StatusCode)
				}
				return nil, &ConnectorTokenReadError{Status: resp.StatusCode, ErrorCode: errCode}
			}
			tok, _ := body["accessToken"].(string)
			repoMap, _ := body["repository"].(map[string]any)
			owner, _ := repoMap["owner"].(string)
			repoName, _ := repoMap["repo"].(string)
			if tok == "" || owner == "" || repoName == "" {
				return nil, errors.New("connector token broker returned malformed GitHub project clone response")
			}
			return &GithubProjectCloneAccess{AccessToken: tok, Owner: owner, Repo: repoName}, nil
		}
	}
	cloneFn := deps.CloneGithub
	if cloneFn == nil {
		cloneFn = func(ctx context.Context, usersRoot, builderSlug, projectSlug, owner, repo, token string) (string, error) {
			return workspace.CloneGithubProjectCheckout(ctx, deps.Logger, usersRoot, builderSlug, projectSlug, owner, repo, token)
		}
	}

	materializeLimit := auth.NewRateLimiter(600, time.Minute)
	cloneLimit := auth.NewRateLimiter(120, time.Minute)

	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if r.Method == http.MethodGet && strings.HasSuffix(p, "/materialize") {
			if !materializeLimit.Allow("gateway-owner") {
				writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many internal connector requests."})
				return
			}
			connectorID := strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(p, "/"), "/materialize"))
			if connectorID == "" || strings.Contains(connectorID, "/") || !IsConnectorAgentRuntimeTokenMaterializable(connectorID) {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden", "code": "connector_not_materializable"})
				return
			}
			if !auth.IsIsolatedGatewayClassValue(strings.TrimSpace(getenv("GATEWAY_CLASS"))) {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden", "code": "owner_runtime_gateway_required"})
				return
			}
			tok, found, err := readToken(r.Context(), connectorID)
			if err != nil {
				var cErr *ConnectorTokenReadError
				if errors.As(err, &cErr) {
					if cErr.Status == 403 {
						writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"})
						return
					}
					if cErr.ErrorCode == "reauth_required" {
						writeJSON(w, http.StatusConflict, map[string]any{"status": "disconnected", "connectorId": connectorID, "reason": "reauth_required"})
						return
					}
				}
				writeJSON(w, http.StatusBadGateway, map[string]any{"error": "connector materialization failed"})
				return
			}
			if !found || tok == "" {
				writeJSON(w, http.StatusNotFound, map[string]any{"status": "disconnected", "connectorId": connectorID, "reason": "not_connected"})
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"status": "connected", "connectorId": connectorID, "accessToken": tok})
			return
		}

		if r.Method == http.MethodPost && p == "/github/clone" {
			if !cloneLimit.Allow("gateway-owner") {
				writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many internal connector requests."})
				return
			}
			var body map[string]any
			if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&body); err != nil {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"})
				return
			}
			projectSlug, _ := body["projectSlug"].(string)
			builderSlug, _ := body["builderSlug"].(string)
			projectSlug = strings.TrimSpace(projectSlug)
			builderSlug = strings.TrimSpace(builderSlug)
			expected := claimedSlug()
			if projectSlug == "" || builderSlug == "" || builderSlug != expected || !auth.IsIsolatedGatewayClassValue(strings.TrimSpace(getenv("GATEWAY_CLASS"))) {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "forbidden"})
				return
			}
			acc, err := readClone(r.Context(), projectSlug)
			if err != nil {
				var cErr *ConnectorTokenReadError
				if errors.As(err, &cErr) {
					if cErr.ErrorCode == "reauth_required" {
						writeJSON(w, http.StatusConflict, map[string]any{"error": "reauth_required"})
						return
					}
					if cErr.Status == 403 || cErr.Status == 503 {
						writeJSON(w, cErr.Status, map[string]any{"error": cErr.ErrorCode})
						return
					}
				}
				writeJSON(w, http.StatusBadGateway, map[string]any{"error": "GitHub project clone failed"})
				return
			}
			if acc == nil {
				writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "GitHub project clone unavailable", "code": "OWNER_GITHUB_NOT_CONNECTED"})
				return
			}
			root := strings.TrimSpace(getenv("CUSTOMERS_DIR"))
			if root == "" {
				root = "/home/node/.openclaw/customers"
			}
			status, err := cloneFn(r.Context(), root, builderSlug, projectSlug, acc.Owner, acc.Repo, acc.AccessToken)
			if err != nil {
				writeJSON(w, http.StatusBadGateway, map[string]any{"error": "GitHub project clone failed"})
				return
			}
			code := http.StatusOK
			if status == "cloned" {
				code = http.StatusCreated
			}
			writeJSON(w, code, map[string]any{"status": status})
			return
		}

		writeJSON(w, http.StatusNotFound, map[string]any{"error": "Not found"})
	})

	return authMW(inner)
}

type ApprovalClient interface {
	HasApprovalScope() bool
	Call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error)
	Close()
}

type rpcApprovalClient struct {
	sock   *openclawrpc.NativeUserSocket
	callFn openclawrpc.LocalRPCCaller
}

func (c *rpcApprovalClient) HasApprovalScope() bool {
	if c.sock == nil {
		return true
	}
	return c.sock.Scopes["operator.admin"] || c.sock.Scopes["operator.approvals"]
}

func (c *rpcApprovalClient) Call(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
	if c.sock != nil {
		return c.sock.RPC.Call(ctx, method, params)
	}
	return c.callFn(ctx, method, params)
}

func (c *rpcApprovalClient) Close() {
	if c.sock != nil {
		c.sock.Close()
	}
}

type ConnectorApprovalsDeps struct {
	Getenv          func(string) string
	Logger          *logging.Logger
	Now             func() time.Time
	ResolveIdentity func(ctx context.Context, gwID, authz string) (vmroutes.WorkspaceNativeIdentity, error)
	OpenService     func(ctx context.Context) (ApprovalClient, error)
	OpenUser        func(ctx context.Context, uid, gwID string) (ApprovalClient, error)
}

func validateNativeApprovalSnapshot(raw json.RawMessage, nativeID, agentID string) error {
	var env struct {
		Approval *struct {
			ID           string  `json:"id"`
			Status       string  `json:"status"`
			ExpiresAtMs  float64 `json:"expiresAtMs"`
			Decision     string  `json:"decision"`
			Presentation *struct {
				Kind     string `json:"kind"`
				PluginID string `json:"pluginId"`
				AgentID  string `json:"agentId"`
			} `json:"presentation"`
		} `json:"approval"`
	}
	if err := json.Unmarshal(raw, &env); err != nil || env.Approval == nil {
		return errors.New("Native connector approval binding is invalid")
	}
	a := env.Approval
	if a.ID != nativeID || a.ExpiresAtMs <= 0 || a.Presentation == nil ||
		a.Presentation.Kind != "plugin" || a.Presentation.PluginID != connectorApprovalPlugin || a.Presentation.AgentID != agentID {
		return errors.New("Native connector approval binding is invalid")
	}
	switch a.Status {
	case "pending", "allowed", "denied", "expired", "cancelled":
	default:
		return errors.New("Native connector approval binding is invalid")
	}
	if a.Status == "allowed" && a.Decision != "allow-once" {
		return errors.New("Native connector approval binding is invalid")
	}
	return nil
}

func NewInternalConnectorApprovalsHandler(deps ConnectorApprovalsDeps, gatewayIDFromCtx func(*http.Request) string) http.Handler {
	getenv := deps.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	resolveID := deps.ResolveIdentity
	if resolveID == nil {
		resolveID = func(ctx context.Context, gwID, authz string) (vmroutes.WorkspaceNativeIdentity, error) {
			return vmroutes.ResolveWorkspaceNativeIdentity(ctx, vmroutes.WorkspaceIdentityOptions{
				GatewayID:     gwID,
				Authorization: authz,
				Getenv:        getenv,
			})
		}
	}
	openService := deps.OpenService
	if openService == nil {
		openService = func(ctx context.Context) (ApprovalClient, error) {
			return &rpcApprovalClient{
				callFn: func(c context.Context, method string, params map[string]any) (json.RawMessage, error) {
					return openclawrpc.InvokeLocalOpenClaw(c, strings.TrimSpace(getenv("GATEWAY_ID")), getenv, nil, 15*time.Second, method, params)
				},
			}, nil
		}
	}
	openUser := deps.OpenUser
	if openUser == nil {
		openUser = func(ctx context.Context, uid, gwID string) (ApprovalClient, error) {
			sock, err := openclawrpc.OpenNativeUserSocket(ctx, openclawrpc.NativeUserSocketOptions{UID: uid, GatewayID: gwID, Getenv: getenv})
			if err != nil {
				return nil, err
			}
			return &rpcApprovalClient{sock: sock}, nil
		}
	}

	limiter := auth.NewRateLimiter(1200, time.Minute)
	authed := RequireByotSyncAuth(getenv, deps.Logger, deps.Now, func(w http.ResponseWriter, r *http.Request, body map[string]any, _ []byte) {
		purpose, _ := body["purpose"].(string)
		cmd, _ := body["command"].(map[string]any)
		if purpose != "connector-approval" || cmd == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_approval_command"})
			return
		}
		gwID, _ := cmd["gatewayId"].(string)
		ownerUID, _ := cmd["ownerUid"].(string)
		agentID, _ := cmd["agentId"].(string)
		op, _ := cmd["operation"].(string)
		if gwID == "" || ownerUID == "" || agentID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_approval_command"})
			return
		}
		valid := false
		switch op {
		case "create":
			title, _ := cmd["title"].(string)
			detail, _ := cmd["detail"].(string)
			actionURL, _ := cmd["actionUrl"].(string)
			coachChannelID, _ := cmd["coachChannelId"].(string)
			valid = title != "" && detail != "" && actionURL != "" && coachChannelID != ""
		case "get":
			nativeID, _ := cmd["nativeId"].(string)
			_, hasRev := cmd["reviewerUid"]
			rev, isStr := cmd["reviewerUid"].(string)
			valid = strings.HasPrefix(nativeID, "plugin:") && (!hasRev || isStr && rev != "")
		case "resolve":
			nativeID, _ := cmd["nativeId"].(string)
			rev, _ := cmd["reviewerUid"].(string)
			dec, _ := cmd["decision"].(string)
			valid = strings.HasPrefix(nativeID, "plugin:") && rev != "" && dec == "deny"
		}
		if !valid {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_approval_command"})
			return
		}
		paramGW := ""
		if gatewayIDFromCtx != nil {
			paramGW = gatewayIDFromCtx(r)
		}
		if gwID != strings.TrimSpace(getenv("GATEWAY_ID")) || gwID != paramGW {
			writeJSON(w, http.StatusConflict, map[string]any{"error": "gateway_mismatch"})
			return
		}
		isolated := auth.IsIsolatedGatewayClassValue(getenv("GATEWAY_CLASS"))
		reviewerUID, _ := cmd["reviewerUid"].(string)
		if isolated && op != "create" && reviewerUID != "" {
			authz, _ := body["authorization"].(string)
			ident, err := resolveID(r.Context(), gwID, authz)
			if err != nil {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "approval_forbidden"})
				return
			}
			if ident.UID != reviewerUID {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "reviewer_mismatch"})
				return
			}
		}

		if !isolated && reviewerUID != "" && reviewerUID != ownerUID {
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "approval_forbidden"})
			return
		}
		var client ApprovalClient
		var err error
		if isolated && reviewerUID != "" {
			client, err = openUser(r.Context(), reviewerUID, gwID)
		} else {
			client, err = openService(r.Context())
		}
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		defer client.Close()

		if op != "create" && reviewerUID != "" && isolated && !client.HasApprovalScope() {
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "approval_forbidden"})
			return
		}

		if op == "create" {
			if !strings.HasPrefix(agentID, "octogee-") || !strings.HasSuffix(agentID, "-coach") {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Connector approval requires a coach"})
				return
			}
			username := strings.TrimSuffix(strings.TrimPrefix(agentID, "octogee-"), "-coach")
			title, _ := cmd["title"].(string)
			detail, _ := cmd["detail"].(string)
			actionURL, _ := cmd["actionUrl"].(string)
			coachChannelID, _ := cmd["coachChannelId"].(string)
			resRaw, err := client.Call(r.Context(), "plugin.approval.request", map[string]any{
				"pluginId":            connectorApprovalPlugin,
				"agentId":             agentID,
				"title":               title,
				"description":         "Approve in Octogee. You can deny here or there: " + actionURL,
				"detail":              detail,
				"severity":            "warning",
				"allowedDecisions":    []string{"deny"},
				"timeoutMs":           connectorApprovalTimeoutMs,
				"twoPhase":            true,
				"turnSourceChannel":   "mattermost",
				"turnSourceAccountId": username + "-coach",
				"turnSourceTo":        "channel:" + coachChannelID,
			})
			if err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
				return
			}
			var resMap map[string]any
			if json.Unmarshal(resRaw, &resMap) != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "OpenClaw did not accept the connector approval delivery"})
				return
			}
			st, _ := resMap["status"].(string)
			id, _ := resMap["id"].(string)
			exp, _ := resMap["expiresAtMs"].(float64)
			if st != "accepted" || !strings.HasPrefix(id, "plugin:") || exp <= 0 {
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "OpenClaw did not accept the connector approval delivery"})
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			writeJSON(w, http.StatusOK, resMap)
			return
		}

		nativeID, _ := cmd["nativeId"].(string)
		getRaw, err := client.Call(r.Context(), "approval.get", map[string]any{"id": nativeID})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if err := validateNativeApprovalSnapshot(getRaw, nativeID, agentID); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if op == "get" {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(getRaw)
			return
		}
		decision, _ := cmd["decision"].(string)
		resRaw, err := client.Call(r.Context(), "approval.resolve", map[string]any{"id": nativeID, "kind": "plugin", "decision": decision})
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		if err := validateNativeApprovalSnapshot(resRaw, nativeID, agentID); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(resRaw)
	})

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || (r.URL.Path != "/" && r.URL.Path != "") {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Not found"})
			return
		}
		if !limiter.Allow(auth.ClientAddressKey(r, 0)) {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many requests, please try again later."})
			return
		}
		authed(w, r)
	})
}
