package compute

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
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
	const oauthEndpoint = "https://oauth2.googleapis.com/token"
	requested := time.Now().Unix()
	saCalls := 0
	saProvider := &ServiceAccountTokenProvider{
		Creds: ServiceAccountCredentials{
			ClientEmail:  "fleet-ctrl@example.invalid",
			PrivateKey:   pemStr,
			PrivateKeyID: "kid-1",
		},
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			saCalls++
			if req.Method != http.MethodPost || req.URL.String() != oauthEndpoint || req.FormValue("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
				t.Errorf("token request = %s %s %v", req.Method, req.URL, req.Form)
			}
			header, claims := verifyAssertion(t, &privKey.PublicKey, req.FormValue("assertion"))
			if want := map[string]any{"alg": "RS256", "typ": "JWT", "kid": "kid-1"}; !reflect.DeepEqual(header, want) {
				t.Errorf("assertion header = %v, want %v", header, want)
			}
			issued, _ := claims["iat"].(float64)
			if want := map[string]any{"iss": "fleet-ctrl@example.invalid", "aud": oauthEndpoint, "scope": "https://www.googleapis.com/auth/compute", "iat": issued, "exp": issued + 3600}; !reflect.DeepEqual(claims, want) || issued < float64(requested) || issued > float64(time.Now().Unix()) {
				t.Errorf("assertion claims = %v, want %v issued since %d", claims, want, requested)
			}
			return jsonResp(200, map[string]any{"access_token": "sa-oauth-tok", "expires_in": 3600}), nil
		}),
	}
	saTok, err := saProvider.AccessToken(context.Background())
	if err != nil || saTok != "sa-oauth-tok" || saCalls != 1 {
		t.Fatalf("unexpected SA token: %q calls=%d err=%v", saTok, saCalls, err)
	}
}

// verifyAssertion checks the signature the way the token endpoint does, over the encoded text it received.
func verifyAssertion(t *testing.T, key *rsa.PublicKey, assertion string) (header, claims map[string]any) {
	t.Helper()
	parts := strings.Split(assertion, ".")
	if len(parts) != 3 {
		t.Fatalf("assertion has %d parts, want 3", len(parts))
	}
	decoded := make([][]byte, len(parts))
	for i, part := range parts {
		raw, err := base64.RawURLEncoding.DecodeString(part)
		if err != nil {
			t.Fatal(err)
		}
		decoded[i] = raw
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], decoded[2]); err != nil {
		t.Errorf("assertion is not signed by the service account key: %v", err)
	}
	if err := json.Unmarshal(decoded[0], &header); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(decoded[1], &claims); err != nil {
		t.Fatal(err)
	}
	return header, claims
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
			disks := body["disks"].([]any)
			boot := disks[0].(map[string]any)["initializeParams"].(map[string]any)
			home := disks[1].(map[string]any)
			data := home["initializeParams"].(map[string]any)
			labels := data["labels"].(map[string]any)
			if !strings.HasSuffix(boot["diskType"].(string), "/pd-ssd") || boot["diskSizeGb"] != "25" || home["autoDelete"] != false || data["diskName"] != "vm-1-home" || labels["octogee-owner-uid"] != "alice" || labels["octogee-storage"] != "customer-home" {
				t.Fatal("invalid scoped disk request")
			}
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
		Name: "vm-1", BootDiskSizeGiB: 25, BootDiskType: "pd-ssd", HomeDiskSizeGiB: 30, Labels: map[string]string{"octogee-owner-uid": "alice"},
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

