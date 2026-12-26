package edgeroutes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

const maxModelRefLength = 128

// Apply Fleet's skew bound to both ends. A fast guest can otherwise
// timestamp a pre-suspend challenge after the VM start time.
const maxChannelClockSkewMs = 15_000

var validModelRefRe = regexp.MustCompile(`(?i)^[a-z0-9][a-z0-9._:-]*(/[a-z0-9][a-z0-9._:-]*){1,2}$`)
var reasoningEffortRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
var channelSessionRouteRe = regexp.MustCompile(`^agent:([^:]+):mattermost:(group|channel):([a-z0-9]{26})$`)

func isValidModelRef(ref string) bool {
	return len(ref) <= maxModelRefLength && validModelRefRe.MatchString(ref)
}

type ChannelReadinessScope struct {
	legacyLogin   bool
	VMStartedAt   int64  `json:"vmStartedAt,omitempty"`
	GatewayID     string `json:"gatewayId"`
	ChannelID     string `json:"channelId"`
	WorkspaceID   string `json:"workspaceId"`
	Project       string `json:"project"`
	HasProject    bool   `json:"-"`
	PeerKind      string `json:"peerKind"`
	AgentID       string `json:"agentId"`
	AgentMMUserID string `json:"agentMmUserId"`
}

type ChannelReadinessAuthOutcome struct {
	Kind          string
	Authorization *ChannelReadinessScope
}

type ReadinessSnapshot struct {
	Config   any
	Channels any
	Models   any
	Session  any
}

type ChannelAgentReadinessConfig struct {
	Authorize      func(ctx context.Context, gatewayID, channelID, authorization string) (ChannelReadinessAuthOutcome, error)
	Read           func(ctx context.Context, scope ChannelReadinessScope) (bool, error)
	LocalGatewayID func() string
	Getenv         func(string) string
	HTTPClient     *http.Client
	TokenPath      string
}

// Keep numeric timestamps untruncated through the upper-bound check. An
// out-of-range activity timestamp must not look like a missing optional field.
func wholeMillis(value any) float64 {
	var n float64
	switch t := value.(type) {
	case json.Number:
		n, _ = t.Float64()
	case float64:
		n = t
	case int64:
		n = float64(t)
	case int:
		n = float64(t)
	}
	if n <= 0 || n != math.Trunc(n) {
		return 0
	}
	return n
}

