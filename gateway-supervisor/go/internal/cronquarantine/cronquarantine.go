package cronquarantine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sqlitecli"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

const (
	webhookDestinationReason     = "webhook-destination"
	systemDreamingDeclarationKey = "memory-core:memory-dreaming-promotion"
)

var (
	userAgentIDRe       = regexp.MustCompile(`^octogee-[a-z0-9-]+(?:-proj-[a-z0-9-]+)?-coach$`)
	mattermostSessionRe = regexp.MustCompile(`(?i)^agent:([^:]+):mattermost:(direct|group|channel):([^:]+)(?::thread:[^:]+)?$`)

	requiredCronColumns = []string{
		"store_key", "job_id", "owner_agent_id", "agent_id", "payload_kind", "job_json", "updated_at",
	}

	hostExecSchedules = map[string]bool{
		"stream":  true,
		"on-exit": true,
	}
	hostExecPayloads = map[string]bool{
		"script":  true,
		"command": true,
	}
	safeModels = map[string]bool{
		"anthropic/claude-sonnet-4-6":                  true,
		"anthropic/claude-haiku-4-5":                   true,
		"platform-openrouter/z-ai/glm-5.2":             true,
		"platform-openrouter/minimax/minimax-m3":       true,
		"platform-openrouter/deepseek/deepseek-v4-pro": true,
		"platform-openrouter/openai/gpt-5.6-luna":      true,
		"platform-openai/gpt-5.4-mini":                 true,
		"platform-openai/gpt-6-luna":                   true,
		"platform-openai/gpt-6.1-terra":                true,
		"platform-openai/gpt-6.1-sol":                  true,
	}
	safeSessionTargets = map[string]bool{
		"main":     true,
		"isolated": true,
		"current":  true,
	}
	nativeTargetPrefix = map[string]string{
		"direct":  "user",
		"group":   "channel",
		"channel": "channel",
	}
	safeCoreScheduledTools = []string{
		"decision_evaluate",
		"ls",
		"read",
		"write",
		"edit",
		"web_search",
		"web_fetch",
		"brave_search",
		"tavily_search",
		"tavily_extract",
		"x_search",
		"memory_search",
		"memory_get",
		"personal_instructions",
		"presence",
		"sessions_list",
		"sessions_history",
		"sessions_send",
		"agents_wait",
		"sessions_yield",
		"session_status",
		"suggest_task",
		"dismiss_task",
		"screen",
		"theme",
		"dashboard",
		"portal",
		"github_identity_status",
		"github_publish",
		"get_goal",
		"create_goal",
		"update_goal",
		"progress_card",
		"ask_user",
		"skills_search",
		"skills_read",
		"view_image",
		"image_generate",
		"music_generate",
		"video_generate",
	}
)

func buildSafeScheduledToolsSet() map[string]bool {
	out := make(map[string]bool, len(safeCoreScheduledTools)+64)
	for _, t := range sysconfig.UserWorkflowTools() {
		out[t] = true
	}
	for _, t := range safeCoreScheduledTools {
		out[t] = true
	}
	return out
}

type Result struct {
	Removed        int
	Skipped        string
	QuarantinePath string
}

type cronDBRow struct {
	StoreKey       string  `json:"store_key"`
	JobID          string  `json:"job_id"`
	DeclarationKey *string `json:"declaration_key"`
	OwnerAgentID   *string `json:"owner_agent_id"`
	AgentID        *string `json:"agent_id"`
	PayloadKind    string  `json:"payload_kind"`
	JobJSON        string  `json:"job_json"`
	UpdatedAt      any     `json:"updated_at"`
	UpdatedAtSQL   string  `json:"updated_at_sql"`
}

type quarantinedRow struct {
	cronDBRow
	Reason        string
	ScheduleKind  any
	TriggerScript any
}

type mattermostRoute struct {
	agentID string
	kind    string
	peerID  string
}

func objectValue(v any) map[string]any {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return nil
	}
	return m
}

func recordValue(rec map[string]any, key string) any {
	if rec == nil {
		return nil
	}
	val, ok := rec[key]
	if !ok {
		return nil
	}
	return val
}