func TestVmCreateHardeningAndClaimStandbyCAS(t *testing.T) {
	var createdShielded map[string]any
	var createdMeta map[string]string
	getCount := 0
	currentFingerprint := "fp-initial"
	currentOwner := ""
	setMetaCalls := 0

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		p := req.URL.Path
		switch {
		case strings.HasSuffix(p, "/instances") && req.Method == http.MethodPost:
			var body map[string]any
			_ = json.NewDecoder(req.Body).Decode(&body)
			createdShielded, _ = body["shieldedInstanceConfig"].(map[string]any)
			createdMeta = map[string]string{}
			if metaObj, ok := body["metadata"].(map[string]any); ok {
				if items, ok := metaObj["items"].([]any); ok {
					for _, raw := range items {
						item, _ := raw.(map[string]any)
						k, _ := item["key"].(string)
						v, _ := item["value"].(string)
						createdMeta[k] = v
					}
				}
			}
			return jsonResp(200, ComputeOperation{Name: "op-create", Status: "DONE"}), nil
		case strings.Contains(p, "/operations/"):
			return jsonResp(200, ComputeOperation{Name: "op-done", Status: "DONE"}), nil
		case strings.Contains(p, "/instances/vm-cas") && req.Method == http.MethodGet:
			getCount++
			// Simulate a concurrent writer mutating the instance fingerprint immediately after the initial Get!
			fp := currentFingerprint
			if getCount == 1 {
				currentFingerprint = "fp-mutated-by-rival"
			}
			items := []map[string]string{{"key": "existing", "value": "1"}}
			if currentOwner != "" {
				items = append(items, map[string]string{"key": "octogee-owner-uid", "value": currentOwner})
			}
			return jsonResp(200, map[string]any{
				"id":          "777",
				"name":        "vm-cas",
				"zone":        "zones/us-central1-a",
				"status":      "RUNNING",
				"machineType": "zones/us-central1-a/machineTypes/n2-standard-2",
				"metadata": map[string]any{
					"fingerprint": fp,
					"items":       items,
				},
			}), nil
		case strings.HasSuffix(p, "/setMetadata") && req.Method == http.MethodPost:
			setMetaCalls++
			var body struct {
				Fingerprint string `json:"fingerprint"`
			}
			_ = json.NewDecoder(req.Body).Decode(&body)
			if body.Fingerprint != currentFingerprint {
				return jsonResp(412, map[string]any{
					"error": map[string]any{
						"code":    412,
						"message": "Supplied fingerprint does not match current metadata fingerprint.",
						"errors":  []map[string]string{{"reason": "conditionNotMet"}},
					},
				}), nil
			}
			return jsonResp(200, ComputeOperation{Name: "op-meta", Status: "DONE"}), nil
		}
		return jsonResp(404, nil), nil
	})

	httpClient := NewComputeHTTPClient("example-gcp-project", StaticTokenProvider{Token: "tok"}, rt)
	httpClient.PollInterval = time.Millisecond
	vmClient := NewGCEVmClient(httpClient)

	// 1. Create MUST set block-project-ssh-keys="true", keep vTPM + integrity monitoring on,
	//    and leave enableSecureBoot=false because octogee-computer uses an unsigned UEFI bootloader.
	_, err := vmClient.Create(context.Background(), VmCreateOpts{
		Name:        "vm-cas",
		Zone:        "us-central1-a",
		MachineType: "n2-standard-2",
		BootImage:   "projects/octogee/global/images/vm-os-1",
	})
	if err != nil {
		t.Fatalf("Create failed: %v", err)
	}
	if createdMeta["block-project-ssh-keys"] != "true" {
		t.Errorf("expected block-project-ssh-keys=true in default VM metadata, got %+v", createdMeta)
	}
	if createdShielded["enableSecureBoot"] != false || createdShielded["enableVtpm"] != true || createdShielded["enableIntegrityMonitoring"] != true {
		t.Errorf("expected shieldedInstanceConfig enableSecureBoot=false, enableVtpm=true, enableIntegrityMonitoring=true, got %+v", createdShielded)
	}

	// 2. ClaimStandby MUST pass the initial Get's MetadataFingerprint directly to /setMetadata (failing 412 on concurrent mutation)
	//    instead of re-fetching via SetMetadata and silently clobbering a rival claim!
	getCount = 0
	currentFingerprint = "fp-initial"
	setMetaCalls = 0
	if _, err := vmClient.ClaimStandby(context.Background(), "us-central1-a", "vm-cas", "uid-1", "gw-1", "lease-1"); err == nil {
		t.Fatal("ClaimStandby succeeded despite concurrent metadata mutation — re-fetched fingerprint defeated optimistic concurrency!")
	}
	if getCount != 1 {
		t.Errorf("expected ClaimStandby to issue exactly 1 Get before /setMetadata, got %d", getCount)
	}

	// 3. ClaimStandby MUST reject claims if inst.Metadata["octogee-owner-uid"] is already set to another user!
	getCount = 10 // keep fingerprint stable
	currentFingerprint = "fp-stable"
	currentOwner = "uid-other"
	setMetaCalls = 0
	if _, err := vmClient.ClaimStandby(context.Background(), "us-central1-a", "vm-cas", "uid-1", "gw-1", "lease-1"); err == nil || setMetaCalls != 0 {
		t.Fatalf("expected ClaimStandby to reject VM already owned by uid-other without calling setMetadata, err=%v setMetaCalls=%d", err, setMetaCalls)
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
	if len(snap.Pods) != 1 || !snap.Pods[0].Ready || snap.Pods[0].UID != "octogee-gateway-gw-vm-1-vm-999" || len(snap.ObservedPodUIDs) != 1 || snap.ObservedPodUIDs[0] != snap.Pods[0].UID {
		t.Fatalf("unexpected VM endpoint snapshot: %+v", snap)
	}
}

