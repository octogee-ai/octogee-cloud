package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/provisioningsync"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

type fixtureHolders struct {
	snapshot provisioningsync.GitHolderSnapshot
	releases []string
}

func (f *fixtureHolders) GitHolders(context.Context) (provisioningsync.GitHolderSnapshot, error) {
	return f.snapshot, nil
}
func (f *fixtureHolders) ReleaseAbsentHolder(_ context.Context, holder string, asOf time.Time) error {
	if asOf != f.snapshot.AsOf {
		return errors.New("wrong clock")
	}
	f.releases = append(f.releases, holder)
	return nil
}

func TestGitHoldersRequireTwoCompleteObservations(t *testing.T) {
	now := time.Unix(100, 0)
	holders := &fixtureHolders{snapshot: provisioningsync.GitHolderSnapshot{AsOf: time.Unix(90, 0), Holders: []struct{ Holder, GatewayID string }{{"gw/current", "gw"}, {"gw/old", "gw"}}}}
	current := map[string]bool{"gw/current": true}
	incomplete := false
	sweep := gitHolderSweep{mode: "enforce", service: holders, now: func() time.Time { return now }, log: func(string) {}, live: func(context.Context) (map[string]bool, error) {
		if incomplete {
			return nil, errors.New("partial list")
		}
		return current, nil
	}}
	tick := func(step time.Duration) {
		t.Helper()
		now = now.Add(step)
		if err := sweep.tick(t.Context()); (err != nil) != incomplete {
			t.Fatalf("tick: %v", err)
		}
		if len(holders.releases) != 0 {
			t.Fatalf("premature release %v", holders.releases)
		}
	}
	tick(0)
	tick(9 * time.Minute)
	current["gw/old"] = true
	tick(time.Minute)
	delete(current, "gw/old")
	tick(time.Hour)
	incomplete = true
	tick(time.Hour)
	incomplete = false
	sweep.mode = "dry-run"
	tick(time.Minute)
	sweep.mode = "enforce"
	if err := sweep.tick(t.Context()); err != nil || len(holders.releases) != 1 || holders.releases[0] != "gw/old" {
		t.Fatalf("release: %v %v", holders.releases, err)
	}
}

// The shipped TypeScript agent and current Go agent both export this POD_UID.
// Use a literal here so a broken formatter cannot also change the expectation.
func testLiveVMGitHolders(t *testing.T, db *platformstate.Store) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const id = "b-x"
	const current = "b-x/octogee-gateway-b-x-vm-4242"
	const previous = "b-x/octogee-gateway-b-x-vm-4241"
	check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "isolated", "profile": "isolated", "imageProfile": "isolated", "ownerUid": "fixture", "builderSlug": "fixture", "sizingTier": "s", "sizingProfile": "retained"}))
	defer func() { check(db.Gateways.DeleteRoot(ctx, id, nil)) }()
	check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": id, "runtime": "gce-vm", "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{}, "vm": map[string]any{"instanceId": "4242", "status": "RUNNING"}}))
	defer func() { check(db.FleetRegistry.Delete(ctx, id)) }()
	pods := &prelaunchTransport{}
	pods.pod.Metadata.Name = "another-service"
	d := deploymentReconciler{store: db, namespace: "ns", k8s: kube.NewClient("ns", pods)}
	now := time.Unix(100, 0)
	holders := &fixtureHolders{snapshot: provisioningsync.GitHolderSnapshot{AsOf: now, Holders: []struct{ Holder, GatewayID string }{{current, id}, {previous, id}}}}
	sweep := gitHolderSweep{mode: "enforce", service: holders, now: func() time.Time { return now }, log: func(string) {}, live: d.liveGitHolders}
	check(sweep.tick(ctx))
	now = now.Add(gitHolderGrace)
	check(sweep.tick(ctx))
	if len(holders.releases) != 1 || holders.releases[0] != previous {
		t.Fatalf("expected only previous VM released, got %v", holders.releases)
	}
	holders.snapshot.Holders = holders.snapshot.Holders[:1]
	patch := func(vm map[string]any) { check(db.FleetRegistry.Patch(ctx, id, map[string]any{"vm": vm}, nil)) }
	patch(map[string]any{"instanceId": "4242", "status": "SUSPENDED"})
	check(sweep.tick(ctx))
	now = now.Add(gitHolderGrace)
	check(sweep.tick(ctx))
	for _, instance := range []any{nil, "not-a-vm", "0"} {
		patch(map[string]any{"instanceId": instance, "status": "RUNNING"})
		now = now.Add(gitHolderGrace)
		if sweep.tick(ctx) == nil {
			t.Fatal("accepted ambiguous VM inventory")
		}
	}
	if len(holders.releases) != 1 {
		t.Fatal("released live holder")
	}
}

func TestGatewayKeySweepRunsWithoutProvisioningService(t *testing.T) {
	stale := time.Unix(100, 0).Add(-time.Hour).UTC().Format(time.RFC3339)
	var retired []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /admin/users":
			io.WriteString(w, `[{"login":"ws-alice"}]`)
		case "GET /users/ws-alice/keys":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"id": 3, "title": hosts.BuildGatewayKeyTitle("gw/gone"), "key": "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8g", "created_at": stale}})
		case "DELETE /admin/users/ws-alice/keys/3":
			retired = append(retired, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Error("unexpected request", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer api.Close()
	host := func() (*hosts.GiteaGitHost, error) {
		return hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: api.URL, Token: func() string { return "fixture" }})
	}
	sweep := gitHolderSweep{mode: "enforce", host: host, now: func() time.Time { return time.Unix(100, 0) }, log: func(string) {}, live: func(context.Context) (map[string]bool, error) {
		return map[string]bool{"gw/pod": true}, nil
	}}
	if err := sweep.tick(t.Context()); err != nil || len(retired) != 1 {
		t.Fatalf("sweep: %v %v", err, retired)
	}
}

func TestLiveGitHoldersRefuseWithoutKubernetes(t *testing.T) {
	d := &deploymentReconciler{}
	if _, err := d.liveGitHolders(t.Context()); err == nil {
		t.Fatal("read live holders without a pod inventory")
	}
}
