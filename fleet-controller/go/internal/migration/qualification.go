package migration

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type qualificationRepair struct {
	agents                             []string
	paused, patched, verified, claimed bool
	receipt                            RepairProof
	live, desired                      int
}

func (q *qualificationRepair) Discover(context.Context, SharedRepair) ([]string, error) {
	return slices.Clone(q.agents), nil
}
func (q *qualificationRepair) Reserve(context.Context, SharedRepair, []SourceAnchor) error {
	q.claimed = true
	return nil
}
func (q *qualificationRepair) CheckClaim(_ context.Context, in SharedRepair, expected []SourceAnchor) error {
	now, err := in.Authority.Anchors()
	if err != nil || !q.claimed || !slices.Equal(now, expected) {
		return errors.New("lost source reservation")
	}
	return nil
}
func (q *qualificationRepair) PauseDeployment(_ context.Context, _ SharedRepair, pause bool) error {
	if !q.claimed || q.paused == pause || !pause && !q.verified {
		return errors.New("unsafe source deployment change")
	}
	q.paused = pause
	return nil
}
func (q *qualificationRepair) PatchOriginalPod(context.Context, SharedRepair) error {
	if !q.paused || !q.claimed {
		return errors.New("source patched before pause")
	}
	q.patched = true
	return nil
}
func (q *qualificationRepair) ObserveInstalled(_ context.Context, in SharedRepair) (RepairProof, error) {
	if !q.patched {
		return RepairProof{}, errors.New("original pod not repaired")
	}
	return RepairProof{PodUID: in.PodUID, GatewayImageID: surge.ImmutableImage(in.GatewayImage), EdgeImageID: surge.ImmutableImage(in.EdgeImage)}, nil
}
func (q *qualificationRepair) VerifyDoctor(_ context.Context, in SharedRepair, p RepairProof) (RepairProof, error) {
	if p.PodUID != in.PodUID || p.GatewayImageID == "" || !q.paused {
		return p, errors.New("Doctor ran before installation")
	}
	p.AttemptID = in.AttemptID
	p.StartedAt = 1
	p.CompletedAt = 2
	p.ReleaseKey = "release"
	p.VerifiedAgents = slices.Clone(q.agents)
	q.verified = true
	return p, nil
}
func (q *qualificationRepair) ManagementHealth(_ context.Context, _ SharedRepair, p RepairProof) (RepairProof, error) {
	if !q.verified {
		return p, errors.New("health before Doctor")
	}
	p.BootID = "boot"
	p.Healthy = true
	return p, nil
}
func (q *qualificationRepair) CommitRepair(_ context.Context, in SharedRepair, p RepairProof) error {
	if q.paused || !q.claimed || !p.Healthy {
		return errors.New("premature repair receipt")
	}
	q.receipt = p
	q.claimed = false
	q.desired = in.Authority.Root.LatestRelease + 1
	return nil
}

// Qualify the actual Shared move graph without provisioning a database or
// gateway. Only the durable results of external effects are synthetic.
func qualifySharedMove(ctx context.Context, in HandoffRequest, state CutoverState, source, target SharedBuild) error {
	if !source.verified() || !target.verified() || source.PodUID == target.PodUID || source.ContainerID == target.ContainerID || source.GatewayID != in.From || target.GatewayID != in.To || source.OpenClawSourceSHA != target.OpenClawSourceSHA || source.LaunchFingerprint != target.LaunchFingerprint || source.RuntimeFingerprint != target.RuntimeFingerprint {
		return errQualificationBuild
	}
	m := moveSession{MoveState: MoveState{Request: in, Operation: state.Op, Assignment: state.SourceAssignment}}
	m.Operation.Status = "pending"
	history := []string{"synthetic agent session", "synthetic prior turn"}
	var imported []string
	// Final sync appears twice. Ownership changes before the journal advances.
	for _, phase := range []string{"", keysStep, preStep, drainStep, stopStep, removeStep, flushStep, finalStep, finalStep, restoreStep, cleanupStep} {
		if err := ctx.Err(); err != nil {
			return err
		}
		edge := m.edge()
		if m.phase != phase || edge.run == nil && edge.next == "" {
			return fmt.Errorf("shared qualification expected %q, reached %q", phase, m.phase)
		}
		switch phase {
		case "":
			m.Operation.Status = "running"
		case drainStep:
			m.Assignment.State = "quiescing"
			m.Assignment.UpdatedByOperationID = &in.OperationID
			state.SourceAssignment = m.Assignment
			state.User.Fences.Migration = map[string]any{"state": "moving", "operationId": in.OperationID}
		case stopStep:
			state.Transfer = platformstate.ScheduleTransfer{UID: in.UID, MigrationID: in.MigrationID, SourceGatewayID: in.From, TargetGatewayID: in.To, Slug: in.Slug, Records: []any{map[string]any{"sourceJobId": "job", "agentId": in.Anchors[0].AgentID, "job": map[string]any{"name": "schedule"}}}, Skipped: []any{}, SnapshotAt: 30}
			m.Transfer = &state.Transfer
		case removeStep:
			ids, err := in.checkJobs(m.Transfer, false)
			if err != nil || !slices.Equal(ids, []string{"job"}) {
				return errors.New("schedule removed without durable snapshot")
			}
		case finalStep:
			if m.Operation.CutoverCommittedAt == nil {
				at := int64(40)
				next, stores, err := PlanSharedCutover(in, state, at)
				if err != nil {
					return err
				}
				if len(stores) != 1 || stores[0].StoreID != in.Anchors[0].StoreID || stores[0].Schema != in.Anchors[0].Schema || *stores[0].GatewayID != in.To || *stores[0].AssignmentEpoch != in.Epoch+1 {
					return errors.New("agent store changed during transfer")
				}
				imported = slices.Clone(history)
				m.Assignment, m.Operation.CutoverCommittedAt = next, &at
			}
		case restoreStep:
			if m.Assignment.GatewayID != in.To || m.Assignment.State != "serving" || !slices.Equal(history, imported) {
				return errors.New("history or scheduler custody lost at cutover")
			}
			m.Transfer.RestoredTo = in.To
		case cleanupStep:
			if edge.next != "" || m.Transfer.RestoredTo != in.To {
				return errors.New("source unmounted before restore")
			}
		}
		m.phase = edge.next
	}
	return nil
}

