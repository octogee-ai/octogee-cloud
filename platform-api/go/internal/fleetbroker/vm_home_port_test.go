package fleetbroker

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

const (
	homeNow         = int64(1788603300500)
	homeCheckpoint  = "20260905T101500Z.tar.gz"
	homeCheckpoint2 = "20260905T101501Z.tar.gz"
)

var homeSha = strings.Repeat("a", 64)

type homeCommitCall struct {
	checkpointPath, currentPath string
	cp                          VmHomeCheckpoint
}

type homePruneCall struct {
	prefix, current string
	keep            int
}

type recordingHomeStore struct {
	current   *VmHomeCheckpoint
	commitErr error
	canonical *VmHomeCheckpoint
	deleted   int
	commits   []homeCommitCall
	reads     []string
	prunes    []homePruneCall
}

func (s *recordingHomeStore) Commit(_ context.Context, checkpointPath, currentPath string, cp VmHomeCheckpoint) (VmHomeCheckpoint, error) {
	s.commits = append(s.commits, homeCommitCall{checkpointPath, currentPath, cp})
	if s.commitErr != nil {
		return VmHomeCheckpoint{}, s.commitErr
	}
	if s.canonical != nil {
		return *s.canonical, nil
	}
	return cp, nil
}

func (s *recordingHomeStore) ReadCurrent(_ context.Context, currentPath string) (*VmHomeCheckpoint, error) {
	s.reads = append(s.reads, currentPath)
	return s.current, nil
}

func (s *recordingHomeStore) Prune(_ context.Context, prefix, current string, keep int) (int, error) {
	s.prunes = append(s.prunes, homePruneCall{prefix, current, keep})
	return s.deleted, nil
}

type recordingSigner struct {
	*memBlobStore
	signed []BlobSignedURLInput
}

func (s *recordingSigner) SignedURL(ctx context.Context, in BlobSignedURLInput, exp time.Time) (*BlobSignedURL, error) {
	s.signed = append(s.signed, in)
	return s.memBlobStore.SignedURL(ctx, in, exp)
}

type homeFixture struct {
	store  *mockFleetStore
	root   *platformstate.GatewayRoot
	rt     *platformstate.FleetRegistryRecord
	home   *recordingHomeStore
	bucket *pointerBucket
	now    int64
	signer *recordingSigner
	bound  middleware.BoundTenant
}

func newHomeFixture() *homeFixture {
	owner, slug, runtime, live := "uid-bob", "bob", "gce-vm", 1
	root := &platformstate.GatewayRoot{GatewayID: "b-x", GatewayClass: "isolated", DesiredStatus: "running", LatestRelease: 1, DesiredRelease: 1, LiveRelease: &live, OwnerUID: &owner, BuilderSlug: &slug}
	rt := &platformstate.FleetRegistryRecord{GatewayID: "b-x", Runtime: &runtime, VM: map[string]any{"instanceId": "4242", "instanceName": "octogee-gw-b-x"}, VMHome: map[string]any{}}
	return &homeFixture{
		store: &mockFleetStore{
			users: map[string]*platformstate.PlatformUserRecord{owner: {UID: owner, Slug: &slug, Revision: "1"}},
			roots: map[string]*platformstate.GatewayRoot{"b-x": root},
			fleet: map[string]*platformstate.FleetRegistryRecord{"b-x": rt},
		},
		root:   root,
		rt:     rt,
		home:   &recordingHomeStore{},
		signer: &recordingSigner{memBlobStore: newMemBlobStore()},
		bound:  middleware.BoundTenant{Kind: "gateway", GatewayID: "b-x", OwnerUID: owner, SAName: "octogee-computer-test", PodName: "octogee-gw-b-x", PodUID: "4242"},
	}
}

func (f *homeFixture) post(t *testing.T, route, body string, status int) map[string]any {
	t.Helper()
	if body == "" {
		body = `{}`
	}
	body = `{"gatewayId":"b-x","slug":"bob",` + strings.TrimPrefix(body, "{")
	body = strings.Replace(body, `,}`, `}`, 1)
	now := homeNow
	if f.now != 0 {
		now = f.now
	}
	deps := FleetDeps{Store: f.store, VmHome: f.home, Blobs: f.signer, Now: func() time.Time { return time.UnixMilli(now) }}
	if f.bucket != nil {
		deps.VmHome, deps.Blobs = &BlobVmHomeStore{Blobs: f.bucket}, f.bucket
	}
	return postFleet(t, deps, f.bound, "/computer-home/"+route, body, status)
}

