package controller

import (
	"context"
	"fmt"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
)

// drainSharedChain records one completed drain per hop, alternating between a
// live move and a rebuild, and leaves the owner serving on the last gateway.
func drainSharedChain(t *testing.T, ctx context.Context, db *platformstate.Store, uid, slug string, epoch int, at int64, route ...string) []string {
	t.Helper()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var ids []string
	for i, to := range route[1:] {
		from, source, start := route[i], epoch+i, at+int64(i)*10
		id := fmt.Sprintf("chain-%d-%s", source, uid)
		input := map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to, "source": adminapi.SharedDrainMove(platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Epoch: source}, to, 0).Source}
		op := map[string]any{
			"id": id, "kind": "migrate-user", "origin": "automatic", "status": "succeeded", "createdAt": start, "startedAt": start + 1,
			"cutoverCommittedAt": start + 2, "completedAt": start + 3, "schedulerHandoffReleased": true,
			"createdBy": "glm-controller-placement-policy", "inputUid": uid, "gatewayId": to, "input": input, "steps": []any{},
			"schedulerHandoff": map[string]any{"forwardRecovery": map[string]any{"schemaVersion": 1, "phase": "source-flushed", "sourceEpoch": source}},
			"output":           map[string]any{"sharedMoveVersion": "1"},
		}
		if i%2 == 1 {
			input["durableRebuild"], input["expectedSourceEpoch"], input["plannedSharedRestore"] = true, source, map[string]any{"targetPodUid": "new-pod"}
			op["schedulerHandoff"], op["output"] = map[string]any{}, map[string]any{"sharedRebuildVersion": "1", "phase": "complete"}
		}
		check(db.Journal.CreateOperation(ctx, op))
		ids = append(ids, id)
	}
	last := len(ids) - 1
	served := at + int64(last)*10 + 2
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture.shared-chain"}, func(tx *platformstate.Store) error {
		rows, err := tx.Gateways.ListAssignmentsForUID(ctx, uid)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if err := tx.Gateways.DeleteAssignment(ctx, row.GatewayID, uid, nil); err != nil {
				return err
			}
		}
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: route[len(route)-1], UID: uid, Slug: slug, Epoch: epoch + len(ids), State: "serving", Source: "migrate-user", CreatedAt: served, UpdatedAt: served, UpdatedByOperationID: &ids[last]}); err != nil {
			return err
		}
		return tx.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": route[len(route)-1], "gatewayAssignedAt": served}}, nil)
	}))
	return ids
}

// requireSharedChain proves a three-drain chain is accepted only while every
// link is intact. frozen must evaluate the return from current database state.
func requireSharedChain(t *testing.T, ctx context.Context, db *platformstate.Store, ids []string, frozen func() (bool, error)) {
	t.Helper()
	want := func(label string, expect bool) {
		t.Helper()
		if got, err := frozen(); err != nil || got != expect {
			t.Fatalf("%s: frozen return is %v, want %v: %v", label, got, expect, err)
		}
	}
	want("unbroken chain", true)
	middle, err := db.Journal.GetOperation(ctx, ids[1])
	if err != nil {
		t.Fatal(err)
	}
	skipped, rerouted := map[string]any{}, map[string]any{}
	for k, v := range middle.Input {
		skipped[k], rerouted[k] = v, v
	}
	skipped["expectedSourceEpoch"], rerouted["fromGatewayId"] = 99, "shared-elsewhere"
	for _, tc := range []struct {
		label       string
		patch, undo map[string]any
	}{
		{"missing epoch", map[string]any{"input": skipped}, map[string]any{"input": middle.Input}},
		{"different source gateway", map[string]any{"input": rerouted}, map[string]any{"input": middle.Input}},
		{"operator move", map[string]any{"origin": "operator"}, map[string]any{"origin": "automatic"}},
		{"unreleased schedule", map[string]any{"schedulerHandoffReleased": false}, map[string]any{"schedulerHandoffReleased": true}},
		{"failed move", map[string]any{"status": "failed"}, map[string]any{"status": "succeeded"}},
		{"cutover before the prior move ended", map[string]any{"cutoverCommittedAt": *middle.CutoverCommittedAt - 10}, map[string]any{"cutoverCommittedAt": *middle.CutoverCommittedAt}},
	} {
		if err := db.Journal.PatchOperation(ctx, ids[1], tc.patch, nil); err != nil {
			t.Fatal(err)
		}
		want(tc.label, false)
		if err := db.Journal.PatchOperation(ctx, ids[1], tc.undo, nil); err != nil {
			t.Fatal(err)
		}
	}
	want("restored chain", true)
}
