package compute

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestOwnedArchiveLifecycle(t *testing.T) {
	const uid, zone, name = "Alice", "us-central1-a", "home-archive-fixture"
	const base = "projects/fleet/zones/us-central1-a/"
	const source = base + "disks/home"
	const snap = "projects/fleet/global/snapshots/" + name
	home := map[string]any{"projectId": "fleet", "zone": zone, "name": "home", "source": source, "sizeGb": 30, "id": "421"}
	vm := VmDescription{Name: "computer", ID: "322", Zone: zone}
	storage := map[string]string{"octogee-owner-uid": "alice", "octogee-storage": "customer-home"}
	var snapshot, restored map[string]any
	active, recoverable := false, false
	writes := 0
	api := NewComputeHTTPClient("fleet", StaticTokenProvider{Token: "fixture"}, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		p := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/compute/v1/"), "/compute/beta/")
		if r.Method != "GET" {
			writes++
			if len(r.URL.Query().Get("requestId")) != 36 {
				t.Fatal("no operation idempotency key")
			}
			var body map[string]any
			if r.Method == "POST" {
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
			}
			switch r.Method + " " + p {
			case "POST " + source + "/createSnapshot":
				if active || body["name"] != name {
					t.Fatal("unexpected snapshot creation")
				}
				snapshot = body
				active = true
				maps.Copy(snapshot, map[string]any{"id": "632", "sourceDisk": source, "sourceDiskId": "421", "diskSizeGb": "30", "status": "READY", "selfLink": snap})
			case "POST " + base + "disks":
				restored = body
				maps.Copy(restored, map[string]any{"sourceSnapshotId": "632", "status": "READY", "id": "945"})
			case "DELETE " + snap:
				active = false
				recoverable = true
			case "DELETE projects/fleet/global/recoverableSnapshots/copy":
				recoverable = false
			default:
				t.Fatal("unexpected compute action", r.Method, p)
			}
			return jsonResp(200, map[string]any{"name": "op"}), nil
		}
		switch p {
		case base + "instances/computer":
			return jsonResp(200, map[string]any{"name": "computer", "id": vm.ID, "zone": zone, "status": "TERMINATED", "metadata": map[string]any{"items": []any{map[string]any{"key": "octogee-owner-uid", "value": uid}}}}), nil
		case source:
			return jsonResp(200, map[string]any{"id": "421", "name": "home", "sizeGb": "30", "labels": storage, "users": []string{base + "instances/computer"}}), nil
		case base + "operations/op", "projects/fleet/global/operations/op":
			return jsonResp(200, map[string]any{"status": "DONE"}), nil
		case snap:
			if active {
				return jsonResp(200, snapshot), nil
			}
		case base + "disks/restore":
			if restored != nil {
				return jsonResp(200, restored), nil
			}
		case "projects/fleet/global/recoverableSnapshots":
			if recoverable {
				return jsonResp(200, map[string]any{"items": []any{map[string]any{"id": "987", "name": "copy", "originalResource": snapshot}}}), nil
			}
			return jsonResp(200, map[string]any{}), nil
		default:
			t.Fatal("unexpected compute read", p)
		}
		return jsonResp(404, map[string]any{"error": map[string]any{"message": "missing"}}), nil
	}))
	api.PollInterval = time.Millisecond
	c := NewGCEVmClient(api)
	ctx := t.Context()
	check := func() error { return nil }
	receipt, e := c.ArchiveStoppedHome(ctx, uid, vm, home, name, check)
	if e != nil || receipt["id"] != "632" {
		t.Fatal("snapshot receipt", e)
	}
	if e = c.VerifyOwnedSnapshot(ctx, "alice", receipt); e == nil {
		t.Fatal("case-folded identity accepted")
	}
	for k, bad := range map[string]any{"id": "634", "sourceDiskId": "42", "storageLocations": []string{"us-west1"}, "diskSizeGb": "25", "snapshotType": "ARCHIVE"} {
		saved := snapshot[k]
		snapshot[k] = bad
		if _, e = c.EraseOwnedSnapshot(ctx, uid, receipt, check); e == nil {
			t.Fatal("released changed", k)
		}
		snapshot[k] = saved
	}
	if _, e = c.EraseOwnedSnapshot(ctx, uid, receipt, func() error { return errors.New("fence lost") }); e == nil || writes != 1 {
		t.Fatal("claim lost before release")
	}
	disk, e := c.RestoreOwnedSnapshot(ctx, uid, receipt, zone, "restore", 40, check)
	if e != nil || disk["id"] != "945" || disk["sizeGb"] != int64(40) {
		t.Fatal("restore", disk, e)
	}
	restored["users"] = []string{"other"}
	if _, e = c.RestoreOwnedSnapshot(ctx, uid, receipt, zone, "restore", 40, check); e == nil {
		t.Fatal("reused attached home")
	}
	for _, expected := range []bool{false, false, true} {
		done, e := c.EraseOwnedSnapshot(ctx, uid, receipt, check)
		if e != nil || done != expected {
			t.Fatal("release convergence", e, done)
		}
	}
	if writes != 4 || active || recoverable {
		t.Fatal("unexpected operation count", writes)
	}
}
