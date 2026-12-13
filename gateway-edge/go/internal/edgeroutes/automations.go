package edgeroutes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
)

const (
	automationPageSize      = 200
	automationMaxInventory  = 2000
	automationMaxRunEntries = 2000
)

var sessionAgentRe = regexp.MustCompile(`^agent:([^:]+):.+$`)
var mattermostRouteRe = regexp.MustCompile(`^agent:([^:]+):mattermost:(channel|group|dm):([a-z0-9]{26})$`)

type AutomationScope struct {
	Slug           string `json:"slug"`
	GatewayID      string `json:"gatewayId"`
	CoachChannelID string `json:"coachChannelId"`
}

type AutomationAuthOutcome struct {
	Kind           string
	Slug           string
	GatewayID      string
	CoachChannelID string
}

type AutomationBrokerError struct {
	Status  int
	Code    string
	Details map[string]any
}

func (e *AutomationBrokerError) Error() string {
	return e.Code
}

type NativeAutomationError struct {
	Code    string
	Message string
	Details map[string]any
}

func (e *NativeAutomationError) Error() string {
	return e.Message
}

type AutomationInvokeFunc func(ctx context.Context, method string, params map[string]any) (any, error)

type AutomationsConfig struct {
	AuthorizeOwner func(ctx context.Context, gatewayID, authorization, uid string) (AutomationAuthOutcome, error)
	LocalGatewayID func() string
	Invoke         AutomationInvokeFunc
	AuthMW         func(http.Handler) http.Handler
	Getenv         func(string) string
	HTTPClient     *http.Client
	TokenPath      string
}

func DefaultAutomationAuthorizer(getenv func(string) string, client *http.Client, tokenPath string) func(ctx context.Context, gatewayID, authorization, uid string) (AutomationAuthOutcome, error) {
	getenv = getenvOrDefault(getenv)
	return func(ctx context.Context, gatewayID, authorization, uid string) (AutomationAuthOutcome, error) {
		_ = uid
		if !isValidGatewayID(gatewayID) {
			return AutomationAuthOutcome{Kind: "not_found"}, nil
		}
		if !strings.HasPrefix(authorization, "Bearer ") {
			return AutomationAuthOutcome{Kind: "unauthenticated"}, nil
		}
		rawBase := strings.TrimSpace(getenv("AUTOMATIONS_BROKER_URL"))
		if rawBase == "" {
			rawBase = strings.TrimSpace(getenv("OPENCLAW_RUNTIME_BROKER_URL"))
		}
		base, err := trustedBrokerBaseURL(rawBase, getenv)
		if err != nil {
			return AutomationAuthOutcome{}, err
		}
		body, _ := json.Marshal(map[string]string{"gatewayId": gatewayID})
		ctxTimeout, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		resp, err := doInternalRequest(
			ctxTimeout,
			client,
			http.MethodPost,
			base+"/internal/automations/authorize",
			map[string]string{
				"authorization": authorization,
				"content-type":  "application/json",
			},
			body,
			tokenPath,
			true,
			getenv,
		)
		if err != nil {
			return AutomationAuthOutcome{}, err
		}
		defer resp.Body.Close()
		switch resp.StatusCode {
		case http.StatusUnauthorized:
			return AutomationAuthOutcome{Kind: "unauthenticated"}, nil
		case http.StatusForbidden:
			return AutomationAuthOutcome{Kind: "forbidden"}, nil
		case http.StatusNotFound:
			return AutomationAuthOutcome{Kind: "not_found"}, nil
		case http.StatusConflict:
			return AutomationAuthOutcome{Kind: "coach_channel_not_ready"}, nil
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return AutomationAuthOutcome{}, fmt.Errorf("automation authorization broker returned %d", resp.StatusCode)
		}
		var payload map[string]any
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.UseNumber()
		if err := dec.Decode(&payload); err != nil {
			return AutomationAuthOutcome{}, errors.New("automation authorization broker returned malformed response")
		}
		gw, _ := payload["gatewayId"].(string)
		slug, _ := payload["slug"].(string)
		ch, _ := payload["coachChannelId"].(string)
		if gw != gatewayID || !isValidUsername(slug) || !isValidMattermostID(ch) {
			return AutomationAuthOutcome{}, errors.New("automation authorization broker returned malformed authorization response")
		}
		return AutomationAuthOutcome{
			Kind:           "authorized",
			Slug:           slug,
			GatewayID:      gatewayID,
			CoachChannelID: ch,
		}, nil
	}
}