var errQualificationBuild = errors.New("Shared runtime comparison is unavailable")

func QualifyLegacySharedRecovery(ctx context.Context) error {
	source, target, uid, slug := "shared-legacy", "shared-replacement", "synthetic-owner", "legacy-fixture"
	agent := "octogee-" + slug + "-coach"
	live, epoch, stale := 1, 7, 6
	root := platformstate.GatewayRoot{GatewayID: source, GatewayClass: "shared", DesiredStatus: "draining", DesiredRelease: 1, LatestRelease: 1, LiveRelease: &live}
	user := platformstate.PlatformUserRecord{UID: uid, Slug: &slug, OpenClaw: platformstate.UserOpenClawState{Status: "complete"}, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: source}}
	a := platformstate.GatewayAssignment{GatewayID: source, UID: uid, Slug: slug, Epoch: epoch, State: "serving"}
	store := platformstate.AgentStoreRecord{Kind: "agent", StoreID: "12345678-1234-1234-1234-123456789012", Schema: "legacy_fixture", AgentID: agent, GatewayID: &source, AssignmentEpoch: &stale}
	auth := SourceAuthority{Root: root, Assignments: []platformstate.GatewayAssignment{a}, Users: map[string]platformstate.PlatformUserRecord{uid: user}, Stores: map[string][]platformstate.AgentStoreRecord{uid: {store}}, Projects: map[string][]platformstate.WorkspaceProject{uid: nil}}
	if _, err := auth.Anchors(); err == nil {
		return errors.New("stale anchor admitted")
	}
	store.AssignmentEpoch = &epoch
	auth.Stores[uid][0] = store
	anchors, err := auth.Anchors()
	if err != nil {
		return err
	}
	if len(anchors) != 1 || anchors[0].StoreID != store.StoreID || anchors[0].Schema != store.Schema {
		return errors.New("missing source history anchor")
	}
	repo, tag := "fixture/octogee-gateway", "repair@sha256:"+strings.Repeat("b", 64)
	image := repo + ":" + tag
	in := SharedRepair{Authority: auth, AttemptID: "repair", PodUID: "original", GatewayImage: image, EdgeImage: "fixture/gateway-edge:repair@sha256:" + strings.Repeat("a", 64)}
	repair := qualificationRepair{agents: []string{agent}, live: 1}
	if err := RecoverSharedSource(ctx, in, &repair); err != nil {
		return err
	}
	if repair.claimed || repair.paused || !repair.receipt.Healthy || repair.receipt.PodUID != in.PodUID || repair.live != 1 || repair.desired != 2 {
		return errors.New("repair did not preserve release journal")
	}
	build := strings.Repeat("c", 40)
	if err := qualifyForwardRecovery(root, a, user, in, repair, repo, tag, build); err != nil {
		return err
	}
	if !errors.Is(CheckComparisonLayers([]int64{49 << 20}), ErrRuntimeBudget) {
		return errors.New("oversized runtime layer accepted")
	}
	two := 2
	root.LiveRelease = &two
	root.DesiredRelease = 2
	root.LatestRelease = 2
	dest := platformstate.GatewayRoot{GatewayID: target, GatewayClass: "shared", DesiredStatus: "running", DesiredRelease: 1, LatestRelease: 1, LiveRelease: &live}
	start := int64(20)
	req := HandoffRequest{UID: uid, Slug: slug, OperationID: "move", MigrationID: "mig-move", From: source, To: target, Epoch: epoch, Anchors: anchors, ClaimStartedAt: start, FromRelease: 2, ToRelease: 1}
	op := platformstate.OperationRecord{ID: req.OperationID, Kind: "migrate-user", Status: "running", StartedAt: &start, Input: map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": source, "toGatewayId": target}}
	state := CutoverState{Source: root, Target: dest, SourceAssignment: a, User: user, Op: op, Stores: []platformstate.AgentStoreRecord{store}}
	src := SharedBuild{GatewayID: source, PodUID: in.PodUID, ContainerID: "src", Image: image, ObservedImage: surge.ImmutableImage(image), OpenClawSourceSHA: build, RuntimeFingerprint: strings.Repeat("1", 64), LaunchFingerprint: strings.Repeat("2", 64)}
	dst := src
	dst.GatewayID, dst.PodUID, dst.ContainerID = target, "replacement", "dst"
	dst.Image = repo + ":target@sha256:" + strings.Repeat("d", 64)
	dst.ObservedImage = surge.ImmutableImage(dst.Image)
	dst.RuntimeFingerprint = strings.Repeat("3", 64)
	if qualifySharedMove(ctx, req, state, src, dst) != errQualificationBuild {
		return errors.New("mismatched runtime admitted")
	}
	dst.RuntimeFingerprint = src.RuntimeFingerprint
	return qualifySharedMove(ctx, req, state, src, dst)
}