func (f *homeFixture) touchedNothing(t *testing.T) {
	t.Helper()
	if len(f.signer.signed)+len(f.home.commits)+len(f.home.reads)+len(f.home.prunes) != 0 {
		t.Fatalf("signed %v committed %v read %v pruned %v", f.signer.signed, f.home.commits, f.home.reads, f.home.prunes)
	}
}

var homeRoutes = []struct{ route, body string }{
	{"checkpoint-url", `{"size":1}`},
	{"commit", `{"name":"` + homeCheckpoint + `","size":1,"sha256":"` + strings.Repeat("a", 64) + `","requestedAt":null}`},
	{"download-url", `{}`},
	{"prune", `{}`},
}

func TestComputerHomeServesOnlyTheBoundVMOfItsOwnRunningIsolatedGateway(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*homeFixture)
		body   string
	}{
		{"no gateway binding", func(f *homeFixture) { f.bound = middleware.BoundTenant{} }, ""},
		{"platform binding", func(f *homeFixture) { f.bound = middleware.BoundTenant{Kind: "platform", Actor: "cron"} }, ""},
		{"pod binding without an instance id", func(f *homeFixture) { f.bound.PodUID, f.bound.PodName = "", "" }, ""},
		{"another instance's token", func(f *homeFixture) { f.bound.PodUID = "9999" }, ""},
		{"cluster runtime", func(f *homeFixture) { cluster := "cluster"; f.rt.Runtime = &cluster }, ""},
		{"retiring gateway", func(f *homeFixture) { at := int64(5); f.root.RetireAfter = &at }, ""},
		{"paused gateway", func(f *homeFixture) { f.root.DesiredStatus = "paused" }, ""},
		{"shared gateway", func(f *homeFixture) {
			f.root.GatewayClass, f.root.OwnerUID, f.root.BuilderSlug = "shared", nil, nil
		}, ""},
		{"missing gateway", func(f *homeFixture) { delete(f.store.roots, "b-x") }, ""},
		{"another user's slug", func(*homeFixture) {}, `"slug":"alice"`},
		{"another gateway named in the body", func(*homeFixture) {}, `"gatewayId":"b-y"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHomeFixture()
			tc.change(f)
			for _, r := range homeRoutes {
				body := r.body
				if tc.body != "" {
					body = "{" + tc.body + "," + strings.TrimPrefix(body, "{")
					body = strings.Replace(body, ",}", "}", 1)
				}
				f.post(t, r.route, body, 403)
			}
			f.touchedNothing(t)
			if f.rt.VMHome["lastCheckpoint"] != nil || f.store.users["uid-bob"].Home.HomeCheckpoint != nil {
				t.Fatalf("recorded %v %v", f.rt.VMHome, f.store.users["uid-bob"].Home)
			}
		})
	}
	f := newHomeFixture()
	if got := f.post(t, "download-url", `{"slug":"Not A Slug"}`, 400); got["error"] != "invalid_slug" {
		t.Fatalf("malformed slug = %v", got)
	}
}

func TestComputerHomeCheckpointURLIsCreateOnlyUnderTheUsersHomePrefix(t *testing.T) {
	f := newHomeFixture()
	got := f.post(t, "checkpoint-url", `{"size":2048}`, 200)
	path := "customers/bob/computer-home/checkpoints/" + homeCheckpoint
	if got["name"] != homeCheckpoint || asObject(got["upload"])["gcsPath"] != path || asObject(got["upload"])["method"] != "PUT" {
		t.Fatalf("upload = %v", got)
	}
	size := int64(2048)
	want := []BlobSignedURLInput{{Action: "write", GCSPath: path, ContentType: "application/gzip", ContentLength: &size, IfGenerationMatch: "0"}}
	if !reflect.DeepEqual(f.signer.signed, want) {
		t.Fatalf("signed %+v", f.signer.signed)
	}
	for _, size := range []string{`0`, `4294967297`, `"2048"`, `null`} {
		f := newHomeFixture()
		if got := f.post(t, "checkpoint-url", `{"size":`+size+`}`, 400); got["error"] != "invalid_size" {
			t.Fatalf("size %s = %v", size, got)
		}
		f.touchedNothing(t)
	}
	f = newHomeFixture()
	if got := f.post(t, "checkpoint-url", `{}`, 400); got["error"] != "invalid_size" {
		t.Fatalf("missing size = %v", got)
	}
}

func TestComputerHomeCommitRecordsTheVerifiedCheckpointForTheFleetController(t *testing.T) {
	f := newHomeFixture()
	got := f.post(t, "commit", `{"name":"`+homeCheckpoint+`","size":2048,"sha256":"`+homeSha+`","requestedAt":null}`, 200)
	if !reflect.DeepEqual(got, map[string]any{"name": homeCheckpoint, "size": float64(2048), "sha256": homeSha, "completedAt": float64(homeNow)}) {
		t.Fatalf("commit = %v", got)
	}
	cp := VmHomeCheckpoint{Name: homeCheckpoint, Size: 2048, Sha256: homeSha, InstanceID: "4242", CompletedAt: homeNow}
	if !reflect.DeepEqual(f.home.commits, []homeCommitCall{{"customers/bob/computer-home/checkpoints/" + homeCheckpoint, "customers/bob/computer-home/current.json", cp}}) {
		t.Fatalf("store commit %+v", f.home.commits)
	}
	want := map[string]any{"lastCheckpoint": checkpointMap(cp), "checkpointAcknowledgedAt": nil}
	if !reflect.DeepEqual(f.rt.VMHome, want) {
		t.Fatalf("vmHome = %v", f.rt.VMHome)
	}

	f = newHomeFixture()
	canonical := VmHomeCheckpoint{Name: homeCheckpoint, Size: 2048, Sha256: homeSha, InstanceID: "4242", CompletedAt: homeNow - 60_000}
	f.home.canonical = &canonical
	if got := f.post(t, "commit", `{"name":"`+homeCheckpoint+`","size":2048,"sha256":"`+homeSha+`","requestedAt":null}`, 200); got["completedAt"] != float64(homeNow-60_000) {
		t.Fatalf("already committed = %v", got)
	}
	if !reflect.DeepEqual(f.rt.VMHome["lastCheckpoint"], checkpointMap(canonical)) {
		t.Fatalf("recorded %v, want the canonical record", f.rt.VMHome["lastCheckpoint"])
	}
}

func TestComputerHomeCommitAcknowledgesOnlyTheRequestObservedBeforeCapture(t *testing.T) {
	f := newHomeFixture()
	f.rt.VMHome["checkpointRequestedAt"] = homeNow - 1_000
	commit := func(name, requestedAt string, status int) {
		t.Helper()
		f.post(t, "commit", `{"name":"`+name+`","size":2048,"sha256":"`+homeSha+`","requestedAt":`+requestedAt+`}`, status)
	}
	commit(homeCheckpoint, "null", 200)
	if f.rt.VMHome["checkpointAcknowledgedAt"] != nil {
		t.Fatalf("periodic upload acknowledged %v", f.rt.VMHome)
	}
	commit(homeCheckpoint, "1788603299500", 200)
	if !sameInt(f.rt.VMHome["checkpointAcknowledgedAt"], homeNow-1_000) || !sameInt(f.rt.VMHome["checkpointRequestedAt"], homeNow-1_000) {
		t.Fatalf("observed request not acknowledged %v", f.rt.VMHome)
	}
	// After Fleet clears checkpointRequestedAt (e.g. when entering retire-source-scheduler
	// during a native return), a periodic checkpoint arriving with requestedAt:null must
	// advance lastCheckpoint without wiping the already-recorded checkpointAcknowledgedAt.
	delete(f.rt.VMHome, "checkpointRequestedAt")
	commit(homeCheckpoint2, "null", 200)
	if !sameInt(f.rt.VMHome["checkpointAcknowledgedAt"], homeNow-1_000) {
		t.Fatalf("periodic upload wiped checkpointAcknowledgedAt: %v", f.rt.VMHome)
	}
	if stringField(asObject(f.rt.VMHome["lastCheckpoint"]), "name") != homeCheckpoint2 {
		t.Fatalf("periodic upload did not advance lastCheckpoint: %v", f.rt.VMHome)
	}
	for _, requestedAt := range []string{"1788603300501", "-1", `"1000"`} {
		commit(homeCheckpoint2, requestedAt, 400)
	}
	f.post(t, "commit", `{"name":"`+homeCheckpoint2+`","size":2048,"sha256":"`+homeSha+`"}`, 400)
	if len(f.home.commits) != 3 {
		t.Fatalf("invalid acknowledgements reached the store: %d commits", len(f.home.commits))
	}
}

func TestComputerHomeCommitRefusesMalformedRecordsAndUnverifiedUploads(t *testing.T) {
	for _, body := range []string{
		`{"name":"../current.json","size":2048,"sha256":"` + homeSha + `","requestedAt":null}`,
		`{"name":"` + homeCheckpoint + `","size":2048,"sha256":"zz","requestedAt":null}`,
		`{"name":"` + homeCheckpoint + `","size":0,"sha256":"` + homeSha + `","requestedAt":null}`,
		`{"name":"` + homeCheckpoint + `","size":2048,"sha256":"` + homeSha + `","requestedAt":null,"coverage":"builder-home-v2","writerProtocol":3}`,
	} {
		f := newHomeFixture()
		if got := f.post(t, "commit", body, 400); got["error"] != "invalid_checkpoint" {
			t.Fatalf("%s = %v", body, got)
		}
		f.touchedNothing(t)
	}
	f := newHomeFixture()
	f.home.commitErr = &VmHomeCheckpointError{Code: "checkpoint_not_uploaded"}
	if got := f.post(t, "commit", `{"name":"`+homeCheckpoint+`","size":2048,"sha256":"`+homeSha+`","requestedAt":null}`, 409); !reflect.DeepEqual(got, map[string]any{"error": "checkpoint_not_uploaded"}) {
		t.Fatalf("unverified upload = %v", got)
	}
	if len(f.rt.VMHome) != 0 || f.store.users["uid-bob"].Home.HomeCheckpoint != nil {
		t.Fatalf("unverified upload recorded %v %v", f.rt.VMHome, f.store.users["uid-bob"].Home)
	}
}

func TestComputerHomeDownloadReturnsTheCurrentCheckpointOrNone(t *testing.T) {
	f := newHomeFixture()
	if got := f.post(t, "download-url", "", 404); !reflect.DeepEqual(got, map[string]any{"error": "no_checkpoint"}) {
		t.Fatalf("no checkpoint = %v", got)
	}
	f = newHomeFixture()
	f.home.current = &VmHomeCheckpoint{Name: homeCheckpoint, Size: 2048, Sha256: homeSha, InstanceID: "4141", CompletedAt: homeNow - 60_000}
	got := f.post(t, "download-url", "", 200)
	path := "customers/bob/computer-home/checkpoints/" + homeCheckpoint
	download := asObject(got["download"])
	if got["name"] != homeCheckpoint || got["sha256"] != homeSha || got["instanceId"] != "4141" || got["completedAt"] != float64(homeNow-60_000) || download["method"] != "GET" || download["gcsPath"] != path {
		t.Fatalf("download = %v", got)
	}
	if !reflect.DeepEqual(f.home.reads, []string{"customers/bob/computer-home/current.json"}) || !reflect.DeepEqual(f.signer.signed, []BlobSignedURLInput{{Action: "read", GCSPath: path}}) {
		t.Fatalf("read %v signed %+v", f.home.reads, f.signer.signed)
	}
}

func TestComputerHomePruneKeepsTheRetentionWindowAndTheCurrentCheckpoint(t *testing.T) {
	f := newHomeFixture()
	f.home.current = &VmHomeCheckpoint{Name: homeCheckpoint}
	f.home.deleted = 3
	if got := f.post(t, "prune", "", 200); got["deleted"] != float64(3) {
		t.Fatalf("prune = %v", got)
	}
	if !reflect.DeepEqual(f.home.prunes, []homePruneCall{{"customers/bob/computer-home/checkpoints", homeCheckpoint, 5}}) {
		t.Fatalf("pruned %+v", f.home.prunes)
	}
}

func TestComputerHomeRetiredGatewayUploadsItsFinalCheckpointOnlyThroughAFinalCheckpointBinding(t *testing.T) {
	retire := func(f *homeFixture) {
		f.root.DesiredStatus, f.root.RetirementClaim = "retired", map[string]any{"operationId": "op-1", "version": 1}
		f.rt.VMHome = map[string]any{"checkpointRequestedAt": homeNow - 30_000, "lastCheckpoint": nil}
	}
	plain := newHomeFixture()
	retire(plain)
	for _, r := range homeRoutes {
		plain.post(t, r.route, r.body, 403)
	}
	plain.touchedNothing(t)

	foreign := newHomeFixture()
	retire(foreign)
	foreign.bound.PodUID, foreign.bound.FinalHomeCheckpoint = "9999", true
	foreign.post(t, "commit", homeRoutes[1].body, 403)
	foreign.touchedNothing(t)

	final := newHomeFixture()
	retire(final)
	final.bound.FinalHomeCheckpoint = true
	final.post(t, "checkpoint-url", `{"size":1}`, 200)
	final.post(t, "commit", `{"name":"`+homeCheckpoint+`","size":2048,"sha256":"`+homeSha+`","requestedAt":null}`, 200)
	want := map[string]any{"checkpointRequestedAt": homeNow - 30_000, "checkpointAcknowledgedAt": nil,
		"lastCheckpoint": checkpointMap(VmHomeCheckpoint{Name: homeCheckpoint, Size: 2048, Sha256: homeSha, InstanceID: "4242", CompletedAt: homeNow})}
	if !reflect.DeepEqual(final.rt.VMHome, want) {
		t.Fatalf("final checkpoint recorded %v", final.rt.VMHome)
	}
	final.post(t, "prune", "", 200)
	final.post(t, "download-url", "", 403)
}

func rebuildCandidate(phase string, change map[string]any) map[string]any {
	c := map[string]any{
		"phase": phase, "uid": "uid-bob", "sourceGatewayId": "source-builder", "sourceAssignmentEpoch": 3, "instanceId": "4242",
		"home": map[string]any{"projectId": "test", "zone": "us-central1-a", "name": "fresh-home", "id": "777",
			"source": "projects/test/zones/us-central1-a/disks/fresh-home", "sizeGb": 20, "diskType": "pd-balanced"},
		"targetRelease": map[string]any{"release": 1, "payloadHash": strings.Repeat("b", 64), "openclawSourceSha": strings.Repeat("c", 40)},
	}
	for k, v := range change {
		c[k] = v
	}
	return c
}

func TestComputerHomeHonorsRebuildCandidateCustody(t *testing.T) {
	sourceCheckpoint := VmHomeCheckpoint{Name: homeCheckpoint, Size: 2048, Sha256: homeSha, InstanceID: "4141", CompletedAt: homeNow - 60_000}
	t.Run("a held fresh home boots empty without reading, signing or changing the owner's checkpoint", func(t *testing.T) {
		f := newHomeFixture()
		f.rt.VMHome["durableRebuildCandidate"] = rebuildCandidate("preparing", nil)
		f.home.current = &sourceCheckpoint
		f.post(t, "download-url", "", 404)
		for _, r := range []string{"checkpoint-url", "commit", "prune"} {
			for _, route := range homeRoutes {
				if route.route == r {
					f.post(t, r, route.body, 403)
				}
			}
		}
		f.touchedNothing(t)
	})
	for _, tc := range []struct {
		name    string
		phase   string
		change  map[string]any
		restore bool
		status  int
	}{
		{"candidate held for another instance", "preparing", map[string]any{"instanceId": "4444"}, false, 403},
		{"candidate held for another user", "preparing", map[string]any{"uid": "foreign"}, false, 403},
		{"candidate sourced from this gateway", "preparing", map[string]any{"sourceGatewayId": "b-x"}, false, 403},
		{"explicit restore checkpoint on a held fresh disk", "preparing", nil, true, 409},
		{"promoted marker for another user", "promoted", map[string]any{"uid": "foreign"}, false, 403},
		{"promoted marker without a home disk", "promoted", map[string]any{"home": nil}, false, 403},
		{"promoted marker excludes the source VM's implicit checkpoint", "promoted", nil, false, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHomeFixture()
			f.rt.VMHome["durableRebuildCandidate"] = rebuildCandidate(tc.phase, tc.change)
			if tc.restore {
				f.rt.VMHome["restoreCheckpoint"] = checkpointMap(VmHomeCheckpoint{Name: homeCheckpoint, Size: 2048, Sha256: homeSha, InstanceID: "4141", Generation: "7", CompletedAt: homeNow - 60_000})
			}
			f.home.current = &sourceCheckpoint
			f.post(t, "download-url", "", tc.status)
			if len(f.signer.signed) != 0 || tc.status != 404 && len(f.home.reads) != 0 {
				t.Fatalf("read %v signed %+v", f.home.reads, f.signer.signed)
			}
		})
	}
	t.Run("the promoted instance recovers its own checkpoint", func(t *testing.T) {
		f := newHomeFixture()
		f.rt.VMHome["durableRebuildCandidate"] = rebuildCandidate("promoted", nil)
		own := sourceCheckpoint
		own.InstanceID = "4242"
		f.home.current = &own
		f.post(t, "download-url", "", 200)
		if len(f.signer.signed) != 1 {
			t.Fatalf("signed %+v", f.signer.signed)
		}
	})
	t.Run("a replacement reads the promoted VM's checkpoint only when it is the required restore", func(t *testing.T) {
		saved := VmHomeCheckpoint{Name: homeCheckpoint, Size: 2048, Sha256: homeSha, InstanceID: "4242", Generation: "23", CompletedAt: homeNow - 60_000}
		replacement := func(restore bool) *homeFixture {
			f := newHomeFixture()
			f.rt.VM["instanceId"] = "5555"
			f.bound.PodUID = "5555"
			f.rt.VMHome["durableRebuildCandidate"] = rebuildCandidate("promoted", nil)
			if restore {
				f.rt.VMHome["restoreCheckpoint"] = checkpointMap(saved)
			}
			f.home.current = &saved
			return f
		}
		admitted := replacement(true)
		admitted.post(t, "download-url", "", 200)
		if len(admitted.signer.signed) != 1 || admitted.signer.signed[0].Generation != "23" || admitted.signer.signed[0].Action != "read" {
			t.Fatalf("signed %+v", admitted.signer.signed)
		}
		unrequested := replacement(false)
		unrequested.post(t, "download-url", "", 404)
		stale := replacement(true)
		stale.bound.PodUID = "4242"
		stale.post(t, "download-url", "", 403)
		if len(unrequested.signer.signed)+len(stale.signer.signed) != 0 {
			t.Fatalf("signed %+v %+v", unrequested.signer.signed, stale.signer.signed)
		}
	})
}

func TestComputerHomeRequiredRecoveryCheckpointPinsItsImmutableGeneration(t *testing.T) {
	saved := VmHomeCheckpoint{Name: homeCheckpoint, Size: 2048, Sha256: homeSha, InstanceID: "4141", Generation: "9007199254740995", CompletedAt: homeNow - 60_000}
	f := newHomeFixture()
	f.rt.VMHome["restoreCheckpoint"] = checkpointMap(saved)
	f.home.current = &saved
	got := f.post(t, "download-url", "", 200)
	if got["generation"] != saved.Generation || len(f.signer.signed) != 1 || f.signer.signed[0].Generation != saved.Generation {
		t.Fatalf("download %v signed %+v", got, f.signer.signed)
	}
	changed := func(edit func(*VmHomeCheckpoint)) *VmHomeCheckpoint {
		c := saved
		edit(&c)
		return &c
	}
	for name, current := range map[string]*VmHomeCheckpoint{
		"unavailable":        nil,
		"another generation": changed(func(c *VmHomeCheckpoint) { c.Generation = "9007199254740996" }),
		"another instance":   changed(func(c *VmHomeCheckpoint) { c.InstanceID = "foreign" }),
		"another digest":     changed(func(c *VmHomeCheckpoint) { c.Sha256 = strings.Repeat("b", 64) }),
	} {
		f := newHomeFixture()
		f.rt.VMHome["restoreCheckpoint"] = checkpointMap(saved)
		f.home.current = current
		f.post(t, "download-url", "", 409)
		if len(f.signer.signed) != 0 {
			t.Fatalf("%s: signed %+v", name, f.signer.signed)
		}
	}
	corrupt := newHomeFixture()
	stored := checkpointMap(saved)
	stored["generation"] = 123
	corrupt.rt.VMHome["restoreCheckpoint"] = stored
	corrupt.post(t, "download-url", "", 409)
	corrupt.touchedNothing(t)
}

func homeCommitBody(name string, size int) string {
	return `{"name":"` + name + `","size":` + strconv.Itoa(size) + `,"sha256":"` + homeSha + `","requestedAt":null}`
}

func committedRecord(name string) VmHomeCheckpoint {
	return VmHomeCheckpoint{Name: name, Size: 2048, Sha256: homeSha, InstanceID: "4242", Generation: "9007199254740995", CompletedAt: homeNow}
}

func TestComputerHomeCommitAdvancesTheCurrentPointerOnlyForward(t *testing.T) {
	pointerFixture := func() *homeFixture {
		f := newHomeFixture()
		f.bucket = newPointerBucket()
		return f
	}
	t.Run("a delayed older commit never replaces the accepted newer checkpoint", func(t *testing.T) {
		f := pointerFixture()
		f.post(t, "commit", homeCommitBody(homeCheckpoint2, 2048), 200)
		if got := f.post(t, "commit", homeCommitBody(homeCheckpoint, 2048), 409); got["error"] != "checkpoint_stale" {
			t.Fatalf("older commit = %v", got)
		}
		if f.bucket.current(t).Name != homeCheckpoint2 || len(f.bucket.writes) != 1 || stringField(asObject(f.rt.VMHome["lastCheckpoint"]), "name") != homeCheckpoint2 {
			t.Fatalf("pointer %s writes %v vmHome %v", f.bucket.pointer, f.bucket.writes, f.rt.VMHome)
		}
	})
	t.Run("the first pointer is create-only and later ones match the exact generation", func(t *testing.T) {
		f := pointerFixture()
		f.post(t, "commit", homeCommitBody(homeCheckpoint, 2048), 200)
		f.post(t, "commit", homeCommitBody(homeCheckpoint2, 2048), 200)
		if !reflect.DeepEqual(f.bucket.writes, []string{"0", "9007199254740994"}) {
			t.Fatalf("preconditions %v", f.bucket.writes)
		}
		if got := f.bucket.current(t); got != committedRecord(homeCheckpoint2) {
			t.Fatalf("pointer %+v", got)
		}
	})
	t.Run("order is rechecked after another writer wins the generation race", func(t *testing.T) {
		f := pointerFixture()
		f.bucket.beforeSave = func(cp VmHomeCheckpoint) {
			if cp.Name == homeCheckpoint {
				f.bucket.beforeSave = nil
				f.bucket.put(committedRecord(homeCheckpoint2))
			}
		}
		if got := f.post(t, "commit", homeCommitBody(homeCheckpoint, 2048), 409); got["error"] != "checkpoint_stale" {
			t.Fatalf("raced older commit = %v", got)
		}
		if f.bucket.current(t).Name != homeCheckpoint2 || len(f.bucket.writes) != 0 {
			t.Fatalf("pointer %s writes %v", f.bucket.pointer, f.bucket.writes)
		}
	})
	t.Run("a newer commit advances after a concurrent older commit wins first", func(t *testing.T) {
		f := pointerFixture()
		f.bucket.beforeSave = func(cp VmHomeCheckpoint) {
			f.bucket.beforeSave = nil
			f.bucket.put(committedRecord(homeCheckpoint))
		}
		f.post(t, "commit", homeCommitBody(homeCheckpoint2, 2048), 200)
		if f.bucket.current(t).Name != homeCheckpoint2 || !reflect.DeepEqual(f.bucket.writes, []string{"9007199254740994"}) {
			t.Fatalf("pointer %s writes %v", f.bucket.pointer, f.bucket.writes)
		}
	})
	t.Run("a retry after a lost response keeps the original completion time", func(t *testing.T) {
		for _, lostReply := range []bool{false, true} {
			f := pointerFixture()
			if lostReply {
				f.bucket.afterSaveErr = errors.New("save response lost")
				f.post(t, "commit", homeCommitBody(homeCheckpoint, 2048), 503)
				f.bucket.afterSaveErr = nil
			} else {
				f.post(t, "commit", homeCommitBody(homeCheckpoint, 2048), 200)
			}
			f.now = homeNow + 1_000
			if got := f.post(t, "commit", homeCommitBody(homeCheckpoint, 2048), 200); got["completedAt"] != float64(homeNow) {
				t.Fatalf("lost reply %v: retry = %v", lostReply, got)
			}
			if len(f.bucket.writes) != 1 || f.bucket.current(t) != committedRecord(homeCheckpoint) {
				t.Fatalf("lost reply %v: pointer %s writes %v", lostReply, f.bucket.pointer, f.bucket.writes)
			}
		}
	})
	for _, tc := range []struct {
		name string
		edit func(*homeFixture) string
	}{
		{"digest", func(f *homeFixture) string {
			return strings.Replace(homeCommitBody(homeCheckpoint, 2048), homeSha, strings.Repeat("b", 64), 1)
		}},
		{"size", func(f *homeFixture) string {
			f.bucket.archiveSize = "2049"
			return homeCommitBody(homeCheckpoint, 2049)
		}},
		{"instance", func(f *homeFixture) string {
			f.rt.VM["instanceId"], f.bound.PodUID = "5555", "5555"
			return homeCommitBody(homeCheckpoint, 2048)
		}},
	} {
		t.Run("a same-name commit with another "+tc.name+" is a conflict", func(t *testing.T) {
			f := pointerFixture()
			f.post(t, "commit", homeCommitBody(homeCheckpoint, 2048), 200)
			if got := f.post(t, "commit", tc.edit(f), 409); got["error"] != "checkpoint_conflict" {
				t.Fatalf("conflicting commit = %v", got)
			}
			if f.bucket.current(t) != committedRecord(homeCheckpoint) {
				t.Fatalf("pointer %s", f.bucket.pointer)
			}
		})
	}
	t.Run("repeated generation conflicts fail explicitly after bounded retries", func(t *testing.T) {
		f := pointerFixture()
		f.bucket.beforeSave = func(VmHomeCheckpoint) { f.bucket.put(committedRecord(homeCheckpoint)) }
		if got := f.post(t, "commit", homeCommitBody(homeCheckpoint2, 2048), 409); got["error"] != "checkpoint_commit_conflict" {
			t.Fatalf("exhausted retries = %v", got)
		}
		if len(f.bucket.writes) != 0 {
			t.Fatalf("writes %v", f.bucket.writes)
		}
	})
	for _, tc := range []struct {
		name   string
		setup  func(*pointerBucket)
		status int
		code   string
	}{
		{"a corrupt pointer is preserved and reported", func(b *pointerBucket) { b.pointer = []byte(`{"broken":true}`) }, 409, "current_pointer_corrupt"},
		{"an archive metadata failure is not an absent upload", func(b *pointerBucket) { b.archiveErr = errors.New("metadata unavailable") }, 503, "checkpoint_commit_failed"},
		{"a pointer read failure does not recreate the pointer", func(b *pointerBucket) {
			b.put(committedRecord(homeCheckpoint))
			b.downloadErr = errors.New("forbidden")
		}, 503, "checkpoint_commit_failed"},
		{"a missing upload", func(b *pointerBucket) { b.archiveErr = ErrBlobNotFound }, 409, "checkpoint_not_uploaded"},
		{"an upload of another size", func(b *pointerBucket) { b.archiveSize = "2047" }, 409, "checkpoint_size_mismatch"},
		{"an archive without a valid generation", func(b *pointerBucket) { b.archiveGeneration = "" }, 409, "checkpoint_generation_invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := pointerFixture()
			tc.setup(f.bucket)
			before := append([]byte(nil), f.bucket.pointer...)
			if got := f.post(t, "commit", homeCommitBody(homeCheckpoint2, 2048), tc.status); got["error"] != tc.code {
				t.Fatalf("commit = %v", got)
			}
			if len(f.bucket.writes) != 0 || string(f.bucket.pointer) != string(before) || f.rt.VMHome["lastCheckpoint"] != nil {
				t.Fatalf("pointer %s writes %v vmHome %v", f.bucket.pointer, f.bucket.writes, f.rt.VMHome)
			}
		})
	}
	t.Run("the exact archive generation is recorded as a string", func(t *testing.T) {
		f := pointerFixture()
		f.post(t, "commit", homeCommitBody(homeCheckpoint, 2048), 200)
		if f.bucket.current(t).Generation != "9007199254740995" || asObject(f.rt.VMHome["lastCheckpoint"])["generation"] != "9007199254740995" ||
			f.store.users["uid-bob"].Home.HomeCheckpoint["generation"] != "9007199254740995" {
			t.Fatalf("pointer %s vmHome %v owner %v", f.bucket.pointer, f.rt.VMHome, f.store.users["uid-bob"].Home.HomeCheckpoint)
		}
	})
}

func TestComputerHomePruneDeletesOnlyCheckpointsOlderThanCurrentBeyondTheWindow(t *testing.T) {
	prefix := "customers/bob/computer-home/checkpoints/"
	day := func(d int) string { return fmt.Sprintf("202609%02dT000000Z.tar.gz", d) }
	for _, tc := range []struct {
		name    string
		current string
		deleted []string
	}{
		{"current inside the window", day(7), []string{day(1), day(2), day(3)}},
		{"current beyond the window keeps every newer upload", day(2), []string{day(1)}},
		{"no current pointer", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHomeFixture()
			f.bucket = newPointerBucket()
			for d := 1; d <= 8; d++ {
				f.bucket.data[prefix+day(d)] = []byte("x")
			}
			f.bucket.data[prefix+"notes.txt"] = []byte("x")
			if tc.current != "" {
				f.bucket.put(committedRecord(tc.current))
			}
			got := f.post(t, "prune", "", 200)
			var gone []string
			for d := 1; d <= 8; d++ {
				if _, ok := f.bucket.data[prefix+day(d)]; !ok {
					gone = append(gone, day(d))
				}
			}
			if got["deleted"] != float64(len(tc.deleted)) || !reflect.DeepEqual(gone, tc.deleted) || f.bucket.data[prefix+"notes.txt"] == nil {
				t.Fatalf("prune = %v, deleted %v", got, gone)
			}
		})
	}
}