func NewAutomationsHandler(cfg AutomationsConfig) http.Handler {
	getenv := getenvOrDefault(cfg.Getenv)
	localGW := cfg.LocalGatewayID
	if localGW == nil {
		localGW = func() string { return strings.TrimSpace(getenv("GATEWAY_ID")) }
	}
	authorize := cfg.AuthorizeOwner
	if authorize == nil {
		authorize = DefaultAutomationAuthorizer(getenv, cfg.HTTPClient, cfg.TokenPath)
	}
	invoke := cfg.Invoke
	if invoke == nil {
		invoke = func(ctx context.Context, method string, params map[string]any) (any, error) {
			gwID := strings.TrimSpace(getenv("GATEWAY_ID"))
			if !isValidGatewayID(gwID) {
				return nil, errors.New("GATEWAY_ID is required for automation broker")
			}
			ctxTimeout, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			raw, err := openclawrpc.InvokeLocalOpenClaw(ctxTimeout, gwID, getenv, nil, 10*time.Second, method, params)
			if err != nil {
				var rpcErr *openclawrpc.WireError
				if errors.As(err, &rpcErr) {
					return nil, &NativeAutomationError{
						Code:    string(rpcErr.Code),
						Message: rpcErr.Message,
						Details: rpcErr.Details,
					}
				}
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
		if r.URL.Path != "/rpc" || r.Method != http.MethodPost {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		gwID := GatewayIDFromContext(r)
		if !isValidGatewayID(gwID) || localGW() != gwID {
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		}
		outcome, err := authorize(r.Context(), gwID, r.Header.Get("Authorization"), "")
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "automation_authorization_unavailable"})
			return
		}
		switch outcome.Kind {
		case "unauthenticated":
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "Unauthenticated"})
			return
		case "not_found":
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
			return
		case "forbidden":
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
			return
		case "coach_channel_not_ready":
			writeJSON(w, http.StatusConflict, map[string]string{"error": "coach_channel_not_ready"})
			return
		}
		body, err := readJSONObject(r, 1024*1024)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_automation_request"})
			return
		}
		scope := AutomationScope{
			Slug:           outcome.Slug,
			GatewayID:      outcome.GatewayID,
			CoachChannelID: outcome.CoachChannelID,
		}
		result, err := ExecuteAutomation(r.Context(), invoke, scope, body)
		if err != nil {
			var brokerErr *AutomationBrokerError
			if errors.As(err, &brokerErr) {
				resp := map[string]any{"error": brokerErr.Code}
				if brokerErr.Details != nil {
					resp["details"] = brokerErr.Details
				}
				writeJSON(w, brokerErr.Status, resp)
				return
			}
			var nativeErr *NativeAutomationError
			if errors.As(err, &nativeErr) {
				status := http.StatusBadGateway
				if nativeErr.Code == "INVALID_REQUEST" {
					status = http.StatusBadRequest
				}
				resp := map[string]any{
					"error":   "native_automation_error",
					"code":    nativeErr.Code,
					"message": nativeErr.Message,
				}
				if nativeErr.Details != nil && nativeErr.Details["code"] == "CRON_JOB_CHANGED" {
					status = http.StatusConflict
					resp["details"] = map[string]any{
						"code":                   "CRON_JOB_CHANGED",
						"expectedConfigRevision": nativeErr.Details["expectedConfigRevision"],
						"actualConfigRevision":   nativeErr.Details["actualConfigRevision"],
					}
				}
				writeJSON(w, status, resp)
				return
			}
			writeJSON(w, http.StatusBadGateway, map[string]string{"error": "native_automation_error", "message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"result": result})
	})

	if cfg.AuthMW != nil {
		return cfg.AuthMW(core)
	}
	return core
}

func automationAgentID(scope AutomationScope) string {
	return "octogee-" + scope.Slug + "-coach"
}

func automationAccountID(scope AutomationScope) string {
	return scope.Slug + "-coach"
}

func sessionAgent(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	m := sessionAgentRe.FindStringSubmatch(s)
	if len(m) != 2 {
		return ""
	}
	return m[1]
}

func routeAgentID(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	m := mattermostRouteRe.FindStringSubmatch(s)
	if len(m) != 4 {
		return ""
	}
	return m[1]
}

