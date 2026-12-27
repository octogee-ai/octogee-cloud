package controller

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type quarantineRoundTrip func(*http.Request) (*http.Response, error)

func (f quarantineRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestQuarantineEndpointEligibilityAndSignedRequest(t *testing.T) {
	const (
		gwID     = "alice-m-89a8471b"
		ownerUID = "uid-alice"
		slug     = "alice"
		opID     = "op-quarantine-1"
		instance = "42"
		ip       = "10.0.0.9"
	)
	digest := strings.Repeat("a", 64)
	tag := "aaaaaaa-oc2026.12.15@sha256:" + digest
	payload := map[string]any{
		"imageRepository":   "us-central1-docker.pkg.dev/test/repo/octogee-gateway-builder",
		"imageTag":          tag,
		"openclawVersion":   "2026.12.15",
		"openclawSourceSha": strings.Repeat("b", 40),
		"gatewayEdgeImage": map[string]any{
			"imageRepository": "us-central1-docker.pkg.dev/test/repo/gateway-edge",
			"imageTag":        tag,
		},
	}
	gwImg, edgeImg := adminapi.GuestImageRefs(payload)
	now := int64(10_000_000)
	rtKind := "gce-vm"
	uidCopy, slugCopy := ownerUID, slug
	root := platformstate.GatewayRoot{
		GatewayID:      gwID,
		GatewayClass:   "isolated",
		DesiredStatus:  "running",
		DesiredRelease: 1,
		LatestRelease:  1,
		OwnerUID:       &uidCopy,
		BuilderSlug:    &slugCopy,
		Allocation: &platformstate.IsolatedGatewayAllocation{
			Kind:         "disposable-builder",
			LeaseID:      "lease-1",
			Generation:   3,
			ClaimedByUID: ownerUID,
		},
	}
	rel := &platformstate.GatewayRelease{GatewayID: gwID, Release: 1, Payload: payload}
	bundle := map[string]any{"renderedAt": now - 100}

	makeHeldRT := func(lifecycle string) *platformstate.FleetRegistryRecord {
		return &platformstate.FleetRegistryRecord{
			GatewayID:  gwID,
			Runtime:    &rtKind,
			Release:    1,
			Lifecycle:  lifecycle,
			VM:         map[string]any{"status": "RUNNING", "instanceId": instance, "internalIp": ip, "startedAt": now - 90},
			VMInstance: map[string]any{"ownerUid": ownerUID, "builderSlug": slug, "replicas": 1},
			VMBootRecovery: map[string]any{
				"instanceId":     instance,
				"bundleVersion":  "unavailable",
				"ready":          false,
				"observedAt":     now - 10,
				"currentPointId": "boot-" + strings.Repeat("c", 32),
				"retainedPoints": float64(1),
				"freeBytes":      float64(49 << 30),
			},
			Heartbeat: map[string]any{
				"status":            "booting",
				"startedAt":         now - 50,
				"lastHeartbeatAt":   now - 10,
				"version":           "aaaaaaa-oc2026.12.15",
				"mountedCustomers":  []any{},
				"migratingIn":       []any{},
				"openclawProcess":   map[string]any{"state": "held"},
				"configuredBuilder": map[string]any{"state": "claimed", "generation": 3},
			},
			VMImages: map[string]any{
				"instanceId": instance,
				"observedAt": now - 10,
				"containers": []any{
					map[string]any{"name": "gateway", "imageReference": gwImg, "digests": []string{"us-central1-docker.pkg.dev/test/repo/octogee-gateway-builder@sha256:" + digest}, "running": true},
					map[string]any{"name": "gateway-edge", "imageReference": edgeImg, "digests": []string{"us-central1-docker.pkg.dev/test/repo/gateway-edge@sha256:" + digest}, "running": true},
				},
			},
		}
	}

	for _, lifecycle := range []string{"provisioning", "serving"} {
		rt := makeHeldRT(lifecycle)
		if !quarantineEndpointEligible(root, rt, rel, bundle, now) {
			t.Fatalf("expected held prelaunch GCE VM (lifecycle=%s) with UnavailableBootSample to be eligible", lifecycle)
		}
	}

	for _, tc := range []struct {
		name   string
		mutate func(*platformstate.FleetRegistryRecord)
	}{
		{"wrong ownerUid", func(rt *platformstate.FleetRegistryRecord) { rt.VMInstance["ownerUid"] = "other-uid" }},
		{"replicas != 1", func(rt *platformstate.FleetRegistryRecord) { rt.VMInstance["replicas"] = 2 }},
		{"public IP", func(rt *platformstate.FleetRegistryRecord) { rt.VM["internalIp"] = "8.8.8.8" }},
		{"VMStopOnPark set", func(rt *platformstate.FleetRegistryRecord) { rt.VMStopOnPark = map[string]any{"reason": "idle"} }},
	} {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			rt := makeHeldRT("provisioning")
			tc.mutate(rt)
			if quarantineEndpointEligible(root, rt, rel, bundle, now) {
				t.Fatalf("expected quarantineEndpointEligible to reject %s", tc.name)
			}
		})
	}

	// Verify surge.RebuildRequest sends an Ed25519 signature scoped with GatewayScopedJobID(migrationId, gwID).
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubB64 := base64.StdEncoding.EncodeToString(pub)
	privPEM := base64.StdEncoding.EncodeToString(priv)

	var gotPath, gotMigID, gotOpID, gotSig string
	var gotRaw string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotPath = r.URL.Path
		gotRaw = string(b)
		gotSig = r.Header.Get(heartbeat.SignatureHeader)
		var parsed map[string]any
		_ = json.Unmarshal(b, &parsed)
		gotMigID, _ = parsed["migrationId"].(string)
		gotOpID, _ = parsed["operationId"].(string)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"dryRun": true, "wouldQuarantine": []string{"octogee-alice-coach"}})
	}))
	t.Cleanup(srv.Close)

	podName := compute.GatewayVMPodName(gwID, instance)
	client := &surge.SurgeRuntimeClient{
		PrivateKey: privPEM,
		Now:        func() time.Time { return time.UnixMilli(now) },
		Transport: quarantineRoundTrip(func(r *http.Request) (*http.Response, error) {
			r2 := r.Clone(r.Context())
			r2.URL.Scheme = "http"
			r2.URL.Host = strings.TrimPrefix(srv.URL, "http://")
			r2.RequestURI = ""
			return http.DefaultTransport.RoundTrip(r2)
		}),
	}
	at := surge.MoveEndpoint{
		GatewayID:   gwID,
		Pod:         surge.SurgePod{UID: podName, Name: podName, PodIP: ip, Ready: true},
		MigrationID: "mig-quarantine-" + opID,
		Slug:        slug,
	}
	reply, err := client.RebuildRequest(t.Context(), at, "quarantine-orphaned-agents", map[string]any{
		"ownerUid":     ownerUID,
		"targetPodUid": podName,
		"operationId":  opID,
		"dryRun":       true,
	}, 10*time.Second)
	if err != nil {
		t.Fatalf("RebuildRequest failed: %v", err)
	}
	if gotPath != "/quarantine-orphaned-agents/"+gwID || gotMigID != "mig-quarantine-"+opID || gotOpID != opID {
		t.Fatalf("unexpected request: path=%s migId=%s opId=%s", gotPath, gotMigID, gotOpID)
	}
	scopedJob := heartbeat.GatewayScopedJobID(gotMigID, gwID)
	if !heartbeat.VerifyFleetHTTPRequest(pubB64, heartbeat.FleetHTTPRequest{
		Method:  http.MethodPost,
		Path:    gotPath,
		JobID:   scopedJob,
		RawBody: gotRaw,
	}, gotSig, now) {
		t.Fatalf("signature did not verify under GatewayScopedJobID(%q, %q)", gotMigID, gwID)
	}
	if heartbeat.VerifyFleetHTTPRequest(pubB64, heartbeat.FleetHTTPRequest{
		Method:  http.MethodPost,
		Path:    gotPath,
		JobID:   gotMigID,
		RawBody: gotRaw,
	}, gotSig, now) {
		t.Fatal("signature unexpectedly verified under unscoped jobID")
	}
	if reply["dryRun"] != true {
		t.Fatalf("unexpected reply: %v", reply)
	}
}
