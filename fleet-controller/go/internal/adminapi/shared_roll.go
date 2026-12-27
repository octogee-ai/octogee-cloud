package adminapi

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type peerRecovery struct {
	from, to      string
	live, desired int
	observedAt    int64
	diag          kube.GatewayPodDiagnostics
}

func (q peerRecovery) id() string {
	return fmt.Sprintf("recover-shared-roll-%s-to-%s-r%d-to-r%d", q.from, q.to, q.desired, q.live)
}

func (q peerRecovery) detail() map[string]any {
	return map[string]any{"sourceGatewayId": q.from, "targetGatewayId": q.to, "supersededRelease": q.desired, "sourceRelease": q.live}
}

func (q peerRecovery) matches(op *platformstate.OperationRecord) bool {
	return op != nil && op.ID == q.id() && op.Kind == "rollout" && op.Input["gatewayId"] == q.to && rollbackNumber(op.Input["targetRelease"]) == int64(q.desired+1) && helm.CanonicalFingerprint(op.Input["sharedPeerRollRecovery"]) == helm.CanonicalFingerprint(q.detail())
}

func handleSharedRollRecovery(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, e := decodeJSONObjectBody(r)
		q := peerRecovery{from: r.PathValue("id"), to: strings.TrimSpace(asString(b["targetGatewayId"])), live: int(rollbackNumber(b["expectedLiveRelease"])), desired: int(rollbackNumber(b["expectedDesiredRelease"]))}
		if e != nil || !isValidGatewayID(q.from) || !isValidGatewayID(q.to) || q.from == q.to || q.live < 1 || q.desired < 1 || q.live > 2147483647 || q.desired >= 2147483647 {
			writeClientError(w, 400, errInvalidRequest, "expected distinct gateways and positive live and desired release numbers")
			return
		}
		before := map[string]any{"sourceGatewayId": q.from, "expectedLiveRelease": q.live, "expectedDesiredRelease": q.desired}
		mutation := maps.Clone(before)
		mutation["kind"], mutation["targetGatewayId"] = "supersede-rolling-shared-gateway", q.to
		audit := MutationInput{Req: r, What: "supersede rolling shared gateway", Why: "shared gateway recovery", Target: map[string]any{"gatewayId": q.to}, PreActionStatus: before, Mutation: mutation}
		q.diag.Status = kube.PodStatusUnknown
		if deps.ObserveGatewayPods != nil {
			if d, err := deps.ObserveGatewayPods(r.Context(), q.from); err == nil && (d.Status == kube.PodStatusReady || d.Status == kube.PodStatusNotReady || d.Status == kube.PodStatusMissing) {
				q.diag = d
				q.observedAt = deps.Now().UnixMilli()
			}
		}
		runSharedAction(w, deps, audit, q.apply)
	}
}

func (q peerRecovery) apply(ctx context.Context, tx *platformstate.Store, now int64, dry bool) (map[string]any, error) {
	op, e := tx.Journal.GetOperation(ctx, q.id())
	if e != nil {
		return nil, e
	}
	rt, e := tx.FleetRegistry.Get(ctx, q.from)
	if e != nil {
		return nil, e
	}
	status := q.diag.Status
	if rt == nil || ptrStringValue(rt.Runtime) != "cluster" || q.observedAt > now || now-q.observedAt > 180000 {
		status = kube.PodStatusUnknown
	}
	out := map[string]any{"kind": "already-scheduled", "operationId": q.id(), "release": q.desired + 1, "sourceKubernetesStatus": status}
	if q.matches(op) {
		return out, nil
	}
	if status == kube.PodStatusUnknown {
		return nil, &HTTPRefusalError{Status: 409, Body: map[string]any{"code": "observation-unknown", "error": "source pod status unavailable"}}
	}
	refuse := func(msg string) (map[string]any, error) { return nil, sharedRefusal("roll-not-eligible", msg) }
	if op != nil || status != kube.PodStatusMissing || q.diag.TotalPods != 0 || q.diag.ReadyPods != 0 {
		return refuse("a conflicting recovery exists or the source is no longer missing")
	}
	source, e := tx.Gateways.GetRoot(ctx, q.from)
	if e != nil {
		return nil, e
	}
	target, e := tx.Gateways.GetRoot(ctx, q.to)
	if e != nil {
		return nil, e
	}
	if !sharedMember(source) || !sharedMember(target) || source.DesiredStatus != "running" || source.RetirementClaim != nil || source.RuntimeRestartFence != nil || effectiveShard(source.AgentStoreShardID) != effectiveShard(target.AgentStoreShardID) || target.LatestRelease != q.desired || target.DesiredRelease != q.desired {
		return refuse("Shared pool membership, store shard or release changed")
	}
	peer, e := tx.FleetRegistry.Get(ctx, q.to)
	if e != nil {
		return nil, e
	}
	liveRoot := *target
	liveRoot.DesiredRelease = q.live
	if !ReadyForPlacement(&liveRoot, peer, now) || ptrStringValue(peer.Runtime) != "cluster" {
		return refuse("target does not serve the live release")
	}
	rows, e := tx.Gateways.ListAssignments(ctx, q.to, 0)
	if e != nil {
		return nil, e
	}
	mounted := map[string]bool{}
	slugs, _ := peer.Heartbeat["mountedCustomers"].([]any)
	for _, slug := range slugs {
		mounted[asString(slug)] = true
	}
	for _, row := range rows {
		if row.State != "serving" || row.Slug == "" || !mounted[row.Slug] {
			return refuse("target does not serve its assigned users")
		}
	}
	moving, e := migrationInvolves(ctx, tx, q.to)
	if e != nil {
		return nil, e
	}
	if moving {
		return refuse("an active migration involves the target")
	}
	release, e := tx.Gateways.GetRelease(ctx, q.to, q.live)
	if e != nil {
		return nil, e
	}
	replacement, e := tx.Gateways.GetRelease(ctx, q.to, q.desired+1)
	if e != nil {
		return nil, e
	}
	if replacement != nil || release == nil || asString(release.Payload["imageTag"]) == "" || asString(release.Payload["imageRepository"]) == "" || release.PayloadHash != helm.CanonicalFingerprint(release.Payload) {
		return refuse("invalid live release or conflicting replacement")
	}
	out["kind"] = "scheduled"
	if dry {
		return out, nil
	}
	note := "shared peer recovery from " + q.from
	next, e := tx.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{GatewayID: q.to, ExpectedLatestRelease: q.desired, CreatedAt: now, CreatedBy: placementActor, SourceRelease: &q.live, Note: &note, Payload: release.Payload, PayloadHash: release.PayloadHash, Activate: false, UpdatedBy: placementActor})
	if e != nil {
		return nil, e
	}
	input := map[string]any{"gatewayId": q.to, "targetRelease": next, "imageTag": release.Payload["imageTag"], "imageRepository": release.Payload["imageRepository"], "sharedPeerRollRecovery": q.detail()}
	e = tx.Journal.CreateOperation(ctx, map[string]any{"id": q.id(), "kind": "rollout", "status": "pending", "origin": "automatic", "createdBy": placementActor, "createdAt": now, "gatewayId": q.to, "input": input, "steps": []any{}})
	return out, e
}

