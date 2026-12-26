package fleetbroker

import (
	"context"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"slices"
	"strings"
)

func RestoreAuthority(ctx context.Context, store FleetBrokerStore, b middleware.BoundTenant, uid, slug string, now int64) (recoveryObject, error) {
	var authority recoveryObject
	err := store.ReadTransaction(ctx, "fleet-broker.restore-authority", func(db FleetBrokerStore) error {
		tx, ok := db.(anchorStore)
		if !ok {
			return errAnchorDenied
		}
		s := anchorSession{bound: b, uid: uid, slug: slug, now: now}
		if err := s.load(ctx, tx); err != nil {
			return err
		}
		op, err := s.restoreOperation(ctx, tx)
		if err != nil {
			return err
		}
		authority, err = s.dispatched(op)
		return err
	})
	if err != nil {
		return nil, err
	}
	return authority, nil
}

func (s *anchorSession) dispatched(op *platformstate.OperationRecord) (recoveryObject, error) {
	intent, fence := op.RestoreAttempt, s.user.Fences.RestoreFence
	source, b := stringField(op.Input, "fromGatewayId"), s.bound
	attempt, commit := stringField(intent, "attemptId"), stringField(intent, "expectedSystemConfigCommit")
	at, ok := integer(intent["dispatchedAt"])
	if !ok || at <= 0 || attempt == "" || len(attempt) > 256 || !gitCommitHexRe.MatchString(commit) || !sameRecoveryValue(fence["dispatchClaimStartedAt"], intent["dispatchClaimStartedAt"]) {
		return nil, errAnchorDenied
	}
	claim := *op.StartedAt
	if v, present := intent["dispatchClaimStartedAt"]; present {
		claim, ok = integer(v)
	}
	if !ok || claim <= 0 || claim > *op.StartedAt || claim > at {
		return nil, errAnchorDenied
	}
	scope := recoveryObject{"uid": s.uid, "slug": s.slug, "operationId": op.ID, "attemptId": attempt, "gatewayId": b.GatewayID, "fromGatewayId": source, "phase": "dispatched", "freshRuntimeStores": true, "expectedSystemConfigCommit": commit, "claimStartedAt": *op.StartedAt, "assignmentEpoch": s.assignment.Epoch, "dispatchedAt": at}
	for key, v := range scope {
		if !sameRecoveryValue(intent[key], v) || !sameRecoveryValue(fence[key], v) {
			return nil, errAnchorDenied
		}
	}
	scope["dispatchClaimStartedAt"] = claim
	scope["migrationId"] = "mig-" + op.ID
	return scope, nil
}
func (s *anchorSession) restoreClaim(ctx context.Context, tx anchorStore) (*platformstate.OperationRecord, error) {
	b, root, rt, a, u := s.bound, s.root, s.runtime, s.assignment, s.user
	fence := u.Fences.RestoreFence
	id := stringField(fence, "operationId")
	if !recoveryMigration.MatchString("mig-"+id) || root.DesiredStatus != "running" || u.Gateway == nil || a == nil || a.UID != s.uid || a.GatewayID != b.GatewayID || str(a.UpdatedByOperationID) != id || u.OpenClaw.Status != "complete" || u.AccountLifecycle != nil && u.AccountLifecycle.Status != "active" {
		return nil, errAnchorDenied
	}
	op, err := tx.GetOperation(ctx, id)
	if err != nil {
		return nil, err
	}
	if op == nil || op.ID != id || op.Kind != "migrate-user" || op.Status != "running" || op.StartedAt == nil || op.CancellationRequestedAt != nil {
		return nil, errAnchorDenied
	}
	input, handoff, intent := op.Input, op.SchedulerHandoff, op.RestoreAttempt
	source := stringField(input, "fromGatewayId")
	if !validGatewayRe.MatchString(source) || source == b.GatewayID || input["uid"] != s.uid || input["userSlug"] != s.slug || input["toGatewayId"] != b.GatewayID || handoff["fromGatewayId"] != source || handoff["toGatewayId"] != b.GatewayID || handoff["uid"] != s.uid || handoff["slug"] != s.slug {
		return nil, errAnchorDenied
	}
	pin := asObject(intent["targetRelease"])
	if root.LiveRelease == nil || root.DesiredRelease != *root.LiveRelease || rt.Release != root.DesiredRelease || !sameInt(pin["release"], int64(rt.Release)) || !sameRecoveryValue(fence["targetRelease"], pin) {
		return nil, errAnchorDenied
	}
	if good, err := pinMatches(ctx, tx, b.GatewayID, pin, false); err != nil {
		return nil, err
	} else if !good {
		return nil, errAnchorDenied
	}
	shared := root.GatewayClass == "shared"
	if shared {
		pod := currentRecoveryPod(root, rt, s.now, false)
		if pod["uid"] != b.PodUID || pod["name"] != b.PodName || rt.OpenClawHealthyBuild != pin["openclawSourceSha"] {
			return nil, errAnchorDenied
		}
	}
	return op, nil
}

