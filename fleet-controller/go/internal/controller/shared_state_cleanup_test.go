package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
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
		"unstable pod set":   {podsErr: fmt.Errorf("%w: waiting for a stable pod set", errUnstablePodSet)},
		"pod not answering":  {pods: []surge.SurgePod{ready}, liveErr: errors.New("connection refused")},
		"store not reported": {pods: []surge.SurgePod{ready}, liveErr: errors.New("pod does not report its state store")},
	} {
		t.Run(name, func(t *testing.T) {
			var logs []string
			c := &sharedStateCleanup{
				now:  time.Now,
				log:  func(line string) { logs = append(logs, line) },
				pods: func(context.Context, string) ([]surge.SurgePod, error) { return tc.pods, tc.podsErr },
				live: func(context.Context, surge.SurgePod) (surge.PodStateStore, error) { return reported, tc.liveErr },
				connect: func(context.Context, string) (*pgx.Conn, error) {
					t.Fatal("cleanup reached the store")
					return nil, nil
				},
			}
			for range 3 {
				if err := c.gateway(t.Context(), settledSharedRoot()); err != nil {
					t.Fatalf("expected a quiet skip, got %v", err)
				}
			}
			if len(logs) != 1 || !strings.Contains(logs[0], "shared-a: skipped") {
				t.Fatalf("expected one log line for three passes, got %q", logs)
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
		if pick, _, err := c.pickOrphan(t.Context(), "shared-a", schemas, live); err == nil || pick != nil {
			t.Errorf("%s: expected refusal, got %v %v", name, pick, err)
		}
	}
}

func TestSharedStateCleanupFindsTheLiveStoreInAnyOrder(t *testing.T) {
	c := &sharedStateCleanup{now: time.Now}
	live := surge.PodStateStore{StoreID: "11111111-2222-3333-4444-555555555555", Schema: "octogee_state_live"}
	schemas := []sharedStateSchema{
		{Name: live.Schema, StoreID: live.StoreID, CreatedAt: 1},
		{Name: "octogee_state_copy", StoreID: live.StoreID, CreatedAt: 1},
	}
	for range 2 {
		if pick, _, err := c.pickOrphan(t.Context(), "shared-a", schemas, live); err != nil || pick != nil {
			t.Fatalf("expected the live store and no candidate, got %v %v", pick, err)
		}
		schemas[0], schemas[1] = schemas[1], schemas[0]
	}
}

func TestSharedStateCleanupRefusesCreationTimesThatAreNotMilliseconds(t *testing.T) {
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	var logs []string
	c := &sharedStateCleanup{now: func() time.Time { return now }, log: func(line string) { logs = append(logs, line) }}
	live := surge.PodStateStore{StoreID: "11111111-2222-3333-4444-555555555555", Schema: "octogee_state_live"}
	schemas := []sharedStateSchema{
		{Name: live.Schema, StoreID: live.StoreID, CreatedAt: now.UnixMilli()},
		{Name: "octogee_state_seconds", StoreID: "22222222-2222-3333-4444-555555555555", CreatedAt: now.Add(-48 * time.Hour).Unix()},
		{Name: "octogee_state_future", StoreID: "33333333-2222-3333-4444-555555555555", CreatedAt: now.Add(time.Minute).UnixMilli()},
		{Name: "octogee_state_zero", StoreID: "44444444-2222-3333-4444-555555555555"},
	}
	pick, others, err := c.pickOrphan(t.Context(), "shared-a", schemas, live)
	if err != nil || pick != nil || others != 3 || len(logs) != 3 {
		t.Fatalf("expected every implausible creation time refused, got %v %d %v %q", pick, others, err, logs)
	}
}

func TestSharedStateCleanupConfirmsTheSameObservation(t *testing.T) {
	pod := surge.SurgePod{UID: "pod-1", Name: "gw-0", PodIP: "10.0.0.1", Ready: true}
	live := surge.PodStateStore{StoreID: "11111111-2222-3333-4444-555555555555", Schema: "octogee_state_live"}
	for name, tc := range map[string]struct {
		pod   surge.SurgePod
		store surge.PodStateStore
		err   error
		want  bool
	}{
		"same":              {pod, live, nil, true},
		"replaced pod":      {surge.SurgePod{UID: "pod-2", PodIP: "10.0.0.2", Ready: true}, live, nil, false},
		"other store id":    {pod, surge.PodStateStore{StoreID: "99999999-2222-3333-4444-555555555555", Schema: live.Schema}, nil, false},
		"other schema":      {pod, surge.PodStateStore{StoreID: live.StoreID, Schema: "octogee_state_next"}, nil, false},
		"stopped answering": {pod, live, errors.New("connection refused"), false},
	} {
		c := &sharedStateCleanup{
			pods: func(context.Context, string) ([]surge.SurgePod, error) { return []surge.SurgePod{tc.pod}, nil },
			live: func(context.Context, surge.SurgePod) (surge.PodStateStore, error) { return tc.store, tc.err },
		}
		if got := c.confirm(t.Context(), "shared-a", pod, live); got != tc.want {
			t.Errorf("%s: confirm = %v", name, got)
		}
	}
}

func TestSharedStateCleanupSkipsTheStoreWhileTheCleanPodStays(t *testing.T) {
	pod := surge.SurgePod{UID: "pod-1", Name: "gw-0", PodIP: "10.0.0.1", Ready: true}
	calls := map[string]int{}
	current := pod
	c := &sharedStateCleanup{
		now: time.Now,
		pods: func(context.Context, string) ([]surge.SurgePod, error) {
			calls["pods"]++
			return []surge.SurgePod{current}, nil
		},
		live: func(context.Context, surge.SurgePod) (surge.PodStateStore, error) {
			calls["health"]++
			return surge.PodStateStore{}, errors.New("not reported yet")
		},
		connect: func(context.Context, string) (*pgx.Conn, error) {
			calls["connect"]++
			return nil, errors.New("unreachable")
		},
	}
	c.setCleanPod("shared-a", pod.UID)
	if err := c.gateway(t.Context(), settledSharedRoot()); err != nil {
		t.Fatal(err)
	}
	if calls["pods"] != 1 || calls["health"] != 0 || calls["connect"] != 0 {
		t.Fatalf("clean pod pass made %v", calls)
	}
	current = surge.SurgePod{UID: "pod-2", Name: "gw-0", PodIP: "10.0.0.2", Ready: true}
	if err := c.gateway(t.Context(), settledSharedRoot()); err != nil {
		t.Fatal(err)
	}
	if c.cleanPod("shared-a") != "" || calls["pods"] != 3 || calls["health"] != 1 {
		t.Fatalf("a replaced pod must be observed again: %v", calls)
	}
}

func TestSharedStateCleanupReportsAKubernetesFailure(t *testing.T) {
	c := &sharedStateCleanup{
		now: time.Now,
		pods: func(context.Context, string) ([]surge.SurgePod, error) {
			return nil, errors.New("apiserver unavailable")
		},
	}
	if err := c.gateway(t.Context(), settledSharedRoot()); err == nil {
		t.Fatal("a failed pod list must be reported")
	}
}

func TestSharedStateCleanupSeesPodsInEveryGatewayNamespace(t *testing.T) {
	running := map[string]bool{"control": true, "gateways": true}
	image := "reg/gateway@sha256:" + strings.Repeat("a", 64)
	d := &deploymentReconciler{namespace: "control", gatewayNamespace: "gateways", surge: &surge.SurgeRuntimeClient{}}
	d.k8s = kube.NewClient("gateways", &nsRoutingTransport{handler: func(req kube.HTTPRequest) (*kube.HTTPResponse, error) {
		items := []any{}
		for ns, up := range running {
			if up && req.Path == "/api/v1/namespaces/"+ns+"/pods" {
				items = append(items, map[string]any{
					"metadata": map[string]any{"name": "gw-0", "uid": "pod-" + ns, "labels": map[string]any{"gateway-id": "shared-a"}},
					"spec":     map[string]any{"containers": []any{map[string]any{"name": "gateway", "image": image}, map[string]any{"name": "gateway-edge", "image": image}}},
					"status": map[string]any{"phase": "Running", "podIP": "10.0.0.1", "containerStatuses": []any{
						map[string]any{"name": "gateway", "imageID": image, "state": map[string]any{"running": map[string]any{}}},
						map[string]any{"name": "gateway-edge", "imageID": image, "state": map[string]any{"running": map[string]any{}}},
					}},
				})
			}
		}
		body, err := json.Marshal(map[string]any{"metadata": map[string]any{"resourceVersion": "1"}, "items": items})
		return &kube.HTTPResponse{Status: 200, Body: body}, err
	}})
	c := d.sharedStateCleanup(nil)
	if pods, err := c.pods(t.Context(), "shared-a"); err == nil {
		t.Fatalf("a pod in each namespace passed as one: %v", pods)
	}
	for _, ns := range []string{"control", "gateways"} {
		running = map[string]bool{ns: true}
		pods, err := c.pods(t.Context(), "shared-a")
		if err != nil || len(pods) != 1 || pods[0].UID != "pod-"+ns {
			t.Fatalf("%s: %v %v", ns, pods, err)
		}
	}
}
