package provisioner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

type scheduleRow = map[string]any
type scheduleTransfer struct {
	ctx   context.Context
	rpc   GatewayRPCClient
	scope []string
	jobs  []scheduleRow
}

func jobText(m scheduleRow, k string) string { v, _ := m[k].(string); return v }
func jobOwner(m scheduleRow) string {
	if v, ok := m["agentId"].(string); ok {
		return v
	}
	return jobText(m, "effectiveAgentId")
}
func (m *MigrationHTTPState) schedulerScope(ctx context.Context, slug string) ([]string, error) {
	cfg, err := m.RPC.ConfigGet(ctx)
	if err != nil {
		return nil, err
	}
	var extra []string
	if m.OpenClawDir != "" {
		entries, err := os.ReadDir(filepath.Join(m.OpenClawDir, "agents"))
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
		for _, e := range entries {
			if e.IsDir() && sysconfig.AgentIDBelongsToSlug(e.Name(), slug) {
				extra = append(extra, e.Name())
			}
		}
	}
	return schedulerHandoffAgentIDs(cfg.Config, slug, extra), nil
}
func (s *scheduleTransfer) request(method string, params scheduleRow) (scheduleRow, error) {
	raw, err := s.rpc.CronRequest(s.ctx, "cron."+method, params)
	if err != nil {
		return nil, err
	}
	return asMap(raw), nil
}
func (s *scheduleTransfer) list() error {
	s.jobs = nil
	for offset := 0; ; {
		page, err := s.request("list", scheduleRow{"includeDisabled": true, "limit": 200, "offset": offset})
		if err != nil {
			return err
		}
		jobs, ok := page["jobs"].([]any)
		if !ok {
			return errors.New("invalid cron.list jobs page")
		}
		for _, raw := range jobs {
			if j := asMap(raw); j != nil {
				s.jobs = append(s.jobs, j)
			}
		}
		if page["hasMore"] != true {
			return nil
		}
		next, ok := jsonNumberFloat(page["nextOffset"])
		if !ok || next != float64(int(next)) || int(next) <= offset {
			return errors.New("invalid cron.list cursor")
		}
		offset = int(next)
	}
}
func scheduleDefinition(job scheduleRow, agent string) scheduleRow {
	out := scheduleRow{"agentId": agent}
	for _, key := range strings.Fields("name declarationKey displayName owner sessionKey description enabled deleteAfterRun schedule pacing activeHours idleOnly trigger sessionTarget wakeMode payload delivery failureAlert scheduledToolPolicy toolsAllowProvenance") {
		if v, ok := job[key]; ok {
			out[key] = v
		}
	}
	return out
}
func carriedScheduleKey(key string) bool {
	return strings.HasPrefix(key, "octogee:transfer:") || strings.HasPrefix(key, "octogee:coach-monitor:") || strings.HasPrefix(key, "octogee:owner-automation:")
}
func transferDeclaration(row scheduleRow) string {
	if key := jobText(asMap(row["job"]), "declarationKey"); carriedScheduleKey(key) {
		return key
	}
	body, _ := json.Marshal([]string{jobText(row, "agentId"), jobText(row, "sourceJobId")})
	return fmt.Sprintf("octogee:transfer:%x", sha256.Sum256(body))
}
func unmovableSchedule(job scheduleRow) string {
	if key, ok := job["declarationKey"].(string); ok && !carriedScheduleKey(key) {
		return "declared job; the platform recreates it on the target"
	}
	if _, ok := job["payloadSource"]; ok {
		return "plugin command job"
	}
	kind := asMap(job["schedule"])["kind"]
	if _, ok := job["streamExecutionHost"]; ok || kind == "stream" || kind == "on-exit" {
		return "host-bound process schedule"
	}
	payload := asMap(job["payload"])["kind"]
	if payload == "command" || payload == "script" {
		return "host exec payload"
	}
	_, policy := job["scheduledToolPolicy"]
	_, provenance := job["toolsAllowProvenance"]
	if payload != "agentTurn" && strings.TrimSpace(jobText(asMap(job["trigger"]), "script")) == "" && (policy || provenance) {
		return "dormant tool policy cannot be restored by this OpenClaw build"
	}
	return ""
}
func (s *scheduleTransfer) patch(id string, patch scheduleRow) error {
	_, err := s.request("update", scheduleRow{"id": id, "patch": patch})
	return err
}
func (s *scheduleTransfer) scratch(id string) (scheduleRow, error) {
	v, err := s.request("scratch.get", scheduleRow{"id": id})
	if err != nil {
		return nil, err
	}
	raw, ok := v["scratch"]
	if ok && raw == nil {
		return nil, nil
	}
	row := asMap(raw)
	if _, ok := row["content"].(string); !ok {
		return nil, schedulerRefusal("invalid scratch response")
	}
	return row, nil
}
func (s *scheduleTransfer) wait(ids map[string]bool) error {
	deadline := time.Now().Add(30 * time.Second)
	for len(ids) > 0 {
		if err := s.list(); err != nil {
			return err
		}
		active := false
		for _, j := range s.jobs {
			if ids[jobText(j, "id")] && (j["runningAtMs"] != nil || asMap(j["state"])["runningAtMs"] != nil) {
				active = true
				break
			}
		}
		if !active || time.Now().After(deadline) {
			break
		}
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return nil
}

var errScheduleHeld = errors.New("schedule snapshot held by another claim")

// Keep the last pause intent for this slug, outside the transferred workspace.
// A lost snapshot reply or rolled-back database write leaves cron jobs disabled.
// Replaying the same claim must preserve their original enabled flags.
type scheduleFence struct {
	Gateway, Migration, Claim string
	Enabled                   map[string]string  // job ID to agent
	Paused                    map[string]float64 // updatedAtMs from the acknowledged pause
	Releasing                 map[string]float64 // retained empty after this claim closes
}

func (f scheduleFence) save(path string) error {
	if data, _ := json.Marshal(f); len(data) > SchedulerMaxJSONBodyBytes {
		return schedulerRefusal("schedule fence exceeds receipt limit")
	}
	return writeReceipt(path, f)
}

func (m *MigrationHTTPState) scheduleFence(env *SignedMigrationEnvelope, claim string, snapshot *scheduleTransfer) (string, scheduleFence, error) {
	path, err := publicationFile(m.OpenClawDir, env.Slug, "schedule-fence.json")
	var f scheduleFence
	if err != nil {
		return "", f, err
	}
	err = readBoundedReceipt(path, &f, SchedulerMaxJSONBodyBytes)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", f, err
	}
	// Older controllers signed the migration and slug but omitted the scheduler
	// claim. Only that migration can adopt its still-unclaimed receipt.
	if f.Claim == "" && strings.TrimSpace(claim) != "" && f.Gateway == m.GatewayID && f.Migration == env.MigrationID {
		f.Claim = claim
	}
	if f.Gateway != m.GatewayID || f.Migration != env.MigrationID || f.Claim != claim {
		if err == nil && snapshot == nil {
			return "", f, nil // a stale release cannot close another claim
		}
		// A committed move removes the paused jobs and rollback restores them.
		// Until then, only the original snapshot may refresh this receipt.
		if snapshot != nil {
			for _, j := range snapshot.jobs {
				if agent, held := f.Enabled[jobText(j, "id")]; held && agent == jobOwner(j) && j["enabled"] == false {
					return "", f, errScheduleHeld
				}
			}
		}
		f = scheduleFence{Gateway: m.GatewayID, Migration: env.MigrationID, Claim: claim, Enabled: map[string]string{}}
	} else if f.Enabled == nil {
		return "", f, errors.New("invalid schedule fence")
	}
	return path, f, nil
}

