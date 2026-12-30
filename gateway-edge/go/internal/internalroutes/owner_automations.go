package internalroutes

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

const (
	MaxOwnerAutomations = 10
	cronPageSize        = 200
	maxAutomationInv    = 2000
)

var (
	ownerAutomationKeyRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	cronMinuteRe         = regexp.MustCompile(`^(?:\d|[1-5]\d)$`)
	cronFieldRe          = regexp.MustCompile(`^[0-9A-Za-z*,/-]{1,40}$`)
	mmIDRe               = regexp.MustCompile(`^[a-z0-9]{26}$`)
	ownerAutoTools       = []string{"group:web", "group:sessions", "group:messaging", "memory_search", "memory_get"}
)

type OwnerAutomationTenant struct {
	Slug                  string
	AgentID               string
	OwnerMattermostUserID string
	CoachChannelID        string
}

type OwnerAutomationAuthOutcome struct {
	Kind              string
	Tenant            OwnerAutomationTenant
	Tainted           bool
	RetryAfterSeconds *int
}

type AutomationBrokerError struct {
	Status  int
	Code    string
	Details map[string]any
}

func (e *AutomationBrokerError) Error() string {
	return e.Code
}

type OwnerAutomationDeps struct {
	Getenv               func(string) string
	Logger               *logging.Logger
	Client               *http.Client
	Authorize            func(ctx context.Context, turnToken, agentID, action string) (OwnerAutomationAuthOutcome, error)
	AuthorizeLegacy      func(ctx context.Context, ts, sig, rawBody, agentID string) (OwnerAutomationAuthOutcome, error)
	TurnSignerConfigured func() bool
	TurnVerifier         *turncap.Verifier
	CallRPC              openclawrpc.LocalRPCCaller
}

func authorizeOwnerAutomationRequest(ctx context.Context, client *http.Client, getenv func(string) string, turnToken, agentID string, payloadObj map[string]any) (OwnerAutomationAuthOutcome, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	gwID := strings.TrimSpace(getenv("GATEWAY_ID"))
	if gwID == "" {
		return OwnerAutomationAuthOutcome{}, errors.New("GATEWAY_ID is required")
	}
	rawBase := strings.TrimSpace(getenv("AUTOMATIONS_BROKER_URL"))
	if rawBase == "" {
		rawBase = strings.TrimSpace(getenv("OPENCLAW_RUNTIME_BROKER_URL"))
	}
	if rawBase == "" {
		return OwnerAutomationAuthOutcome{}, errors.New("AUTOMATIONS_BROKER_URL or OPENCLAW_RUNTIME_BROKER_URL is required")
	}
	base, err := auth.TrustedBrokerBaseURL(rawBase, getenv)
	if err != nil {
		return OwnerAutomationAuthOutcome{}, err
	}
	hdrs, err := auth.SidecarBrokerHeaders("", getenv)
	if err != nil {
		return OwnerAutomationAuthOutcome{}, err
	}
	hdrs.Set("Content-Type", "application/json")
	if turnToken != "" {
		hdrs.Set(turncap.HeaderName, turnToken)
	}
	payloadObj["gatewayId"] = gwID
	payload, _ := json.Marshal(payloadObj)
	resp, err := auth.InternalFetch(ctx, http.MethodPost, base+"/internal/owner-automations/authorize", hdrs, payload, auth.InternalFetchOptions{
		Client:  client,
		Timeout: 10 * time.Second,
		Getenv:  getenv,
	})
	if err != nil {
		return OwnerAutomationAuthOutcome{}, err
	}
	defer resp.Body.Close()
	var body map[string]any
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body)
	if resp.StatusCode == http.StatusForbidden {
		if errCode, _ := body["error"].(string); errCode == "turn_tainted" {
			return OwnerAutomationAuthOutcome{Kind: "turn_tainted", Tainted: true}, nil
		}
		return OwnerAutomationAuthOutcome{Kind: "forbidden"}, nil
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		out := OwnerAutomationAuthOutcome{Kind: "rate_limited"}
		if r, ok := body["retryAfterSeconds"].(float64); ok {
			ri := int(r)
			out.RetryAfterSeconds = &ri
		}
		return out, nil
	}
	if resp.StatusCode != http.StatusOK {
		return OwnerAutomationAuthOutcome{}, fmt.Errorf("owner automation broker HTTP %d", resp.StatusCode)
	}
	bGW, _ := body["gatewayId"].(string)
	slug, _ := body["slug"].(string)
	bAgent, _ := body["agentId"].(string)
	mmUser, _ := body["ownerMattermostUserId"].(string)
	ch, _ := body["coachChannelId"].(string)
	if bGW != gwID || !workspace.IsValidUsername(slug) || bAgent != agentID || agentID != "octogee-"+slug+"-coach" ||
		!mmIDRe.MatchString(mmUser) || !mmIDRe.MatchString(ch) {
		return OwnerAutomationAuthOutcome{}, errors.New("owner automation broker returned an invalid tenant")
	}
	return OwnerAutomationAuthOutcome{
		Kind: "authorized",
		Tenant: OwnerAutomationTenant{
			Slug:                  slug,
			AgentID:               agentID,
			OwnerMattermostUserID: mmUser,
			CoachChannelID:        ch,
		},
	}, nil
}