func TestGuestEvidence(t *testing.T) {
	for _, failure := range []string{"", "swap", "foreign", "automatic-delete", "incomplete"} {
		t.Run("inventory-"+failure, func(t *testing.T) {
			reads := 0
			base := "projects/fleet/zones/z/disks/"
			client := NewGCEVmClient(NewComputeHTTPClient("fleet", StaticTokenProvider{Token: "fixture"}, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.HasSuffix(req.URL.Path, "/aggregated/instances"):
					if req.URL.Query().Get("pageToken") == "" {
						return jsonResp(200, map[string]any{"nextPageToken": "next"}), nil
					}
					if failure == "incomplete" {
						return jsonResp(200, map[string]any{"unreachables": []string{"z"}}), nil
					}
					return jsonResp(200, map[string]any{"items": map[string]any{"zones/z": map[string]any{"instances": []any{map[string]any{"id": "42", "name": "alice"}}}}}), nil
				case strings.HasSuffix(req.URL.Path, "/instances/alice"):
					return jsonResp(200, map[string]any{"name": "alice", "id": "42", "metadata": map[string]any{"items": []any{map[string]string{"key": "gateway-id", "value": "gw"}, map[string]string{"key": "octogee-owner-uid", "value": "Alice"}}}, "disks": []any{map[string]any{"boot": true, "source": base + "boot"}, map[string]any{"deviceName": "octogee-home", "source": base + "home", "autoDelete": failure == "automatic-delete"}}}), nil
				case strings.HasSuffix(req.URL.Path, "/disks/home"):
					reads++
					owner, id := "alice", "11"
					if failure == "foreign" {
						owner = "other"
					}
					if failure == "swap" && reads == 2 {
						id = "12"
					}
					return jsonResp(200, map[string]any{"id": id, "name": "home", "sizeGb": "40", "type": "pd-balanced", "labels": map[string]string{"octogee-owner-uid": owner}}), nil
				case strings.HasSuffix(req.URL.Path, "/disks/boot"):
					return jsonResp(200, map[string]any{"id": "77", "sourceImageId": "99"}), nil
				}
				t.Fatalf("unexpected path %s", req.URL.Path)
				return nil, nil
			})))
			inventory, err := client.List(t.Context(), "", map[string]string{"purpose": "octogee-computer"})
			if failure == "incomplete" {
				if err == nil {
					t.Fatal("partial inventory accepted")
				}
				return
			}
			if err != nil || len(inventory) != 1 {
				t.Fatal("missed paginated inventory", err)
			}
			evidence, err := client.VerifiedGuestDisks(t.Context(), inventory[0], "Alice", "gw")
			if failure != "" {
				if err == nil {
					t.Fatal("unverified home retained")
				}
				return
			}
			if err != nil || evidence.BootDiskID != "77" || evidence.BootImageID != "99" || evidence.Home["id"] != "11" || evidence.Home["source"] != base+"home" {
				t.Fatal("invalid guest evidence", err)
			}
		})
	}
}