func executionScoped(job map[string]any, scope AutomationScope) bool {
	aid := automationAgentID(scope)
	if job["effectiveAgentId"] != aid {
		return false
	}
	if sk, has := job["sessionKey"]; has && sk != nil {
		if sessionAgent(sk) != aid {
			return false
		}
	}
	st, _ := job["sessionTarget"].(string)
	if st == "isolated" || st == "main" {
		return true
	}
	if sk, ok := job["sessionKey"].(string); ok && sessionAgent(sk) == aid && st == "session:"+sk {
		return true
	}
	return false
}

func tenantAgentJob(job map[string]any, scope AutomationScope) bool {
	aid := automationAgentID(scope)
	payload, _ := toMap(job["payload"])
	return job["agentId"] == aid &&
		job["effectiveAgentId"] == aid &&
		payload != nil && payload["kind"] == "agentTurn" &&
		sessionAgent(job["sessionKey"]) == aid &&
		executionScoped(job, scope)
}

func protectedPayload(job map[string]any) bool {
	payload, _ := toMap(job["payload"])
	schedule, _ := toMap(job["schedule"])
	if payload != nil && (payload["kind"] == "command" || payload["kind"] == "script") {
		return true
	}
	if schedule != nil && (schedule["kind"] == "on-exit" || schedule["kind"] == "stream") {
		return true
	}
	return false
}

func scopedPolicy(job, owner map[string]any, scope AutomationScope) bool {
	raw, exists := job["scheduledToolPolicy"]
	if !exists || raw == nil {
		return true
	}
	policy, ok := toMap(raw)
	if !ok {
		return false
	}
	ver, vok := jsonInt(policy["version"], 1, 1)
	if !vok || ver != 1 || policy["mode"] != "account" {
		return false
	}
	aid := automationAgentID(scope)
	return policy["ownerAccountId"] == automationAccountID(scope) &&
		policy["ownerSessionKey"] == owner["sessionKey"] &&
		sessionAgent(policy["ownerSessionKey"]) == aid
}

func ownsJob(job map[string]any, scope AutomationScope) bool {
	if protectedPayload(job) {
		return false
	}
	aid := automationAgentID(scope)
	rawOwner, hasOwner := job["owner"]
	if !hasOwner || rawOwner == nil {
		rawPol, hasPol := job["scheduledToolPolicy"]
		if !hasPol || rawPol == nil {
			return tenantAgentJob(job, scope)
		}
		pol, ok := toMap(rawPol)
		if !ok {
			return false
		}
		ver, vok := jsonInt(pol["version"], 1, 1)
		return vok && ver == 1 && pol["mode"] == "trusted" && tenantAgentJob(job, scope)
	}
	owner, ok := toMap(rawOwner)
	if !ok {
		return false
	}
	if owner["agentId"] != aid || owner["accountId"] != automationAccountID(scope) || routeAgentID(owner["sessionKey"]) != aid {
		return false
	}
	return scopedPolicy(job, owner, scope)
}

func validateNativeJob(v any) (map[string]any, error) {
	job, ok := toMap(v)
	if !ok {
		return nil, &AutomationBrokerError{Status: http.StatusBadGateway, Code: "invalid_native_automation_inventory"}
	}
	if _, ok := nonBlankExactString(job["id"]); !ok {
		return nil, &AutomationBrokerError{Status: http.StatusBadGateway, Code: "invalid_native_automation_inventory"}
	}
	if _, ok := nonBlankExactString(job["name"]); !ok {
		return nil, &AutomationBrokerError{Status: http.StatusBadGateway, Code: "invalid_native_automation_inventory"}
	}
	if _, ok := job["enabled"].(bool); !ok {
		return nil, &AutomationBrokerError{Status: http.StatusBadGateway, Code: "invalid_native_automation_inventory"}
	}
	if _, ok := nonBlankExactString(job["configRevision"]); !ok {
		return nil, &AutomationBrokerError{Status: http.StatusBadGateway, Code: "invalid_native_automation_inventory"}
	}
	if p, ok := toMap(job["payload"]); !ok || p == nil {
		return nil, &AutomationBrokerError{Status: http.StatusBadGateway, Code: "invalid_native_automation_inventory"}
	}
	if s, ok := toMap(job["schedule"]); !ok || s == nil {
		return nil, &AutomationBrokerError{Status: http.StatusBadGateway, Code: "invalid_native_automation_inventory"}
	}
	if st, ok := toMap(job["state"]); !ok || st == nil {
		return nil, &AutomationBrokerError{Status: http.StatusBadGateway, Code: "invalid_native_automation_inventory"}
	}
	return job, nil
}