func ChannelAgentReady(scope ChannelReadinessScope, snap ReadinessSnapshot) bool {
	return channelAgentReadyAt(scope, snap, time.Now().UnixMilli())
}
func channelAgentReadyAt(scope ChannelReadinessScope, snap ReadinessSnapshot, now int64) bool {
	state, ok := toMap(snap.Config)
	if !ok {
		return false
	}
	revHash, ok := nonBlankExactString(state["configRevisionHash"])
	if !ok || state["appliedConfigHash"] != revHash {
		return false
	}
	config, ok := toMap(state["config"])
	if !ok {
		return false
	}
	accountID := scope.WorkspaceID + "-coach"
	if scope.HasProject && scope.Project != "" {
		accountID = scope.WorkspaceID + "-proj-" + scope.Project
	}
	agentsCfg, _ := toMap(config["agents"])
	entries, _ := toMap(agentsCfg["entries"])
	agent, _ := toMap(entries[scope.AgentID])
	defaultsCfg, _ := toMap(agentsCfg["defaults"])
	modelVal := agent["model"]
	if modelVal == nil {
		modelVal = defaultsCfg["model"]
	}
	var fallbacks any
	if am, ok := toMap(agent["model"]); ok && am["fallbacks"] != nil {
		fallbacks = am["fallbacks"]
	} else if dm, ok := toMap(defaultsCfg["model"]); ok {
		fallbacks = dm["fallbacks"]
	}

	selected := selectedProviders(scope, snap, modelVal, fallbacks)
	modelsMap, _ := toMap(snap.Models)
	providersRaw, ok := modelsMap["providers"].([]any)
	if !ok {
		return false
	}
	providerReady := false
	for _, p := range providersRaw {
		h, ok := toMap(p)
		if !ok {
			continue
		}
		prov, _ := h["provider"].(string)
		st, _ := h["status"].(string)
		if sliceContains(selected, prov) && (st == "static" || st == "ok" || st == "expiring") {
			providerReady = true
			break
		}
	}
	if !providerReady {
		return false
	}

	bindingsRaw, _ := config["bindings"].([]any)
	routed := false
	if entries[scope.AgentID] != nil {
		for _, item := range bindingsRaw {
			b, ok := toMap(item)
			if !ok {
				continue
			}
			match, ok := toMap(b["match"])
			if !ok {
				continue
			}
			peer, ok := toMap(match["peer"])
			if !ok {
				continue
			}
			if b["agentId"] == scope.AgentID &&
				match["channel"] == "mattermost" &&
				match["accountId"] == accountID &&
				peer["kind"] == "group" &&
				peer["id"] == scope.ChannelID {
				routed = true
				break
			}
		}
	}
	if !routed {
		return false
	}
	channelsMap, _ := toMap(snap.Channels)
	// During a connector reload OpenClaw can return recorded account state.
	if channelsMap["partial"] == true {
		return false
	}
	chanAccounts, _ := toMap(channelsMap["channelAccounts"])
	accounts, ok := chanAccounts["mattermost"].([]any)
	if !ok {
		return false
	}
	var account map[string]any
	for _, item := range accounts {
		if row, ok := toMap(item); ok && row["accountId"] == accountID {
			if account != nil {
				return false
			}
			account = row
		}
	}
	if account["ingressUnavailable"] == true || account["running"] != true || account["connected"] != true {
		return false
	}
	lifecycle, hasLC := account["lifecycle"]
	if scope.VMStartedAt == 0 {
		return !hasLC || lifecycle == "ready"
	}
	if lifecycle != "ready" || account["lastError"] != nil && account["lastError"] != "" {
		return false
	}
	// During a short suspension an authenticated socket can survive. The
	// Mattermost plugin records the send time of a challenge only after
	// its matching reply. A buffered pre-suspend reply cannot prove liveness.
	login := wholeMillis(account["lastConnectedAt"])
	// Only the authorization broker can identify an older guest. New
	// guests also omit activity until their first acknowledged ping.
	activity, present := account["lastTransportActivityAt"]
	if scope.legacyLogin && !present {
		return login >= float64(scope.VMStartedAt) && login <= float64(now+maxChannelClockSkewMs)
	}
	proof := max(login, wholeMillis(activity))
	return login > 0 && proof-maxChannelClockSkewMs > float64(scope.VMStartedAt) && proof <= float64(now+maxChannelClockSkewMs)
}

func selectedProviders(scope ChannelReadinessScope, snap ReadinessSnapshot, model, fallbacks any) []string {
	sessOuter, _ := toMap(snap.Session)
	if sessVal, has := sessOuter["session"]; has && sessVal != nil {
		live, ok := toMap(sessVal)
		if !ok {
			return nil
		}
		expectedKey := fmt.Sprintf("agent:%s:mattermost:%s:%s", scope.AgentID, scope.PeerKind, scope.ChannelID)
		mp, _ := live["modelProvider"].(string)
		m, _ := live["model"].(string)
		if live["key"] != expectedKey || mp == "" || m == "" {
			return nil
		}
		return []string{mp}
	}
	var primary string
	switch v := model.(type) {
	case string:
		primary = v
	case map[string]any:
		primary, _ = v["primary"].(string)
	}
	if !strings.Contains(primary, "/") {
		return nil
	}
	refs := []string{primary}
	if fbList, ok := fallbacks.([]any); ok {
		for _, fb := range fbList {
			if s, ok := fb.(string); ok && strings.Contains(s, "/") {
				refs = append(refs, s)
			}
		}
	}
	out := make([]string, 0, len(refs))
	for _, ref := range refs {
		parts := strings.SplitN(ref, "/", 2)
		out = append(out, parts[0])
	}
	return out
}