func TestDetachedOwnerHome(t *testing.T) {
	home := map[string]any{"projectId": "fleet", "zone": "z", "name": "home", "source": "projects/fleet/zones/z/disks/home", "id": "15"}
	for _, tc := range []struct {
		name, id, owner string
		attached, ok    bool
	}{{"detached", "15", "alice", false, true}, {"wrong-owner", "15", "other", false, false}, {"attached", "15", "alice", true, false}, {"recreated", "16", "alice", false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			client := NewGCEVmClient(NewComputeHTTPClient("fleet", StaticTokenProvider{Token: "fixture"}, roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(req.URL.Path, "/projects/fleet/zones/z/disks/home") || req.Method != "GET" {
					t.Fatal("unexpected disk action")
				}
				disk := map[string]any{"name": "home", "id": tc.id, "labels": map[string]string{"octogee-owner-uid": tc.owner, "octogee-storage": "customer-home"}}
				if tc.attached {
					disk["users"] = []string{"current"}
				}
				return jsonResp(200, disk), nil
			})))
			if err := client.VerifyDetachedOwnerHome(t.Context(), home, "Alice"); (err == nil) != tc.ok {
				t.Fatal("unexpected home admission", err)
			}
		})
	}
}
func TestEraseDetachedOwnerHome(t *testing.T) {
	home := map[string]any{"projectId": "fleet", "zone": "z", "name": "home", "source": "projects/fleet/zones/z/disks/home", "id": "15"}
	deleted := false
	client := NewGCEVmClient(NewComputeHTTPClient("fleet", StaticTokenProvider{Token: "fixture"}, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/projects/fleet/zones/z/operations/erased") {
			return jsonResp(200, map[string]any{"name": "erased", "status": "DONE"}), nil
		}
		if !strings.HasSuffix(req.URL.Path, "/projects/fleet/zones/z/disks/home") {
			t.Fatal("wrong disk request")
		}
		if deleted {
			if req.Method != "GET" {
				t.Fatal("repeated deletion")
			}
			return jsonResp(404, map[string]any{}), nil
		}
		if req.Method == "DELETE" {
			deleted = true
			return jsonResp(200, map[string]string{"name": "erased"}), nil
		}
		return jsonResp(200, map[string]any{"name": "home", "id": "15", "labels": map[string]string{"octogee-owner-uid": "alice", "octogee-storage": "customer-home"}}), nil
	})))
	if err := client.EraseDetachedOwnerHome(t.Context(), home, "Alice", func() error { return context.Canceled }); err == nil || deleted {
		t.Fatal("lost job authority")
	}
	for range 2 {
		if err := client.EraseDetachedOwnerHome(t.Context(), home, "Alice", func() error { return nil }); err != nil || !deleted {
			t.Fatal("idempotent home erasure failed", err)
		}
	}
}

func TestPreemptionUsesExactInstanceAndLatestInsertAcrossPages(t *testing.T) {
	calls := 0
	client := NewGCEVmClient(NewComputeHTTPClient("fleet", StaticTokenProvider{Token: "fixture"}, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		calls++
		q := req.URL.Query()
		if !strings.HasSuffix(req.URL.Path, "/projects/fleet/zones/z/operations") || q.Get("filter") != `operationType = "compute.instances.preempted"` {
			t.Fatalf("unexpected operation request %v", req.URL)
		}
		switch q.Get("pageToken") {
		case "":
			return jsonResp(200, map[string]any{"nextPageToken": "p&2", "items": []any{map[string]any{"targetLink": "/instances/other-vm", "insertTime": "2026-12-13T10:00:09Z"}, map[string]any{"targetLink": "/instances/vm", "insertTime": "2026-12-13T10:00:01Z"}}}), nil
		case "p&2":
			return jsonResp(200, map[string]any{"items": []any{map[string]any{"targetLink": "/instances/vm", "insertTime": "2026-12-13T10:00:03.5Z"}, map[string]any{"targetLink": "/instances/vm", "insertTime": "2026-12-13T10:00:02Z"}}}), nil
		default:
			t.Fatalf("invalid paging %v", q)
			return nil, context.Canceled
		}
	})))
	got, err := client.LastPreemptedAt(t.Context(), "z", "vm")
	if err != nil || got == nil || *got != time.Date(2026, 12, 13, 10, 0, 3, 500000000, time.UTC).UnixMilli() || calls != 2 {
		t.Fatalf("latest preemption: %v %v", got, err)
	}
}

