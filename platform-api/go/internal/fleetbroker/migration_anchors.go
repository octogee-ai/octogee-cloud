package fleetbroker

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

// A target has no assignment before cutover. Resolve its user through the
// journal inside the same transaction that verifies custody and reads or
// reports anchors. Never use a target-supplied uid as proof of ownership.
type anchorMigration struct {
	id                                                           string
	implicit                                                     bool
	op                                                           *platformstate.OperationRecord
	source                                                       *platformstate.GatewayAssignment
	started                                                      int64
	sourceSurge, isolatedSource, sharedToShared, builderToShared bool
}

func (s *anchorSession) run(ctx context.Context, tx anchorStore, fresh bool) (recoveryObject, error) {
	raw, hasID := s.body["migrationId"]
	envelope, hasEnvelope := s.body["migration"]
	m := anchorMigration{implicit: !hasID && !hasEnvelope}
	if !m.implicit {
		if fresh || !isValidSlug(s.slug) || s.report && !hasEnvelope {
			return nil, errAnchorDenied
		}
		if hasEnvelope {
			m.id = stringField(asObject(envelope), "migrationId")
			if hasID && raw != m.id {
				return nil, errAnchorDenied
			}
		} else {
			m.id, _ = raw.(string)
		}
		if err := m.resolve(ctx, tx, s); err != nil {
			return nil, err
		}
	}
	if err := s.load(ctx, tx); err != nil {
		return nil, err
	}
	if fresh {
		return s.fresh(ctx, tx)
	}
	if m.implicit {
		id := stringField(s.user.Fences.Migration, "operationId")
		if id == "" || s.root.GatewayClass != "shared" || s.assignment == nil || s.assignment.State != "quiescing" {
			return s.ordinary(ctx, tx)
		}
		m.id = id
		if !strings.HasPrefix(id, "surge-") {
			m.id = "mig-" + id
		}
		if err := m.resolve(ctx, tx, s); err != nil {
			return nil, err
		}
	}
	if s.report && s.root.GatewayClass != "shared" || s.user.Fences.RestoreFence != nil ||
		s.user.Fences.SourceTransferFence != nil || s.user.Gateway == nil {
		return nil, errAnchorDenied
	}
	if m.op == nil {
		if !m.surge(s, hasEnvelope) {
			return nil, errAnchorDenied
		}
	} else if err := m.crossGateway(ctx, tx, s); err != nil {
		return nil, err
	}
	if m.isolatedSource {
		return m.apply(ctx, tx, s, nil)
	}
	a := m.source
	authority := recoveryObject{"migrationId": m.id, "sourceGatewayId": a.GatewayID, "sourceEpoch": a.Epoch, "claimStartedAt": m.started}
	if hasEnvelope {
		expected := asObject(envelope)
		if len(expected) != len(authority) || expected["migrationId"] != m.id || expected["sourceGatewayId"] != a.GatewayID ||
			!sameInt(expected["sourceEpoch"], int64(a.Epoch)) || !sameInt(expected["claimStartedAt"], m.started) {
			return nil, errAnchorDenied
		}
	}
	if s.report && (!sameInt(s.body["assignmentEpoch"], int64(a.Epoch)) || s.body["assignmentState"] != "quiescing") {
		return nil, errAnchorDenied
	}
	return m.apply(ctx, tx, s, authority)
}

func (m *anchorMigration) resolve(ctx context.Context, tx anchorStore, s *anchorSession) error {
	var uid string
	switch {
	case recoveryMigration.MatchString(m.id):
		id := m.id[4:]
		op, err := tx.GetOperation(ctx, id)
		if err != nil {
			return err
		}
		if op == nil || op.ID != id || op.Kind != "migrate-user" {
			return errAnchorDenied
		}
		uid = stringField(op.Input, "uid")
		m.op = op
	case strings.HasPrefix(m.id, "surge-"):
		a, err := tx.FindAssignmentBySlug(ctx, s.bound.GatewayID, s.slug)
		if err != nil {
			return err
		}
		if a == nil {
			return errAnchorDenied
		}
		uid = a.UID
	default:
		return errAnchorDenied
	}
	if requested, ok := s.body["uid"]; ok && requested != uid {
		return errAnchorDenied
	}
	if !isSafeDocID(uid) || s.uid != "" && s.uid != uid {
		return errAnchorDenied
	}
	s.uid = uid
	return nil
}

