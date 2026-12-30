package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

var errSharedMount = errors.New("shared mount agent store or assignment is inconsistent")

// A config.patch alone does not initialize an agent. Land any recorded identities
// before agents.create, then prove the resulting stores before enabling routing.
// Report against the original assignment so a concurrent move fences this writer.
func (l *LifecycleService) registerSharedAgents(ctx context.Context, snap *BrokerUserSnapshot, entries []map[string]any, ids []string, heldCurrent func() error) (result error) {
	stage := "anchor-read"
	defer func() { l.mountFailure(stage, result) }()
	raw, err := os.ReadFile(l.OpenClawConfig)
	if err != nil {
		return err
	}
	var config map[string]any
	if json.Unmarshal(raw, &config) != nil || config == nil {
		return errSharedMount
	}
	db := asMap(config["database"])
	engine := asMap(asMap(db["families"])["agent"])["engine"]
	if engine == nil {
		engine = db["engine"]
	}
	check := ctx.Err
	if heldCurrent != nil {
		if engine != "postgres" || !disklessScope(snap, snap.RestoreWorkspaceCommits) {
			return errSharedMount
		}
		check = heldCurrent
	}
	if engine != "postgres" {
		stage = "agent-create"
		return l.registerMountAgents(ctx, snap.Slug, entries, check, nil)
	}

	broker := l.Broker.Base
	request := fleetbroker.ReadAgentAnchorsInput{Slug: snap.Slug, UID: snap.UID}
	if heldCurrent == nil {
		request = projectMountRead(snap)
	}
	recorded, err := broker.ReadAgentAnchors(ctx, request)
	if err != nil {
		return err
	}
	if heldCurrent == nil {
		if err := checkProjectGenerations(snap, recorded); err != nil {
			return err
		}
	}
	as := recorded.Assignment
	if as == nil || as.UID != snap.UID || as.State != "serving" || as.Epoch < 0 || as.RestorePending || recorded.Migration != nil || recorded.Anchors == nil {
		return errSharedMount
	}

	ops := l.mountAnchorOps
	root := runtimerestore.OpenClawStateRoot(l.LookupEnv)
	known := map[string]fleetbroker.AgentAnchor{}
	var expected []fleetbroker.AgentAnchor
	for _, a := range recorded.Anchors {
		if _, selected := slices.BinarySearch(ids, a.AgentID); !selected {
			continue
		}
		if _, dup := known[a.AgentID]; dup || !runtimerestore.IsAgentAnchorValid(a) {
			return errSharedMount
		}
		known[a.AgentID] = a
		expected = append(expected, a)
	}
	if heldCurrent != nil {
		// Same-build recovery may only reattach the broker's existing stores.
		if int64(as.Epoch) != snap.RestoreAuthority.AssignmentEpoch || len(expected) != len(ids) {
			return errSharedMount
		}
		if err := check(); err != nil {
			return err
		}
	}
	verified := map[string]fleetbroker.AgentAnchor{}
	verify := func(ctx context.Context, a fleetbroker.AgentAnchor) error {
		if prev, ok := known[a.AgentID]; (ok && prev != a) || !runtimerestore.IsAgentAnchorValid(a) {
			return errSharedMount
		}
		if prev, ok := verified[a.AgentID]; ok && prev == a {
			return nil
		}
		if err := runtimerestore.VerifyAgentAnchorInPostgres(ctx, ops, a); err != nil {
			return err
		}
		verified[a.AgentID] = a
		return nil
	}
	existing, err := runtimerestore.ReadLocalAgentAnchors(ctx, ops, root, ids)
	if err != nil {
		return err
	}
	existingByID := make(map[string]fleetbroker.AgentAnchor, len(existing))
	for _, a := range existing {
		if err := verify(ctx, a); err != nil {
			return err
		}
		known[a.AgentID] = a
		existingByID[a.AgentID] = a
	}
	if heldCurrent != nil && slices.Contains(l.Runtime.MountedUsers(), snap.Slug) {
		// A replay can verify an existing mount, never repair it in place.
		if len(existing) != len(ids) {
			return errSharedMount
		}
		return check()
	}
	landed, _, err := runtimerestore.LandAgentAnchors(ctx, ops, root, expected, verify)
	if err != nil {
		return err
	}
	landedSet := make(map[string]bool, len(landed))
	for _, id := range landed {
		landedSet[id] = true
	}
	for _, a := range expected {
		if landedSet[a.AgentID] {
			continue
		}
		if prev, ok := existingByID[a.AgentID]; ok && prev == a {
			continue
		}
		local, err := ops.ReadPostgresAgentAnchor(ctx, runtimerestore.AgentStorePath(root, a.AgentID))
		if err != nil {
			return err
		}
		if local == nil || local.StoreID != a.StoreID || local.Schema != a.Schema {
			return errSharedMount
		}
	}
	stage = "agent-create"
	if heldCurrent == nil {
		if _, err := l.projectRoster(ctx, snap, recorded, false); err != nil {
			return err
		}
	}
	if err := l.registerMountAgents(ctx, snap.Slug, entries, check, nil); err != nil {
		return err
	}
	stage = "anchor-report"
	observed, err := runtimerestore.ReadLocalAgentAnchors(ctx, ops, root, ids)
	if err != nil {
		return err
	}
	if len(observed) != len(ids) {
		return errSharedMount
	}
	for _, a := range observed {
		if err := verify(ctx, a); err != nil {
			return err
		}
	}
	if err := check(); err != nil {
		return err
	}
	var births map[string]string
	if heldCurrent == nil {
		births, err = l.projectStoreBirths(ctx, root, snap, observed, recorded.Anchors)
		if err != nil {
			return err
		}
	}
	return broker.ReportAgentAnchors(ctx, fleetbroker.ReportAgentAnchorsInput{
		ProjectStoreBirths: births,
		UID:                snap.UID, Slug: snap.Slug, AssignmentState: as.State, AssignmentEpoch: &as.Epoch,
		Anchors: observed, ConfiguredAgentIDs: ids,
	})
}

// Only fixed stage identifiers are eligible for forwarding to the disposable
// Kind report. Never include a remote response, customer identifier or error text.
func (l *LifecycleService) mountFailure(stage string, err error) {
	if stage == "" || err == nil {
		return
	}
	category := "failed"
	if e, ok := errors.AsType[*fleetbroker.HTTPError](err); ok && e.Status >= 400 && e.Status <= 599 {
		category = fmt.Sprintf("http-%d", e.Status)
	} else if e, ok := errors.AsType[*OpenclawWireError](err); ok {
		switch e.Code {
		case "invalid-patch", "hash-mismatch", "invalid-response", "rpc-error":
			category = e.Code
		}
	} else if errors.Is(err, context.DeadlineExceeded) {
		category = "timeout"
	}
	l.Log("[native-mount] " + stage + " " + category)
}