func sliceContains(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func NewChannelAgentReadinessHandler(cfg ChannelAgentReadinessConfig) http.Handler {
	getenv := getenvOrDefault(cfg.Getenv)
	localGW := cfg.LocalGatewayID
	if localGW == nil {
		localGW = func() string { return strings.TrimSpace(getenv("GATEWAY_ID")) }
	}
	authorize := cfg.Authorize
	if authorize == nil {
		authorize = func(ctx context.Context, gatewayID, channelID, authorization string) (ChannelReadinessAuthOutcome, error) {
			if !strings.HasPrefix(authorization, "Bearer ") {
				return ChannelReadinessAuthOutcome{Kind: "unauthenticated"}, nil
			}
			if !isValidGatewayID(gatewayID) || !isValidMattermostID(channelID) {
				return ChannelReadinessAuthOutcome{Kind: "not_found"}, nil
			}
			base, err := trustedBrokerBaseURL(getenv("OPENCLAW_RUNTIME_BROKER_URL"), getenv)
			if err != nil {
				return ChannelReadinessAuthOutcome{}, err
			}
			body, _ := json.Marshal(map[string]string{"gatewayId": gatewayID, "channelId": channelID})
			ctxT, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			resp, err := doInternalRequest(ctxT, cfg.HTTPClient, http.MethodPost, base+"/internal/channel-agent-readiness/authorize", map[string]string{
				"authorization": authorization,
				"content-type":  "application/json",
			}, body, cfg.TokenPath, true, getenv)
			if err != nil {
				return ChannelReadinessAuthOutcome{}, err
			}
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusUnauthorized {
				return ChannelReadinessAuthOutcome{Kind: "unauthenticated"}, nil
			}
			if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
				return ChannelReadinessAuthOutcome{Kind: "not_found"}, nil
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return ChannelReadinessAuthOutcome{}, fmt.Errorf("channel readiness authorization broker returned %d", resp.StatusCode)
			}
			var raw map[string]any
			if err := json.NewDecoder(io.LimitReader(resp.Body, 128*1024)).Decode(&raw); err != nil {
				return ChannelReadinessAuthOutcome{}, errors.New("channel readiness authorization broker returned malformed metadata")
			}
			start, provided := raw["vmStartedAt"]
			startedAt := wholeMillis(start)
			if provided && (startedAt == 0 || startedAt > 9007199254740991) {
				return ChannelReadinessAuthOutcome{}, errors.New("invalid VM start time")
			}
			wsID, _ := raw["workspaceId"].(string)
			peerKind, _ := raw["peerKind"].(string)
			agentID, _ := raw["agentId"].(string)
			mmUserID, _ := raw["agentMmUserId"].(string)
			if raw["gatewayId"] != gatewayID || raw["channelId"] != channelID || !isValidUsername(wsID) || (peerKind != "channel" && peerKind != "group") || strings.TrimSpace(agentID) == "" || !isValidMattermostID(mmUserID) {
				return ChannelReadinessAuthOutcome{}, errors.New("channel readiness authorization broker returned malformed metadata")
			}
			var proj string
			var hasProj bool
			if pVal, exists := raw["project"]; exists && pVal != nil {
				pStr, ok := pVal.(string)
				if !ok || !workspace.IsValidProjectID(pStr) {
					return ChannelReadinessAuthOutcome{}, errors.New("channel readiness authorization broker returned malformed metadata")
				}
				proj = pStr
				hasProj = true
			}
			return ChannelReadinessAuthOutcome{
				Kind: "authorized",
				Authorization: &ChannelReadinessScope{
					VMStartedAt:   int64(startedAt),
					legacyLogin:   provided && raw["legacyCoachLogin"] == true,
					GatewayID:     gatewayID,
					ChannelID:     channelID,
					WorkspaceID:   wsID,
					Project:       proj,
					HasProject:    hasProj,
					PeerKind:      peerKind,
					AgentID:       agentID,
					AgentMMUserID: mmUserID,
				},
			}, nil
		}
	}
	readReady := cfg.Read
	if readReady == nil {
		readReady = func(ctx context.Context, scope ChannelReadinessScope) (bool, error) {
			gwID := strings.TrimSpace(getenv("GATEWAY_ID"))
			ctxT, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			rpc, err := openclawrpc.OpenLocalRPC(ctxT, gwID, getenv, nil, 5*time.Second)
			if err != nil {
				return false, err
			}
			defer rpc.Close()
			call := func(method string, params map[string]any) (any, error) {
				raw, err := rpc.Call(ctxT, method, params)
				if err != nil {
					return nil, err
				}
				var out any
				dec := json.NewDecoder(bytes.NewReader(raw))
				dec.UseNumber()
				if err := dec.Decode(&out); err != nil {
					return nil, err
				}
				return out, nil
			}
			cfgRes, err := call("config.get", map[string]any{})
			if err != nil {
				return false, err
			}
			chanRes, err := call("channels.status", map[string]any{"channel": "mattermost"})
			if err != nil {
				return false, err
			}
			sessRes, err := call("sessions.describe", map[string]any{
				"key":     fmt.Sprintf("agent:%s:mattermost:%s:%s", scope.AgentID, scope.PeerKind, scope.ChannelID),
				"agentId": scope.AgentID,
			})
			if err != nil {
				return false, err
			}
			modRes, err := call("models.authStatus", map[string]any{"agentId": scope.AgentID})
			if err != nil {
				return false, err
			}
			return ChannelAgentReady(scope, ReadinessSnapshot{
				Config:   cfgRes,
				Channels: chanRes,
				Models:   modRes,
				Session:  sessRes,
			}), nil
		}
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		channelID := strings.TrimPrefix(r.URL.Path, "/")
		gwID := GatewayIDFromContext(r)
		if gwID == "" || gwID != localGW() || !isValidMattermostID(channelID) || strings.Contains(channelID, "/") {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		outcome, err := authorize(r.Context(), gwID, channelID, r.Header.Get("Authorization"))
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error":  "Agent readiness unavailable",
				"reason": "platform-unavailable",
			})
			return
		}
		if outcome.Kind == "unauthenticated" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Unauthenticated"})
			return
		}
		if outcome.Kind == "not_found" || outcome.Authorization == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		ready, err := readReady(r.Context(), *outcome.Authorization)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"error":  "Agent readiness unavailable",
				"reason": readinessFailureReason(err),
			})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, map[string]any{
			"channelId":     channelID,
			"agentMmUserId": outcome.Authorization.AgentMMUserID,
			"ready":         ready,
		})
	})
}