func DefaultAuthorizeOwnerAutomation(client *http.Client, getenv func(string) string) func(context.Context, string, string, string) (OwnerAutomationAuthOutcome, error) {
	return func(ctx context.Context, turnToken, agentID, action string) (OwnerAutomationAuthOutcome, error) {
		turnToken = strings.TrimSpace(turnToken)
		if turnToken == "" {
			return OwnerAutomationAuthOutcome{Kind: "forbidden"}, nil
		}
		return authorizeOwnerAutomationRequest(ctx, client, getenv, turnToken, agentID, map[string]any{
			"agentId": agentID,
			"action":  action,
		})
	}
}

func DefaultAuthorizeLegacyOwnerAutomation(client *http.Client, getenv func(string) string) func(context.Context, string, string, string, string) (OwnerAutomationAuthOutcome, error) {
	return func(ctx context.Context, ts, sig, rawBody, agentID string) (OwnerAutomationAuthOutcome, error) {
		ts = strings.TrimSpace(ts)
		sig = strings.TrimSpace(sig)
		if ts == "" || sig == "" {
			return OwnerAutomationAuthOutcome{Kind: "forbidden"}, nil
		}
		return authorizeOwnerAutomationRequest(ctx, client, getenv, "", agentID, map[string]any{
			"proof": map[string]string{
				"timestamp": ts,
				"signature": sig,
				"body":      rawBody,
			},
		})
	}
}

func exactKeysMap(m map[string]any, allowed []string) bool {
	if len(m) != len(allowed) {
		return false
	}
	for _, k := range allowed {
		if _, ok := m[k]; !ok {
			return false
		}
	}
	return true
}