func TestVmCreateDefaultsBootDiskToPdBalancedAndHonorsExplicitOverride(t *testing.T) {
	var seenBootTypes []string
	var seenBootSizes []any
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		p := req.URL.Path
		switch {
		case strings.HasSuffix(p, "/instances") && req.Method == http.MethodPost:
			var body map[string]any
			_ = json.NewDecoder(req.Body).Decode(&body)
			disks := body["disks"].([]any)
			boot := disks[0].(map[string]any)["initializeParams"].(map[string]any)
			diskType, _ := boot["diskType"].(string)
			seenBootTypes = append(seenBootTypes, diskType)
			seenBootSizes = append(seenBootSizes, boot["diskSizeGb"])
			return jsonResp(200, ComputeOperation{Name: "op-create", Status: "DONE"}), nil
		case strings.Contains(p, "/operations/"):
			return jsonResp(200, ComputeOperation{Name: "op-create", Status: "DONE"}), nil
		case strings.Contains(p, "/instances/") && req.Method == http.MethodGet:
			return jsonResp(200, map[string]any{
				"id":          "42",
				"name":        "vm-boot",
				"zone":        "zones/us-central1-a",
				"status":      "RUNNING",
				"machineType": "zones/us-central1-a/machineTypes/e2-standard-2",
			}), nil
		}
		return jsonResp(404, nil), nil
	})
	httpClient := NewComputeHTTPClient("example-gcp-project", StaticTokenProvider{Token: "tok"}, rt)
	httpClient.PollInterval = time.Millisecond
	vmClient := NewGCEVmClient(httpClient)

	if _, err := vmClient.Create(t.Context(), VmCreateOpts{
		Name:            "vm-default",
		Zone:            "us-central1-a",
		MachineType:     "e2-standard-2",
		BootImage:       "projects/octogee/global/images/vm-os-1",
		BootDiskSizeGiB: 80,
	}); err != nil {
		t.Fatalf("default boot disk create failed: %v", err)
	}
	if _, err := vmClient.Create(t.Context(), VmCreateOpts{
		Name:            "vm-ssd",
		Zone:            "us-central1-a",
		MachineType:     "e2-standard-2",
		BootImage:       "projects/octogee/global/images/vm-os-1",
		BootDiskSizeGiB: 80,
		BootDiskType:    "pd-ssd",
	}); err != nil {
		t.Fatalf("explicit pd-ssd create failed: %v", err)
	}
	if _, err := vmClient.Create(t.Context(), VmCreateOpts{
		Name:            "vm-invalid",
		Zone:            "us-central1-a",
		MachineType:     "e2-standard-2",
		BootImage:       "projects/octogee/global/images/vm-os-1",
		BootDiskSizeGiB: 80,
		BootDiskType:    "pd-extreme",
	}); err == nil {
		t.Fatal("invalid boot disk type accepted")
	}

	if len(seenBootTypes) != 2 || seenBootTypes[0] != "zones/us-central1-a/diskTypes/pd-balanced" || seenBootTypes[1] != "zones/us-central1-a/diskTypes/pd-ssd" {
		t.Fatalf("unexpected boot disk types: %v", seenBootTypes)
	}
	if seenBootSizes[0] != "80" || seenBootSizes[1] != "80" {
		t.Fatalf("unexpected boot disk sizes: %v", seenBootSizes)
	}
}