var readinessRepairRe = regexp.MustCompile(`(?i)doctor --fix|publication was superseded|Sessions remain unavailable|agent database`)
var readinessStartingRe = regexp.MustCompile(`(?i)ECONNREFUSED|ECONNRESET|timed out|timeout|not initialized|starting`)

func readinessFailureReason(err error) string {
	message := err.Error()
	if readinessRepairRe.MatchString(message) {
		return "agent-repair-required"
	}
	if readinessStartingRe.MatchString(message) || errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, context.DeadlineExceeded) {
		return "agent-starting"
	}
	return "unavailable"
}

type ChannelRunAccess struct {
	GatewayID       string
	SessionKey      string
	ExpectedAgentID string
	CallerMMUserID  string
	IsOwner         bool
}

type ChannelRunControlsConfig struct {
	GetAccess      func(ctx context.Context, uid, channelID string) (*ChannelRunAccess, error)
	Invoke         AutomationInvokeFunc
	AuthMW         func(http.Handler) http.Handler
	LocalGatewayID func() string
	Getenv         func(string) string
	HTTPClient     *http.Client
	TokenPath      string
}

func NewChannelRunControlsHandler(cfg ChannelRunControlsConfig) http.Handler {
	getenv := getenvOrDefault(cfg.Getenv)
	localGW := cfg.LocalGatewayID
	if localGW == nil {
		localGW = func() string { return strings.TrimSpace(getenv("GATEWAY_ID")) }
	}
	getAccess := cfg.GetAccess
	if getAccess == nil {
		getAccess = func(ctx context.Context, uid, channelID string) (*ChannelRunAccess, error) {
			gwID := localGW()
			base, err := trustedBrokerBaseURL(getenv("OPENCLAW_RUNTIME_BROKER_URL"), getenv)
			if err != nil {
				return nil, err
			}
			raw, _ := json.Marshal(map[string]string{
				"gatewayId": gwID,
				"uid":       uid,
				"channelId": channelID,
			})
			ctxT, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			resp, err := doInternalRequest(ctxT, cfg.HTTPClient, http.MethodPost, base+"/internal/openclaw/activity/run-control-access", map[string]string{"content-type": "application/json"}, raw, cfg.TokenPath, true, getenv)
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
				return nil, nil
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return nil, fmt.Errorf("channel run access returned %d", resp.StatusCode)
			}
			var body map[string]any
			if err := json.NewDecoder(io.LimitReader(resp.Body, 128*1024)).Decode(&body); err != nil {
				return nil, err
			}
			g, _ := body["gatewayId"].(string)
			sk, _ := body["sessionKey"].(string)
			ea, _ := body["expectedAgentId"].(string)
			cm, _ := body["callerMmUserId"].(string)
			own, _ := body["isOwner"].(bool)
			return &ChannelRunAccess{
				GatewayID:       g,
				SessionKey:      sk,
				ExpectedAgentID: ea,
				CallerMMUserID:  cm,
				IsOwner:         own,
			}, nil
		}
	}
	invoke := cfg.Invoke
	if invoke == nil {
		invoke = func(ctx context.Context, method string, params map[string]any) (any, error) {
			gwID := localGW()
			ctxT, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			raw, err := openclawrpc.InvokeLocalOpenClaw(ctxT, gwID, getenv, nil, 5*time.Second, method, params)
			if err != nil {
				return nil, err
			}
			var out any
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			if err := dec.Decode(&out); err != nil {
				return nil, err
			}
			return out, nil
		}
	}

	core := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "" {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		gwID := localGW()
		reqGW := GatewayIDFromContext(r)
		channelID := r.URL.Query().Get("channelId")
		stopping := r.Method == http.MethodPost
		var requestedRunID string
		if rawRunID, has := r.URL.Query()["runId"]; has {
			if len(rawRunID) != 1 || rawRunID[0] == "" || len(rawRunID[0]) > 256 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "A channel and its active run are required."})
				return
			}
			requestedRunID = rawRunID[0]
		} else if stopping {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "A channel and its active run are required."})
			return
		}
		if gwID == "" || reqGW != gwID || !isValidMattermostID(channelID) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "A channel and its active run are required."})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		uid := uidFromRequest(r)
		access, err := getAccess(r.Context(), uid, channelID)
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "The Gateway could not confirm channel run controls."})
			return
		}
		if access == nil || access.GatewayID != gwID {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		m := channelSessionRouteRe.FindStringSubmatch(access.SessionKey)
		if len(m) != 4 || m[3] != channelID || m[1] != access.ExpectedAgentID {
			w.WriteHeader(http.StatusForbidden)
			return
		}

		allowedRunID := ""
		if requestedRunID != "" && access.IsOwner {
			allowedRunID = requestedRunID
		} else {
			originParams := map[string]any{"sessionKey": access.SessionKey}
			if requestedRunID != "" {
				originParams["runId"] = requestedRunID
			}
			var originRunID, starterMM string
			if res, err := invoke(r.Context(), "octogee.activity.channelRunOrigin", originParams); err == nil {
				if om, ok := toMap(res); ok {
					originRunID, _ = om["runId"].(string)
					starterMM, _ = om["starterMmUserId"].(string)
				}
			}
			if access.IsOwner {
				if originRunID != "" {
					allowedRunID = originRunID
				} else {
					desc, err := invoke(r.Context(), "sessions.describe", map[string]any{"key": access.SessionKey, "agentId": access.ExpectedAgentID})
					if err != nil {
						writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "The Gateway could not confirm channel run controls."})
						return
					}
					if dm, ok := toMap(desc); ok {
						if sess, ok := toMap(dm["session"]); ok {
							if ids, ok := sess["activeRunIds"].([]any); ok && len(ids) == 1 {
								if s, ok := ids[0].(string); ok && len(s) > 0 && len(s) <= 256 {
									allowedRunID = s
								}
							}
						}
					}
				}
			} else if starterMM != "" && starterMM == access.CallerMMUserID {
				if requestedRunID != "" {
					allowedRunID = requestedRunID
				} else {
					allowedRunID = originRunID
				}
			}
		}

		if !stopping {
			if allowedRunID != "" {
				writeJSON(w, http.StatusOK, map[string]any{"allowed": true, "runId": allowedRunID})
			} else {
				writeJSON(w, http.StatusOK, map[string]any{"allowed": false})
			}
			return
		}
		if allowedRunID == "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		stoppedRaw, err := invoke(r.Context(), "sessions.abort", map[string]any{
			"key":     access.SessionKey,
			"agentId": access.ExpectedAgentID,
			"runId":   allowedRunID,
		})
		if err != nil {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "The Gateway could not confirm channel run controls."})
			return
		}
		stopped, _ := toMap(stoppedRaw)
		st, _ := stopped["status"].(string)
		abortedID, _ := stopped["abortedRunId"].(string)
		if st != "no-active-run" && !(st == "aborted" && abortedID == allowedRunID) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": "The Gateway could not stop that run."})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": st})
	})

	if cfg.AuthMW != nil {
		return cfg.AuthMW(core)
	}
	return core
}