func (m *anchorMigration) surge(s *anchorSession, expected bool) bool {
	gw, pod := s.bound.GatewayID, s.bound.PodUID
	logical, ok := strings.CutPrefix(m.id, "surge-"+gw+"-")
	a, marker := s.assignment, s.user.Fences.Migration
	started, _ := integer(marker["startedAt"])
	if !ok || !storeUUID.MatchString(logical) || !storeUUID.MatchString(pod) || s.root.GatewayClass != "shared" ||
		a == nil || a.GatewayID != gw || a.UID != s.uid || a.State != "quiescing" || a.Epoch < 0 ||
		str(a.UpdatedByOperationID) != m.id || a.UpdatedAt <= 0 || a.UpdatedAt >= 1<<53 ||
		s.user.Gateway.GatewayID != gw || s.user.OpenClaw.Status != "complete" || marker["state"] != "moving" ||
		marker["operationId"] != m.id || started <= 0 {
		return false
	}
	receiving := logical
	if recovery := a.SharedSurgeForwardRecovery; recovery != nil {
		receiving = stringField(recovery, "receivingPodUid")
		if recovery["operationId"] != m.id || recovery["targetPodUid"] != logical || !storeUUID.MatchString(receiving) {
			return false
		}
	}
	m.source, m.started = a, a.UpdatedAt
	m.sourceSurge = receiving != pod
	if m.implicit {
		return m.sourceSurge && pod != logical
	}
	return !m.sourceSurge || (!expected && !s.report && s.body["uid"] == s.uid && pod != logical)
}

