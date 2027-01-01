package controller

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

type freshImageFixture struct {
	compute.VmClient
	image         *compute.BootImageConfig
	named, family int
}

func (v *freshImageFixture) ReadImage(_ context.Context, project, name string) (*compute.BootImageConfig, error) {
	v.named++
	if project != "project" || name != "qualified" {
		return nil, fmt.Errorf("wrong image request")
	}
	return v.image, nil
}

func (v *freshImageFixture) ReadFamilyImage(_ context.Context, project, family string) (*compute.BootImageConfig, error) {
	v.family++
	return &compute.BootImageConfig{Project: project, Image: "legacy", Family: family, ID: "1", Status: "READY"}, nil
}

func testBuilderPin(gateway, edge string) string {
	return fmt.Sprintf(`{"project":"project","name":"qualified","id":"22","gatewayDigest":%q,"edgeDigest":%q}`, gateway, edge)
}

func TestFreshBuilderImage(t *testing.T) {
	gateway, edge := "sha256:"+strings.Repeat("1", 64), "sha256:"+strings.Repeat("2", 64)
	pin := testBuilderPin(gateway, edge)
	opts := helm.UpsertInstanceOpts{ImageTag: "aaaaaaa@" + gateway, GatewayEdgeImageTag: "aaaaaaa@" + edge}
	ready := compute.BootImageConfig{Project: "project", Image: "qualified", ID: "22", Status: "READY"}
	stale, deprecated, pending := ready, ready, ready
	stale.ID = "23"
	deprecated.Deprecated = true
	pending.Status = "PENDING"
	for _, tc := range []struct {
		name, pin string
		image     *compute.BootImageConfig
		named     int
		want      string
	}{
		{"not configured", "", nil, 0, "legacy"},
		{"qualified", pin, &ready, 1, "qualified"},
		{"malformed", "{", nil, 0, ""},
		{"foreign project", strings.Replace(pin, `:"project"`, `:"foreign"`, 1), nil, 0, ""},
		{"invalid id", strings.Replace(pin, `"22"`, `"18446744073709551616"`, 1), nil, 0, ""},
		{"gateway mismatch", testBuilderPin(edge, edge), nil, 0, ""},
		{"edge mismatch", testBuilderPin(gateway, gateway), nil, 0, ""},
		{"missing", pin, nil, 1, ""},
		{"changed", pin, &stale, 1, ""},
		{"deprecated", pin, &deprecated, 1, ""},
		{"pending", pin, &pending, 1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := &freshImageFixture{image: tc.image}
			d := deploymentReconciler{vm: vm, env: map[string]string{"GATEWAY_COMPUTE_PROJECT_ID": "project", "OCTOGEE_FRESH_BUILDER_IMAGE": tc.pin}}
			rt := &platformstate.FleetRegistryRecord{VMSpec: map[string]any{"imageFamily": "default"}}
			got, err := d.bootForHome(t.Context(), platformstate.GatewayRoot{GatewayClass: "isolated"}, rt, &platformstate.PlatformUserRecord{}, opts)
			if tc.want == "" {
				if err == nil || got != nil {
					t.Errorf("expected a refusal, got %v", got)
				}
			} else if err != nil || got == nil || got.Image != tc.want {
				t.Errorf("image %v, error %v", got, err)
			}
			if vm.named != tc.named || (vm.family > 0) != (tc.want == "legacy") {
				t.Errorf("image reads named=%d family=%d", vm.named, vm.family)
			}
		})
	}
}

// The product chart can install a new image pin while the Shared release is
// still old. A refusal must leave both automatic and operator paths retryable.
func testBuilderImageAdmission(t *testing.T, d *deploymentReconciler, source, digest string) {
	ctx, db := t.Context(), d.store
	check := func(e error) {
		t.Helper()
		if e != nil {
			t.Fatal(e)
		}
	}
	const uid = "u-pin"
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: "pin", Persona: map[string]any{"name": "Pin"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: source, UID: uid, Slug: "pin", Source: "onboarding", State: "serving", Epoch: 1, CreatedAt: 1, UpdatedAt: 1}))
	proof := map[string]any{"leaseId": "pin", "generation": 1, "sizingKey": "retained"}
	check(db.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": source, "gatewayAssignedAt": 1}, "home": map[string]any{"homeMigration": map[string]any{"phase": "complete", "preparedFor": proof}}}, nil))
	check(db.Users.SetActivationLease(ctx, uid, map[string]any{"leaseId": "pin", "generation": 1, "status": "requested", "sourceGatewayId": source, "sourceAssignmentEpoch": 1, "entitlementTier": "retained", "sizingTier": "s"}, platformstate.ActivationLeaseFence{HasLeaseID: true}))
	handler := adminapi.NewServer(adminapi.ServerDeps{Store: db, Identity: fixtureAdminIdentity(), Now: d.now, ReadSizingKey: func(context.Context, string) (string, error) { return "retained", nil }, CheckFreshBuilderRelease: d.checkFreshBuilderRelease}).Handler()
	post := func(path, body string, code int) {
		t.Helper()
		r := httptest.NewRequest("POST", "/api/admin/users/"+uid+"/isolated-gateway"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Authorization", "Bearer fixture")
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != code || code == 409 && !strings.Contains(w.Body.String(), "fresh-builder-image-mismatch") {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	const key = "OCTOGEE_FRESH_BUILDER_IMAGE"
	defer delete(d.env, key)
	d.env[key] = testBuilderPin("sha256:"+strings.Repeat("3", 64), digest)
	const operator = `{"sizingProfile":"retained"}`
	allocate := fmt.Sprintf(`{"leaseId":"pin","generation":1,"sourceGatewayId":%q,"sourceAssignmentEpoch":1,"sizingKey":"retained","sizingTier":"s"}`, source)
	post("", operator, 409)
	post("/allocate", allocate, 409)
	u, err := db.Users.Get(ctx, uid)
	check(err)
	owned, err := db.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{OwnerUID: uid})
	check(err)
	if len(owned) != 0 || u.ActivationLease["status"] != "requested" || u.ActivationLease["targetGatewayId"] != nil {
		t.Fatal("release skew stranded an allocation")
	}
	d.env[key] = testBuilderPin(digest, digest)
	post("?dryRun=true", operator, 200)
	post("/allocate?dryRun=true", allocate, 200)
}