type ChatModelAccess struct {
	SessionKey  string
	AgentID     string
	LockedRef   string
	LockedLabel string
	HasLocked   bool
}

type ChatModelConfig struct {
	openRPC            func(context.Context, string) (*openclawrpc.MultiplexClient, error)
	LookupConversation func(ctx context.Context, gatewayID, uid, channelID, threadRootPostID string) (*ChatModelAccess, error)
	Invoke             AutomationInvokeFunc
	AuthMW             func(http.Handler) http.Handler
	LocalGatewayID     func() string
	Getenv             func(string) string
	HTTPClient         *http.Client
	TokenPath          string
	Log                func(msg string, meta map[string]any)
}

func NewChatModelHandler(cfg ChatModelConfig) http.Handler {
	getenv := getenvOrDefault(cfg.Getenv)
	localGW := cfg.LocalGatewayID
	if localGW == nil {
		localGW = func() string { return strings.TrimSpace(getenv("GATEWAY_ID")) }
	}
	lookup := cfg.LookupConversation
	if lookup == nil {
		lookup = func(ctx context.Context, gatewayID, uid, channelID, threadRootPostID string) (*ChatModelAccess, error) {
			base, err := trustedBrokerBaseURL(getenv("OPENCLAW_RUNTIME_BROKER_URL"), getenv)
			if err != nil {
				return nil, err
			}
			reqPayload := map[string]any{
				"gatewayId":          gatewayID,
				"uid":                uid,
				"channelId":          channelID,
				"includeModelAccess": true,
			}
			if threadRootPostID != "" {
				reqPayload["threadRootPostId"] = threadRootPostID
			}
			raw, _ := json.Marshal(reqPayload)
			ctxT, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			resp, err := doInternalRequest(ctxT, cfg.HTTPClient, http.MethodPost, base+"/internal/openclaw/activity/conversation-access", map[string]string{"content-type": "application/json"}, raw, cfg.TokenPath, true, getenv)
			if err != nil {
				return nil, err
			}
			defer resp.Body.Close()
			if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound {
				return nil, nil
			}
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return nil, fmt.Errorf("OpenClaw conversation authorization returned %d", resp.StatusCode)
			}
			var scope map[string]any
			if err := json.NewDecoder(io.LimitReader(resp.Body, 128*1024)).Decode(&scope); err != nil {
				return nil, err
			}
			trp, _ := scope["threadRootPostId"].(string)
			if scope["ownerUid"] != uid || scope["gatewayId"] != gatewayID || scope["channelId"] != channelID || trp != threadRootPostID {
				return nil, nil
			}
			sk, _ := scope["sessionKey"].(string)
			aid, _ := scope["expectedAgentId"].(string)
			access := &ChatModelAccess{SessionKey: sk, AgentID: aid}
			rawLocked, has := scope["lockedModel"]
			if !has {
				return nil, errors.New("Conversation model allowance unavailable")
			}
			if rawLocked != nil {
				lm, ok := toMap(rawLocked)
				if !ok {
					return nil, errors.New("Conversation model allowance unavailable")
				}
				ref, rok := lm["ref"].(string)
				label, lok := lm["label"].(string)
				if !rok || !isValidModelRef(ref) || !lok || label == "" {
					return nil, errors.New("Conversation model allowance unavailable")
				}
				access.LockedRef = ref
				access.LockedLabel = label
				access.HasLocked = true
			}
			return access, nil
		}
	}
	open := cfg.openRPC
	if open == nil {
		open = func(ctx context.Context, gatewayID string) (*openclawrpc.MultiplexClient, error) {
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			return openclawrpc.OpenLocalRPC(ctx, gatewayID, getenv, nil, 5*time.Second)
		}
	}

	currentModelState := func(sess map[string]any) map[string]any {
		var model any
		if sess != nil {
			mp, _ := sess["modelProvider"].(string)
			m, _ := sess["model"].(string)
			if mp != "" && m != "" {
				model = mp + "/" + m
			}
		}
		inherited := true
		locked := false
		var thinkingLevel any
		var thinkingLevels any
		var fastMode any
		if sess != nil {
			if sess["modelOverrideSource"] == "user" {
				inherited = false
			}
			if sess["modelSelectionLocked"] == true {
				locked = true
			}
			if tl := sess["thinkingLevel"]; tl != nil {
				thinkingLevel = tl
			} else if td := sess["thinkingDefault"]; td != nil {
				thinkingLevel = td
			}
			if tls, has := sess["thinkingLevels"]; has {
				thinkingLevels = tls
			}
			if fm, has := sess["effectiveFastMode"]; has {
				fastMode = fm
			}
		}
		out := map[string]any{
			"model":         model,
			"inherited":     inherited,
			"locked":        locked,
			"thinkingLevel": thinkingLevel,
			"fastMode":      fastMode,
		}
		if thinkingLevels != nil {
			out["thinkingLevels"] = thinkingLevels
		}
		return out
	}

	describeSession := func(invoke AutomationInvokeFunc, ctx context.Context, sessionKey, agentID string) (bool, map[string]any, error) {
		raw, err := invoke(ctx, "sessions.describe", map[string]any{"key": sessionKey, "agentId": agentID})
		if err != nil {
			return false, nil, err
		}
		m, _ := toMap(raw)
		sess, _ := toMap(m["session"])
		return sess != nil, currentModelState(sess), nil
	}

	core := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		gwID := GatewayIDFromContext(r)
		if !isValidGatewayID(gwID) || gwID != localGW() {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "Chat model controls are unavailable here."})
			return
		}
		channelID := r.URL.Query().Get("channelId")
		threadRoot := r.URL.Query().Get("threadRootPostId")
		_, hasThread := r.URL.Query()["threadRootPostId"]
		if !isValidMattermostID(channelID) || (hasThread && !isValidMattermostID(threadRoot)) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Select a valid conversation."})
			return
		}

		switching := r.Method == http.MethodPost
		var patch map[string]any
		if switching {
			body, err := readJSONObject(r, 64*1024)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Select valid model, speed, or reasoning settings."})
				return
			}
			patch = map[string]any{}
			if rawM, has := body["model"]; has {
				if rawM != nil {
					s, ok := rawM.(string)
					if !ok || !isValidModelRef(s) {
						writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Select valid model, speed, or reasoning settings."})
						return
					}
				}
				patch["model"] = rawM
			}
			if rawT, has := body["thinkingLevel"]; has {
				if rawT != nil {
					s, ok := rawT.(string)
					if !ok || !reasoningEffortRe.MatchString(s) {
						writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Select valid model, speed, or reasoning settings."})
						return
					}
				}
				patch["thinkingLevel"] = rawT
			}
			if rawF, has := body["fastMode"]; has {
				if rawF != nil {
					_, isBool := rawF.(bool)
					s, isStr := rawF.(string)
					if !isBool && (!isStr || (s != "auto" && s != "ultrafast")) {
						writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Select valid model, speed, or reasoning settings."})
						return
					}
				}
				patch["fastMode"] = rawF
			}
			if len(patch) == 0 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Select valid model, speed, or reasoning settings."})
				return
			}
		}

		logUnavailable := func(stage string, err error) {
			if cfg.Log == nil {
				return
			}
			meta := map[string]any{"gatewayId": gwID, "method": r.Method, "stage": stage}
			if err != nil {
				meta["error"] = err.Error()
			}
			cfg.Log("Chat model request failed", meta)
		}

		uid := uidFromRequest(r)
		access, err := lookup(r.Context(), gwID, uid, channelID, threadRoot)
		if err != nil {
			logUnavailable("conversation-access", err)
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Could not load models. Open the picker to try again."})
			return
		}
		if access == nil {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "Model selection is unavailable for this conversation."})
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		if access.HasLocked && switching {
			writeJSON(w, http.StatusPaymentRequired, map[string]string{"error": "Model selection is locked on the Free allowance."})
			return
		}

		// Bind all reads and any post-patch confirmation to the same authenticated
		// connection. A gateway handoff must not silently switch the backing session.
		invoke := cfg.Invoke
		if invoke == nil {
			rpc, err := open(r.Context(), gwID)
			if err != nil {
				logUnavailable("open-rpc", err)
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Could not load models. Open the picker to try again."})
				return
			}
			defer rpc.Close()
			invoke = func(ctx context.Context, method string, params map[string]any) (any, error) {
				response := rpc.CallRaw(ctx, method, params)
				if !response.OK {
					if response.Error != nil {
						return nil, &NativeAutomationError{Code: response.Error.Code, Message: response.Error.Message}
					}
					return nil, errors.New(response.Reason)
				}
				var out any
				dec := json.NewDecoder(bytes.NewReader(response.Result))
				dec.UseNumber()
				if err := dec.Decode(&out); err != nil {
					return nil, err
				}
				return out, nil
			}
		}
		if switching {
			reqParams := map[string]any{"key": access.SessionKey, "agentId": access.AgentID}
			for k, v := range patch {
				reqParams[k] = v
			}
			_, err := invoke(r.Context(), "sessions.patch", reqParams)
			if err != nil {
				var nativeErr *NativeAutomationError
				if errors.As(err, &nativeErr) && nativeErr.Code == "INVALID_REQUEST" {
					writeJSON(w, http.StatusConflict, map[string]string{"error": "The agent could not use those settings in this conversation."})
					return
				}
				logUnavailable("sessions.patch", err)
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Could not confirm the change. Reopen the dial to check the current settings."})
				return
			}
			_, st, err := describeSession(invoke, r.Context(), access.SessionKey, access.AgentID)
			if err != nil {
				logUnavailable("sessions.describe", err)
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Could not confirm the change. Reopen the dial to check the current settings."})
				return
			}
			writeJSON(w, http.StatusOK, st)
			return
		}

		if access.HasLocked {
			hasSess, st, err := describeSession(invoke, r.Context(), access.SessionKey, access.AgentID)
			if err != nil {
				logUnavailable("locked-describe", err)
				writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Could not load models. Open the picker to try again."})
				return
			}
			if hasSess && st["model"] != access.LockedRef {
				if _, err := invoke(r.Context(), "sessions.patch", map[string]any{
					"key":     access.SessionKey,
					"agentId": access.AgentID,
					"model":   access.LockedRef,
				}); err != nil {
					logUnavailable("locked-patch", err)
					writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Could not load models. Open the picker to try again."})
					return
				}
				_, st, err = describeSession(invoke, r.Context(), access.SessionKey, access.AgentID)
				if err != nil || st["model"] != access.LockedRef {
					if err == nil {
						err = errors.New("Free session model update was not applied")
					}
					logUnavailable("locked-confirm", err)
					writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Could not load models. Open the picker to try again."})
					return
				}
			}
			st["agentId"] = access.AgentID
			st["model"] = access.LockedRef
			st["locked"] = true
			st["freeAllowance"] = true
			st["options"] = []map[string]string{{"value": access.LockedRef, "label": access.LockedLabel}}
			writeJSON(w, http.StatusOK, st)
			return
		}

		// Match Promise.all in the TypeScript handler. The multiplexed client
		// correlates out-of-order replies by RPC ID.
		ctx, cancel := context.WithCancel(r.Context())
		defer cancel()
		var catRaw any
		var catErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			catRaw, catErr = invoke(ctx, "models.list", map[string]any{
				"view": "configured", "agentId": access.AgentID, "sessionKey": access.SessionKey,
			})
			if catErr != nil {
				cancel()
			}
		}()
		_, st, err := describeSession(invoke, ctx, access.SessionKey, access.AgentID)
		if err != nil {
			cancel()
		}
		<-done
		if catErr != nil || err != nil {
			if catErr != nil {
				logUnavailable("models.list", catErr)
			} else {
				logUnavailable("sessions.describe", err)
			}
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "Could not load models. Open the picker to try again."})
			return
		}
		catMap, _ := toMap(catRaw)
		modelsRaw, _ := catMap["models"].([]any)
		options := make([]map[string]any, 0, len(modelsRaw))
		for _, item := range modelsRaw {
			choice, ok := toMap(item)
			if !ok {
				continue
			}
			prov, _ := choice["provider"].(string)
			id, _ := choice["id"].(string)
			ref := prov + "/" + id
			if !isValidModelRef(ref) {
				continue
			}
			disabled := choice["available"] == false || choice["manualSelectionAllowed"] == false
			opt := map[string]any{
				"value":    ref,
				"label":    choice["name"],
				"provider": prov,
				"disabled": disabled,
			}
			for _, extra := range []string{"providerName", "contextWindow", "thinkingLevels", "thinkingDefault", "effectiveFastMode", "supportsFastMode", "serviceTiers"} {
				if v, has := choice[extra]; has && v != nil {
					opt[extra] = v
				}
			}
			options = append(options, opt)
		}
		st["agentId"] = access.AgentID
		st["options"] = options
		writeJSON(w, http.StatusOK, st)
	})

	if cfg.AuthMW != nil {
		return cfg.AuthMW(core)
	}
	return core
}
