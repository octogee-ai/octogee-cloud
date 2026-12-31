package fleetbroker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	checkpointRepo = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)
	commitSHA      = regexp.MustCompile(`^[0-9a-f]{40}$`)
	numericID      = regexp.MustCompile(`^[0-9]+$`)
	podSuffix      = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,198}[a-z0-9])?$`)
)

func gatewayPod(b middleware.BoundTenant) bool {
	if rest, ok := strings.CutPrefix(b.PodName, "octogee-gateway-"+b.GatewayID+"-"); ok && podSuffix.MatchString(rest) {
		return true
	}
	if slot, ok := strings.CutPrefix(b.PodName, "octogee-warm-"); ok && b.PodUID != "" && podSuffix.MatchString(slot) {
		return true
	}
	return false
}

func integer(v any) (int64, bool) {
	var f float64
	switch n := v.(type) {
	case json.Number:
		var err error
		f, err = n.Float64()
		if err != nil {
			return 0, false
		}
	case int:
		f = float64(n)
	case int64:
		f = float64(n)
	case float64:
		f = n
	default:
		return 0, false
	}
	return int64(f), math.Abs(f) < 1<<53 && f == math.Trunc(f)
}

func sameInt(v any, n int64) bool {
	x, ok := integer(v)
	return ok && x == n
}

func validWorkspaceCommits(m map[string]any) bool {
	if _, ok := m["workspace"]; !ok {
		return false
	}
	for k, v := range m {
		hash, ok := v.(string)
		if !ok || !checkpointRepo.MatchString(k) || !commitSHA.MatchString(hash) {
			return false
		}
	}
	return true
}

func validIDs(ids []any) bool {
	for _, v := range ids {
		if id, ok := v.(string); !ok || id == "" {
			return false
		}
	}
	return true
}

func parseSchedule(m map[string]any) map[string]any {
	op, opOK := m["operationId"].(string)
	agents, _ := m["agentIds"].([]any)
	jobs, jobsOK := m["jobs"].([]any)
	scratch, scratchOK := m["scratch"].([]any)
	if !sameInt(m["version"], 1) || !opOK || len(agents) == 0 || !validIDs(agents) || !jobsOK || !scratchOK {
		return nil
	}
	ids := map[string]bool{}
	for _, raw := range jobs {
		job, _ := raw.(map[string]any)
		id, idOK := job["id"].(string)
		_, agentOK := job["agentId"].(string)
		if !idOK || !agentOK || ids[id] {
			return nil
		}
		ids[id] = true
	}
	for _, raw := range scratch {
		item, _ := raw.(map[string]any)
		id, ok := item["jobId"].(string)
		if !ok || !ids[id] {
			return nil
		}
		for _, key := range []string{"revision", "updatedAtMs"} {
			if _, ok := integer(item[key]); !ok {
				return nil
			}
		}
		for _, key := range []string{"content", "sourceSha256"} {
			v, exists := item[key]
			if !exists {
				return nil
			}
			if _, ok := v.(string); v != nil && !ok {
				return nil
			}
		}
	}
	out := map[string]any{"version": 1, "operationId": op, "agentIds": agents, "jobs": jobs, "scratch": scratch}
	if v, exists := m["retainedJobIds"]; exists {
		retained, ok := v.([]any)
		if !ok || !validIDs(retained) {
			return nil
		}
		out["retainedJobIds"] = retained
	}
	return out
}

func schedulesOwnedBy(s map[string]any, slug string) bool {
	if !isValidSlug(slug) {
		return false
	}
	known := map[string]bool{}
	for _, v := range s["agentIds"].([]any) {
		id := v.(string)
		body, ok := strings.CutSuffix(id, "-coach")
		if !ok {
			return false
		}
		if body != "octogee-"+slug {
			pr, ok := strings.CutPrefix(body, "octogee-"+slug+"-proj-")
			if !ok || !validProjectRe.MatchString(pr) {
				return false
			}
		}
		known[id] = true
	}
	for _, v := range s["jobs"].([]any) {
		if !known[v.(map[string]any)["agentId"].(string)] {
			return false
		}
	}
	return true
}

func transferDeclaration(agentID, jobID string) string {
	body, _ := json.Marshal([]string{agentID, jobID})
	sum := sha256.Sum256(body)
	return "octogee:transfer:" + hex.EncodeToString(sum[:])
}

func carriedDeclaration(key string) bool {
	for _, prefix := range []string{"octogee:transfer:", "octogee:coach-monitor:", "octogee:owner-automation:"} {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

func keepsEveryJob(stored, next map[string]any) bool {
	nextJobs, _ := next["jobs"].([]any)
	storedJobs, _ := stored["jobs"].([]any)
	for _, raw := range storedJobs {
		job, _ := raw.(map[string]any)
		agent, agentOK := job["agentId"].(string)
		id, idOK := job["id"].(string)
		if !agentOK || !idOK {
			return true
		}
		key, _ := job["declarationKey"].(string)
		transferred := transferDeclaration(agent, id)
		kept := false
		for _, candidateRaw := range nextJobs {
			candidate, _ := candidateRaw.(map[string]any)
			candidateKey, _ := candidate["declarationKey"].(string)
			if candidate["agentId"] == agent && (candidate["id"] == id || candidateKey == transferred || carriedDeclaration(key) && candidateKey == key) {
				kept = true
				break
			}
		}
		if !kept {
			return false
		}
	}
	return true
}

func unchangedSchedule(last map[string]any, gw string, epoch int64, podUID string, next map[string]any) bool {
	if last == nil || last["gatewayId"] != gw || !sameInt(last["assignmentEpoch"], epoch) || last["podUid"] != podUID {
		return false
	}
	stored, err := json.Marshal(last["snapshot"])
	if err != nil {
		return false
	}
	reported, err := json.Marshal(next)
	return err == nil && string(stored) == string(reported)
}

// TypeScript checkpoints have no writer ID. A partial inventory could be a
// deletion on the original pod or missing state on a replacement. Keep the
// snapshot until a verified writer reports every recorded job.
const unknownScheduleWriter = "schedule_checkpoint_writer_unknown"

func dropsRecordedJobs(last map[string]any, gw string, epoch int64, podUID string, next map[string]any) bool {
	if last == nil || last["gatewayId"] != gw || !sameInt(last["assignmentEpoch"], epoch) || last["podUid"] == podUID {
		return false
	}
	snapshot, _ := last["snapshot"].(map[string]any)
	recorded := parseSchedule(snapshot)
	return recorded != nil && !keepsEveryJob(recorded, next)
}

func sameWriter(writer map[string]any, b middleware.BoundTenant) bool {
	return writer["podUid"] == b.PodUID && writer["podName"] == b.PodName
}

func writerRefusal(root *platformstate.GatewayRoot, runtime *platformstate.FleetRegistryRecord, b middleware.BoundTenant, now int64) string {
	if root.DesiredStatus != "running" && !(root.GatewayClass == "shared" && root.DesiredStatus == "draining") || root.RetirementClaim != nil || root.RuntimeRestartFence != nil {
		return "gateway_not_serving"
	}
	if root.Allocation != nil && root.Allocation.EphemeralHomeGiB != nil {
		if root.EphemeralWriter["exclusion"] == nil && sameWriter(root.EphemeralWriter, b) {
			return ""
		}
		return "ephemeral_writer_mismatch"
	}
	if runtime == nil {
		return "kubernetes_writer_unobserved"
	}
	if runtime.Runtime != nil && *runtime.Runtime == "gce-vm" {
		if runtime.VM["status"] == "RUNNING" && runtime.VM["instanceId"] == b.PodUID && numericID.MatchString(b.PodUID) && b.PodName == "octogee-gateway-"+root.GatewayID+"-vm-"+b.PodUID {
			return ""
		}
		return "vm_writer_mismatch"
	}
	k := runtime.Kubernetes
	if k["status"] != "ready" || !sameInt(k["totalPods"], 1) || !sameInt(k["readyPods"], 1) {
		return "kubernetes_writer_unobserved"
	}
	at, ok := integer(k["observedAt"])
	if !ok || at > now || now-at > 180000 {
		return "kubernetes_observation_stale"
	}
	pods, _ := k["pods"].([]any)
	if len(pods) == 1 {
		p, _ := pods[0].(map[string]any)
		if p["uid"] == b.PodUID && p["name"] == b.PodName {
			return ""
		}
	}
	return "kubernetes_writer_mismatch"
}

func checkpointFenced(ctx context.Context, tx FleetBrokerStore, u *platformstate.PlatformUserRecord, schedule bool) (bool, error) {
	f := u.Fences
	if f.RestoreFence != nil || f.ComputerRecovery != nil || f.RuntimeResetPending() || schedule && f.Migration != nil {
		return true, nil
	}
	r := f.PendingNativeSchedulerRetirement
	if r == nil {
		return false, nil
	}
	id := stringField(r, "returnOperationId")
	at, ok := integer(r["cutoverCommittedAt"])
	completed, done := integer(r["completedAt"])
	if id == "" || !ok || at <= 0 || !done || completed < at || r["uid"] != u.UID || r["slug"] != *u.Slug {
		return true, nil
	}
	op, err := tx.GetOperation(ctx, id)
	if err != nil || op == nil {
		return false, err
	}
	return op.Kind != "migrate-user" || op.Status != "succeeded" || op.CutoverCommittedAt == nil || *op.CutoverCommittedAt != at || op.Input["uid"] != u.UID || stringField(op.Input, "fromGatewayId") != stringField(r, "sourceGatewayId") || stringField(op.Input, "toGatewayId") != stringField(r, "sharedGatewayId"), nil
}

type checkpointReport struct {
	bound                  middleware.BoundTenant
	uid, field, key        string
	epoch, observedAt, now int64
	data                   map[string]any
}

func (cp checkpointReport) record(ctx context.Context, tx FleetBrokerStore) (string, error) {
	gw := cp.bound.GatewayID
	root, err := tx.GetGatewayRoot(ctx, gw)
	if err != nil || root == nil {
		return "gateway_missing", err
	}
	u, err := tx.GetUser(ctx, cp.uid)
	if err != nil || u == nil {
		return "user_missing", err
	}
	assignment, err := tx.GetAssignment(ctx, gw, cp.uid)
	if err != nil || assignment == nil {
		return "assignment_missing", err
	}
	rt, err := tx.GetFleetRegistry(ctx, gw)
	if err != nil {
		return "", err
	}
	if reason := writerRefusal(root, rt, cp.bound, cp.now); reason != "" {
		return reason, nil
	}
	if u.Slug == nil || *u.Slug == "" || u.Gateway == nil || u.Gateway.GatewayID != gw || assignment.Slug != *u.Slug || int64(assignment.Epoch) != cp.epoch {
		return "assignment_not_owned", nil
	}
	schedule := cp.field == "scheduleCheckpoint"
	if assignment.State != "serving" && (schedule || assignment.State != "quiescing") {
		return "assignment_not_serving", nil
	}
	if fenced, err := checkpointFenced(ctx, tx, u, schedule); err != nil || fenced {
		return "user_fenced", err
	}
	last := u.WorkspaceCheckpoint
	if schedule {
		if !schedulesOwnedBy(cp.data, *u.Slug) {
			return "foreign_schedules", nil
		}
		last = u.ScheduleCheckpoint
	}
	if t, ok := integer(last["observedAt"]); ok && last["gatewayId"] == gw && sameInt(last["assignmentEpoch"], cp.epoch) && t >= cp.observedAt {
		return "", nil
	}
	checkpoint := map[string]any{"gatewayId": gw, "assignmentEpoch": cp.epoch, "observedAt": cp.observedAt, cp.key: cp.data}
	if schedule && unchangedSchedule(last, gw, cp.epoch, cp.bound.PodUID, cp.data) {
		return "", nil
	}
	if schedule {
		if dropsRecordedJobs(last, gw, cp.epoch, cp.bound.PodUID, cp.data) {
			if stringField(last, "podUid") == "" {
				return unknownScheduleWriter, nil
			}
			return "schedule_checkpoint_missing_jobs", nil
		}
		checkpoint["podUid"] = cp.bound.PodUID
	}
	patch := map[string]any{cp.field: checkpoint}
	return "", tx.PatchUser(ctx, cp.uid, patch, &platformstate.UserFence{Revision: u.Revision, HasGatewayID: true, GatewayID: &gw})
}

func handleUserCheckpoint(w http.ResponseWriter, r *http.Request, deps FleetDeps, field string) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, 400, "invalid_request")
		return
	}
	b, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	if b.PodUID == "" || b.PodName == "" {
		server.WriteError(w, 403, "forbidden")
		return
	}
	now := time.Now
	if deps.Now != nil {
		now = deps.Now
	}
	uid, uidOK := body["uid"].(string)
	epoch, epochOK := integer(body["assignmentEpoch"])
	at, atOK := integer(body["observedAt"])
	_, atNumber := body["observedAt"].(json.Number)
	kind := strings.TrimSuffix(field, "Checkpoint")
	key := "commits"
	if kind == "schedule" {
		key = "snapshot"
	}
	data, _ := body[key].(map[string]any)
	if kind == "schedule" {
		data = parseSchedule(data)
	} else if !validWorkspaceCommits(data) {
		data = nil
	}
	if !uidOK || !epochOK || !atNumber || data == nil {
		server.WriteError(w, 400, "invalid_"+kind+"_checkpoint")
		return
	}
	cp := checkpointReport{bound: b, uid: uid, field: field, key: key, epoch: epoch, observedAt: at, now: now().UnixMilli(), data: data}
	reason := "report_stale"
	if atOK && at <= cp.now+5000 && at >= cp.now-60000 {
		err = deps.Store.Transaction(r.Context(), "gateway-"+kind+"-checkpoint.record", func(tx FleetBrokerStore) error {
			var e error
			reason, e = cp.record(r.Context(), tx)
			return e
		})
		if err != nil {
			server.WriteError(w, 502, "checkpoint_store_unavailable")
			return
		}
	}
	if reason != "" {
		server.WriteJSON(w, 409, map[string]any{"error": kind + "_checkpoint_writer_conflict", "reason": reason})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func claimWriter(ctx context.Context, tx FleetBrokerStore, b middleware.BoundTenant) (bool, error) {
	root, err := tx.GetGatewayRoot(ctx, b.GatewayID)
	if err != nil || root == nil {
		return false, err
	}
	alloc := root.Allocation
	if !gatewayPod(b) || root.GatewayClass != "isolated" || root.DesiredStatus != "running" || root.OwnerUID == nil || *root.OwnerUID != b.OwnerUID || alloc == nil || alloc.ClaimedByUID != b.OwnerUID || alloc.EphemeralHomeGiB == nil || root.RetirementClaim != nil || root.RuntimeRestartFence != nil {
		return false, nil
	}
	if old := root.EphemeralWriter; old != nil {
		if _, excluded := old["exclusion"]; !excluded {
			return sameWriter(old, b), nil
		}
		if sameWriter(old, b) {
			return false, nil
		}
		u, err := tx.GetUser(ctx, b.OwnerUID)
		if err != nil || u == nil {
			return false, err
		}
		a, err := tx.GetAssignment(ctx, b.GatewayID, b.OwnerUID)
		if err != nil {
			return false, err
		}
		lease := u.ActivationLease
		if u.Gateway != nil && u.Gateway.GatewayID == b.GatewayID || a != nil || u.Fences.RestoreFence != nil || lease["status"] != "provisioning" || lease["targetGatewayId"] != b.GatewayID || lease["leaseId"] != alloc.LeaseID || !sameInt(lease["generation"], int64(alloc.Generation)) {
			return false, nil
		}
	}
	rt, err := tx.GetFleetRegistry(ctx, b.GatewayID)
	if err != nil {
		return false, err
	}
	writer := map[string]any{"podName": b.PodName, "podUid": b.PodUID}
	if rt != nil {
		pods, _ := rt.Kubernetes["pods"].([]any)
		for _, raw := range pods {
			p, _ := raw.(map[string]any)
			if p["uid"] == b.PodUID && p["name"] == b.PodName && stringField(p, "providerId") != "" && stringField(p, "instanceId") != "" {
				writer["node"] = map[string]any{"providerId": p["providerId"], "instanceId": p["instanceId"]}
				break
			}
		}
	}
	return true, tx.PatchGatewayRoot(ctx, b.GatewayID, map[string]any{"ephemeralWriter": writer}, &platformstate.GatewayRootFence{Revision: root.Revision})
}

func handleEphemeralWriterClaim(w http.ResponseWriter, r *http.Request, deps FleetDeps) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, 400, "invalid_request")
		return
	}
	b, ok := boundGatewayFromReq(w, r, body)
	if !ok {
		return
	}
	if b.OwnerUID == "" || b.PodUID == "" || b.PodName == "" {
		server.WriteError(w, 403, "forbidden")
		return
	}
	var claimed bool
	err = deps.Store.Transaction(r.Context(), "ephemeral-recovery.claim-writer", func(tx FleetBrokerStore) error {
		var e error
		claimed, e = claimWriter(r.Context(), tx, b)
		return e
	})
	if err != nil {
		server.WriteError(w, 502, "writer_store_unavailable")
		return
	}
	if !claimed {
		server.WriteError(w, 409, "ephemeral_writer_claim_conflict")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
