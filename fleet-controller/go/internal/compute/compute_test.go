package compute

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(req *http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonResp(status int, payload any) *http.Response {
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	rec.WriteHeader(status)
	if payload != nil {
		_ = json.NewEncoder(rec).Encode(payload)
	}
	return rec.Result()
}

func TestTokenProviders(t *testing.T) {
	metadataCalls := 0
	metaProvider := &MetadataTokenProvider{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			metadataCalls++
			if req.Header.Get("Metadata-Flavor") != "Google" {
				return jsonResp(403, nil), nil
			}
			return jsonResp(200, map[string]any{"access_token": "meta-tok-1", "expires_in": 3600}), nil
		}),
	}
	tok1, err := metaProvider.AccessToken(context.Background())
	if err != nil || tok1 != "meta-tok-1" {
		t.Fatalf("unexpected metadata token: %q err=%v", tok1, err)
	}
	tok2, err := metaProvider.AccessToken(context.Background())
	if err != nil || tok2 != "meta-tok-1" || metadataCalls != 1 {
		t.Fatalf("expected cached metadata token, calls=%d err=%v", metadataCalls, err)
	}

	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pkcs8, err := x509.MarshalPKCS8PrivateKey(privKey)
	if err != nil {
		t.Fatal(err)
	}
	pemStr := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pkcs8}))
	saCalls := 0
	saProvider := &ServiceAccountTokenProvider{
		Creds: ServiceAccountCredentials{
			ClientEmail:  "fleet-ctrl@example.invalid",
			PrivateKey:   pemStr,
			PrivateKeyID: "kid-1",
		},
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			saCalls++
			return jsonResp(200, map[string]any{"access_token": "sa-oauth-tok", "expires_in": 3600}), nil
		}),
	}
	saTok, err := saProvider.AccessToken(context.Background())
	if err != nil || saTok != "sa-oauth-tok" || saCalls != 1 {
		t.Fatalf("unexpected SA token: %q calls=%d err=%v", saTok, saCalls, err)
	}
}

func TestVmPlacementStockoutFallbackAndClaim(t *testing.T) {
	var createCalls []string
	var metaUpdates map[string]string

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		p := req.URL.Path
		switch {
		case strings.HasSuffix(p, "/instances") && req.Method == http.MethodPost:
			var body map[string]any
			_ = json.NewDecoder(req.Body).Decode(&body)
			sched, _ := body["scheduling"].(map[string]any)
			model, _ := sched["provisioningModel"].(string)
			parts := strings.Split(p, "/")
			zone := parts[len(parts)-2]
			createCalls = append(createCalls, zone+":"+model)
			if model == "SPOT" {
				return jsonResp(503, map[string]any{
					"error": map[string]any{
						"message": "Stockout",
						"errors":  []map[string]string{{"reason": "ZONE_RESOURCE_POOL_EXHAUSTED"}},
					},
				}), nil
			}
			return jsonResp(200, ComputeOperation{Name: "op-create-1", Status: "DONE"}), nil
		case strings.Contains(p, "/operations/"):
			return jsonResp(200, ComputeOperation{Name: "op-create-1", Status: "DONE"}), nil
		case strings.HasSuffix(p, "/setMetadata") && req.Method == http.MethodPost:
			var body struct {
				Fingerprint string `json:"fingerprint"`
				Items       []struct {
					Key   string `json:"key"`
					Value string `json:"value"`
				} `json:"items"`
			}
			_ = json.NewDecoder(req.Body).Decode(&body)
			metaUpdates = map[string]string{}
			for _, it := range body.Items {
				metaUpdates[it.Key] = it.Value
			}
			return jsonResp(200, ComputeOperation{Name: "op-meta-1", Status: "DONE"}), nil
		case strings.Contains(p, "/instances/vm-1") && req.Method == http.MethodGet:
			return jsonResp(200, map[string]any{
				"id":                "123456",
				"name":              "vm-1",
				"zone":              "zones/us-central1-a",
				"status":            "RUNNING",
				"machineType":       "zones/us-central1-a/machineTypes/n2-standard-4",
				"scheduling":        map[string]any{"provisioningModel": "STANDARD"},
				"networkInterfaces": []map[string]any{{"networkIP": "10.128.0.5"}},
				"metadata": map[string]any{
					"fingerprint": "fp-1",
					"items":       []map[string]string{{"key": "existing", "value": "yes"}},
				},
			}), nil
		}
		return jsonResp(404, nil), nil
	})

	httpClient := NewComputeHTTPClient("example-gcp-project", StaticTokenProvider{Token: "tok"}, rt)
	httpClient.PollInterval = time.Millisecond
	vmClient := NewGCEVmClient(httpClient)

	vm, err := vmClient.PlaceAcrossZones(context.Background(), []string{"us-central1-a", "us-central1-b"}, VmCreateOpts{
		Name:              "vm-1",
		MachineType:       "n2-standard-4",
		ProvisioningModel: ProvisioningSpot,
		BootImage:         "projects/octogee/global/images/vm-os-1",
	}, true)
	if err != nil || vm == nil || vm.InternalIP != "10.128.0.5" {
		t.Fatalf("PlaceAcrossZones failed: vm=%+v err=%v", vm, err)
	}
	if len(createCalls) != 3 || createCalls[2] != "us-central1-a:STANDARD" {
		t.Fatalf("expected 2 SPOT attempts then STANDARD fallback, got %v", createCalls)
	}

	_, err = vmClient.ClaimStandby(context.Background(), "us-central1-a", "vm-1", "uid-1", "gw-1", "lease-1")
	if err != nil {
		t.Fatalf("ClaimStandby failed: %v", err)
	}
	if metaUpdates["octogee-owner-uid"] != "uid-1" || metaUpdates["existing"] != "yes" {
		t.Fatalf("unexpected standby metadata: %+v", metaUpdates)
	}
}

