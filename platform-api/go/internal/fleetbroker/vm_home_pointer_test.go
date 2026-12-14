package fleetbroker

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type pointerBucket struct {
	*memBlobStore
	pointer           []byte
	generation        uint64
	revision          *string
	archiveSize       string
	archiveGeneration string
	archiveErr        error
	downloadErr       error
	beforeSave        func(VmHomeCheckpoint)
	afterSaveErr      error
	writes            []string
}

func newPointerBucket() *pointerBucket {
	return &pointerBucket{memBlobStore: newMemBlobStore(), generation: 9007199254740993, archiveSize: "2048", archiveGeneration: "9007199254740995"}
}

func (b *pointerBucket) put(cp VmHomeCheckpoint) {
	b.pointer, _ = json.Marshal(cp)
	b.generation++
}

func (b *pointerBucket) current(t *testing.T) VmHomeCheckpoint {
	t.Helper()
	var cp VmHomeCheckpoint
	if err := json.Unmarshal(b.pointer, &cp); err != nil {
		t.Fatalf("pointer %s: %v", b.pointer, err)
	}
	return cp
}

func (b *pointerBucket) Metadata(_ context.Context, key string) (*BlobMetadata, error) {
	if b.archiveErr != nil {
		return nil, b.archiveErr
	}
	return &BlobMetadata{Size: b.archiveSize, Generation: b.archiveGeneration}, nil
}

func (b *pointerBucket) Download(_ context.Context, key string) (*BlobObject, error) {
	if b.downloadErr != nil {
		return nil, b.downloadErr
	}
	if b.pointer == nil {
		return nil, nil
	}
	revision := strconv.FormatUint(b.generation, 10)
	if b.revision != nil {
		revision = *b.revision
	}
	return &BlobObject{Bytes: b.pointer, Revision: revision}, nil
}

func (b *pointerBucket) Save(_ context.Context, key string, data []byte, _ string, ifGen string) error {
	if b.beforeSave != nil {
		var cp VmHomeCheckpoint
		_ = json.Unmarshal(data, &cp)
		b.beforeSave(cp)
	}
	if ifGen == "0" && b.pointer != nil || ifGen != "0" && ifGen != "" && ifGen != strconv.FormatUint(b.generation, 10) {
		return ErrBlobPreconditionFailed
	}
	b.writes = append(b.writes, ifGen)
	b.pointer = append([]byte(nil), data...)
	b.generation++
	return b.afterSaveErr
}

func TestComputerHomeCommitNeverOverwritesAPointerWithoutAGeneration(t *testing.T) {
	owner, slug, runtime, live := "uid-bob", "bob", "gce-vm", 1
	rt := &platformstate.FleetRegistryRecord{GatewayID: "b-x", Runtime: &runtime, VM: map[string]any{"instanceId": "4242"}, VMHome: map[string]any{}}
	store := &mockFleetStore{
		users: map[string]*platformstate.PlatformUserRecord{owner: {UID: owner, Slug: &slug, Revision: "1"}},
		roots: map[string]*platformstate.GatewayRoot{"b-x": {GatewayID: "b-x", GatewayClass: "isolated", DesiredStatus: "running", LatestRelease: 1, DesiredRelease: 1, LiveRelease: &live, OwnerUID: &owner, BuilderSlug: &slug}},
		fleet: map[string]*platformstate.FleetRegistryRecord{"b-x": rt},
	}
	bound := middleware.BoundTenant{Kind: "gateway", GatewayID: "b-x", OwnerUID: owner, PodName: "octogee-gw-b-x", PodUID: "4242"}
	sha := strings.Repeat("a", 64)
	bucket := newPointerBucket()
	bucket.put(VmHomeCheckpoint{Name: "20260905T101500Z.tar.gz", Size: 2048, Sha256: sha, InstanceID: "4242", Generation: "9007199254740995", CompletedAt: 1})
	noGeneration := ""
	bucket.revision = &noGeneration
	before := string(bucket.pointer)
	deps := FleetDeps{Store: store, Blobs: bucket, Now: func() time.Time { return time.UnixMilli(1788603301000) }}
	got := postFleet(t, deps, bound, "/computer-home/commit", `{"gatewayId":"b-x","slug":"bob","name":"20260905T101501Z.tar.gz","size":2048,"sha256":"`+sha+`","requestedAt":null}`, 409)
	if got["error"] != "current_pointer_corrupt" || len(bucket.writes) != 0 || string(bucket.pointer) != before || rt.VMHome["lastCheckpoint"] != nil {
		t.Fatalf("commit = %v, writes %v, pointer %s, vmHome %v", got, bucket.writes, bucket.pointer, rt.VMHome)
	}
}