func (m *anchorMigration) crossGateway(ctx context.Context, tx anchorStore, s *anchorSession) error {
	op := m.op
	from, to := stringField(op.Input, "fromGatewayId"), stringField(op.Input, "toGatewayId")
	sourceRequest := s.bound.GatewayID == from
	if !isSafeDocID(from) || !isSafeDocID(to) || from == to || (!sourceRequest && s.bound.GatewayID != to) ||
		s.user.Gateway.GatewayID != from || s.user.Fences.Migration["operationId"] != op.ID {
		return errAnchorDenied
	}
	source, err := tx.GetGatewayRoot(ctx, from)
	if err != nil {
		return err
	}
	target, err := tx.GetGatewayRoot(ctx, to)
	if err != nil {
		return err
	}
	a, err := tx.GetAssignment(ctx, from, s.uid)
	if err != nil {
		return err
	}
	next, err := tx.GetAssignment(ctx, to, s.uid)
	if err != nil {
		return err
	}
	if source == nil || source.RetirementClaim != nil || next != nil || a == nil || a.UID != s.uid || a.Slug != s.slug ||
		a.GatewayID != from || a.Epoch < 0 {
		return errAnchorDenied
	}
	m.source = a
	if op.StartedAt != nil {
		m.started = *op.StartedAt
	}
	if sourceRequest && source.GatewayClass == "isolated" {
		m.isolatedSource = true
		return m.isolated(ctx, tx, s, target)
	}
	if !sourceRequest {
		held, err := importHeld(ctx, tx, to, s.user)
		if err != nil {
			return err
		}
		if held {
			return errAnchorDenied
		}
	}
	released := op.SchedulerHandoffReleased != nil && *op.SchedulerHandoffReleased
	stranded := sourceRequest && op.Status == "failed" && op.RolledBack != nil && !*op.RolledBack && !released
	if stranded && m.started <= 0 && len(op.AttemptHistory) > 0 {
		m.started, _ = integer(asObject(op.AttemptHistory[len(op.AttemptHistory)-1])["startedAt"])
	}
	if a.State != "quiescing" || m.started <= 0 || m.started >= 1<<53 || op.Status != "running" && !stranded ||
		op.CutoverCommittedAt != nil || !m.claimCurrent(s, to) {
		return errAnchorDenied
	}
	if sourceRequest {
		if source.GatewayClass != "shared" || released || str(a.UpdatedByOperationID) != op.ID || !m.recoveryIntent(s) {
			return errAnchorDenied
		}
	} else {
		if target == nil || target.DesiredStatus != "running" || target.RetirementClaim != nil {
			return errAnchorDenied
		}
		m.sharedToShared = source.GatewayClass == "shared" && target.GatewayClass == "shared"
		m.builderToShared = source.GatewayClass == "isolated" && target.GatewayClass == "shared" &&
			str(source.OwnerUID) == s.uid && str(source.BuilderSlug) == s.slug && str(a.UpdatedByOperationID) == op.ID
	}
	// A return uses the same placement source as activation, but the
	// allocation belongs to the departing Builder. The receiving Shared
	// gateway has no allocation. Recheck this on read and again on report.
	if m.builderToShared && op.Input["source"] == "builder-activation-lease" {
		alloc, lease := source.Allocation, s.user.ActivationLease
		if alloc == nil || alloc.Kind != "disposable-builder" || alloc.ClaimedByUID != s.uid || alloc.Generation < 1 || alloc.LeaseID == "" ||
			op.ID != fmt.Sprintf("builder-return-%s-g%d", from, alloc.Generation) || op.Input["userSlug"] != s.slug ||
			lease["targetGatewayId"] != from || lease["leaseId"] != alloc.LeaseID || !sameInt(lease["generation"], int64(alloc.Generation)) ||
			lease["status"] != "returning" || lease["returnOperationId"] != op.ID {
			return errAnchorDenied
		}
		return nil
	}
	if !m.targetAllowed(s, target, sourceRequest) {
		return errAnchorDenied
	}
	return nil
}

func (m *anchorMigration) claimCurrent(s *anchorSession, to string) bool {
	op, a := m.op, m.source
	if op.CancellationRequestedAt != nil {
		if !op.MigrationCancellationDeferred() {
			return false
		}
		if op.UserMigrationV2 == nil {
			return op.SchedulerHandoff["slug"] == s.slug &&
				sameInt(asObject(op.SchedulerHandoff["forwardRecovery"])["sourceEpoch"], int64(a.Epoch))
		}
	}
	v := op.UserMigrationV2
	if v == nil {
		return true
	}
	_, cutover := v["cutoverAt"]
	return !cutover && v["phase"] == "sourceQuiesced" && v["operationId"] == op.ID && v["migrationId"] == m.id &&
		v["uid"] == s.uid && v["slug"] == s.slug && v["sourceGatewayId"] == a.GatewayID && v["targetGatewayId"] == to &&
		sameInt(v["sourceEpoch"], int64(a.Epoch)) && v["sourceAssignmentMode"] == "assigned"
}