func TestHomeDiskSnapshotAndCopyClient(t *testing.T) {
	usedBetaErase := false
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		p := req.URL.Path
		switch {
		case strings.Contains(p, "/disks/disk-1") && req.Method == http.MethodGet:
			return jsonResp(200, map[string]any{"name": "disk-1", "sizeGb": "50", "users": []string{}}), nil
		case strings.HasSuffix(p, "/disks/disk-1/resize"):
			return jsonResp(200, ComputeOperation{Name: "op-resize", Status: "DONE"}), nil
		case strings.HasSuffix(p, "/disks/disk-1/createSnapshot"):
			return jsonResp(200, ComputeOperation{Name: "op-snap", Status: "DONE"}), nil
		case strings.HasSuffix(p, "/snapshots/snap-1") && req.Method == http.MethodGet:
			return jsonResp(200, map[string]any{"name": "snap-1", "status": "READY", "diskSizeGb": "100", "sourceDisk": "zones/us-central1-a/disks/disk-1"}), nil
		case strings.HasSuffix(p, "/snapshots/snap-1") && req.Method == http.MethodDelete:
			usedBetaErase = strings.Contains(p, "/compute/beta/")
			return jsonResp(200, ComputeOperation{Name: "op-del-snap", Status: "DONE"}), nil
		case strings.Contains(p, "/operations/"):
			return jsonResp(200, ComputeOperation{Name: "op-done", Status: "DONE"}), nil
		case strings.HasSuffix(p, "/internal/home-copy/advance"):
			return jsonResp(200, HomeCopyProgress{OperationID: "op-copy-1", Phase: "copy", Status: "running", BytesTransferred: 1024, BytesTotal: 2048}), nil
		case strings.HasSuffix(p, "/internal/home-copy/op-copy-1/release"):
			return jsonResp(200, map[string]any{"released": true}), nil
		}
		return jsonResp(404, nil), nil
	})
	httpClient := NewComputeHTTPClient("example-gcp-project", StaticTokenProvider{Token: "tok"}, rt)
	httpClient.PollInterval = time.Millisecond
	home := NewHomeDiskClient(httpClient)

	detached, err := home.VerifyDetachedHome(context.Background(), "us-central1-a", "disk-1")
	if err != nil || !detached {
		t.Fatalf("expected detached home disk, detached=%v err=%v", detached, err)
	}
	sz, err := home.ExpandHome(context.Background(), "us-central1-a", "disk-1", 100)
	if err != nil || sz != 100 {
		t.Fatalf("expected resize to 100, got %d err=%v", sz, err)
	}
	snap, err := home.SnapshotStoppedHome(context.Background(), "us-central1-a", "disk-1", "snap-1", nil)
	if err != nil || snap.SnapshotName != "snap-1" || snap.SizeGb != 100 {
		t.Fatalf("unexpected snapshot: %+v err=%v", snap, err)
	}
	if err := home.EraseHomeSnapshot(context.Background(), "snap-1", true); err != nil || !usedBetaErase {
		t.Fatalf("expected beta erase, usedBeta=%v err=%v", usedBetaErase, err)
	}

	vmEdgeBase := (&url.URL{Scheme: "http", Host: "vm-edge:3003"}).String()
	copyClient := NewHomeCopyClient(rt, "secret")
	prog, err := copyClient.Advance(context.Background(), vmEdgeBase, map[string]any{"operationId": "op-copy-1"})
	if err != nil || prog.BytesTransferred != 1024 {
		t.Fatalf("unexpected home copy progress: %+v err=%v", prog, err)
	}
	if err := copyClient.Release(context.Background(), vmEdgeBase, "op-copy-1"); err != nil {
		t.Fatalf("home copy release failed: %v", err)
	}
}

func TestPlacementAndVmEndpoints(t *testing.T) {
	zones := SpreadZones(
		[]string{"us-central1-a", "us-central1-b", "us-central1-c"},
		[]string{"us-central1-a", "us-central1-a", "us-central1-b"},
		map[string]bool{"us-central1-c": true},
	)
	if zones[0] != "us-central1-b" || zones[2] != "us-central1-c" {
		t.Fatalf("unexpected zone spread order: %v", zones)
	}

	probe := CreateVMReadinessProbe("3003", time.Second, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return jsonResp(200, map[string]any{"ready": true}), nil
	}), nil)
	snap := ListVMEndpoints(context.Background(), "gw-vm-1", "RUNNING", "999", "octogee-vm-1", "10.0.0.8", probe)
	if len(snap.Pods) != 1 || !snap.Pods[0].Ready || snap.Pods[0].UID != "octogee-gateway-gw-vm-1-999" {
		t.Fatalf("unexpected VM endpoint snapshot: %+v", snap)
	}
}