func accountIDForAgent(agentID string) string {
	if !userAgentIDRe.MatchString(agentID) {
		return ""
	}
	body := agentID[len("octogee-") : len(agentID)-len("-coach")]
	if strings.Contains(body, "-proj-") {
		return body
	}
	return body + "-coach"
}

func configuredAgentAccounts(config map[string]any) map[string]string {
	accountIDs := map[string]bool{}
	if ch := objectValue(config["channels"]); ch != nil {
		if mm := objectValue(ch["mattermost"]); mm != nil {
			if accts := objectValue(mm["accounts"]); accts != nil {
				for k := range accts {
					accountIDs[k] = true
				}
			}
		}
	}
	bindings := map[string]string{}
	add := func(agentID string) {
		if agentID == "" {
			return
		}
		accountID := accountIDForAgent(agentID)
		if accountID != "" && accountIDs[accountID] {
			bindings[agentID] = accountID
		}
	}
	if agents := objectValue(config["agents"]); agents != nil {
		if list, ok := agents["list"].([]any); ok {
			for _, item := range list {
				if entry := objectValue(item); entry != nil {
					if id, ok := entry["id"].(string); ok {
						add(id)
					}
				}
			}
		}
		if entries := objectValue(agents["entries"]); entries != nil {
			for agentID := range entries {
				add(agentID)
			}
		}
	}
	return bindings
}

func parseMattermostSession(sessionKey any) *mattermostRoute {
	s, ok := sessionKey.(string)
	if !ok {
		return nil
	}
	m := mattermostSessionRe.FindStringSubmatch(s)
	if m == nil {
		return nil
	}
	return &mattermostRoute{
		agentID: strings.ToLower(m[1]),
		kind:    strings.ToLower(m[2]),
		peerID:  m[3],
	}
}

func sessionOwnedBy(sessionKey any, agentID string) bool {
	s, ok := sessionKey.(string)
	return ok && strings.HasPrefix(s, "agent:"+agentID+":")
}

func destinationMatchesSession(val any, route *mattermostRoute) bool {
	if val == nil {
		return true
	}
	s, ok := val.(string)
	if !ok {
		return false
	}
	return s == route.peerID ||
		s == fmt.Sprintf("mattermost:%s:%s", route.kind, route.peerID) ||
		s == fmt.Sprintf("%s:%s", nativeTargetPrefix[route.kind], route.peerID)
}

func safeModelList(val any) bool {
	if val == nil {
		return true
	}
	arr, ok := val.([]any)
	if !ok {
		return false
	}
	for _, item := range arr {
		s, ok := item.(string)
		if !ok || !safeModels[s] {
			return false
		}
	}
	return true
}

func safeToolList(val any, allowedTools map[string]bool) bool {
	if val == nil {
		return true
	}
	arr, ok := val.([]any)
	if !ok {
		return false
	}
	seen := make(map[string]bool, len(arr))
	for _, item := range arr {
		s, ok := item.(string)
		if !ok || seen[s] || !allowedTools[s] {
			return false
		}
		seen[s] = true
	}
	return true
}

func matchesShadowNullable(rec map[string]any, key string, col *string) bool {
	if rec == nil {
		return false
	}
	val, exists := rec[key]
	if !exists {
		return false
	}
	if val == nil {
		return col == nil
	}
	s, ok := val.(string)
	return ok && col != nil && s == *col
}

func jsonNumberIsOne(v any) bool {
	switch n := v.(type) {
	case float64:
		return n == 1
	case int:
		return n == 1
	case int64:
		return n == 1
	default:
		return false
	}
}