func (m *anchorMigration) targetAllowed(s *anchorSession, target *platformstate.GatewayRoot, source bool) bool {
	op := m.op
	own := target != nil && target.GatewayClass == "isolated" && str(target.OwnerUID) == s.uid && target.Allocation != nil &&
		target.Allocation.Kind == "disposable-builder" && target.Allocation.ClaimedByUID == s.uid
	if op.Input["source"] == "builder-activation-lease" {
		if !own {
			return false
		}
		alloc, lease := target.Allocation, s.user.ActivationLease
		return alloc.Generation > 0 && op.ID == fmt.Sprintf("builder-activate-%s-g%d", target.GatewayID, alloc.Generation) &&
			alloc.LeaseID != "" && lease["leaseId"] == alloc.LeaseID && sameInt(lease["generation"], int64(alloc.Generation)) &&
			lease["sourceGatewayId"] == m.source.GatewayID && lease["targetGatewayId"] == target.GatewayID &&
			sameInt(lease["sourceAssignmentEpoch"], int64(m.source.Epoch)) && (lease["status"] == "activating" || source &&
			lease["status"] == "failed")
	}
	if own || target != nil && target.GatewayClass == "shared" {
		return true
	}
	if source && op.Input["recoverSourceOnly"] == true {
		steps, _ := asObject(op.SchedulerHandoff["sourceRecovery"])["steps"].([]any)
		for _, item := range steps {
			if v := asObject(item); v["name"] == "rollback:unmount-target" && v["status"] == "done" {
				return true
			}
		}
	}
	return false
}

func (m *anchorMigration) recoveryIntent(s *anchorSession) bool {
	input, h := m.op.Input, m.op.SchedulerHandoff
	if slug, ok := input["userSlug"]; ok && slug != s.slug {
		return false
	}
	if input["recoverSourceOnly"] != true {
		return true
	}
	r := asObject(h["sourceRecovery"])
	_, steps := r["steps"].([]any)
	suffix, ok := strings.CutPrefix(stringField(h, "migrationId"), m.id+":scheduler:")
	attempt, stamp, claim := strings.Cut(suffix, ":claim:")
	if !ok || !claim || !steps {
		return false
	}
	for _, v := range []string{attempt, stamp} {
		n, err := strconv.ParseUint(v, 10, 53)
		if err != nil || n == 0 || strconv.FormatUint(n, 10) != v {
			return false
		}
	}
	return h["uid"] == s.uid && h["slug"] == s.slug && h["fromGatewayId"] == m.source.GatewayID &&
		h["toGatewayId"] == input["toGatewayId"] && r["migrationId"] == h["migrationId"] &&
		sameInt(r["sourceEpoch"], int64(m.source.Epoch))
}

func (m *anchorMigration) isolated(ctx context.Context, tx anchorStore, s *anchorSession, target *platformstate.GatewayRoot) error {
	op, a, root, rt := m.op, m.source, s.root, s.runtime
	marker := s.user.Fences.Migration
	phase, hasPhase := marker["phase"]
	// Allocated Builders pre-sync while still serving. The final export requires moving.
	preSync := root.Allocation != nil && a.State == "serving" && marker["state"] == "preparing" && (!hasPhase || phase == "preparing")
	if s.report || s.body["migration"] != nil ||
		!middleware.ConfiguredCredentialBootstrapAllowed(root, s.bound.GatewayID, s.bound.PodName, s.slug, s.uid) ||
		op.Status != "running" || op.CompletedAt != nil || op.CancellationRequestedAt != nil || op.CutoverCommittedAt != nil ||
		m.started <= 0 || m.started > s.now ||
		!preSync && marker["state"] != "moving" || s.user.AccountLifecycle != nil && s.user.AccountLifecycle.Status != "active" ||
		target == nil || target.GatewayClass != "shared" || target.DesiredStatus != "running" || target.RetirementClaim != nil ||
		a.State != "serving" && (a.State != "quiescing" || str(a.UpdatedByOperationID) != op.ID) {
		return errAnchorDenied
	}
	if slug, ok := op.Input["userSlug"]; ok && slug != s.slug {
		return errAnchorDenied
	}
	if epoch, ok := s.body["assignmentEpoch"]; ok && !sameInt(epoch, int64(a.Epoch)) {
		return errAnchorDenied
	}
	if alloc := root.Allocation; alloc != nil {
		if alloc.ClaimedByUID != s.uid || alloc.Generation < 1 || alloc.LeaseID == "" {
			return errAnchorDenied
		}
		return nil
	}
	k := rt.Kubernetes
	observed, ok := integer(k["observedAt"])
	pods, _ := k["pods"].([]any)
	if root.LiveRelease == nil || *root.LiveRelease != root.DesiredRelease || rt.Lifecycle != "serving" ||
		str(rt.Runtime) != "cluster" || rt.Release != root.DesiredRelease || rt.GatewayID != root.GatewayID ||
		k["status"] != "ready" && k["status"] != "not-ready" || !ok || observed > s.now || s.now-observed > 180000 ||
		!sameInt(k["totalPods"], 1) || len(pods) != 1 || asObject(pods[0])["uid"] != s.bound.PodUID ||
		asObject(pods[0])["name"] != s.bound.PodName {
		return errAnchorDenied
	}
	all, err := tx.allAssignments(ctx, s.uid)
	if err != nil {
		return err
	}
	if len(all) != 1 || all[0].UID != s.uid || all[0].GatewayID != a.GatewayID || all[0].Slug != s.slug ||
		all[0].Epoch != a.Epoch || all[0].State != a.State || str(all[0].UpdatedByOperationID) != str(a.UpdatedByOperationID) {
		return errAnchorDenied
	}
	return nil
}