func (s *anchorSession) restoreOperation(ctx context.Context, tx anchorStore) (*platformstate.OperationRecord, error) {
	op, err := s.restoreClaim(ctx, tx)
	if err != nil {
		return nil, err
	}
	b, root, a, u := s.bound, s.root, s.assignment, s.user
	fence := u.Fences.RestoreFence
	id, input, intent := op.ID, op.Input, op.RestoreAttempt
	source := stringField(input, "fromGatewayId")
	pin := asObject(intent["targetRelease"])
	shared := root.GatewayClass == "shared"
	if input["durableRebuild"] != true {
		if !shared || input["durableRecovery"] != true || op.CutoverCommittedAt == nil || *op.CutoverCommittedAt <= 0 || u.Gateway.GatewayID != b.GatewayID || a.State != "serving" || asObject(intent["freshPreflight"])["targetPodUid"] != b.PodUID {
			return nil, errAnchorDenied
		}
		src, err := tx.GetAssignment(ctx, source, s.uid)
		if err != nil {
			return nil, err
		}
		if src != nil {
			return nil, errAnchorDenied
		}
		return op, nil
	}
	if a.State != "migrating" || op.CutoverCommittedAt != nil || u.Gateway.GatewayID != source || u.Fences.Migration["operationId"] != id || !sameRecoveryValue(input["targetRelease"], pin) {
		return nil, errAnchorDenied
	}
	var scope recoveryObject
	if lease := u.ActivationLease; lease != nil {
		scope = recoveryObject{"generation": lease["generation"], "leaseId": lease["leaseId"], "status": lease["status"], "targetGatewayId": lease["targetGatewayId"]}
	}
	if !sameRecoveryValue(intent["rebuildActivationScope"], scope) || !sameRecoveryValue(fence["rebuildActivationScope"], scope) {
		return nil, errAnchorDenied
	}
	assignments, err := tx.allAssignments(ctx, s.uid)
	if err != nil {
		return nil, err
	}
	if len(assignments) != 2 || !slices.ContainsFunc(assignments, func(row platformstate.GatewayAssignment) bool {
		return row.GatewayID == source && row.State == "quiescing" && row.Slug == s.slug && str(row.UpdatedByOperationID) == id && sameInt(input["expectedSourceEpoch"], int64(row.Epoch))
	}) {
		return nil, errAnchorDenied
	}
	if shared {
		if !s.excluded(op) {
			return nil, errAnchorDenied
		}
	} else {
		release, err := tx.recoveryRelease(ctx, b.GatewayID, s.runtime.Release)
		if err != nil {
			return nil, err
		}
		if release == nil || !s.candidateCurrent(op, release.Payload) {
			return nil, errAnchorDenied
		}
	}
	return op, nil
}
func (s *anchorSession) excluded(op *platformstate.OperationRecord) bool {
	b, u, input, intent := s.bound, s.user, op.Input, op.RestoreAttempt
	fence := u.Fences.RestoreFence
	scope := recoveryObject{"targetPodName": b.PodName, "targetPodUid": b.PodUID}
	exclusion := asObject(intent["sharedSourceExclusion"])
	if str(op.Origin) != "automatic" || input["source"] != "continuous-placement-policy" || !sameRecoveryValue(scope, input["plannedSharedRestore"]) || !sameRecoveryValue(scope, intent["plannedSharedRestore"]) || !sameRecoveryValue(scope, fence["plannedSharedRestore"]) || !sameRecoveryValue(exclusion, fence["sharedSourceExclusion"]) || stringField(exclusion, "podUid") == "" || exclusion["podUid"] != input["sourcePodUid"] || exclusion["podUid"] == b.PodUID {
		return false
	}
	ids := []string{"octogee-" + s.slug + "-coach"}
	ids = append(ids, u.Agents.AgentIDs...)
	if u.OpenClaw.AgentID != "" {
		ids = append(ids, u.OpenClaw.AgentID)
	}
	for _, row := range s.rows {
		if row.Kind == "agent" {
			ids = append(ids, row.AgentID)
		}
	}
	receipt := asObject(intent["freshRuntimeStoreReceipt"])
	archived, ok := receipt["sourceAnchors"].([]any)
	if receipt != nil && !ok {
		return false
	}
	for _, raw := range archived {
		if row := asObject(raw); row["kind"] == "agent" {
			ids = append(ids, stringField(row, "agentId"))
		}
	}
	ids = slices.DeleteFunc(ids, func(v string) bool { return v == fallbackAgent })
	for _, id := range ids {
		if !ownsAgent(s.slug, id) {
			return false
		}
	}
	slices.Sort(ids)
	return sameRecoveryValue(slices.Compact(ids), exclusion["excludedAgentIds"])
}
func (s *anchorSession) candidateCurrent(op *platformstate.OperationRecord, payload recoveryObject) bool {
	b, rt, input, intent := s.bound, s.runtime, op.Input, op.RestoreAttempt
	pin := asObject(intent["targetRelease"])
	c := asObject(rt.VMHome["durableRebuildCandidate"])
	if str(rt.Runtime) != "gce-vm" || rt.VM["instanceId"] != b.PodUID || rt.VM["status"] != "RUNNING" || b.PodName != "octogee-gateway-"+b.GatewayID+"-vm-"+b.PodUID || input["targetInstanceId"] != b.PodUID || rt.OpenClawHealthyBuild != nil && rt.OpenClawHealthyBuild != pin["openclawSourceSha"] {
		return false
	}
	if c["phase"] != "preparing" || c["uid"] != s.uid || c["sourceGatewayId"] != input["fromGatewayId"] || !sameRecoveryValue(c["sourceAssignmentEpoch"], input["expectedSourceEpoch"]) || c["instanceId"] != b.PodUID || c["home"] == nil || !sameRecoveryValue(c["home"], asObject(intent["durableRebuildHomePromotion"])["targetHome"]) || !sameRecoveryValue(c["targetRelease"], pin) {
		return false
	}
	started, ok := integer(rt.VM["startedAt"])
	at, seen := integer(rt.VMImages["observedAt"])
	rows, _, valid := vmImageSample(rt.VMImages)
	if !ok || started <= 0 || !seen || at < started || at > s.now || s.now-at > 180000 || !valid || rt.VMImages["instanceId"] != b.PodUID {
		return false
	}
	profiles := asObject(payload["profileImages"])
	image := asObject(profiles["isolated"])
	if image == nil {
		image = asObject(profiles["builder"])
	}
	if image == nil {
		image = payload
	}
	expected := map[string]recoveryObject{"gateway": image, "gateway-edge": asObject(payload["gatewayEdgeImage"])}
	for _, raw := range rows {
		row := asObject(raw)
		target := expected[stringField(row, "name")]
		_, digest, _ := strings.Cut(stringField(target, "imageTag"), "@")
		want := stringField(target, "imageRepository") + "@" + digest
		repo, hash, _ := strings.Cut(stringField(row, "imageReference"), "@")
		if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
			repo = repo[:i]
		}
		if row["running"] != true || !imageDigest.MatchString(want) || repo+"@"+hash != want || !slices.ContainsFunc(row["digests"].([]any), func(d any) bool { v, _ := d.(string); return strings.HasSuffix(v, "@"+digest) }) {
			return false
		}
	}
	return true
}