func isSupportedSystemDeclaration(row cronDBRow) bool {
	if row.DeclarationKey == nil || *row.DeclarationKey != systemDreamingDeclarationKey ||
		row.AgentID != nil || row.OwnerAgentID != nil {
		return false
	}
	var parsed any
	if err := json.Unmarshal([]byte(row.JobJSON), &parsed); err != nil {
		return false
	}
	job := objectValue(parsed)
	if job == nil {
		return false
	}
	jobIDVal, hasID := job["id"].(string)
	if !hasID || jobIDVal != row.JobID {
		return false
	}
	if decl, _ := job["declarationKey"].(string); decl != systemDreamingDeclarationKey {
		return false
	}
	if recordValue(job, "agentId") != nil {
		return false
	}
	owner := objectValue(job["owner"])
	if recordValue(owner, "agentId") != nil {
		return false
	}
	payload := objectValue(job["payload"])
	payloadKindVal, hasPK := recordValue(payload, "kind").(string)
	if !hasPK || payloadKindVal != row.PayloadKind || hostExecPayloads[row.PayloadKind] {
		return false
	}
	schedule := objectValue(job["schedule"])
	if sk, ok := recordValue(schedule, "kind").(string); ok && hostExecSchedules[sk] {
		return false
	}
	trigger := objectValue(job["trigger"])
	if recordValue(trigger, "script") != nil {
		return false
	}
	if allowUnsafe := recordValue(payload, "allowUnsafeExternalContent"); allowUnsafe != nil {
		if b, ok := allowUnsafe.(bool); !ok || b {
			return false
		}
	}
	delivery := objectValue(job["delivery"])
	failureDelivery := objectValue(recordValue(delivery, "failureDestination"))
	failureAlert := objectValue(job["failureAlert"])
	hasCompletion := false
	if delivery != nil {
		_, hasCompletion = delivery["completionDestination"]
	}
	if recordValue(delivery, "mode") == "webhook" ||
		recordValue(failureDelivery, "mode") == "webhook" ||
		recordValue(failureAlert, "mode") == "webhook" ||
		hasCompletion {
		return false
	}
	return true
}