// A handoff may only confirm existing user stores. Gateway state and
// auxiliary schemas stay on the source, and the journal owns cutover.
func (m *anchorMigration) apply(ctx context.Context, tx anchorStore, s *anchorSession, authority recoveryObject) (recoveryObject, error) {
	a := m.source
	owned := []agentRow{}
	known := map[string]agentRow{}
	for _, row := range s.rows {
		if row.Kind != "agent" || !ownsAgent(s.slug, row.AgentID) {
			continue
		}
		if !storeUUID.MatchString(row.StoreID) || !storeSchema.MatchString(row.Schema) ||
			m.sourceSurge && (str(row.GatewayID) != a.GatewayID || row.AssignmentEpoch == nil || *row.AssignmentEpoch != a.Epoch) {
			return nil, errAnchorConflict
		}
		owned = append(owned, row)
		known[row.AgentID] = row
	}
	if !s.report {
		out := normalizeAnchors(owned)
		if slices.ContainsFunc(owned, func(row agentRow) bool { return row.AgentID != "octogee-"+s.slug+"-coach" }) {
			archived, err := s.archivedProjectAnchors(ctx, tx)
			if err != nil {
				return nil, err
			}
			var ids []string
			for id := range known {
				if archived[id] {
					ids = append(ids, id)
				}
			}
			if len(ids) > 0 {
				slices.Sort(ids)
				out["archivedAgentIds"] = ids
			}
		}
		if !m.isolatedSource {
			out["assignment"] = recoveryObject{"uid": s.uid, "epoch": a.Epoch, "state": a.State}
			if !m.sourceSurge {
				out["migration"] = authority
			}
			if m.sharedToShared {
				out["sharedToShared"] = true
				// Before cutover the target cannot read a full user snapshot.
				// Bind the owner to the same transaction as the migration claim.
				if id := str(s.user.MattermostUserID); s.user.UID == s.uid && mattermostIDRe.MatchString(id) {
					out["mattermostUserId"] = id
				}
			}
			if m.builderToShared {
				out["builderToShared"] = true
			}
		}
		return out, nil
	}
	rows, _, err := anchorReport(s.body, s.slug, true)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		prev, ok := known[row.AgentID]
		if !ok || prev.Schema != row.Schema || prev.StoreID != row.StoreID {
			return nil, errAnchorConflict
		}
	}
	for _, row := range rows {
		row.GatewayID, row.AssignmentEpoch, row.Generation, row.RecordedAt = &a.GatewayID, &a.Epoch, known[row.AgentID].Generation, s.now
		if err := tx.recordAnchor(ctx, s.uid, row); err != nil {
			return nil, err
		}
	}
	return nil, nil
}
