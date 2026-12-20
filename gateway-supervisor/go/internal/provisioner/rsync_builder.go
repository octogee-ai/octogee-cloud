package provisioner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

type builderHandoff struct {
	fleetbroker.AgentAnchorMigration
	UID                string                    `json:"uid"`
	Slug               string                    `json:"slug"`
	GatewayID          string                    `json:"gatewayId"`
	TargetPodUID       string                    `json:"targetPodUid"`
	AttemptID          string                    `json:"transferAttemptId"`
	SystemConfigCommit string                    `json:"systemConfigCommit"`
	Anchors            []fleetbroker.AgentAnchor `json:"anchors"`
}

var (
	commitSHA                    = regexp.MustCompile("^[a-f0-9]{40}$")
	errPreparePrelaunchPreparing = fmt.Errorf("%w: prelaunch preparing", errRefuseStage)
	errPrepareGateStarting       = fmt.Errorf("%w: gate starting", errRefuseStage)
	errPrepareHydrateUnavailable = fmt.Errorf("%w: hydrate unavailable", errRefuseStage)
	errPrepareNotReleased        = fmt.Errorf("%w: readiness not released", errRefuseStage)
)

func (m *MigrationHTTPState) syncPrepareFailure(err error) {
	switch {
	case errors.Is(err, errPreparePrelaunchPreparing):
		m.syncFailure("prepare-prelaunch-preparing", err)
	case errors.Is(err, errPrepareGateStarting):
		m.syncFailure("prepare-gate-starting", err)
	case errors.Is(err, errPrepareHydrateUnavailable):
		m.syncFailure("prepare-hydrate-unavailable", err)
	case errors.Is(err, errPrepareNotReleased):
		m.syncFailure("prepare-not-released", err)
	default:
		m.syncFailure("prepare", errRefuseStage)
	}
}

type builderAdmission struct {
	projectSnapshot     *BrokerUserSnapshot
	githubCheckoutReady map[string]string
	preserve            bool
	resumeSource        bool
	claim               identity.UserClaimRecord
	req                 surgeopenclaw.MigrationRequest
	held                bool
	owner               string
	attempt             string
}

func (m *MigrationHTTPState) builderAdmission(ctx context.Context, scope transferScope, c transferClaim) (*builderAdmission, error) {
	return m.checkBuilder(ctx, scope, c, false)
}
func (m *MigrationHTTPState) checkBuilder(ctx context.Context, scope transferScope, c transferClaim, reserve bool) (*builderAdmission, error) {
	if m.finalCandidate == nil || m.ProcessGate == nil || m.ReadinessGate == nil || m.Lifecycle == nil || !m.Lifecycle.IsConfiguredUser(scope.slug) || m.Lifecycle.Broker == nil || m.Lifecycle.Broker.Base == nil || m.Runtime == nil || m.LookupEnv == nil || scope.mode == "final" && c.roster.Migration == nil || c.roster.SharedToShared || c.roster.BuilderToShared {
		return nil, errRefuseStage
	}
	claim, err := m.freshClaim(scope.slug)
	if err != nil || claim.OverlayAppliedAt == nil || claim.ClaimedAt != c.builderClaimedAt || claim.OwnerUID != c.custody.UID || c.custody.GatewayID != m.GatewayID || c.custody.PodUID != m.LookupEnv("POD_UID") || c.custody.MigrationID != scope.migration || !c.custody.Valid() {
		return nil, errRefuseStage
	}
	gate, err := m.ProcessGate.Read()
	if err != nil || gate == nil || gate.PodUID != c.custody.PodUID {
		return nil, errRefuseStage
	}
	r := surgeopenclaw.MigrationRequest{Slug: scope.slug, TargetPodUID: c.custody.PodUID, MigrationID: scope.migration}
	unreserved := gate.Role == "normal" && gate.Mode == "held" && gate.Phase == "held" && !gate.PrelaunchPreparing && gate.TerminalTarget == nil
	switch {
	case gate.Role == "target":
		if !matchesFresh(*gate, r) || gate.Mode == "held" && gate.Phase != "held" || gate.Mode == "permitted" && gate.Phase != "running" {
			return nil, errRefuseStage
		}
	case unreserved:
		if !reserve {
			return nil, errRefuseStage
		}
	case gate.Role == "normal" && gate.Mode == "permitted" && gate.Phase == "running" && (gate.TerminalTarget == nil || matchesFresh(*gate, r)):
		if ready, e := m.ReadinessGate.Released(); e != nil || !ready {
			return nil, errPrepareNotReleased
		}
	case gate.Role == "normal" && gate.Mode == "held" && gate.Phase == "held" && gate.PrelaunchPreparing:
		return nil, errPreparePrelaunchPreparing
	case gate.Role == "normal" && gate.Mode == "permitted" && gate.Phase == "starting":
		return nil, errPrepareGateStarting
	default:
		return nil, errRefuseStage
	}
	projected, err := sysconfiglease.IsSystemConfigRuntimeProjection(m.OpenClawDir, scope.slug)
	if err != nil || !projected {
		return nil, errRefuseStage
	}
	assigned, err := m.Lifecycle.Broker.Base.AssignmentRoster(ctx)
	if err != nil || slices.ContainsFunc(assigned, func(a fleetbroker.AssignmentRosterEntry) bool { return a.UID == claim.OwnerUID }) {
		return nil, errRefuseStage
	}
	if unreserved {
		// Only the supervisor may reserve a proven unassigned target.
		if m.stillCurrent(scope, false, c)(ctx) != nil {
			return nil, errRefuseStage
		}
		if _, err := m.freshCommand(ctx, r, "hydrate"); err != nil {
			return nil, errPrepareHydrateUnavailable
		}
		return m.builderAdmission(ctx, scope, c)
	}
	return &builderAdmission{claim: *claim, req: r, held: gate.Mode == "held"}, nil
}