func evaluateRow(row cronDBRow, bindings map[string]string, allowedTools map[string]bool) (string, any, any) {
	var parsed any
	if err := json.Unmarshal([]byte(row.JobJSON), &parsed); err != nil {
		return "invalid-job-json", nil, nil
	}
	job := objectValue(parsed)
	if job == nil {
		return "invalid-job-json", nil, nil
	}

	owner := objectValue(job["owner"])
	schedule := objectValue(job["schedule"])
	trigger := objectValue(job["trigger"])
	payload := objectValue(job["payload"])
	delivery := objectValue(job["delivery"])
	failureDelivery := objectValue(recordValue(delivery, "failureDestination"))
	failureAlert := objectValue(job["failureAlert"])

	scheduleKind := recordValue(schedule, "kind")
	triggerScript := recordValue(trigger, "script")

	jobIDVal, hasID := job["id"].(string)
	if !hasID || jobIDVal != row.JobID {
		return "job-id-shadow-mismatch", scheduleKind, triggerScript
	}
	if !matchesShadowNullable(owner, "agentId", row.OwnerAgentID) {
		return "owner-agent-shadow-mismatch", scheduleKind, triggerScript
	}
	if !matchesShadowNullable(job, "agentId", row.AgentID) {
		return "agent-shadow-mismatch", scheduleKind, triggerScript
	}
	payloadKindVal, hasPK := recordValue(payload, "kind").(string)
	if !hasPK || payloadKindVal != row.PayloadKind {
		return "payload-kind-shadow-mismatch", scheduleKind, triggerScript
	}

	// Payload safety checks
	if sk, ok := scheduleKind.(string); ok && hostExecSchedules[sk] {
		return "host-exec-schedule", scheduleKind, triggerScript
	}
	if hostExecPayloads[row.PayloadKind] {
		return "host-exec-payload", scheduleKind, triggerScript
	}
	if triggerScript != nil {
		return "trigger-script", scheduleKind, triggerScript
	}
	allowUnsafe := recordValue(payload, "allowUnsafeExternalContent")
	if b, ok := allowUnsafe.(bool); ok && b {
		return "unsafe-external-content", scheduleKind, triggerScript
	}
	if allowUnsafe != nil {
		if _, ok := allowUnsafe.(bool); !ok {
			return "invalid-unsafe-external-content", scheduleKind, triggerScript
		}
	}
	if pm := recordValue(payload, "model"); pm != nil {
		s, ok := pm.(string)
		if !ok || !safeModels[s] {
			return "unsafe-model", scheduleKind, triggerScript
		}
	}
	if !safeModelList(recordValue(payload, "fallbacks")) {
		return "unsafe-fallbacks", scheduleKind, triggerScript
	}
	toolsAllow := recordValue(payload, "toolsAllow")
	if !safeToolList(toolsAllow, allowedTools) {
		return "unsafe-tools", scheduleKind, triggerScript
	}
	st, ok := recordValue(job, "sessionTarget").(string)
	if !ok || !safeSessionTargets[st] {
		return "unsafe-session-target", scheduleKind, triggerScript
	}

	// Authority checks
	if row.AgentID == nil {
		return "unconfigured-agent", scheduleKind, triggerScript
	}
	effectiveAgentID := *row.AgentID
	accountID, ok := bindings[effectiveAgentID]
	if !ok || accountID == "" {
		return "unconfigured-agent", scheduleKind, triggerScript
	}
	if row.OwnerAgentID == nil || *row.OwnerAgentID != effectiveAgentID {
		return "owner-agent-mismatch", scheduleKind, triggerScript
	}
	ownerSessionKey := recordValue(owner, "sessionKey")
	if !sessionOwnedBy(ownerSessionKey, effectiveAgentID) {
		return "owner-session-mismatch", scheduleKind, triggerScript
	}
	sessionKey := recordValue(job, "sessionKey")
	if sessionKey != nil && !sessionOwnedBy(sessionKey, effectiveAgentID) {
		return "session-mismatch", scheduleKind, triggerScript
	}
	route := parseMattermostSession(ownerSessionKey)
	if route == nil || route.agentID != effectiveAgentID {
		return "non-mattermost-owner-session", scheduleKind, triggerScript
	}

	// Job authority checks
	if owner == nil ||
		recordValue(owner, "agentId") != effectiveAgentID ||
		recordValue(owner, "sessionKey") != ownerSessionKey ||
		recordValue(owner, "accountId") != accountID {
		return "job-owner-mismatch", scheduleKind, triggerScript
	}
	if recordValue(job, "agentId") != effectiveAgentID || recordValue(job, "sessionKey") != sessionKey {
		return "job-routing-mismatch", scheduleKind, triggerScript
	}
	if toolsAllow != nil {
		scheduledPolicy := objectValue(job["scheduledToolPolicy"])
		if scheduledPolicy == nil ||
			!jsonNumberIsOne(scheduledPolicy["version"]) ||
			scheduledPolicy["mode"] != "account" ||
			scheduledPolicy["ownerSessionKey"] != ownerSessionKey ||
			scheduledPolicy["ownerAccountId"] != accountID {
			return "scheduled-authority-mismatch", scheduleKind, triggerScript
		}
	}

	// Delivery checks
	accountChecks := [][2]any{
		{recordValue(delivery, "accountId"), "delivery-account-id-mismatch"},
		{recordValue(failureDelivery, "accountId"), "failure-delivery-account-id-mismatch"},
		{recordValue(failureAlert, "accountId"), "failure-alert-account-id-mismatch"},
	}
	for _, chk := range accountChecks {
		if chk[0] != nil && chk[0] != accountID {
			return chk[1].(string), scheduleKind, triggerScript
		}
	}
	channelChecks := [][2]any{
		{recordValue(delivery, "channel"), "delivery-channel-mismatch"},
		{recordValue(failureDelivery, "channel"), "failure-delivery-channel-mismatch"},
		{recordValue(failureAlert, "channel"), "failure-alert-channel-mismatch"},
	}
	for _, chk := range channelChecks {
		if chk[0] != nil && chk[0] != "mattermost" {
			return chk[1].(string), scheduleKind, triggerScript
		}
	}
	if !destinationMatchesSession(recordValue(delivery, "to"), route) {
		return "delivery-destination-mismatch", scheduleKind, triggerScript
	}
	if !destinationMatchesSession(recordValue(failureDelivery, "to"), route) {
		return "failure-delivery-destination-mismatch", scheduleKind, triggerScript
	}
	if !destinationMatchesSession(recordValue(failureAlert, "to"), route) {
		return "failure-alert-destination-mismatch", scheduleKind, triggerScript
	}
	hasCompletion := false
	if delivery != nil {
		_, hasCompletion = delivery["completionDestination"]
	}
	if recordValue(delivery, "mode") == "webhook" ||
		recordValue(failureDelivery, "mode") == "webhook" ||
		recordValue(failureAlert, "mode") == "webhook" ||
		hasCompletion {
		return webhookDestinationReason, scheduleKind, triggerScript
	}

	return "", scheduleKind, triggerScript
}