func TestVmCreateAndPlaceAcrossZonesZeroGSAOmitsServiceAccountAndScopes(t *testing.T) {
	var bodies []map[string]any
	var lastAttached []ServiceAccount
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		p := req.URL.Path
		switch {
		case strings.HasSuffix(p, "/instances") && req.Method == http.MethodPost:
			var body map[string]any
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Fatalf("decode insert payload: %v", err)
			}
			bodies = append(bodies, body)
			lastAttached = nil
			if rawSAs, ok := body["serviceAccounts"].([]any); ok {
				for _, entry := range rawSAs {
					m, _ := entry.(map[string]any)
					email, _ := m["email"].(string)
					var scopes []string
					for _, s := range m["scopes"].([]any) {
						scopes = append(scopes, s.(string))
					}
					lastAttached = append(lastAttached, ServiceAccount{Email: email, Scopes: scopes})
				}
			}
			return jsonResp(200, ComputeOperation{Name: "op-create-zero-gsa", Status: "DONE"}), nil
		case strings.Contains(p, "/operations/"):
			return jsonResp(200, ComputeOperation{Name: "op-create-zero-gsa", Status: "DONE"}), nil
		case strings.Contains(p, "/instances/") && req.Method == http.MethodGet:
			resp := map[string]any{
				"id":          "888",
				"name":        "vm-zero-gsa",
				"zone":        "zones/us-central1-a",
				"status":      "RUNNING",
				"machineType": "zones/us-central1-a/machineTypes/e2-standard-2",
			}
			if len(lastAttached) > 0 {
				resp["serviceAccounts"] = lastAttached
			}
			return jsonResp(200, resp), nil
		}
		return jsonResp(404, nil), nil
	})
	httpClient := NewComputeHTTPClient("example-gcp-project", StaticTokenProvider{Token: "tok"}, rt)
	httpClient.PollInterval = time.Millisecond
	vmClient := NewGCEVmClient(httpClient)

	for _, tc := range []struct {
		name string
		opts VmCreateOpts
	}{
		{
			name: "empty ServiceAccount",
			opts: VmCreateOpts{Name: "vm-empty", Zone: "us-central1-a", MachineType: "e2-standard-2", BootImage: "projects/octogee/global/images/vm-os-1"},
		},
		{
			name: "none ServiceAccount sentinel",
			opts: VmCreateOpts{Name: "vm-none", Zone: "us-central1-a", MachineType: "e2-standard-2", BootImage: "projects/octogee/global/images/vm-os-1", ServiceAccount: "none"},
		},
		{
			name: "NONE uppercase ServiceAccount sentinel",
			opts: VmCreateOpts{Name: "vm-none-upper", Zone: "us-central1-a", MachineType: "e2-standard-2", BootImage: "projects/octogee/global/images/vm-os-1", ServiceAccount: " NONE "},
		},
		{
			name: "empty ServiceAccountEmail field",
			opts: VmCreateOpts{Name: "vm-email-empty", Zone: "us-central1-a", MachineType: "e2-standard-2", BootImage: "projects/octogee/global/images/vm-os-1", ServiceAccountEmail: ""},
		},
		{
			name: "DisableServiceAccount overrides non-empty ServiceAccountEmail",
			opts: VmCreateOpts{Name: "vm-disabled-sa", Zone: "us-central1-a", MachineType: "e2-standard-2", BootImage: "projects/octogee/global/images/vm-os-1", ServiceAccountEmail: "vm@example.iam.gserviceaccount.com", DisableServiceAccount: true},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bodies = nil
			vm, err := vmClient.PlaceAcrossZones(t.Context(), []string{"us-central1-a"}, tc.opts, false)
			if err != nil {
				t.Fatalf("PlaceAcrossZones failed: %v", err)
			}
			if len(bodies) != 1 {
				t.Fatalf("expected 1 insert call, got %d", len(bodies))
			}
			if saField, present := bodies[0]["serviceAccounts"]; present {
				t.Fatalf("expected serviceAccounts omitted for zero-GSA VM, got %+v", saField)
			}
			if len(vm.ServiceAccounts) != 0 {
				t.Fatalf("expected zero attached ServiceAccounts, got %+v", vm.ServiceAccounts)
			}
			if !vm.HasIdentity("") || !vm.HasIdentity("none") {
				t.Fatalf("expected zero-GSA VM to satisfy HasIdentity(\"\") and HasIdentity(\"none\")")
			}
			if vm.HasIdentity("vm@example.iam.gserviceaccount.com") {
				t.Fatal("zero-GSA VM must not match non-empty GSA identity")
			}
		})
	}

	// Explicit ServiceAccountEmail attaches GSA and fails zero-GSA HasIdentity("").
	bodies = nil
	explicitVM, err := vmClient.Create(t.Context(), VmCreateOpts{
		Name:                "vm-explicit-sa",
		Zone:                "us-central1-a",
		MachineType:         "e2-standard-2",
		BootImage:           "projects/octogee/global/images/vm-os-1",
		ServiceAccountEmail: "vm@example.iam.gserviceaccount.com",
	})
	if err != nil {
		t.Fatalf("explicit GSA Create failed: %v", err)
	}
	if !explicitVM.HasIdentity("vm@example.iam.gserviceaccount.com") || explicitVM.HasIdentity("") || explicitVM.HasIdentity("none") {
		t.Fatalf("unexpected HasIdentity on explicit GSA VM: %+v", explicitVM.ServiceAccounts)
	}

	// Never permit "default" to attach the Compute Engine default service account.
	bodies = nil
	if _, err := vmClient.Create(t.Context(), VmCreateOpts{
		Name:           "vm-default-sa",
		Zone:           "us-central1-a",
		MachineType:    "e2-standard-2",
		BootImage:      "projects/octogee/global/images/vm-os-1",
		ServiceAccount: "default",
	}); err == nil || len(bodies) != 0 {
		t.Fatalf("expected default Compute Engine service account to be rejected before insert, err=%v calls=%d", err, len(bodies))
	}
}