func (m *MigrationHTTPState) builderReceipt(ctx context.Context, p transferRequest, c transferClaim, commit string) (builderHandoff, error) {
	b, err := m.builderAdmission(ctx, p.transferScope, c)
	if err != nil || b.held || !HasMountedMarker(filepath.Join(m.OpenClawDir, "customers"), p.slug) || p.attemptID == "" || len(c.roster.Anchors) == 0 || !commitSHA.MatchString(commit) {
		return builderHandoff{}, errRefuseStage
	}
	if err := m.stillCurrent(p.transferScope, false, c)(ctx); err != nil {
		return builderHandoff{}, err
	}
	return builderHandoff{AgentAnchorMigration: *c.roster.Migration, UID: b.claim.OwnerUID, Slug: p.slug, GatewayID: m.GatewayID, TargetPodUID: b.req.TargetPodUID, AttemptID: p.attemptID, SystemConfigCommit: commit, Anchors: c.roster.Anchors}, nil
}

func (m *MigrationHTTPState) ackPath() (string, error) {
	file := filepath.Join(m.OpenClawDir, ".builder-handoff.json")
	return file, runtimerestore.AssertUserStorePath(m.OpenClawDir, file)
}

func (m *MigrationHTTPState) recordBuilderHandoff(ctx context.Context, p transferRequest, c transferClaim) (builderHandoff, error) {
	if m.finalCandidate == nil {
		return builderHandoff{}, errRefuseStage
	}
	if err := m.stillCurrent(p.transferScope, false, c)(ctx); err != nil {
		return builderHandoff{}, err
	}
	rev, err := sysconfig.EnsureBuilderHandoffSystemConfigCommit(p.slug, sysconfig.RestoreOptions{OpenClawDir: m.OpenClawDir, LookupEnv: m.LookupEnv, Broker: m.Lifecycle.Gitea, GitExec: m.finalCandidate.git})
	if err != nil {
		m.syncFailure("commit", err)
		return builderHandoff{}, err
	}
	ack, err := m.builderReceipt(ctx, p, c, rev)
	if err != nil {
		return builderHandoff{}, err
	}
	file, err := m.ackPath()
	if err != nil {
		return builderHandoff{}, err
	}
	if err := writeReceipt(file, ack); err != nil {
		return builderHandoff{}, err
	}
	dir, err := os.Open(m.OpenClawDir)
	if err != nil {
		return builderHandoff{}, err
	}
	if err := errors.Join(dir.Sync(), dir.Close()); err != nil {
		return builderHandoff{}, err
	}
	return ack, nil
}