func readExistingQuarantine(file string) ([]any, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var parsed map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed == nil {
		return nil, fmt.Errorf("invalid user cron quarantine file: %s", file)
	}
	jobs, ok := parsed["jobs"].([]any)
	if !jsonNumberIsOne(parsed["version"]) || !ok {
		return nil, fmt.Errorf("invalid user cron quarantine file: %s", file)
	}
	return jobs, nil
}

func marshalIndentedNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func writeQuarantineFile(file string, rows []quarantinedRow) error {
	existing, err := readExistingQuarantine(file)
	if err != nil {
		return err
	}
	var ordered []any
	indexByKey := map[string]int{}
	for _, rawJob := range existing {
		key := ""
		if obj := objectValue(rawJob); obj != nil {
			sk, _ := obj["storeKey"].(string)
			jid, _ := obj["jobId"].(string)
			key = sk + "\x00" + jid
		}
		if idx, exists := indexByKey[key]; exists && key != "\x00" {
			ordered[idx] = rawJob
		} else {
			indexByKey[key] = len(ordered)
			ordered = append(ordered, rawJob)
		}
	}

	quarantinedAt := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	for _, row := range rows {
		key := row.StoreKey + "\x00" + row.JobID
		entry := map[string]any{
			"storeKey":      row.StoreKey,
			"jobId":         row.JobID,
			"reason":        row.Reason,
			"scheduleKind":  row.ScheduleKind,
			"payloadKind":   row.PayloadKind,
			"triggerScript": row.TriggerScript,
			"jobJson":       row.JobJSON,
			"updatedAt":     row.UpdatedAt,
			"quarantinedAt": quarantinedAt,
		}
		if idx, exists := indexByKey[key]; exists {
			ordered[idx] = entry
		} else {
			indexByKey[key] = len(ordered)
			ordered = append(ordered, entry)
		}
	}

	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return err
	}
	encoded, err := marshalIndentedNoEscape(map[string]any{
		"version": 1,
		"jobs":    ordered,
	})
	if err != nil {
		return err
	}
	return atomicfile.WriteFileStrictAtomically(file, encoded, 0o600)
}