func (m *MigrationHTTPState) releaseScheduleFence(ctx context.Context, env *SignedMigrationEnvelope, claim string) error {
	path, f, err := m.scheduleFence(env, claim, nil)
	if err != nil || path == "" {
		return err
	}
	if len(f.Enabled) == 0 {
		return f.close(path)
	}
	scope, err := m.schedulerScope(ctx, env.Slug)
	if err != nil {
		return err
	}
	s := scheduleTransfer{ctx: ctx, rpc: m.RPC, scope: scope}
	if err := s.list(); err != nil {
		return err
	}
	// A new disable can have the same configRevision as our original pause.
	// Save the job timestamps before enabling anything, even if the reply is lost.
	if f.Releasing == nil {
		f.Releasing = map[string]float64{}
		for _, j := range s.jobs {
			id := jobText(j, "id")
			if agent, held := f.Enabled[id]; held && jobOwner(j) == agent && j["enabled"] == false {
				stamp := f.Paused[id]
				if stamp == 0 { // Legacy receipt or interrupted pause.
					stamp, _ = jsonNumberFloat(j["updatedAtMs"])
				}
				f.Releasing[id] = stamp
			}
		}
		f.Paused = nil
		if err := f.save(path); err != nil {
			return err
		}
	}
	for _, j := range s.jobs {
		id, agent := jobText(j, "id"), jobOwner(j)
		stamp, pending := f.Releasing[id]
		current, _ := jsonNumberFloat(j["updatedAtMs"])
		if !pending || stamp != current || j["enabled"] != false || f.Enabled[id] != agent || !slices.Contains(scope, agent) || unmovableSchedule(j) != "" {
			continue
		}
		if err := s.patch(id, scheduleRow{"enabled": true}); err != nil {
			return err
		}
		// Older gateways omit timestamps. Checkpoint each acknowledged enable.
		if stamp == 0 {
			delete(f.Releasing, id)
			if err := f.save(path); err != nil {
				return err
			}
		}
	}
	return f.close(path)
}

