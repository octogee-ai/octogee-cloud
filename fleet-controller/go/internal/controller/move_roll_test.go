package controller

import (
	"context"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func testRollUnderRunningMove(t *testing.T, db *platformstate.Store, op platformstate.OperationRecord) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var state migration.MoveState
	readMove := func() error {
		return db.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "test.read-move"}, func(tx *platformstate.Store) error {
			var err error
			state, err = migration.ReadMove(ctx, tx, op)
			return err
		})
	}
	check(readMove())
	id := state.Request.From
	before, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	tag := "ccccccc-oc2026.12.15@sha256:" + strings.Repeat("3", 64)
	payload := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": tag, "gatewayEdgeImage": map[string]any{"imageRepository": "reg/gateway-edge", "imageTag": tag}}
	source := before.DesiredRelease
	next, err := db.Gateways.AppendRelease(ctx, platformstate.AppendGatewayReleaseInput{GatewayID: id, ExpectedLatestRelease: before.LatestRelease, CreatedAt: 1, CreatedBy: "operator", SourceRelease: &source, Payload: payload, PayloadHash: helm.CanonicalFingerprint(payload), Activate: true, UpdatedBy: "operator"})
	check(err)
	rel, err := db.Gateways.GetRelease(ctx, id, next)
	check(err)
	runner := &captureHelm{}
	d := deploymentReconciler{store: db, runner: runner, namespace: "ns", chart: "/test", chartFP: "fingerprint",
		beforeWrite: func(context.Context, platformstate.GatewayRoot) error { return nil },
		record:      func(context.Context, platformstate.GatewayRoot, helm.UpsertInstanceOpts, bool) error { return nil }}
	one := 1
	installed := &helm.HelmInstance{GatewayID: id, Image: helm.ImageSpec{Repository: "reg/octogee-gateway", Tag: "build"}, Replicas: &one}
	pass := func() error {
		root, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		return d.reconcilePod(ctx, *root, rel, installed, nil, false)
	}
	if err := readMove(); err == nil {
		t.Fatal("move admitted a gateway whose desired release is not live")
	}
	if err := pass(); err != nil || len(runner.writes) != 1 || runner.writes[0].ImageTag != tag {
		t.Fatalf("roll held by the running move it blocks: %v, %d writes", err, len(runner.writes))
	}
	setRelease := func(desired, live int) {
		root, err := db.Gateways.GetRoot(ctx, id)
		check(err)
		check(db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredRelease": desired, "liveRelease": live}, &platformstate.GatewayRootFence{Revision: root.Revision}))
	}
	setRelease(next, next)
	if err := readMove(); err != nil || state.Request.FromRelease != next {
		t.Fatalf("move refused the rolled gateway once live: %v, release %d", err, state.Request.FromRelease)
	}
	setRelease(source, source)
	check(readMove())
}