func Quarantine(ctx context.Context, lookup func(string) string, logFn func(string)) (Result, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	openclawDir := lookup("OPENCLAW_DIR")
	if openclawDir == "" {
		openclawDir = "/home/node/.openclaw"
	}
	stateRoot := strings.TrimSpace(lookup("OPENCLAW_STATE_DIR"))
	if stateRoot == "" {
		stateRoot = openclawDir
	}
	databasePath := filepath.Join(stateRoot, "state", "openclaw.sqlite")
	if _, err := os.Stat(databasePath); errors.Is(err, os.ErrNotExist) {
		return Result{Removed: 0, Skipped: "missing-database"}, nil
	} else if err != nil {
		return Result{}, err
	}

	qOpts := sqlitecli.Options{ReadOnly: true, LookupEnv: lookup}
	exists, err := sqlitecli.TableExists(ctx, databasePath, "cron_jobs", qOpts)
	if err != nil {
		return Result{}, err
	}
	if !exists {
		return Result{Removed: 0, Skipped: "missing-table"}, nil
	}

	cols, err := sqlitecli.TableColumns(ctx, databasePath, "cron_jobs", qOpts)
	if err != nil {
		return Result{}, err
	}
	for _, reqCol := range requiredCronColumns {
		if !slices.Contains(cols, reqCol) {
			return Result{}, fmt.Errorf("cron_jobs is missing required safety column %s", reqCol)
		}
	}

	configPath := strings.TrimSpace(lookup("OPENCLAW_CONFIG_PATH"))
	if configPath == "" {
		configPath = filepath.Join(openclawDir, "openclaw.json")
	}
	configBytes, err := os.ReadFile(configPath)
	if err != nil {
		return Result{}, err
	}
	var config map[string]any
	if err := json.Unmarshal(configBytes, &config); err != nil {
		return Result{}, err
	}
	bindings := configuredAgentAccounts(config)
	allowedTools := buildSafeScheduledToolsSet()

	selectCols := append([]string(nil), requiredCronColumns...)
	if slices.Contains(cols, "declaration_key") {
		selectCols = append(selectCols, "declaration_key")
	}
	selectCols = append(selectCols, "quote(updated_at) AS updated_at_sql")

	rows, err := sqlitecli.QueryJSON[cronDBRow](
		ctx,
		databasePath,
		"SELECT "+strings.Join(selectCols, ", ")+" FROM cron_jobs",
		qOpts,
	)
	if err != nil {
		return Result{}, err
	}

	var quarantined []quarantinedRow
	for _, row := range rows {
		if isSupportedSystemDeclaration(row) {
			continue
		}
		reason, schedKind, trigScript := evaluateRow(row, bindings, allowedTools)
		if reason != "" {
			quarantined = append(quarantined, quarantinedRow{
				cronDBRow:     row,
				Reason:        reason,
				ScheduleKind:  schedKind,
				TriggerScript: trigScript,
			})
		}
	}
	if len(quarantined) == 0 {
		return Result{Removed: 0}, nil
	}

	quarantinePath := filepath.Join(openclawDir, "cron", "octogee-customer-cron-quarantine.json")
	if err := writeQuarantineFile(quarantinePath, quarantined); err != nil {
		return Result{}, err
	}

	hasScratch, err := sqlitecli.TableExists(ctx, databasePath, "cron_job_scratch", qOpts)
	if err != nil {
		return Result{}, err
	}

	var tx strings.Builder
	tx.WriteString("BEGIN IMMEDIATE;\n")
	for _, row := range quarantined {
		sk := sqlitecli.TextLiteral(row.StoreKey)
		jid := sqlitecli.TextLiteral(row.JobID)
		jjson := sqlitecli.TextLiteral(row.JobJSON)
		uat := row.UpdatedAtSQL
		if uat == "" {
			uat = "NULL"
		}
		matchCond := "store_key = " + sk + " AND job_id = " + jid + " AND job_json = " + jjson + " AND updated_at IS " + uat
		if hasScratch {
			tx.WriteString("DELETE FROM cron_job_scratch WHERE store_key = ")
			tx.WriteString(sk)
			tx.WriteString(" AND job_id = ")
			tx.WriteString(jid)
			tx.WriteString(" AND EXISTS (SELECT 1 FROM cron_jobs WHERE ")
			tx.WriteString(matchCond)
			tx.WriteString(");\n")
		}
		tx.WriteString("DELETE FROM cron_jobs WHERE ")
		tx.WriteString(matchCond)
		tx.WriteString(";\n")
	}
	tx.WriteString("COMMIT;")

	if err := sqlitecli.Exec(ctx, databasePath, tx.String(), sqlitecli.Options{LookupEnv: lookup}); err != nil {
		return Result{}, err
	}
	if logFn != nil {
		logFn(fmt.Sprintf("quarantined %d unsafe user cron job(s)", len(quarantined)))
	}
	return Result{
		Removed:        len(quarantined),
		QuarantinePath: quarantinePath,
	}, nil
}

func RunWithIO(ctx context.Context, lookup func(string) string, stdout, stderr io.Writer) int {
	_, err := Quarantine(ctx, lookup, func(line string) {
		_, _ = fmt.Fprintln(stdout, line)
	})
	if err != nil {
		_, _ = fmt.Fprintln(stderr, err.Error())
		return 1
	}
	return 0
}

func Run(args []string) int {
	return RunWithIO(context.Background(), os.Getenv, os.Stdout, os.Stderr)
}
