package controller

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func settledSharedRoot() platformstate.GatewayRoot {
	live := 3
	return platformstate.GatewayRoot{GatewayID: "shared-a", GatewayClass: "shared", DesiredStatus: "running", DesiredRelease: 3, LiveRelease: &live}
}

func TestSharedStateCleanupRunsOnlyOnSettledSharedGateways(t *testing.T) {
	owner, older := "uid-1", 2
	for name, mutate := range map[string]func(*platformstate.GatewayRoot){
		"isolated":       func(r *platformstate.GatewayRoot) { r.GatewayClass = "isolated" },
		"owned":          func(r *platformstate.GatewayRoot) { r.OwnerUID = &owner },
		"draining":       func(r *platformstate.GatewayRoot) { r.DesiredStatus = "draining" },
		"retiring":       func(r *platformstate.GatewayRoot) { r.RetirementClaim = map[string]any{"operationId": "op"} },
		"restarting":     func(r *platformstate.GatewayRoot) { r.RuntimeRestartFence = map[string]any{"operationId": "op"} },
		"rolling":        func(r *platformstate.GatewayRoot) { r.LiveRelease = &older },
		"never deployed": func(r *platformstate.GatewayRoot) { r.LiveRelease = nil },
	} {
		root := settledSharedRoot()
		mutate(&root)
		if sharedStateSettled(root) {
			t.Errorf("%s: cleanup admitted", name)
		}
	}
	if !sharedStateSettled(settledSharedRoot()) {
		t.Fatal("settled shared gateway refused")
	}
}

func TestSharedStateCleanupDropsNothingWithoutOneReportingPod(t *testing.T) {
	ready := surge.SurgePod{UID: "pod-1", Name: "gw-0", PodIP: "10.0.0.1", Ready: true, GatewayContainerRunning: true}
	reported := surge.PodStateStore{StoreID: "11111111-2222-3333-4444-555555555555", Schema: "octogee_state_live"}
	for name, tc := range map[string]struct {
		pods    []surge.SurgePod
		podsErr error
		liveErr error
	}{
		"zero pods":          {},
		"surge pod":          {pods: []surge.SurgePod{ready, {UID: "pod-2", Name: "gw-1", PodIP: "10.0.0.2", Ready: true}}},
		"pod not ready":      {pods: []surge.SurgePod{{UID: "pod-1", PodIP: "10.0.0.1"}}},
		"unstable pod set":   {podsErr: errors.New("waiting for a stable pod set")},
		"pod not answering":  {pods: []surge.SurgePod{ready}, liveErr: errors.New("connection refused")},
		"store not reported": {pods: []surge.SurgePod{ready}, liveErr: errors.New("pod does not report its state store")},
	} {
		t.Run(name, func(t *testing.T) {
			c := &sharedStateCleanup{
				now:  time.Now,
				pods: func(context.Context, string) ([]surge.SurgePod, error) { return tc.pods, tc.podsErr },
				live: func(context.Context, surge.SurgePod) (surge.PodStateStore, error) { return reported, tc.liveErr },
				connect: func(context.Context, string) (*pgx.Conn, error) {
					t.Fatal("cleanup reached the store")
					return nil, nil
				},
			}
			if err := c.gateway(t.Context(), settledSharedRoot()); err == nil {
				t.Fatal("expected the observation to refuse cleanup")
			}
		})
	}
}

func TestSharedStateCleanupRequiresTheReportedStoreAmongTheGatewaySchemas(t *testing.T) {
	c := &sharedStateCleanup{now: time.Now}
	live := surge.PodStateStore{StoreID: "11111111-2222-3333-4444-555555555555", Schema: "octogee_state_live"}
	for name, schemas := range map[string][]sharedStateSchema{
		"absent":         {},
		"other store id": {{Name: live.Schema, StoreID: "99999999-2222-3333-4444-555555555555", CreatedAt: 1}},
		"other schema":   {{Name: "octogee_state_other", StoreID: live.StoreID, CreatedAt: 1}},
	} {
		if pick, err := c.pickOrphan(t.Context(), schemas, live); err == nil || pick != nil {
			t.Errorf("%s: expected refusal, got %v %v", name, pick, err)
		}
	}
}