func (m *MigrationHTTPState) replayBuilderHandoff(ctx context.Context, p transferRequest) (builderHandoff, error) {
	var ack builderHandoff
	file, err := m.ackPath()
	if err != nil {
		return ack, err
	}
	if err := readReceipt(file, &ack); err != nil {
		return ack, err
	}
	if ack.MigrationID != p.migration || ack.Slug != p.slug || ack.AttemptID != p.attemptID || ack.GatewayID != m.GatewayID || ack.TargetPodUID != m.LookupEnv("POD_UID") {
		return builderHandoff{}, os.ErrNotExist
	}
	c, err := m.transferClaim(ctx, p.transferScope, false)
	if err != nil {
		return builderHandoff{}, err
	}
	expected, err := m.builderReceipt(ctx, p, c, ack.SystemConfigCommit)
	if err != nil {
		return builderHandoff{}, err
	}
	if !reflect.DeepEqual(expected, ack) {
		return builderHandoff{}, os.ErrNotExist
	}
	if err := m.checkBuilderArchive(ctx, p, c, m.stillCurrent(p.transferScope, false, c)); err != nil {
		return builderHandoff{}, err
	}
	return ack, nil
}

// The Builder ACK is persisted before the final archive rename. A crash
// between the two leaves a valid receipt but an incomplete handoff. Do not
// publish it or change files on a read. A signed retry of the same attempt
// can finish the mount and archive the detached data.
func (m *MigrationHTTPState) checkBuilderArchive(ctx context.Context, p transferRequest, c transferClaim, current func(context.Context) error) error {
	tx, err := m.pendingPublication(ctx, p.transferScope, c, current)
	if err != nil {
		return err
	}
	if tx == nil || tx.Retained == nil {
		return nil
	}
	if tx.Phase != "mounted" || tx.Attempt == "" || tx.Attempt != p.attemptID || tx.checkRetained(ctx, filepath.Join(tx.dir, "previous")) != nil {
		return errRefuseStage
	}
	return os.ErrNotExist
}

func (p transferRequest) ack(w http.ResponseWriter, a builderHandoff) {
	writeJSON(w, 200, map[string]any{"migrationId": p.migration, "slug": p.slug, "imported": true, "builderHandoff": a})
}

func (m *MigrationHTTPState) builderControl(w http.ResponseWriter, r *http.Request, p transferRequest) bool {
	_, required := p.body["acknowledgeBuilderHandoff"]
	_, only := p.body["readBuilderHandoffOnly"]
	if !required && !only {
		return false
	}
	if p.body["acknowledgeBuilderHandoff"] != true || only && p.body["readBuilderHandoffOnly"] != true || m.Lifecycle == nil || !m.Lifecycle.IsConfiguredUser(p.slug) || p.mode != "final" || p.body["configTransferMode"] == UserSystemConfigTransfer || p.attemptID == "" {
		writeJSON(w, 400, map[string]string{"error": "invalid Builder handoff request"})
		return true
	}
	if !only {
		return false
	}
	if !m.transferMu.TryLock() {
		busyImport(w)
		return true
	}
	defer m.transferMu.Unlock()
	if prior := m.rsyncAttempts[p.transferScope]; prior.ID != "" && prior.ID != p.attemptID {
		writeJSON(w, 404, map[string]string{"error": "superseded transfer attempt"})
		return true
	}
	ack, err := m.replayBuilderHandoff(r.Context(), p)
	if err == nil {
		p.ack(w, ack)
		return true
	}
	status := 409
	if errors.Is(err, os.ErrNotExist) {
		status = 404
	}
	writeJSON(w, status, map[string]string{"error": "Builder handoff acknowledgment unavailable"})
	return true
}

var errBuilderPending = errors.New("builder handoff pending")

// A failed confirmation after the runtime commit can only be resumed
// on the exact persisted attempt. Do not advertise ordinary refusals,
// partial installs, or stale custody as retryable.
func (d *sharedDelivery) publishImport(ctx context.Context, landing string, expedited bool) error {
	err := d.publish(ctx, landing, expedited)
	if err != nil && !errors.Is(err, errRefuseStage) && d.builder != nil && d.builder.preserve &&
		d.tx != nil && d.tx.Preserve && d.tx.Expedited == expedited && d.tx.Attempt != "" && d.tx.Attempt == d.builder.attempt &&
		(d.tx.Phase == "applied" && errors.Is(err, errUnconfirmed) || d.tx.Phase == "mounted") &&
		d.current(ctx) == nil {
		return errors.Join(errBuilderPending, err)
	}
	return err
}