// Release is terminal even if it wins the race with the first snapshot.
func (f scheduleFence) close(path string) error {
	f.Enabled = map[string]string{}
	f.Paused = nil
	f.Releasing = map[string]float64{}
	return f.save(path)
}

func (s *scheduleTransfer) snapshot(out scheduleRow, path string, f scheduleFence) error {
	pending, records, skipped := []scheduleRow{}, []scheduleRow{}, []scheduleRow{}
	ids := map[string]bool{}
	if f.Paused == nil {
		f.Paused = map[string]float64{}
	}
	for _, j := range s.jobs {
		agent, id := jobOwner(j), jobText(j, "id")
		if !slices.Contains(s.scope, agent) {
			continue
		}
		if id == "" || ids[id] {
			return errors.New("invalid scheduler job identity")
		}
		if reason := unmovableSchedule(j); reason != "" {
			skipped = append(skipped, scheduleRow{"name": j["name"], "jobId": id, "reason": reason})
			continue
		}
		if stamp, _ := jsonNumberFloat(j["updatedAtMs"]); f.Paused[id] != 0 && f.Paused[id] != stamp {
			delete(f.Paused, id)
			delete(f.Enabled, id)
		}
		if j["enabled"] != false {
			f.Enabled[id] = agent
		}
		pending = append(pending, scheduleRow{"sourceJobId": id, "agentId": agent, "job": scheduleDefinition(j, agent)})
		ids[id] = true
	}
	if err := f.save(path); err != nil {
		return err
	}
	for _, row := range pending {
		id, job := jobText(row, "sourceJobId"), asMap(row["job"])
		if job["enabled"] != false {
			paused, err := s.request("update", scheduleRow{"id": id, "patch": scheduleRow{"enabled": false}})
			if err != nil {
				skipped = append(skipped, scheduleRow{"name": job["name"], "jobId": id, "reason": err.Error()})
				delete(ids, id)
			} else if stamp, ok := jsonNumberFloat(paused["updatedAtMs"]); ok {
				f.Paused[id] = stamp
			}
		} else if f.Enabled[id] == jobText(row, "agentId") {
			job["enabled"] = true
		}
	}
	if len(f.Paused) > 0 {
		if err := f.save(path); err != nil {
			return err
		}
	}
	if err := s.wait(ids); err != nil {
		return err
	}
	for _, row := range pending {
		id := jobText(row, "sourceJobId")
		if !ids[id] {
			continue
		}
		scratch, err := s.scratch(id)
		if err != nil {
			job := asMap(row["job"])
			if job["enabled"] != false {
				if e := s.patch(id, scheduleRow{"enabled": true}); e != nil {
					return e
				}
			}
			skipped = append(skipped, scheduleRow{"jobId": id, "name": job["name"], "reason": err.Error()})
			continue
		}
		row["scratch"] = scratch["content"]
		records = append(records, row)
	}
	out["records"], out["skipped"] = records, skipped
	return nil
}
func (s *scheduleTransfer) remove(ids []any, out scheduleRow) {
	owners := map[string]string{}
	for _, job := range s.jobs {
		owners[jobText(job, "id")] = jobOwner(job)
	}
	failed := []scheduleRow{}
	for _, raw := range ids {
		id := raw.(string)
		agent, ok := owners[id]
		if !ok {
			continue
		}
		var err error
		if !slices.Contains(s.scope, agent) {
			err = errors.New("not this user's job")
		} else {
			_, err = s.request("remove", scheduleRow{"id": id})
		}
		if err != nil {
			failed = append(failed, scheduleRow{"jobId": id, "error": err.Error()})
		} else {
			delete(owners, id)
		}
	}
	out["removed"], out["failed"] = len(ids)-len(failed), failed
}
func (s *scheduleTransfer) present(row scheduleRow) scheduleRow {
	var found scheduleRow
	key, agent := transferDeclaration(row), jobText(row, "agentId")
	for _, j := range s.jobs {
		if jobOwner(j) == agent {
			if j["declarationKey"] == key {
				return j
			}
			if j["id"] == row["sourceJobId"] {
				found = j
			}
		}
	}
	return found
}
func (s *scheduleTransfer) check(records []any, out scheduleRow) {
	type identity struct{ agent, name string }
	named := map[identity]string{}
	for _, j := range s.jobs {
		if a := jobOwner(j); slices.Contains(s.scope, a) {
			named[identity{a, jobText(j, "name")}] = jobText(j, "id")
		}
	}
	pairs := map[identity]map[string]bool{}
	var pending []scheduleRow
	for _, raw := range records {
		row := asMap(raw)
		name, ok := asMap(row["job"])["name"].(string)
		if s.present(row) != nil || !ok {
			continue
		}
		id := identity{jobText(row, "agentId"), name}
		if pairs[id] == nil {
			pairs[id] = map[string]bool{}
		}
		pairs[id][transferDeclaration(row)] = true
		pending = append(pending, row)
	}
	conflicts := []scheduleRow{}
	for _, row := range pending {
		id := identity{jobText(row, "agentId"), jobText(asMap(row["job"]), "name")}
		if named[id] != "" || len(pairs[id]) > 1 {
			clash := scheduleRow{"name": id.name, "agentId": id.agent, "sourceJobId": row["sourceJobId"], "jobId": nil}
			if named[id] != "" {
				clash["jobId"] = named[id]
			}
			conflicts = append(conflicts, clash)
		}
	}
	out["conflicts"] = conflicts
}
func (s *scheduleTransfer) restoreOne(row scheduleRow, reconcile bool) (bool, error) {
	id, agent := jobText(row, "sourceJobId"), jobText(row, "agentId")
	job := asMap(row["job"])
	if !slices.Contains(s.scope, agent) {
		return false, schedulerRefusal("agent is not on this gateway")
	}
	key := transferDeclaration(row)
	exists := s.present(row)
	if reconcile && (key != "octogee:coach-monitor:"+agent && !strings.HasPrefix(key, "octogee:owner-automation:"+agent+":") || exists != nil && exists["declarationKey"] != key) {
		return false, schedulerRefusal("recovered declaration is not owned by this agent")
	}
	scratch, has := row["scratch"].(string)
	enabled := job["enabled"] != false
	if exists != nil && !reconcile {
		if exists["id"] == id {
			if enabled && exists["enabled"] == false {
				return false, s.patch(id, scheduleRow{"enabled": true})
			}
		} else if has && exists["enabled"] == false {
			current, err := s.scratch(jobText(exists, "id"))
			if err != nil {
				return false, err
			}
			if current == nil || enabled {
				return false, schedulerRefusal("existing job is disabled with an incomplete scratch restore")
			}
		}
		return false, nil
	}
	valid := maps.Clone(job)
	valid["declarationKey"] = key
	if reason := unmovableSchedule(valid); reason != "" {
		return false, schedulerRefusal(reason)
	}
	req := scheduleDefinition(job, agent)
	req["enabled"], req["declarationKey"] = enabled && !has, key
	var result scheduleRow
	for i := 1; ; i++ {
		var err error
		result, err = s.request("add", req)
		if err == nil {
			break
		}
		if !reconcile || i >= 5 || !strings.Contains(err.Error(), "is disabled for channel") && !strings.Contains(err.Error(), "delivery.channel is not configured:") {
			return false, err
		}
		select {
		case <-s.ctx.Done():
			return false, s.ctx.Err()
		case <-time.After(250 * time.Millisecond):
		}
	}
	restored := asMap(result["job"])
	if restored == nil {
		restored = result
	}
	target := jobText(restored, "id")
	if target == "" {
		return false, errors.New("missing restored job identity")
	}
	patch := scheduleRow{}
	if has {
		var revision float64
		if reconcile {
			current, err := s.scratch(target)
			if err != nil {
				return false, err
			}
			if current != nil {
				rev, ok := jsonNumberFloat(current["revision"])
				if !ok || rev < 1 || rev > 9007199254740991 || rev != float64(int64(rev)) {
					return false, schedulerRefusal("invalid scratch revision")
				}
				revision = rev
				if current["content"] == scratch {
					revision = -1
				}
			}
		}
		if revision >= 0 {
			written, err := s.request("scratch.set", scheduleRow{"id": target, "content": scratch, "expectedRevision": revision})
			if err != nil {
				return false, err
			}
			if written["ok"] != true {
				return false, schedulerRefusal("failed to restore scratch")
			}
		}
		if enabled {
			patch["enabled"] = true
		}
	}
	if reconcile && !reflect.DeepEqual(restored["failureAlert"], job["failureAlert"]) {
		patch["failureAlert"] = job["failureAlert"]
	}
	if len(patch) > 0 {
		if err := s.patch(target, patch); err != nil {
			return false, err
		}
	}
	active := maps.Clone(req)
	active["id"], active["enabled"] = target, enabled
	s.jobs = append(s.jobs, active)
	return exists == nil && result["created"] != false, nil
}
func (s *scheduleTransfer) restore(records []any, reconcile bool, out scheduleRow) {
	failed := []scheduleRow{}
	count := 0
	for _, raw := range records {
		row := asMap(raw)
		created, err := s.restoreOne(row, reconcile)
		if err != nil {
			name := jobText(asMap(row["job"]), "name")
			if name == "" {
				name = jobText(row, "sourceJobId")
			}
			failed = append(failed, scheduleRow{"name": name, "agentId": row["agentId"], "sourceJobId": row["sourceJobId"], "error": err.Error(), "retryable": schedulerRetry(err)})
		} else if created {
			count++
		}
	}
	out["created"], out["existing"], out["failed"] = count, len(records)-count-len(failed), failed
}

