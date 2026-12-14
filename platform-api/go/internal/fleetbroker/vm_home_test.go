package fleetbroker

import (
	"maps"
	"strings"
	"testing"
	"time"
)

func TestGuestHomeCheckpoint(t *testing.T) {
	s, b := snapshotFixture()
	mode, owner, slug := "gce-vm", "u1", "alice"
	root, rt := s.roots["gw1"], s.fleet["gw1"]
	root.GatewayClass, root.OwnerUID, root.BuilderSlug = "isolated", &owner, &slug
	rt.Runtime = &mode
	rt.VM = map[string]any{"instanceId": "123"}
	rt.VMHome = map[string]any{"checkpointRequestedAt": 100}
	b.PodUID, b.PodName = "123", "octogee-gateway-gw1-vm-123"
	blobs := newMemBlobStore()
	d := FleetDeps{Blobs: blobs, Store: s, Now: func() time.Time { return time.UnixMilli(1000) }}
	const request = `{"slug":"alice","size":3}`
	const read = "/computer-home/download-url"
	const write = "/computer-home/checkpoint-url"
	const commit = "/computer-home/commit"
	postFleet(t, d, b, read, request, 404)
	signed := postFleet(t, d, b, write, request, 200)
	name := "19700101T000001Z.tar.gz"
	if signed["name"] != name || asObject(signed["upload"])["method"] != "PUT" {
		t.Fatal(signed)
	}
	if err := blobs.Save(t.Context(), VmHomeCheckpointPath(slug, name), []byte("123"), "application/gzip", "0"); err != nil {
		t.Fatal(err)
	}
	req := `{"slug":"alice","size":3,"name":"` + name + `","coverage":"builder-home-v2","writerProtocol":2,"requestedAt":100,"sha256":"` + strings.Repeat("a", 64) + `"}`
	for _, invalid := range []string{strings.Replace(req, ":100", ":1001", 1), strings.Replace(req, "v2", "v1", 1), strings.Replace(req, "Protocol\":2", "Protocol\":4", 1)} {
		postFleet(t, d, b, commit, invalid, 400)
	}
	first := postFleet(t, d, b, commit, req, 200)
	if first["completedAt"] != float64(1000) || first["name"] != name || first["checkpoint"] != nil {
		t.Fatal(first)
	}
	postFleet(t, d, b, commit, strings.Replace(req, ":100", ":50", 1), 200)
	observed := s.users["u1"].Home.HomeCheckpoint
	if observed["generation"] != "1001" || rt.VMHome["checkpointAcknowledgedAt"] != int64(100) || rt.VMHome["checkpointRequestedAt"] != 100 {
		t.Fatal(observed, rt.VMHome)
	}
	restore := maps.Clone(observed)
	rt.VMHome["restoreCheckpoint"] = restore
	downloaded := postFleet(t, d, b, read, request, 200)
	if downloaded["completedAt"] != float64(1000) || downloaded["generation"] != "1001" || downloaded["coverage"] != "builder-home-v2" || asObject(downloaded["download"])["method"] != "GET" {
		t.Fatal(downloaded)
	}
	restore["generation"] = "2002"
	postFleet(t, d, b, read, request, 409)
	delete(rt.VMHome, "restoreCheckpoint")
	for _, path := range []string{read, write, commit, "/computer-home/prune"} {
		postFleet(t, d, b, path, `{"slug":"bob"}`, 403)
		stale := b
		stale.PodUID = "222"
		postFleet(t, d, stale, path, request, 403)
	}
	root.DesiredStatus = "paused"
	live := root.DesiredRelease
	root.LiveRelease = &live
	rt.VM["status"] = "RUNNING"
	rt.VMInstance = map[string]any{"ownerUid": owner, "builderSlug": slug}
	postFleet(t, d, b, write, request, 403)
	rt.VMHome["parkRequestedAt"] = 101
	postFleet(t, d, b, write, request, 403)
	rt.VMHome["checkpointRequestedAt"] = 101
	postFleet(t, d, b, read, request, 403)
	postFleet(t, d, b, write, request, 200)
	postFleet(t, d, b, "/computer-home/prune", request, 403)
	postFleet(t, d, b, commit, req, 409)
	postFleet(t, d, b, commit, strings.Replace(req, ":100", ":101", 1), 200)
	postFleet(t, d, b, write, request, 409)
	if got := postFleet(t, d, b, "/computer-home/prune", request, 200); got["deleted"] != float64(0) {
		t.Fatal(got)
	}
	postFleet(t, d, b, read, request, 403)
	root.DesiredStatus = "retired"
	postFleet(t, d, b, write, request, 403)
	b.FinalHomeCheckpoint = true
	postFleet(t, d, b, write, request, 200)
	postFleet(t, d, b, read, request, 403)
}

func TestGCSUsesDeployedBucket(t *testing.T) {
	t.Setenv("BLOB_GCS_BUCKET", "test-bucket")
	t.Setenv("WORKSPACE_BLOB_BUCKET", "fallback")
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	g, err := NewGCSBlobStoreFromEnv(nil)
	if err != nil || g.bucket != "test-bucket" {
		t.Fatalf("GCS deployment configuration unavailable: %v", err)
	}
}