var (
	moveEnds    = []string{"fromGatewayId", "toGatewayId", "sourceGatewayId", "targetGatewayId"}
	moveTargets = []string{"toGatewayId", "targetGatewayId"}
)

func migrationInvolves(ctx context.Context, tx *platformstate.Store, id string) (bool, error) {
	return migrationNames(ctx, tx, id, moveEnds)
}

func migrationNames(ctx context.Context, tx *platformstate.Store, id string, keys []string) (bool, error) {
	ops, err := tx.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
	if err != nil {
		return false, err
	}
	for _, o := range ops {
		if o.Kind != "migrate-user" {
			continue
		}
		for _, v := range []map[string]any{o.Input, o.UserMigrationV2} {
			for _, key := range keys {
				if v[key] == id {
					return true, nil
				}
			}
		}
	}
	return false, nil
}

func refuseStatusDuringMove(ctx context.Context, tx *platformstate.Store, id, status string) error {
	keys := map[string][]string{"paused": moveEnds, "draining": moveTargets}[status]
	if keys == nil {
		return nil
	}
	moving, err := migrationNames(ctx, tx, id, keys)
	if err != nil || !moving {
		return err
	}
	return sharedRefusal("migration-in-flight", "an active migration involves the gateway")
}

func refuseSharedReleaseDuringMove(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot) error {
	if root.GatewayClass != "shared" {
		return nil
	}
	moving, err := migrationInvolves(ctx, tx, root.GatewayID)
	if err != nil || !moving {
		return err
	}
	return sharedRefusal("migration-in-flight", "an active migration involves the gateway")
}

// StagedSharedRecovery returns a rollout only when the staged release is an exact copy of the serving release.
func StagedSharedRecovery(ctx context.Context, tx *platformstate.Store, root *platformstate.GatewayRoot) (*platformstate.OperationRecord, error) {
	if !sharedMember(root) || root.DesiredStatus != "running" || root.RetirementClaim != nil || root.RuntimeRestartFence != nil || root.LiveRelease == nil || root.LatestRelease != root.DesiredRelease+1 {
		return nil, nil
	}
	staged, err := tx.Gateways.GetRelease(ctx, root.GatewayID, root.LatestRelease)
	if err != nil || staged == nil || staged.CreatedBy != placementActor || staged.SourceRelease == nil || *staged.SourceRelease != *root.LiveRelease || staged.Note == nil {
		return nil, err
	}
	from, ok := strings.CutPrefix(*staged.Note, "shared peer recovery from ")
	if !ok || !isValidGatewayID(from) || from == root.GatewayID {
		return nil, nil
	}
	q := peerRecovery{from: from, to: root.GatewayID, live: *root.LiveRelease, desired: root.DesiredRelease}
	op, err := tx.Journal.GetOperation(ctx, q.id())
	if err != nil || !q.matches(op) || op.Status != "pending" && op.Status != "running" || op.CancellationRequestedAt != nil || op.StallPark != nil || ptrStringValue(op.Origin) != "automatic" || ptrStringValue(op.CreatedBy) != placementActor || ptrStringValue(op.GatewayID) != q.to || op.CreatedAt != staged.CreatedAt {
		return nil, err
	}
	live, err := tx.Gateways.GetRelease(ctx, q.to, q.live)
	if err != nil || live == nil || live.PayloadHash != staged.PayloadHash || live.PayloadHash != helm.CanonicalFingerprint(live.Payload) || staged.PayloadHash != helm.CanonicalFingerprint(staged.Payload) {
		return nil, err
	}
	for _, key := range []string{"imageTag", "imageRepository"} {
		if asString(live.Payload[key]) == "" || live.Payload[key] != op.Input[key] {
			return nil, nil
		}
	}
	return op, nil
}