type schedulerRefusal string

func (r schedulerRefusal) Error() string { return string(r) }

func schedulerRetry(err error) bool {
	var refusal schedulerRefusal
	if errors.As(err, &refusal) {
		return false
	}
	var wire *OpenclawWireError
	if errors.As(err, &wire) && wire.Code == "rpc-error" {
		return strings.Contains(wire.Message, "contains unsettled runs") || strings.Contains(wire.Message, "is temporarily unavailable")
	}
	return true
}
func validTransferBody(body scheduleRow) bool {
	switch body["op"] {
	case "snapshot":
		return true
	case "remove":
		ids, ok := body["jobIds"].([]any)
		if !ok {
			return false
		}
		for _, raw := range ids {
			if id, _ := raw.(string); id == "" {
				return false
			}
		}
		return true
	case "restore", "check":
		if flag, has := body["reconcileDeclarations"]; has && (body["op"] != "restore" || flag != true) {
			return false
		}
		rows, ok := body["records"].([]any)
		if !ok {
			return false
		}
		for _, raw := range rows {
			row := asMap(raw)
			if jobText(row, "sourceJobId") == "" || jobText(row, "agentId") == "" || asMap(row["job"]) == nil {
				return false
			}
		}
		return true
	}
	return false
}
func (m *MigrationHTTPState) HandleSchedulesTransfer(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, SchedulerMaxJSONBodyBytes)
	if !ok {
		return
	}
	if !validTransferBody(env.Parsed) {
		writeJSON(w, 400, scheduleRow{"error": "invalid schedule transfer request"})
		return
	}
	if m.RPC == nil {
		writeJSON(w, 503, scheduleRow{"error": "schedule transfer unavailable"})
		return
	}
	// Resume uses this same per-user lock. A disconnected controller may
	// release its database claim before this handler actually returns.
	if !m.tryLockSlug(env.Slug) {
		busyImport(w)
		return
	}
	defer m.unlockSlug(env.Slug)
	scope, err := m.schedulerScope(r.Context(), env.Slug)
	s := scheduleTransfer{ctx: r.Context(), rpc: m.RPC, scope: scope}
	if err == nil {
		err = s.list()
	}
	out := scheduleRow{"migrationId": env.MigrationID, "slug": env.Slug, "op": env.Parsed["op"]}
	if err == nil {
		records, _ := env.Parsed["records"].([]any)
		switch env.Parsed["op"] {
		case "snapshot":
			var path string
			var f scheduleFence
			path, f, err = m.scheduleFence(env, jobText(env.Parsed, "schedulerMigrationId"), &s)
			if errors.Is(err, errScheduleHeld) || err == nil && f.Releasing != nil {
				writeJSON(w, http.StatusConflict, scheduleRow{"error": errScheduleHeld.Error(), "retryable": true})
				return
			}
			if err == nil {
				err = s.snapshot(out, path, f)
			}
		case "remove":
			s.remove(env.Parsed["jobIds"].([]any), out)
		case "check":
			s.check(records, out)
		case "restore":
			s.restore(records, env.Parsed["reconcileDeclarations"] == true, out)
		}
	}
	if err != nil {
		writeJSON(w, 500, scheduleRow{"error": "schedule transfer failed", "message": err.Error(), "retryable": schedulerRetry(err)})
		return
	}
	writeJSON(w, 200, out)
}
func validSchedulerBody(slug string, b scheduleRow) bool {
	phase := jobText(b, "phase")
	switch phase {
	case "stage-requester":
		for _, k := range []string{"agentIds", "snapshot", "retainNonportable", "resolveAgentScope", "targetRequesterProfileId"} {
			if _, exists := b[k]; exists {
				return false
			}
		}
		return true
	case "hold", "export", "stage", "activate", "resume", "retire", "abort":
	default:
		return false
	}
	raw, hasIDs := b["agentIds"]
	if hasIDs {
		ids, ok := raw.([]any)
		if !ok || len(ids) == 0 {
			return false
		}
		for _, v := range ids {
			id, _ := v.(string)
			if !sysconfig.AgentIDBelongsToSlug(id, slug) && id != sysconfig.SafeDefaultAgentID {
				return false
			}
		}
	}
	if phase == "stage" && (!hasIDs || asMap(b["snapshot"]) == nil) {
		return false
	}
	if v, set := b["retainNonportable"]; set {
		if _, ok := v.(bool); !ok || phase != "stage" && phase != "export" && phase != "hold" {
			return false
		}
	}
	if v, set := b["resolveAgentScope"]; set && (v != true || phase != "export" || hasIDs) {
		return false
	}
	if v, set := b["targetRequesterProfileId"]; set {
		requester, _ := v.(string)
		if phase != "export" || b["retainNonportable"] != true || v != nil && (strings.TrimSpace(requester) == "" || len(requester) > 512) {
			return false
		}
	}
	return true
}
func (m *MigrationHTTPState) runScheduler(ctx context.Context, slug, migration string, b scheduleRow) (scheduleRow, error) {
	phase := jobText(b, "phase")
	params := scheduleRow{"operationId": migration, "phase": phase}
	for _, k := range []string{"agentIds", "snapshot", "retainNonportable", "targetRequesterProfileId"} {
		if v, exists := b[k]; exists {
			params[k] = v
		}
	}
	if phase == "hold" || b["resolveAgentScope"] == true {
		ids, err := m.schedulerScope(ctx, slug)
		if err != nil {
			return nil, err
		}
		params["agentIds"] = ids
	}
	res, err := m.RPC.SchedulerMigration(ctx, params)
	if err != nil {
		return nil, err
	}
	if res["operationId"] != migration || res["phase"] != phase {
		return nil, errors.New("scheduler response identity changed")
	}
	return res, nil
}
func (m *MigrationHTTPState) HandleScheduler(w http.ResponseWriter, r *http.Request, pathGW string) {
	env, ok := m.verifyMigration(w, r, pathGW, nil, SchedulerMaxJSONBodyBytes)
	if !ok {
		return
	}
	if !validSchedulerBody(env.Slug, env.Parsed) {
		writeJSON(w, 400, scheduleRow{"error": "invalid scheduler migration request"})
		return
	}
	if m.RPC == nil {
		writeJSON(w, 503, scheduleRow{"error": "scheduler migration unavailable"})
		return
	}
	res, err := m.runScheduler(r.Context(), env.Slug, env.MigrationID, env.Parsed)
	if err != nil {
		writeJSON(w, 500, scheduleRow{"error": "scheduler migration failed", "message": err.Error(), "retryable": schedulerRetry(err)})
		return
	}
	status := http.StatusConflict
	if res["drained"] == true {
		status = 200
	}
	writeJSON(w, status, res)
}
func (m *MigrationHTTPState) holdQuiescingScheduler(ctx context.Context, env *SignedMigrationEnvelope) error {
	if m.RPC == nil {
		return errors.New("scheduler unavailable")
	}
	id := jobText(env.Parsed, "schedulerMigrationId")
	if id == "" {
		id = env.MigrationID
	}
	body := scheduleRow{"phase": "hold"}
	if env.Parsed["retainNonportable"] == true {
		body["retainNonportable"] = true
	}
	result, err := m.runScheduler(ctx, env.Slug, id, body)
	if err != nil {
		return err
	}
	if result["drained"] != true {
		return errors.New("scheduler contains unsettled runs")
	}
	return nil
}