func failedImport(w http.ResponseWriter, err error) {
	for _, named := range []error{errBuilderPending, errSharedAccountAllowlist} {
		if errors.Is(err, named) {
			writeJSON(w, http.StatusConflict, map[string]string{"error": named.Error()})
			return
		}
	}
	busyImport(w)
}

// A signed retry may finish an interrupted admission for the exact persisted
// attempt. Receipt-only reads above must never change process or disk state.
func (m *MigrationHTTPState) retryBuilder(ctx context.Context, p transferRequest) (builderHandoff, error) {
	if prior := m.rsyncAttempts[p.transferScope]; prior.ID != "" && prior.ID != p.attemptID {
		return builderHandoff{}, errRefuseStage
	}
	d, err := m.openSharedDelivery(ctx, p.transferScope, m.finalCandidate.ops)
	if err != nil || d.tx == nil || d.builder == nil || d.tx.Attempt != p.attemptID || d.tx.Preserve != (p.body["preserveSource"] == true) || d.tx.Expedited != (p.body["loadStrategy"] == "expedited") {
		return builderHandoff{}, errRefuseStage
	}
	d.builder.attempt = p.attemptID
	d.builder.preserve = d.tx.Preserve
	if err = d.publishImport(ctx, "", d.tx.Expedited); err != nil {
		return builderHandoff{}, err
	}
	return m.replayBuilderHandoff(ctx, p)
}

type provisioningBuilder struct{ owner *identity.UserClaimRecord }

func (*provisioningBuilder) Error() string { return "isolated source still provisioning" }

// A resumed Builder can publish an updated project roster while its mount
// is still verifying channels. Wait once, before collecting any export
// paths. Subsequent checks must still fail immediately if work restarts.
func (m *MigrationHTTPState) initialExportClaim(ctx context.Context, scope transferScope) (transferClaim, error) {
	first, err := m.transferClaim(ctx, scope, true)
	busy, ok := err.(*provisioningBuilder)
	if !ok {
		return first, err
	}
	wait, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if m.Log != nil {
		m.Log("[native-sync] waiting for source provisioning")
	}
	for m.Runtime.ActiveProvisioning() != 0 {
		if err := sleepCtx(wait, 50*time.Millisecond); err != nil {
			return transferClaim{}, err
		}
	}
	current, err := m.transferClaim(wait, scope, true)
	if err != nil {
		return transferClaim{}, err
	}
	owner, err := m.freshClaim(scope.slug)
	if err != nil || !reflect.DeepEqual(owner, busy.owner) || current.builderClaimedAt != owner.ClaimedAt ||
		!current.custody.Equal(first.custody) || current.assignmentState != first.assignmentState || wait.Err() != nil {
		return transferClaim{}, staleSource
	}
	return current, nil
}

// An isolated authority returns a roster without a shared assignment. Bind
// the independent source assignment, retained overlay and supervisor state
// for every read, including rollback after the migration fence is lifted.
func (m *MigrationHTTPState) bindBuilderSource(ctx context.Context, scope transferScope, c *transferClaim) error {
	owner, err := m.freshClaim(scope.slug)
	if err != nil || owner.OwnerUID != c.custody.UID || owner.OverlayAppliedAt == nil || m.Runtime == nil {
		return staleSource
	}
	if m.Runtime.ActiveProvisioning() != 0 {
		if scope.mode == "keys" && c.assignmentState == "serving" && c.custody.Epoch != nil {
			return &provisioningBuilder{owner}
		}
		return staleSource
	}
	c.builderClaimedAt = owner.ClaimedAt
	req := surgeopenclaw.MigrationRequest{MigrationID: scope.migration, Slug: scope.slug, TargetPodUID: c.custody.PodUID}
	s, err := m.processCommand(ctx, req, "status")
	if err != nil {
		return err
	}
	if s.Role == "source" {
		req.TargetPodUID = s.TargetPodUID
		if !heldSourceFor(s, req) || req.TargetPodUID == "" {
			return staleSource
		}
		c.heldFor = req.TargetPodUID
		return nil
	}
	if s.Role != "normal" || s.Phase != "running" || s.Mode != "permitted" || scope.mode == "final" && c.assignmentState != "quiescing" {
		return staleSource
	}
	return nil
}