type pageMeta struct {
	total      int64
	offset     int64
	limit      int64
	hasMore    bool
	nextOffset any
}

func parsePageMetadata(v any, offset int64, code string) (map[string]any, pageMeta, error) {
	page, ok := toMap(v)
	if !ok {
		return nil, pageMeta{}, &AutomationBrokerError{Status: http.StatusBadGateway, Code: code}
	}
	total, tok := jsonInt(page["total"], 0, 1<<53-1)
	limit, lok := jsonInt(page["limit"], 1, automationPageSize)
	gotOff, ook := jsonInt(page["offset"], 0, 1<<53-1)
	hasMore, hok := page["hasMore"].(bool)
	if !tok || !lok || !ook || gotOff != offset || !hok {
		return nil, pageMeta{}, &AutomationBrokerError{Status: http.StatusBadGateway, Code: code}
	}
	return page, pageMeta{
		total:      total,
		offset:     gotOff,
		limit:      limit,
		hasMore:    hasMore,
		nextOffset: page["nextOffset"],
	}, nil
}

func validateCursor(m pageMeta, count int64, code string) (*int64, error) {
	next := m.offset + count
	if count > m.limit || next > m.total {
		return nil, &AutomationBrokerError{Status: http.StatusBadGateway, Code: code}
	}
	if m.hasMore {
		no, ok := jsonInt(m.nextOffset, 0, 1<<53-1)
		if !ok || no != next || next <= m.offset || next >= m.total {
			return nil, &AutomationBrokerError{Status: http.StatusBadGateway, Code: code}
		}
		return &next, nil
	}
	if m.nextOffset != nil || next != m.total {
		return nil, &AutomationBrokerError{Status: http.StatusBadGateway, Code: code}
	}
	return nil, nil
}

type nativePage struct {
	rows     []map[string]any
	revision string
	total    int64
	next     *int64
}

func readInventoryPage(v any, offset int64) (nativePage, error) {
	page, meta, err := parsePageMetadata(v, offset, "invalid_native_automation_inventory")
	if err != nil {
		return nativePage{}, err
	}
	jobsRaw, ok := page["jobs"].([]any)
	rev, rok := nonBlankExactString(page["snapshotRevision"])
	if !ok || !rok {
		return nativePage{}, &AutomationBrokerError{Status: http.StatusBadGateway, Code: "invalid_native_automation_inventory"}
	}
	if meta.total > automationMaxInventory {
		return nativePage{}, &AutomationBrokerError{Status: http.StatusServiceUnavailable, Code: "automation_inventory_limit"}
	}
	rows := make([]map[string]any, 0, len(jobsRaw))
	for _, item := range jobsRaw {
		job, err := validateNativeJob(item)
		if err != nil {
			return nativePage{}, err
		}
		rows = append(rows, job)
	}
	next, err := validateCursor(meta, int64(len(rows)), "invalid_native_automation_inventory")
	if err != nil {
		return nativePage{}, err
	}
	return nativePage{rows: rows, revision: rev, total: meta.total, next: next}, nil
}

type automationInventory struct {
	jobs     []map[string]any
	revision string
}

func scanInventory(ctx context.Context, invoke AutomationInvokeFunc, keep func(map[string]any) bool, base map[string]any) (*automationInventory, error) {
	jobs := []map[string]any{}
	seenIDs := map[string]bool{}
	var offset int64
	hasNext := true
	revision := ""
	var total int64 = -1
	for hasNext {
		req := make(map[string]any, len(base)+1)
		for k, v := range base {
			req[k] = v
		}
		req["offset"] = offset
		res, err := invoke(ctx, "cron.list", req)
		if err != nil {
			return nil, err
		}
		page, err := readInventoryPage(res, offset)
		if err != nil {
			return nil, err
		}
		if revision != "" && (page.revision != revision || page.total != total) {
			return nil, nil
		}
		revision = page.revision
		total = page.total
		for _, job := range page.rows {
			id := job["id"].(string)
			if seenIDs[id] {
				return nil, &AutomationBrokerError{Status: http.StatusBadGateway, Code: "invalid_native_automation_inventory"}
			}
			seenIDs[id] = true
			if keep(job) {
				jobs = append(jobs, job)
			}
		}
		if page.next == nil {
			hasNext = false
		} else {
			offset = *page.next
		}
	}
	checkReq := make(map[string]any, len(base)+1)
	for k, v := range base {
		checkReq[k] = v
	}
	checkReq["offset"] = int64(0)
	checkRes, err := invoke(ctx, "cron.list", checkReq)
	if err != nil {
		return nil, err
	}
	checkPage, err := readInventoryPage(checkRes, 0)
	if err != nil {
		return nil, err
	}
	if checkPage.revision != revision || checkPage.total != total {
		return nil, nil
	}
	return &automationInventory{jobs: jobs, revision: revision}, nil
}

