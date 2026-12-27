package internalroutes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPlatformGatewayGetParity(t *testing.T) {
	owner := "u-alice"
	slug := "alice"
	liveRelease := 2
	root := &platformstate.GatewayRoot{
		GatewayID:      "gw-1",
		GatewayClass:   "shared",
		DesiredStatus:  "running",
		OwnerUID:       &owner,
		BuilderSlug:    &slug,
		LatestRelease:  2,
		DesiredRelease: 2,
		LiveRelease:    &liveRelease,
		CreatedAt:      1700000000001,
		UpdatedAt:      1700000000002,
	}
	fleet := &platformstate.FleetRegistryRecord{
		GatewayID: "gw-1",
		Release:   2,
		Lifecycle: "serving",
		CreatedAt: 1700000000000,
		Heartbeat: map[string]any{"healthy": true},
	}

	decodeRaw := func(t *testing.T, body []byte) map[string]json.RawMessage {
		t.Helper()
		var out map[string]json.RawMessage
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("unmarshal response %s: %v", string(body), err)
		}
		return out
	}

	t.Run("uid with epoch 0 serving assignment returns spread root, root, fleetRegistry, and assignment", func(t *testing.T) {
		store := &mockPlatformStore{
			gateways:  map[string]*platformstate.GatewayRoot{"gw-1": root},
			fleetByID: map[string]*platformstate.FleetRegistryRecord{"gw-1": fleet},
			assignments: map[string]*platformstate.GatewayAssignment{
				"gw-1/u-alice": {
					GatewayID: "gw-1",
					UID:       "u-alice",
					Slug:      "alice",
					Source:    "placement",
					State:     "serving",
					Epoch:     0,
					CreatedAt: 1700000000010,
					UpdatedAt: 1700000000020,
				},
			},
		}
		h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store})
		rec := productCall(h, http.MethodGet, "/gateways/gw-1?uid=u-alice", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		raw := decodeRaw(t, rec.Body.Bytes())
		if string(raw["gatewayId"]) != `"gw-1"` {
			t.Fatalf("gatewayId=%s", raw["gatewayId"])
		}
		if string(raw["gatewayClass"]) != `"shared"` || string(raw["desiredStatus"]) != `"running"` {
			t.Fatalf("missing spread root fields: gatewayClass=%s desiredStatus=%s", raw["gatewayClass"], raw["desiredStatus"])
		}
		if string(raw["ownerUid"]) != `"u-alice"` || string(raw["latestRelease"]) != `2` {
			t.Fatalf("unexpected spread root fields: ownerUid=%s latestRelease=%s", raw["ownerUid"], raw["latestRelease"])
		}
		var gotRoot platformstate.GatewayRoot
		if err := json.Unmarshal(raw["root"], &gotRoot); err != nil || gotRoot.GatewayID != "gw-1" || gotRoot.GatewayClass != "shared" || gotRoot.DesiredStatus != "running" {
			t.Fatalf("root=%s err=%v", raw["root"], err)
		}
		var gotFleet platformstate.FleetRegistryRecord
		if err := json.Unmarshal(raw["fleetRegistry"], &gotFleet); err != nil || gotFleet.GatewayID != "gw-1" || gotFleet.Lifecycle != "serving" {
			t.Fatalf("fleetRegistry=%s err=%v", raw["fleetRegistry"], err)
		}
		assignmentJSON := string(raw["assignment"])
		if !strings.Contains(assignmentJSON, `"epoch":0`) {
			t.Fatalf("expected exact \"epoch\":0 in assignment JSON, got %s", assignmentJSON)
		}
		var gotAssignment platformstate.GatewayAssignment
		if err := json.Unmarshal(raw["assignment"], &gotAssignment); err != nil || gotAssignment.UID != "u-alice" || gotAssignment.State != "serving" || gotAssignment.Epoch != 0 {
			t.Fatalf("assignment=%s err=%v", assignmentJSON, err)
		}
	})

	t.Run("uid with non-zero epoch and trimmed whitespace", func(t *testing.T) {
		store := &mockPlatformStore{
			gateways:  map[string]*platformstate.GatewayRoot{"gw-1": root},
			fleetByID: map[string]*platformstate.FleetRegistryRecord{"gw-1": fleet},
			assignments: map[string]*platformstate.GatewayAssignment{
				"gw-1/u-alice": {
					GatewayID: "gw-1",
					UID:       "u-alice",
					Slug:      "alice",
					State:     "serving",
					Epoch:     5,
				},
			},
		}
		h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store})
		rec := productCall(h, http.MethodGet, "/gateways/gw-1?uid=%20u-alice%20", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		raw := decodeRaw(t, rec.Body.Bytes())
		if !strings.Contains(string(raw["assignment"]), `"epoch":5`) {
			t.Fatalf("expected epoch 5, got %s", raw["assignment"])
		}
	})

	t.Run("uid provided but assignment not found returns explicit assignment null", func(t *testing.T) {
		store := &mockPlatformStore{
			gateways:    map[string]*platformstate.GatewayRoot{"gw-1": root},
			fleetByID:   map[string]*platformstate.FleetRegistryRecord{"gw-1": fleet},
			assignments: map[string]*platformstate.GatewayAssignment{},
		}
		h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store})
		rec := productCall(h, http.MethodGet, "/gateways/gw-1?uid=u-missing", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		raw := decodeRaw(t, rec.Body.Bytes())
		val, present := raw["assignment"]
		if !present || string(val) != "null" {
			t.Fatalf("expected assignment key to be present with null, present=%v val=%s", present, val)
		}
	})

	t.Run("uid omitted or blank omits assignment key and skips lookup", func(t *testing.T) {
		for _, path := range []string{"/gateways/gw-1", "/gateways/gw-1?uid=", "/gateways/gw-1?uid=%20%20", "/gateways/gw-1?uid=a&uid=b"} {
			store := &mockPlatformStore{
				gateways:  map[string]*platformstate.GatewayRoot{"gw-1": root},
				fleetByID: map[string]*platformstate.FleetRegistryRecord{"gw-1": fleet},
				assignments: map[string]*platformstate.GatewayAssignment{
					"gw-1/u-alice": {GatewayID: "gw-1", UID: "u-alice", State: "serving", Epoch: 1},
				},
			}
			h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store})
			rec := productCall(h, http.MethodGet, path, "")
			if rec.Code != http.StatusOK {
				t.Fatalf("%s status=%d body=%s", path, rec.Code, rec.Body.String())
			}
			raw := decodeRaw(t, rec.Body.Bytes())
			if _, present := raw["assignment"]; present {
				t.Fatalf("%s expected assignment key absent, got %s", path, raw["assignment"])
			}
			if store.assignmentCalls != 0 {
				t.Fatalf("%s expected 0 GetAssignment calls, got %d", path, store.assignmentCalls)
			}
		}
	})

	t.Run("root nil with fleetRegistry present returns 200 with gatewayId, root null, and fleetRegistry", func(t *testing.T) {
		store := &mockPlatformStore{
			gateways:  map[string]*platformstate.GatewayRoot{},
			fleetByID: map[string]*platformstate.FleetRegistryRecord{"gw-1": fleet},
		}
		h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store})
		rec := productCall(h, http.MethodGet, "/gateways/gw-1", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		raw := decodeRaw(t, rec.Body.Bytes())
		if string(raw["gatewayId"]) != `"gw-1"` {
			t.Fatalf("gatewayId=%s", raw["gatewayId"])
		}
		if val, ok := raw["root"]; !ok || string(val) != "null" {
			t.Fatalf("expected root:null, present=%v val=%s", ok, val)
		}
		if _, leaked := raw["gatewayClass"]; leaked {
			t.Fatalf("unexpected leaked root field gatewayClass=%s", raw["gatewayClass"])
		}
		if _, leaked := raw["desiredStatus"]; leaked {
			t.Fatalf("unexpected leaked root field desiredStatus=%s", raw["desiredStatus"])
		}
		if _, present := raw["assignment"]; present {
			t.Fatalf("expected assignment absent when uid omitted, got %s", raw["assignment"])
		}
		var gotFleet platformstate.FleetRegistryRecord
		if err := json.Unmarshal(raw["fleetRegistry"], &gotFleet); err != nil || gotFleet.GatewayID != "gw-1" || gotFleet.Lifecycle != "serving" {
			t.Fatalf("fleetRegistry=%s err=%v", raw["fleetRegistry"], err)
		}

		store.assignments = map[string]*platformstate.GatewayAssignment{}
		recWithUID := productCall(h, http.MethodGet, "/gateways/gw-1?uid=u-alice", "")
		if recWithUID.Code != http.StatusOK {
			t.Fatalf("with uid status=%d body=%s", recWithUID.Code, recWithUID.Body.String())
		}
		rawWithUID := decodeRaw(t, recWithUID.Body.Bytes())
		if val, ok := rawWithUID["assignment"]; !ok || string(val) != "null" {
			t.Fatalf("expected assignment:null when root nil and uid provided, present=%v val=%s", ok, val)
		}
	})

	t.Run("root present with fleetRegistry nil returns 200 with fleetRegistry null", func(t *testing.T) {
		store := &mockPlatformStore{
			gateways:  map[string]*platformstate.GatewayRoot{"gw-1": root},
			fleetByID: map[string]*platformstate.FleetRegistryRecord{},
		}
		h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store})
		rec := productCall(h, http.MethodGet, "/gateways/gw-1", "")
		if rec.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
		}
		raw := decodeRaw(t, rec.Body.Bytes())
		if val, ok := raw["fleetRegistry"]; !ok || string(val) != "null" {
			t.Fatalf("expected fleetRegistry:null, present=%v val=%s", ok, val)
		}
		if string(raw["gatewayClass"]) != `"shared"` {
			t.Fatalf("expected spread gatewayClass, got %s", raw["gatewayClass"])
		}
	})

	t.Run("both root and fleetRegistry nil returns 404", func(t *testing.T) {
		store := &mockPlatformStore{
			gateways:    map[string]*platformstate.GatewayRoot{},
			fleetByID:   map[string]*platformstate.FleetRegistryRecord{},
			assignments: map[string]*platformstate.GatewayAssignment{},
		}
		h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store})
		rec := productCall(h, http.MethodGet, "/gateways/gw-missing?uid=u-alice", "")
		if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), `"not_found"`) {
			t.Fatalf("expected 404 not_found, got %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("store errors return 503 instead of 404", func(t *testing.T) {
		boom := errors.New("db down")
		cases := []struct {
			name  string
			store *mockPlatformStore
			path  string
		}{
			{
				name: "root error",
				store: &mockPlatformStore{
					gatewayRootErr: boom,
					fleetByID:      map[string]*platformstate.FleetRegistryRecord{"gw-1": fleet},
				},
				path: "/gateways/gw-1",
			},
			{
				name: "fleet registry error",
				store: &mockPlatformStore{
					gateways:         map[string]*platformstate.GatewayRoot{"gw-1": root},
					fleetRegistryErr: boom,
				},
				path: "/gateways/gw-1",
			},
			{
				name: "assignment error",
				store: &mockPlatformStore{
					gateways:      map[string]*platformstate.GatewayRoot{"gw-1": root},
					fleetByID:     map[string]*platformstate.FleetRegistryRecord{"gw-1": fleet},
					assignmentErr: boom,
				},
				path: "/gateways/gw-1?uid=u-alice",
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: tc.store})
				rec := productCall(h, http.MethodGet, tc.path, "")
				if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"store_unavailable"`) {
					t.Fatalf("expected 503 store_unavailable, got %d %s", rec.Code, rec.Body.String())
				}
			})
		}
	})
}

type projectReadStore struct {
	*mockPlatformStore
	project *platformstate.WorkspaceProject
	err     error
}

func (s projectReadStore) GetWorkspaceProject(context.Context, string, string) (*platformstate.WorkspaceProject, error) {
	return s.project, s.err
}

func TestProjectReadTellsAFailedReadFromAMissingProject(t *testing.T) {
	for name, c := range map[string]struct {
		store projectReadStore
		code  int
		body  string
	}{
		"stored":      {projectReadStore{project: &platformstate.WorkspaceProject{WorkspaceSlug: "alice", ProjectSlug: "app"}}, http.StatusOK, `"projectSlug":"app"`},
		"missing":     {projectReadStore{}, http.StatusNotFound, `"not_found"`},
		"failed read": {projectReadStore{err: errors.New("db down")}, http.StatusServiceUnavailable, `"store_unavailable"`},
	} {
		t.Run(name, func(t *testing.T) {
			c.store.mockPlatformStore = &mockPlatformStore{}
			h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: c.store})
			rec := productCall(h, http.MethodGet, "/workspaces/alice/projects/app", "")
			if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.body) {
				t.Fatalf("want %d with %s, got %d %s", c.code, c.body, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestPatchGatewayBuilderSudo(t *testing.T) {
	owner := "u-alice"
	store := &mockPlatformStore{
		gateways: map[string]*platformstate.GatewayRoot{
			"gw-1": {
				GatewayID:     "gw-1",
				OwnerUID:      &owner,
				BuilderAccess: map[string]any{"controlUiEnabled": true},
				Revision:      "rev-1",
			},
		},
	}
	h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store})

	// 1. Missing gateway -> 404.
	rec := productCall(h, http.MethodPatch, "/gateways/gw-missing/builder-sudo", `{"ownerUid":"u-alice","allowPasswordlessSudo":true}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing gateway got %d %s, want 404", rec.Code, rec.Body.String())
	}

	// 2. Non-owner -> 403.
	rec = productCall(h, http.MethodPatch, "/gateways/gw-1/builder-sudo", `{"ownerUid":"u-bob","allowPasswordlessSudo":true}`)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("wrong owner got %d %s, want 403", rec.Code, rec.Body.String())
	}

	// 3. Invalid payload -> 400.
	rec = productCall(h, http.MethodPatch, "/gateways/gw-1/builder-sudo", `{"ownerUid":"u-alice","allowPasswordlessSudo":"yes"}`)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid bool got %d %s, want 400", rec.Code, rec.Body.String())
	}

	// 4. Valid owner updates allowPasswordlessSudo=true while preserving existing BuilderAccess keys.
	rec = productCall(h, http.MethodPatch, "/gateways/gw-1/builder-sudo", `{"ownerUid":"u-alice","allowPasswordlessSudo":true}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("enable got %d %s, want 200", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out["ok"] != true || out["allowPasswordlessSudo"] != true {
		t.Fatalf("unexpected enable body: %s", rec.Body.String())
	}
	gw := store.gateways["gw-1"]
	if gw.BuilderAccess["allowPasswordlessSudo"] != true || gw.BuilderAccess["controlUiEnabled"] != true {
		t.Fatalf("stored builderAccess = %+v, want allowPasswordlessSudo:true and controlUiEnabled:true", gw.BuilderAccess)
	}

	// 5. Toggling back to false persists false.
	rec = productCall(h, http.MethodPatch, "/gateways/gw-1/builder-sudo", `{"ownerUid":"u-alice","allowPasswordlessSudo":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("disable got %d %s, want 200", rec.Code, rec.Body.String())
	}
	if gw.BuilderAccess["allowPasswordlessSudo"] != false {
		t.Fatalf("stored builderAccess = %+v, want allowPasswordlessSudo:false", gw.BuilderAccess)
	}
}

