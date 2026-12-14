package controller

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

// Reuse the committed operator migration from the round trip. Resume has
// the same release and PVC, but a different pod and a held OpenClaw gate.
func testOwnedPodResume(t *testing.T, db *platformstate.Store, id string, previous kube.K8sObject) {
	tr := prelaunchTransport{pod: previous}
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const pod = "4346df29-a36d-4901-b71f-53b0593d1000"
	tr.pod.Metadata.UID = pod
	migrationID := "surge-" + id + "-" + pod
	root, err := db.Gateways.GetRoot(ctx, id)
	check(err)
	uid, slug := value(root.OwnerUID), value(root.BuilderSlug)
	rel, err := db.Gateways.GetRelease(ctx, id, root.DesiredRelease)
	check(err)
	rt, err := db.FleetRegistry.Get(ctx, id)
	check(err)
	row, err := db.Gateways.GetAssignment(ctx, id, uid)
	check(err)
	key := testFleetKey(t)
	block, _ := pem.Decode([]byte(key))
	private, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	check(err)
	rawKey, err := x509.MarshalPKIXPublicKey(private.(ed25519.PrivateKey).Public())
	check(err)
	public := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: rawKey}))
	var holds, releases int
	var afterHold func()
	var held string
	ackUID := pod
	var loseResponse bool
	ready := false
	client := &surge.SurgeRuntimeClient{PrivateKey: key, Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
		w := httptest.NewRecorder()
		if req.Method == "POST" {
			raw, e := io.ReadAll(req.Body)
			check(e)
			var b map[string]any
			check(json.Unmarshal(raw, &b))
			job := heartbeat.GatewayScopedJobID(migrationID, id)
			if req.URL.Path == "/fleet-state/"+id {
				job = textField(b, "requestId")
			} else if b["targetPodUid"] != pod || b["migrationId"] != migrationID {
				t.Fatal("wrong process scope")
			}
			if !heartbeat.VerifyFleetHTTPRequest(public, heartbeat.FleetHTTPRequest{Method: req.Method, Path: req.URL.Path, JobID: job, RawBody: string(raw)}, req.Header.Get(heartbeat.SignatureHeader), time.Now().UnixMilli()) {
				t.Fatal("invalid signed resume probe")
			}
			switch req.URL.Path {
			case "/fleet-state/" + id:
				process := map[string]any{"state": "held"}
				if held != "" {
					process["state"], process["migrationId"] = "hydrated", held
				}
				if ready {
					process = map[string]any{"state": "serving"}
				}
				check(json.NewEncoder(w).Encode(map[string]any{"gatewayId": id, "podUid": pod, "startedAt": 100, "status": "booting", "version": "aaaaaaa", "customers": []string{slug}, "migratingIn": []string{}, "configuredBuilder": map[string]any{"state": "claimed", "generation": 1}, "openclawProcess": process}))
			case "/hold-surge-openclaw/" + id:
				if b["slug"] != slug || b["reserveTarget"] != true || b["receivingPodUid"] != pod {
					t.Fatal("wrong hold")
				}
				holds++
				held = migrationID
				if afterHold != nil {
					afterHold()
				}
				check(json.NewEncoder(w).Encode(map[string]any{"targetPodUid": ackUID, "migrationId": migrationID, "slug": slug, "operation": "hold", "mode": "held", "phase": "held", "role": "target"}))
			case "/complete-surge-handoff/" + id:
				if held != migrationID || len(b) != 2 {
					t.Fatal("release without reservation")
				}
				releases++
				ready = true
				if loseResponse {
					return nil, io.ErrUnexpectedEOF
				}
				check(json.NewEncoder(w).Encode(map[string]any{"targetPodUid": pod, "released": true}))
			default:
				t.Fatal(req.URL.Path)
			}
		} else if req.URL.Path == "/health" {
			fmt.Fprintf(w, `{"podUid":%q,"status":"booting","rsyncAttemptFencing":true}`, pod)
		} else if req.URL.Path == "/surge-ready" {
			state := "held"
			if held != "" {
				state = "hydrated"
			}
			if ready {
				state = "serving"
			} else {
				w.WriteHeader(503)
			}
			fmt.Fprintf(w, `{"handoffReleased":%t,"openclawUp":%t,"prelaunchState":%q}`, ready, ready, state)
		} else {
			t.Fatal(req.URL.Path)
		}
		return w.Result(), nil
	})}
	d := deploymentReconciler{namespace: "ns", store: db, k8s: kube.NewClient("ns", &tr), surge: client, now: time.Now}
	opts, _, err := d.releaseOptions(ctx, *root, rel)
	check(err)
	current := &helm.HelmInstance{Replicas: opts.Replicas, DeploymentIntentFingerprint: opts.DeploymentIntentFingerprint}
	current.Image.Repository, current.Image.Tag = opts.ImageRepository, opts.ImageTag
	run := func(wantHolds, wantReleases int) {
		t.Helper()
		err := d.reconcilePod(ctx, *root, rel, current, rt, false)
		if holds != wantHolds || releases != wantReleases || wantReleases > 0 && err != nil {
			t.Fatalf("got %d reservations %d releases, want %d/%d: %v", holds, releases, wantHolds, wantReleases, err)
		}
	}
	held = "mig-other"
	run(0, 0)
	held = ""
	op, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "pending", "origin": "operator", "createdAt": 101, "createdBy": "fixture", "inputUid": uid, "input": map[string]any{"uid": uid, "fromGatewayId": id, "toGatewayId": "shared-a"}, "steps": []any{}})
	check(err)
	run(0, 0)
	check(db.Journal.PatchOperation(ctx, op, map[string]any{"status": "failed", "completedAt": 102, "rolledBack": true}, nil))
	afterHold = func() { tr.pod.Metadata.UID = "replacement" }
	run(1, 0)
	tr.pod.Metadata.UID = pod
	afterHold = func() { check(db.Gateways.PatchAssignment(ctx, id, uid, map[string]any{"epoch": row.Epoch + 1}, nil)) }
	run(2, 0)
	check(db.Gateways.PatchAssignment(ctx, id, uid, map[string]any{"epoch": row.Epoch}, nil))
	afterHold = nil
	ackUID = "stale-reservation"
	run(3, 0)
	ackUID = pod
	run(4, 1)
	run(4, 1)
	// A dropped response can be confirmed from released, serving health.
	ready, held, loseResponse = false, "", true
	run(5, 2)
	run(5, 2)
}