func scanAutomationInventory(ctx context.Context, invoke AutomationInvokeFunc, keep func(map[string]any) bool, filters map[string]any) (*automationInventory, error) {
	base := map[string]any{
		"includeDisabled":         true,
		"includeDeliveryPreviews": false,
		"limit":                   automationPageSize,
	}
	for k, v := range filters {
		base[k] = v
	}
	base["limit"] = automationPageSize
	for attempt := 0; attempt < 2; attempt++ {
		snap, err := scanInventory(ctx, invoke, keep, base)
		if err != nil {
			return nil, err
		}
		if snap != nil {
			return snap, nil
		}
	}
	return nil, &AutomationBrokerError{Status: http.StatusConflict, Code: "automation_inventory_changed"}
}

func revisionHash(v any) string {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func automationPageParams(params map[string]any) (int64, int64, error) {
	var offset int64
	var limit int64 = 50
	if raw, ok := params["offset"]; ok && raw != nil {
		v, ok := jsonInt(raw, 0, 1<<53-1)
		if !ok {
			return 0, 0, &AutomationBrokerError{Status: http.StatusBadRequest, Code: "invalid_automation_pagination"}
		}
		offset = v
	}
	if raw, ok := params["limit"]; ok && raw != nil {
		v, ok := jsonInt(raw, 1, automationPageSize)
		if !ok {
			return 0, 0, &AutomationBrokerError{Status: http.StatusBadRequest, Code: "invalid_automation_pagination"}
		}
		limit = v
	}
	return offset, limit, nil
}

var automationListFields = map[string]bool{
	"agentId": true, "includeDisabled": true, "includeDeliveryPreviews": true,
	"limit": true, "offset": true, "query": true, "enabled": true,
	"scheduleKind": true, "lastRunStatus": true, "trigger": true, "sortBy": true, "sortDir": true,
}

var automationRunFields = map[string]bool{
	"id": true, "agentId": true, "scope": true, "runId": true,
	"limit": true, "offset": true, "statuses": true, "status": true,
	"deliveryStatuses": true, "deliveryStatus": true, "query": true, "sortDir": true,
}

func ExecuteAutomation(ctx context.Context, invoke AutomationInvokeFunc, scope AutomationScope, body map[string]any) (any, error) {
	method, ok := body["method"].(string)
	if !ok {
		return nil, &AutomationBrokerError{Status: http.StatusBadRequest, Code: "unsupported_automation_operation"}
	}
	switch method {
	case "automations.context", "cron.list", "cron.status", "cron.get", "cron.add", "cron.update", "cron.run", "cron.remove", "cron.runs":
	default:
		return nil, &AutomationBrokerError{Status: http.StatusBadRequest, Code: "unsupported_automation_operation"}
	}
	for k := range body {
		if k != "method" && k != "params" {
			return nil, &AutomationBrokerError{Status: http.StatusBadRequest, Code: "invalid_automation_request"}
		}
	}
	params := map[string]any{}
	if rawParams, exists := body["params"]; exists {
		m, ok := toMap(rawParams)
		if !ok {
			return nil, &AutomationBrokerError{Status: http.StatusBadRequest, Code: "invalid_automation_request"}
		}
		params = m
	}

	aid := automationAgentID(scope)
	keepOwned := func(job map[string]any) bool { return ownsJob(job, scope) }

	switch method {
	case "automations.context":
		if len(params) != 0 {
			return nil, &AutomationBrokerError{Status: http.StatusBadRequest, Code: "invalid_automation_request"}
		}
		return map[string]any{
			"agentId":        aid,
			"canManage":      false,
			"readOnlyReason": "Manage automations through your agent.",
			"capabilities": map[string]any{
				"runTranscripts": false,
				"scratch":        false,
			},
		}, nil

	case "cron.add", "cron.update", "cron.run", "cron.remove":
		return nil, &AutomationBrokerError{Status: http.StatusForbidden, Code: "automation_read_only"}

	case "cron.list":
		if !exactKeysAllowed(params, automationListFields) {
			return nil, &AutomationBrokerError{Status: http.StatusBadRequest, Code: "invalid_automation_scope"}
		}
		if pAid, has := params["agentId"]; has && pAid != aid {
			return nil, &AutomationBrokerError{Status: http.StatusBadRequest, Code: "invalid_automation_scope"}
		}
		offset, limit, err := automationPageParams(params)
		if err != nil {
			return nil, err
		}
		if prev, ok := params["includeDeliveryPreviews"].(bool); ok && prev {
			return nil, &AutomationBrokerError{Status: http.StatusBadRequest, Code: "automation_delivery_previews_unavailable"}
		}
		filters := map[string]any{}
		for k, v := range params {
			if k == "agentId" || k == "offset" || k == "limit" || k == "includeDeliveryPreviews" {
				continue
			}
			filters[k] = v
		}
		inv, err := scanAutomationInventory(ctx, invoke, keepOwned, filters)
		if err != nil {
			return nil, err
		}
		total := int64(len(inv.jobs))
		if offset > total {
			return nil, &AutomationBrokerError{Status: http.StatusConflict, Code: "automation_inventory_changed"}
		}
		end := offset + limit
		if end > total {
			end = total
		}
		selected := inv.jobs[offset:end]
		hasMore := end < total
		var nextOffset any
		if hasMore {
			nextOffset = end
		}
		caps := make(map[string]any, len(selected))
		for _, job := range selected {
			caps[job["id"].(string)] = map[string]bool{"history": executionScoped(job, scope)}
		}
		return map[string]any{
			"total":              total,
			"offset":             offset,
			"limit":              limit,
			"hasMore":            hasMore,
			"nextOffset":         nextOffset,
			"jobs":               selected,
			"snapshotRevision":   revisionHash(inv.jobs),
			"hostedCapabilities": caps,
		}, nil

	case "cron.status":
		if len(params) != 0 {
			return nil, &AutomationBrokerError{Status: http.StatusBadRequest, Code: "invalid_automation_request"}
		}
		inv, err := scanAutomationInventory(ctx, invoke, keepOwned, nil)
		if err != nil {
			return nil, err
		}
		nativeRaw, err := invoke(ctx, "cron.status", map[string]any{})
		if err != nil {
			return nil, err
		}
		native, ok := toMap(nativeRaw)
		if !ok {
			return nil, &AutomationBrokerError{Status: http.StatusBadGateway, Code: "invalid_native_automation_status"}
		}
		enabled, eok := native["enabled"].(bool)
		triggersEnabled, tok := native["triggersEnabled"].(bool)
		if !eok || !tok {
			return nil, &AutomationBrokerError{Status: http.StatusBadGateway, Code: "invalid_native_automation_status"}
		}
		var nextWake *int64
		for _, job := range inv.jobs {
			if en, _ := job["enabled"].(bool); !en {
				continue
			}
			st, _ := toMap(job["state"])
			if st == nil {
				continue
			}
			if v, ok := jsonInt(st["nextRunAtMs"], 0, 1<<53-1); ok {
				if nextWake == nil || v < *nextWake {
					val := v
					nextWake = &val
				}
			}
		}
		return map[string]any{
			"enabled":         enabled,
			"triggersEnabled": triggersEnabled,
			"jobs":            len(inv.jobs),
			"nextWakeAtMs":    nextWake,
		}, nil

	case "cron.get":
		if len(params) != 1 {
			if _, ok := params["id"]; !ok || len(params) != 1 {
				return nil, &AutomationBrokerError{Status: http.StatusBadRequest, Code: "invalid_automation_request"}
			}
		}
		id, ok := nonBlankExactString(params["id"])
		if !ok || len(id) > 200 {
			return nil, &AutomationBrokerError{Status: http.StatusBadRequest, Code: "invalid_automation_id"}
		}
		inv, err := scanAutomationInventory(ctx, invoke, keepOwned, nil)
		if err != nil {
			return nil, err
		}
		var current map[string]any
		for _, job := range inv.jobs {
			if job["id"] == id {
				current = job
				break
			}
		}
		if current == nil {
			return nil, &AutomationBrokerError{Status: http.StatusNotFound, Code: "not_found"}
		}
		nativeRaw, err := invoke(ctx, "cron.get", map[string]any{"id": id})
		if err != nil {
			return nil, err
		}
		native, err := validateNativeJob(nativeRaw)
		if err != nil {
			return nil, err
		}
		bound := make(map[string]any, len(native)+1)
		for k, v := range native {
			bound[k] = v
		}
		bound["effectiveAgentId"] = current["effectiveAgentId"]
		if native["configRevision"] != current["configRevision"] || !ownsJob(bound, scope) {
			return nil, &AutomationBrokerError{Status: http.StatusConflict, Code: "automation_inventory_changed"}
		}
		return native, nil

	case "cron.runs":
		if !exactKeysAllowed(params, automationRunFields) {
			return nil, &AutomationBrokerError{Status: http.StatusBadRequest, Code: "invalid_automation_scope"}
		}
		if pAid, has := params["agentId"]; has && pAid != aid {
			return nil, &AutomationBrokerError{Status: http.StatusBadRequest, Code: "invalid_automation_scope"}
		}
		if sc, has := params["scope"]; has && sc != "all" && sc != "job" {
			return nil, &AutomationBrokerError{Status: http.StatusBadRequest, Code: "invalid_automation_scope"}
		}
		offset, limit, err := automationPageParams(params)
		if err != nil {
			return nil, err
		}
		snap, err := scanAutomationInventory(ctx, invoke, keepOwned, nil)
		if err != nil {
			return nil, err
		}
		selectedID, hasID := params["id"]
		single := params["scope"] == "job" || hasID
		var selectedJobs []map[string]any
		if single {
			idStr, ok := nonBlankExactString(selectedID)
			if !ok {
				return nil, &AutomationBrokerError{Status: http.StatusNotFound, Code: "not_found"}
			}
			for _, job := range snap.jobs {
				if job["id"] == idStr {
					selectedJobs = append(selectedJobs, job)
				}
			}
			if len(selectedJobs) == 0 {
				return nil, &AutomationBrokerError{Status: http.StatusNotFound, Code: "not_found"}
			}
			for _, job := range selectedJobs {
				if !executionScoped(job, scope) {
					return nil, &AutomationBrokerError{Status: http.StatusForbidden, Code: "automation_history_scope_unavailable"}
				}
			}
		} else {
			selectedJobs = snap.jobs
		}
		allowedJobIDs := map[string]bool{}
		for _, job := range selectedJobs {
			if executionScoped(job, scope) {
				allowedJobIDs[job["id"].(string)] = true
			}
		}
		filters := map[string]any{}
		for k, v := range params {
			if k == "id" || k == "scope" || k == "agentId" || k == "offset" || k == "limit" {
				continue
			}
			filters[k] = v
		}
		entries, err := readScopedRuns(ctx, invoke, scope, allowedJobIDs, filters)
		if err != nil {
			return nil, err
		}
		check, err := scanAutomationInventory(ctx, invoke, keepOwned, nil)
		if err != nil {
			return nil, err
		}
		if check.revision != snap.revision {
			return nil, &AutomationBrokerError{Status: http.StatusConflict, Code: "automation_inventory_changed"}
		}
		total := int64(len(entries))
		if offset > total {
			return nil, &AutomationBrokerError{Status: http.StatusConflict, Code: "automation_inventory_changed"}
		}
		end := offset + limit
		if end > total {
			end = total
		}
		rows := entries[offset:end]
		hasMore := end < total
		var nextOffset any
		if hasMore {
			nextOffset = end
		}
		caps := make(map[string]any, len(rows))
		for _, entry := range rows {
			caps[entry["jobId"].(string)] = map[string]bool{"history": true}
		}
		return map[string]any{
			"total":              total,
			"offset":             offset,
			"limit":              limit,
			"hasMore":            hasMore,
			"nextOffset":         nextOffset,
			"entries":            rows,
			"hostedCapabilities": caps,
		}, nil
	}
	return nil, &AutomationBrokerError{Status: http.StatusBadRequest, Code: "unsupported_automation_operation"}
}

type nativeRunsPage struct {
	entries     []map[string]any
	total       int64
	next        *int64
	fingerprint string
}

func readRunsPage(v any, offset int64, expectedTotal *int64) (nativeRunsPage, error) {
	if expectedTotal != nil {
		if raw, ok := toMap(v); ok {
			if gotTotal, ok := jsonInt(raw["total"], 0, 1<<53-1); ok && gotTotal != *expectedTotal {
				return nativeRunsPage{}, &AutomationBrokerError{Status: http.StatusConflict, Code: "automation_history_changed"}
			}
		}
	}
	page, meta, err := parsePageMetadata(v, offset, "invalid_native_automation_history")
	if err != nil {
		return nativeRunsPage{}, err
	}
	rawEntries, ok := page["entries"].([]any)
	if !ok || meta.limit != automationPageSize {
		return nativeRunsPage{}, &AutomationBrokerError{Status: http.StatusBadGateway, Code: "invalid_native_automation_history"}
	}
	if meta.total > automationMaxRunEntries {
		return nativeRunsPage{}, &AutomationBrokerError{Status: http.StatusServiceUnavailable, Code: "automation_history_limit"}
	}
	rem := meta.total - offset
	expectedCount := rem
	if expectedCount > automationPageSize {
		expectedCount = automationPageSize
	}
	if int64(len(rawEntries)) != expectedCount {
		return nativeRunsPage{}, &AutomationBrokerError{Status: http.StatusBadGateway, Code: "invalid_native_automation_history"}
	}
	next, err := validateCursor(meta, int64(len(rawEntries)), "invalid_native_automation_history")
	if err != nil {
		return nativeRunsPage{}, err
	}
	entries := make([]map[string]any, 0, len(rawEntries))
	for _, item := range rawEntries {
		entry, ok := toMap(item)
		if !ok {
			return nativeRunsPage{}, &AutomationBrokerError{Status: http.StatusBadGateway, Code: "invalid_native_automation_history"}
		}
		if _, ok := nonBlankExactString(entry["jobId"]); !ok {
			return nativeRunsPage{}, &AutomationBrokerError{Status: http.StatusBadGateway, Code: "invalid_native_automation_history"}
		}
		if _, ok := jsonInt(entry["ts"], 0, 1<<53-1); !ok {
			return nativeRunsPage{}, &AutomationBrokerError{Status: http.StatusBadGateway, Code: "invalid_native_automation_history"}
		}
		entries = append(entries, entry)
	}
	return nativeRunsPage{
		entries:     entries,
		total:       meta.total,
		next:        next,
		fingerprint: revisionHash(entries),
	}, nil
}

func readScopedRuns(ctx context.Context, invoke AutomationInvokeFunc, scope AutomationScope, allowedJobIDs map[string]bool, filters map[string]any) ([]map[string]any, error) {
	aid := automationAgentID(scope)
	base := map[string]any{
		"scope":   "all",
		"agentId": aid,
		"limit":   automationPageSize,
	}
	for k, v := range filters {
		base[k] = v
	}
	base["scope"] = "all"
	base["agentId"] = aid
	base["limit"] = automationPageSize

	type pageSnap struct {
		offset      int64
		fingerprint string
	}
	var snaps []pageSnap
	entries := []map[string]any{}
	var offset int64
	hasNext := true
	var expectedTotal *int64
	for hasNext {
		req := make(map[string]any, len(base)+1)
		for k, v := range base {
			req[k] = v
		}
		req["offset"] = offset
		raw, err := invoke(ctx, "cron.runs", req)
		if err != nil {
			return nil, err
		}
		page, err := readRunsPage(raw, offset, expectedTotal)
		if err != nil {
			return nil, err
		}
		t := page.total
		expectedTotal = &t
		snaps = append(snaps, pageSnap{offset: offset, fingerprint: page.fingerprint})
		for _, entry := range page.entries {
			jobID := entry["jobId"].(string)
			if !allowedJobIDs[jobID] {
				continue
			}
			if sk, has := entry["sessionKey"]; has && sk != nil && sessionAgent(sk) != aid {
				return nil, &AutomationBrokerError{Status: http.StatusBadGateway, Code: "invalid_native_automation_history"}
			}
			entries = append(entries, entry)
		}
		if page.next == nil {
			hasNext = false
		} else {
			offset = *page.next
		}
	}
	if len(snaps) <= 1 {
		return entries, nil
	}
	for _, snap := range snaps {
		req := make(map[string]any, len(base)+1)
		for k, v := range base {
			req[k] = v
		}
		req["offset"] = snap.offset
		raw, err := invoke(ctx, "cron.runs", req)
		if err != nil {
			return nil, err
		}
		page, err := readRunsPage(raw, snap.offset, expectedTotal)
		if err != nil {
			return nil, err
		}
		if page.fingerprint != snap.fingerprint {
			return nil, &AutomationBrokerError{Status: http.StatusConflict, Code: "automation_history_changed"}
		}
	}
	return entries, nil
}