func qualifyForwardRecovery(root platformstate.GatewayRoot, a platformstate.GatewayAssignment, u platformstate.PlatformUserRecord, in SharedRepair, q qualificationRepair, repo, tag, build string) error {
	root.DesiredRelease = q.desired
	root.LatestRelease = q.desired
	payload := map[string]any{"imageRepository": repo, "imageTag": tag, "openclawSourceSha": build}
	source := surge.SurgePod{UID: in.PodUID, Ready: true, GatewayContainerRunning: true, Image: in.GatewayImage, ObservedGatewayImage: q.receipt.GatewayImageID}
	target := source
	target.UID = "surge"
	target.Ready = false
	repair := platformstate.OperationRecord{ID: in.AttemptID, Kind: "restart-gateway", Status: "succeeded", Input: map[string]any{"gatewayId": root.GatewayID, "sourceRecovery": map[string]any{"payload": payload}}, SourceRuntimeRecovery: map[string]any{"gatewayId": root.GatewayID, "podUid": q.receipt.PodUID, "installedImage": map[string]any{"podUid": q.receipt.PodUID, "gatewayImageId": q.receipt.GatewayImageID}, "managementHealth": map[string]any{"health": q.receipt.Healthy, "attemptId": q.receipt.AttemptID}, "release": map[string]any{"operationId": "roll", "release": q.desired}}}
	origin, completed := "operator", int64(123)
	timeout := fmt.Sprintf("roll of %s to %s did not converge within 2700000ms — last status: converging r1 → r2", root.GatewayID, tag)
	roll := platformstate.OperationRecord{ID: "roll", Kind: "rollout", Status: "failed", Origin: &origin, CreatedBy: &repair.ID, CompletedAt: &completed, Error: &timeout, Steps: []any{map[string]any{"name": "release-roll", "status": "failed", "error": timeout}}, Input: map[string]any{"gatewayId": root.GatewayID, "targetRelease": q.desired, "imageRepository": repo, "imageTag": tag}}
	rel := platformstate.GatewayRelease{GatewayID: root.GatewayID, Release: q.desired, CreatedBy: repair.ID, Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload)}
	e := surge.RecoveryEvidence{Root: root, Source: source, Target: target, Release: rel, HealthyBuild: build, Rollout: roll, Recovery: repair}
	if e.Matches() {
		return errors.New("expired rollout continued without custody")
	}
	id := "surge-" + root.GatewayID + "-" + target.UID
	a.State = "quiescing"
	a.UpdatedByOperationID = &id
	a.SharedSurgeForwardRecovery = map[string]any{"operationId": id, "targetPodUid": target.UID, "receivingPodUid": target.UID}
	u.Fences.Migration = map[string]any{"state": "moving", "operationId": id}
	e.Owners = map[string]platformstate.PlatformUserRecord{a.UID: u}
	e.Assignments = []platformstate.GatewayAssignment{a}
	if !e.Matches() {
		return errors.New("timed-out rollout failed to adopt exact forward custody")
	}
	a.SharedSurgeForwardRecovery["receivingPodUid"] = "wrong"
	if e.Matches() {
		return errors.New("wrong receiving pod adopted forward custody")
	}
	return nil
}