func ownerAutomationBodyKeysAllowed(m map[string]any, allowLegacyRequestContext bool) bool {
	for _, req := range []string{"agentId", "action", "params"} {
		if _, ok := m[req]; !ok {
			return false
		}
	}
	for k := range m {
		switch k {
		case "agentId", "action", "params", "turnToken":
		case "requestContext":
			if !allowLegacyRequestContext {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func ownerAutomationKeyPrefix(t OwnerAutomationTenant) string {
	return "octogee-owner:" + t.AgentID + ":"
}

func ownerAutomationAccountID(t OwnerAutomationTenant) string {
	return t.Slug + "-coach"
}

func ownerAutomationSessionKey(t OwnerAutomationTenant) string {
	return fmt.Sprintf("agent:%s:mattermost:channel:%s", t.AgentID, t.CoachChannelID)
}

func validTimeZone(tz string) bool {
	if tz == "" || strings.ContainsAny(tz, "\x00\r\n") {
		return false
	}
	_, err := time.LoadLocation(tz)
	return err == nil
}

func parseCronExpr(v any) (string, bool) {
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	fields := strings.Fields(s)
	if len(fields) != 5 || !cronMinuteRe.MatchString(fields[0]) {
		return "", false
	}
	for _, f := range fields[1:] {
		if !cronFieldRe.MatchString(f) {
			return "", false
		}
	}
	return strings.Join(fields, " "), true
}

func isManagedOwnerAutomation(job map[string]any, t OwnerAutomationTenant) bool {
	declKey, _ := job["declarationKey"].(string)
	if !strings.HasPrefix(declKey, ownerAutomationKeyPrefix(t)) {
		return false
	}
	if job["agentId"] != t.AgentID {
		return false
	}
	if eff, exists := job["effectiveAgentId"]; exists && eff != nil && eff != t.AgentID {
		return false
	}
	if job["sessionTarget"] != "isolated" || job["sessionKey"] != nil || job["trigger"] != nil {
		return false
	}
	if fa, exists := job["failureAlert"]; exists && fa != nil && fa != false {
		return false
	}
	payload, _ := job["payload"].(map[string]any)
	if payload == nil || payload["kind"] != "agentTurn" || payload["toolsAllowIsDefault"] == true ||
		payload["model"] != nil || payload["fallbacks"] != nil || payload["allowUnsafeExternalContent"] != nil {
		return false
	}
	toolsRaw, _ := payload["toolsAllow"].([]any)
	if len(toolsRaw) != len(ownerAutoTools) {
		return false
	}
	toolSet := make(map[string]bool, len(toolsRaw))
	for _, item := range toolsRaw {
		s, ok := item.(string)
		if !ok {
			return false
		}
		toolSet[s] = true
	}
	for _, reqTool := range ownerAutoTools {
		if !toolSet[reqTool] {
			return false
		}
	}
	owner, _ := job["owner"].(map[string]any)
	policy, _ := job["scheduledToolPolicy"].(map[string]any)
	sessKey := ownerAutomationSessionKey(t)
	acctID := ownerAutomationAccountID(t)
	if owner == nil || policy == nil {
		return false
	}
	if owner["agentId"] != t.AgentID || owner["sessionKey"] != sessKey || owner["accountId"] != acctID {
		return false
	}
	ver, _ := policy["version"].(float64)
	if ver != 1 || policy["mode"] != "account" || policy["ownerSessionKey"] != sessKey || policy["ownerAccountId"] != acctID {
		return false
	}
	delivery, _ := job["delivery"].(map[string]any)
	if delivery == nil || delivery["mode"] != "announce" || delivery["channel"] != "mattermost" ||
		delivery["accountId"] != acctID || delivery["to"] != "channel:"+t.CoachChannelID ||
		delivery["failureDestination"] != nil || delivery["completionDestination"] != nil {
		return false
	}
	sched, _ := job["schedule"].(map[string]any)
	return sched != nil && sched["kind"] == "cron"
}

func summarizeOwnerAutomation(job map[string]any, t OwnerAutomationTenant) map[string]any {
	declKey, _ := job["declarationKey"].(string)
	sched, _ := job["schedule"].(map[string]any)
	name := job["displayName"]
	if name == nil {
		name = job["name"]
	}
	return map[string]any{
		"key":           strings.TrimPrefix(declKey, ownerAutomationKeyPrefix(t)),
		"name":          name,
		"schedule":      map[string]any{"expr": sched["expr"], "tz": sched["tz"]},
		"enabled":       job["enabled"],
		"nextRunAtMs":   job["nextRunAtMs"],
		"lastRunStatus": job["lastRunStatus"],
	}
}

func ScanAutomationInventory(ctx context.Context, callRPC openclawrpc.LocalRPCCaller, keep func(map[string]any) bool, filters map[string]any) ([]map[string]any, string, error) {
	base := map[string]any{"includeDisabled": true, "includeDeliveryPreviews": false, "limit": cronPageSize}
	for k, v := range filters {
		base[k] = v
	}
	for attempt := 0; attempt < 2; attempt++ {
		var jobs []map[string]any
		seen := map[string]bool{}
		offset := 0
		hasOffset := true
		revision := ""
		total := -1
		mismatch := false

		for hasOffset {
			req := make(map[string]any, len(base)+1)
			for k, v := range base {
				req[k] = v
			}
			req["offset"] = offset
			raw, err := callRPC(ctx, "cron.list", req)
			if err != nil {
				return nil, "", err
			}
			var page map[string]any
			if json.Unmarshal(raw, &page) != nil {
				return nil, "", &AutomationBrokerError{Status: 502, Code: "invalid_native_automation_inventory"}
			}
			pTotalF, ok1 := page["total"].(float64)
			pLimitF, ok2 := page["limit"].(float64)
			pOffsetF, ok3 := page["offset"].(float64)
			hasMore, ok4 := page["hasMore"].(bool)
			snapRev, ok5 := page["snapshotRevision"].(string)
			rawJobs, ok6 := page["jobs"].([]any)
			if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 || !ok6 || snapRev == "" || int(pOffsetF) != offset || int(pLimitF) < 1 || int(pLimitF) > cronPageSize {
				return nil, "", &AutomationBrokerError{Status: 502, Code: "invalid_native_automation_inventory"}
			}
			pTotal := int(pTotalF)
			pLimit := int(pLimitF)
			if pTotal > maxAutomationInv {
				return nil, "", &AutomationBrokerError{Status: 503, Code: "automation_inventory_limit"}
			}
			if revision != "" && (snapRev != revision || pTotal != total) {
				mismatch = true
				break
			}
			revision = snapRev
			total = pTotal
			for _, item := range rawJobs {
				jm, _ := item.(map[string]any)
				if jm == nil {
					return nil, "", &AutomationBrokerError{Status: 502, Code: "invalid_native_automation_inventory"}
				}
				id, _ := jm["id"].(string)
				name, _ := jm["name"].(string)
				_, okEn := jm["enabled"].(bool)
				cfgRev, _ := jm["configRevision"].(string)
				if id == "" || name == "" || !okEn || cfgRev == "" || jm["payload"] == nil || jm["schedule"] == nil || jm["state"] == nil || seen[id] {
					return nil, "", &AutomationBrokerError{Status: 502, Code: "invalid_native_automation_inventory"}
				}
				seen[id] = true
				if keep(jm) {
					jobs = append(jobs, jm)
				}
			}
			next := offset + len(rawJobs)
			if len(rawJobs) > pLimit || next > pTotal {
				return nil, "", &AutomationBrokerError{Status: 502, Code: "invalid_native_automation_inventory"}
			}
			if hasMore {
				nextOff, ok := page["nextOffset"].(float64)
				if !ok || int(nextOff) != next || next <= offset || next >= pTotal {
					return nil, "", &AutomationBrokerError{Status: 502, Code: "invalid_native_automation_inventory"}
				}
				offset = next
			} else {
				if page["nextOffset"] != nil || next != pTotal {
					return nil, "", &AutomationBrokerError{Status: 502, Code: "invalid_native_automation_inventory"}
				}
				hasOffset = false
			}
		}
		if mismatch {
			continue
		}
		chkReq := make(map[string]any, len(base)+1)
		for k, v := range base {
			chkReq[k] = v
		}
		chkReq["offset"] = 0
		chkRaw, err := callRPC(ctx, "cron.list", chkReq)
		if err != nil {
			return nil, "", err
		}
		var chkPage map[string]any
		if json.Unmarshal(chkRaw, &chkPage) != nil {
			return nil, "", &AutomationBrokerError{Status: 502, Code: "invalid_native_automation_inventory"}
		}
		chkRev, _ := chkPage["snapshotRevision"].(string)
		chkTot, _ := chkPage["total"].(float64)
		if chkRev == revision && int(chkTot) == total {
			return jobs, revision, nil
		}
	}
	return nil, "", &AutomationBrokerError{Status: 409, Code: "automation_inventory_changed"}
}

func resolveOwnerAutomationTurnVerifier(deps OwnerAutomationDeps, getenv func(string) string) *turncap.Verifier {
	if deps.TurnVerifier != nil {
		return deps.TurnVerifier
	}
	if pubPEM := strings.TrimSpace(getenv("TURN_CAPABILITY_PUBLIC_KEY")); pubPEM != "" {
		if v, err := turncap.NewVerifierFromPEM(pubPEM); err == nil {
			return v
		}
	}
	if privPEM := strings.TrimSpace(getenv("TURN_CAPABILITY_SIGNING_KEY")); privPEM != "" {
		if priv, err := turncap.ParsePrivateKeyPEM(privPEM); err == nil {
			if pub, ok := priv.Public().(ed25519.PublicKey); ok {
				if v, verr := turncap.NewVerifier(map[string]ed25519.PublicKey{turncap.KeyIDFromPublicKey(pub): pub}); verr == nil {
					return v
				}
			}
		}
	}
	return nil
}

func NewInternalOwnerAutomationsHandler(deps OwnerAutomationDeps) http.Handler {
	getenv := deps.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	turnVerifier := resolveOwnerAutomationTurnVerifier(deps, getenv)
	authorize := deps.Authorize
	authorizeLegacy := deps.AuthorizeLegacy
	if authorize == nil {
		authorize = DefaultAuthorizeOwnerAutomation(deps.Client, getenv)
		if authorizeLegacy == nil {
			authorizeLegacy = DefaultAuthorizeLegacyOwnerAutomation(deps.Client, getenv)
		}
	}
	callRPC := deps.CallRPC
	if callRPC == nil {
		callRPC = func(ctx context.Context, method string, params map[string]any) (json.RawMessage, error) {
			return openclawrpc.InvokeLocalOpenClaw(ctx, strings.TrimSpace(getenv("GATEWAY_ID")), getenv, nil, 30*time.Second, method, params)
		}
	}
	limiter := auth.NewRateLimiter(1200, time.Minute)
	var tenantLocks sync.Map

	withTenantLock := func(agentID string, fn func() (any, error)) (any, error) {
		val, _ := tenantLocks.LoadOrStore(agentID, &sync.Mutex{})
		mu := val.(*sync.Mutex)
		mu.Lock()
		defer mu.Unlock()
		return fn()
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || (r.URL.Path != "/" && r.URL.Path != "") {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Not found"})
			return
		}
		if !limiter.Allow(auth.ClientAddressKey(r, 0)) {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many requests, please try again later."})
			return
		}
		raw, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_owner_automation"})
			return
		}
		var body map[string]any
		if json.Unmarshal(raw, &body) != nil || body == nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_owner_automation"})
			return
		}
		turnToken, hasTurnToken, okToken := extractTurnToken(r, body)
		allowLegacy := !hasTurnToken && !turnCapabilityEnforced(getenv)
		if !ownerAutomationBodyKeysAllowed(body, allowLegacy) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_owner_automation"})
			return
		}
		agentID, ok := body["agentId"].(string)
		action, okAct := body["action"].(string)
		params, okPar := body["params"].(map[string]any)
		if !ok || !okAct || !okPar {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_owner_automation"})
			return
		}
		var key, name, prompt, expr, tz string
		switch action {
		case "list":
			if !exactKeysMap(params, []string{}) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_owner_automation"})
				return
			}
		case "remove":
			if !exactKeysMap(params, []string{"key"}) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_owner_automation"})
				return
			}
			k, _ := params["key"].(string)
			if !ownerAutomationKeyRe.MatchString(k) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_owner_automation"})
				return
			}
			key = k
		case "save":
			sched, _ := params["schedule"].(map[string]any)
			if !exactKeysMap(params, []string{"key", "name", "schedule", "prompt"}) || sched == nil || !exactKeysMap(sched, []string{"expr", "tz"}) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_owner_automation"})
				return
			}
			k, _ := params["key"].(string)
			nm, _ := params["name"].(string)
			pr, _ := params["prompt"].(string)
			nm = strings.TrimSpace(nm)
			pr = strings.TrimSpace(pr)
			if !ownerAutomationKeyRe.MatchString(k) || nm == "" || jstext.Length(nm) > 100 || pr == "" || jstext.Length(pr) > 4000 {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid_owner_automation"})
				return
			}
			parsedExpr, okExpr := parseCronExpr(sched["expr"])
			if !okExpr {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "owner_automation_schedule_unsupported"})
				return
			}
			tzStr, _ := sched["tz"].(string)
			if !validTimeZone(tzStr) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "owner_automation_time_zone_invalid"})
				return
			}
			key, name, prompt, expr, tz = k, nm, pr, parsedExpr, tzStr
		default:
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "unsupported_owner_automation_action"})
			return
		}

		if !okToken {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "owner_automation_forbidden"})
			return
		}

		if turnVerifier != nil && (hasTurnToken || turnCapabilityEnforced(getenv)) {
			claims, verr := turnVerifier.Verify(turnToken, strings.TrimSpace(getenv("GATEWAY_ID")))
			if verr != nil || !claims.IsOwner || (claims.AgentID != "" && claims.AgentID != agentID) {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "owner_automation_forbidden"})
				return
			}
			if claims.IsTainted() && action != "list" {
				writeJSON(w, http.StatusForbidden, map[string]any{"error": "turn_tainted"})
				return
			}
		}

		legacyTS := strings.TrimSpace(r.Header.Get(proofTimestampHeader))
		legacySig := strings.TrimSpace(r.Header.Get(proofSignatureHeader))
		var outcome OwnerAutomationAuthOutcome
		if allowLegacy && legacyTS != "" && legacySig != "" && authorizeLegacy != nil {
			outcome, err = authorizeLegacy(r.Context(), legacyTS, legacySig, string(raw), agentID)
		} else {
			outcome, err = authorize(r.Context(), turnToken, agentID, action)
		}
		if err != nil {
			var abErr *AutomationBrokerError
			if errors.As(err, &abErr) {
				writeJSON(w, abErr.Status, map[string]any{"error": abErr.Code})
				return
			}
			if deps.Logger != nil {
				deps.Logger.Error("internal/owner-automations: request failed", map[string]any{"error": err.Error()})
			}
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "owner_automation_unavailable"})
			return
		}
		if (outcome.Kind == "turn_tainted" || outcome.Tainted) && action != "list" {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "turn_tainted"})
			return
		}
		if outcome.Kind == "forbidden" || outcome.Kind == "turn_tainted" {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "owner_automation_forbidden"})
			return
		}
		if outcome.Kind == "rate_limited" {
			respBody := map[string]any{"error": "rate_limited"}
			if outcome.RetryAfterSeconds != nil {
				respBody["retryAfterSeconds"] = *outcome.RetryAfterSeconds
			}
			writeJSON(w, http.StatusTooManyRequests, respBody)
			return
		}

		tenant := outcome.Tenant
		prefix := ownerAutomationKeyPrefix(tenant)
		keepTenant := func(job map[string]any) bool {
			dk, _ := job["declarationKey"].(string)
			return strings.HasPrefix(dk, prefix)
		}

		var result any
		switch action {
		case "list":
			jobs, _, err := ScanAutomationInventory(r.Context(), callRPC, keepTenant, nil)
			if err != nil {
				var abErr *AutomationBrokerError
				if errors.As(err, &abErr) {
					writeJSON(w, abErr.Status, map[string]any{"error": abErr.Code})
					return
				}
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "owner_automation_unavailable"})
				return
			}
			out := make([]map[string]any, 0)
			for _, j := range jobs {
				if isManagedOwnerAutomation(j, tenant) {
					out = append(out, summarizeOwnerAutomation(j, tenant))
				}
			}
			result = map[string]any{"automations": out}
		case "save":
			result, err = withTenantLock(tenant.AgentID, func() (any, error) {
				jobs, _, err := ScanAutomationInventory(r.Context(), callRPC, keepTenant, nil)
				if err != nil {
					return nil, err
				}
				declKey := prefix + key
				var existing map[string]any
				others := 0
				for _, j := range jobs {
					if j["declarationKey"] == declKey {
						existing = j
					} else if isManagedOwnerAutomation(j, tenant) {
						others++
					}
				}
				if existing != nil && !isManagedOwnerAutomation(existing, tenant) {
					return nil, &AutomationBrokerError{Status: 409, Code: "owner_automation_key_unavailable"}
				}
				if others >= MaxOwnerAutomations {
					return nil, &AutomationBrokerError{Status: 409, Code: "owner_automation_limit"}
				}
				acct := ownerAutomationAccountID(tenant)
				sess := ownerAutomationSessionKey(tenant)
				def := map[string]any{
					"declarationKey": declKey,
					"agentId":        tenant.AgentID,
					"name":           name,
					"displayName":    name,
					"enabled":        true,
					"sessionTarget":  "isolated",
					"schedule":       map[string]any{"kind": "cron", "expr": expr, "tz": tz},
					"payload": map[string]any{
						"kind":       "agentTurn",
						"message":    prompt,
						"toolsAllow": ownerAutoTools,
					},
					"owner": map[string]any{
						"agentId":    tenant.AgentID,
						"sessionKey": sess,
						"accountId":  acct,
					},
					"scheduledToolPolicy": map[string]any{
						"version":         1,
						"mode":            "account",
						"ownerSessionKey": sess,
						"ownerAccountId":  acct,
					},
					"delivery": map[string]any{
						"mode":      "announce",
						"channel":   "mattermost",
						"accountId": acct,
						"to":        "channel:" + tenant.CoachChannelID,
					},
					"failureAlert": false,
				}
				addRaw, err := callRPC(r.Context(), "cron.add", def)
				if err != nil {
					return nil, err
				}
				var addMap map[string]any
				if json.Unmarshal(addRaw, &addMap) != nil || addMap == nil {
					return nil, &AutomationBrokerError{Status: 502, Code: "invalid_native_automation_result"}
				}
				job, _ := addMap["job"].(map[string]any)
				if job == nil {
					job = addMap
				}
				jobID, _ := job["id"].(string)
				if jobID == "" {
					return nil, &AutomationBrokerError{Status: 502, Code: "invalid_native_automation_result"}
				}
				if !isManagedOwnerAutomation(job, tenant) {
					_, _ = callRPC(r.Context(), "cron.remove", map[string]any{"id": jobID})
					return nil, &AutomationBrokerError{Status: 502, Code: "owner_automation_shape_rejected"}
				}
				created := existing == nil
				if c, ok := addMap["created"].(bool); ok {
					created = c
				}
				return map[string]any{
					"created":    created,
					"automation": summarizeOwnerAutomation(job, tenant),
				}, nil
			})
		case "remove":
			result, err = withTenantLock(tenant.AgentID, func() (any, error) {
				jobs, _, err := ScanAutomationInventory(r.Context(), callRPC, keepTenant, nil)
				if err != nil {
					return nil, err
				}
				declKey := prefix + key
				var found map[string]any
				for _, j := range jobs {
					if j["declarationKey"] == declKey && isManagedOwnerAutomation(j, tenant) {
						found = j
						break
					}
				}
				if found == nil {
					return nil, &AutomationBrokerError{Status: 404, Code: "owner_automation_not_found"}
				}
				if _, err := callRPC(r.Context(), "cron.remove", map[string]any{
					"id":                     found["id"],
					"expectedConfigRevision": found["configRevision"],
				}); err != nil {
					return nil, err
				}
				return map[string]any{"removed": true, "key": key}, nil
			})
		}

		if err != nil {
			var abErr *AutomationBrokerError
			if errors.As(err, &abErr) {
				writeJSON(w, abErr.Status, map[string]any{"error": abErr.Code})
				return
			}
			var we *openclawrpc.WireError
			if errors.As(err, &we) && we.Code == openclawrpc.ErrCodeRPCError {
				sc, _ := we.Details["serverCode"].(string)
				st := http.StatusBadGateway
				if sc == "INVALID_REQUEST" {
					st = http.StatusBadRequest
				}
				writeJSON(w, st, map[string]any{"error": "native_automation_error", "code": sc, "message": we.Message})
				return
			}
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "owner_automation_unavailable"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"result": result})
	})
}