type builderSudoFenceTrackingStore struct {
	*mockPlatformStore
	patchCalls  int
	lastFence   *platformstate.GatewayRootFence
	beforePatch func(gwID string)
}

func (s *builderSudoFenceTrackingStore) PatchGatewayRoot(ctx context.Context, gwID string, patch map[string]any, fence *platformstate.GatewayRootFence) error {
	s.patchCalls++
	s.lastFence = fence
	if s.beforePatch != nil {
		s.beforePatch(gwID)
	}
	return s.mockPlatformStore.PatchGatewayRoot(ctx, gwID, patch, fence)
}

func TestPatchGatewayBuilderSudoRequiresRevisionFence(t *testing.T) {
	owner := "u-alice"

	for _, tc := range []struct {
		name     string
		revision string
	}{
		{name: "empty revision", revision: ""},
		{name: "whitespace revision", revision: "   "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &builderSudoFenceTrackingStore{
				mockPlatformStore: &mockPlatformStore{
					gateways: map[string]*platformstate.GatewayRoot{
						"gw-revless": {
							GatewayID:     "gw-revless",
							OwnerUID:      &owner,
							BuilderAccess: map[string]any{"allowPasswordlessSudo": false},
							Revision:      tc.revision,
						},
					},
				},
			}
			h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store})

			rec := productCall(h, http.MethodPatch, "/gateways/gw-revless/builder-sudo", `{"ownerUid":"u-alice","allowPasswordlessSudo":true}`)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"revision_required"`) {
				t.Fatalf("revisionless gateway got %d %s, want 409 revision_required", rec.Code, rec.Body.String())
			}
			if store.patchCalls != 0 {
				t.Fatalf("expected 0 PatchGatewayRoot calls for revisionless gateway, got %d", store.patchCalls)
			}
			if store.gateways["gw-revless"].BuilderAccess["allowPasswordlessSudo"] != false {
				t.Fatalf("expected BuilderAccess unchanged, got %+v", store.gateways["gw-revless"].BuilderAccess)
			}
		})
	}

	t.Run("fences write on revision and rejects concurrent ownership transfer", func(t *testing.T) {
		newOwner := "u-bob"
		store := &builderSudoFenceTrackingStore{
			mockPlatformStore: &mockPlatformStore{
				gateways: map[string]*platformstate.GatewayRoot{
					"gw-transfer": {
						GatewayID:     "gw-transfer",
						OwnerUID:      &owner,
						BuilderAccess: map[string]any{"allowPasswordlessSudo": false},
						Revision:      "rev-1",
					},
				},
			},
		}
		store.beforePatch = func(gwID string) {
			gw := store.gateways[gwID]
			gw.OwnerUID = &newOwner
			gw.Revision = "rev-2"
		}
		h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store})

		rec := productCall(h, http.MethodPatch, "/gateways/gw-transfer/builder-sudo", `{"ownerUid":"u-alice","allowPasswordlessSudo":true}`)
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"conflict"`) {
			t.Fatalf("concurrent ownership transfer got %d %s, want 409 conflict", rec.Code, rec.Body.String())
		}
		if store.lastFence == nil || store.lastFence.Revision != "rev-1" {
			t.Fatalf("expected write fence rev-1, got %+v", store.lastFence)
		}
		if store.gateways["gw-transfer"].BuilderAccess["allowPasswordlessSudo"] != false {
			t.Fatalf("expected BuilderAccess unchanged after transfer conflict, got %+v", store.gateways["gw-transfer"].BuilderAccess)
		}
	})
}
