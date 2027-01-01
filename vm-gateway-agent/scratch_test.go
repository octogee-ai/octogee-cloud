package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

func fsSupportsSetgid(t *testing.T) bool {
	t.Helper()
	probe := t.TempDir()
	if err := os.Chmod(probe, os.ModeSetgid|0o770); err != nil {
		return false
	}
	info, err := os.Stat(probe)
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeSetgid != 0
}

func pathInodeKey(t *testing.T, p string) inodeKey {
	t.Helper()
	info, err := os.Lstat(p)
	if err != nil {
		t.Fatalf("lstat %s: %v", p, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("lstat %s: missing syscall.Stat_t", p)
	}
	return inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}
}

func scratchVolFixture(owner string, name string) map[string]any {
	full, _ := ScratchVolumeName(owner, name)
	return map[string]any{
		"Name":       full,
		"Driver":     "local",
		"Mountpoint": "/var/lib/docker/volumes/" + full + "/_data",
		"Options":    map[string]any{},
		"Labels": map[string]any{
			"ai.octogee.computer-id": owner,
			"ai.octogee.storage":     "ephemeral",
		},
	}
}

func TestInspectInactiveScratchVolumes(t *testing.T) {
	newScratchTest := func() (*fakeDocker, *logCapture, *map[string]int, *[]map[string]any) {
		d := newFakeDocker()
		logs := &logCapture{}
		replies := map[string]int{}
		customContainers := []map[string]any{}
		d.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
			d.mu.Lock()
			defer d.mu.Unlock()
			d.log = append(d.log, method+" "+reqPath)
			if reqPath == "/info" {
				return &DockerResponse{Status: 200, Body: map[string]any{"DockerRootDir": "/var/lib/docker"}}, true, nil
			}
			if strings.HasPrefix(reqPath, "/volumes?") {
				vols := make([]map[string]any, 0, len(d.volumes))
				for _, v := range d.volumes {
					vols = append(vols, v)
				}
				return &DockerResponse{Status: 200, Body: map[string]any{"Volumes": vols}}, true, nil
			}
			if strings.HasPrefix(reqPath, "/containers/json?") {
				return &DockerResponse{Status: 200, Body: customContainers}, true, nil
			}
			if strings.HasPrefix(reqPath, "/volumes/") {
				name, _ := url.PathUnescape(reqPath[len("/volumes/"):])
				if method == http.MethodGet {
					status := 200
					if s, ok := replies[name]; ok {
						status = s
					} else if _, exists := d.volumes[name]; !exists {
						status = 404
					}
					return &DockerResponse{Status: status, Body: d.volumes[name]}, true, nil
				}
				delete(d.volumes, name)
				return &DockerResponse{Status: 204, Body: ""}, true, nil
			}
			return nil, false, nil
		}
		return d, logs, &replies, &customContainers
	}

	d, logs, _, _ := newScratchTest()
	durable := scratchVolFixture("b-user", "builder-cache")
	durable["Name"] = "customer-home"
	durable["Mountpoint"] = "/var/lib/docker/volumes/customer-home/_data"
	durable["Labels"].(map[string]any)["ai.octogee.storage"] = "durable"
	d.volumes["customer-home"] = durable
	retained := []string{"customer-home"}
	for cycle := 0; cycle < 4; cycle++ {
		cur := "b-" + string(rune('0'+cycle))
		cache := scratchVolFixture(cur, "builder-cache")
		name := cache["Name"].(string)
		d.volumes[name] = cache
		retained = append(retained, name)
		if _, err := InspectInactiveScratchVolumes(context.Background(), InspectScratchInput{Engine: d, VMID: cur, StateRoot: "/srv/octogee", Log: logs.fn()}); err != nil {
			t.Fatal(err)
		}
		var keys []string
		for k := range d.volumes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		want := append([]string(nil), retained...)
		sort.Strings(want)
		if !reflect.DeepEqual(keys, want) {
			t.Fatalf("keys=%v want=%v", keys, want)
		}
	}
	for _, call := range d.log {
		if strings.HasPrefix(call, "DELETE") || strings.Contains(call, "prune") {
			t.Fatalf("unexpected destructive call: %s", call)
		}
	}

	d2, logs2, _, c2 := newScratchTest()
	for _, owner := range []string{"b-running", "b-paused", "b-stopped"} {
		cache := scratchVolFixture(owner, "builder-cache")
		d2.volumes[cache["Name"].(string)] = cache
		*c2 = append(*c2, map[string]any{"Mounts": []map[string]any{{"Type": "volume", "Name": cache["Name"], "Source": cache["Mountpoint"]}}})
	}
	got2, err := InspectInactiveScratchVolumes(context.Background(), InspectScratchInput{Engine: d2, VMID: "b-current", StateRoot: "/srv/octogee", Log: logs2.fn()})
	if err != nil || len(got2) != 0 {
		t.Fatalf("got %v, %v", got2, err)
	}

	for _, kind := range []string{"exact", "parent", "child", "root"} {
		d3, logs3, _, c3 := newScratchTest()
		cache := scratchVolFixture("b-old", "builder-cache")
		d3.volumes[cache["Name"].(string)] = cache
		src := cache["Mountpoint"].(string)
		if kind == "root" {
			src = "/"
		} else if kind == "parent" {
			src = "/var/lib/docker"
		} else if kind == "child" {
			src += "/nested"
		}
		*c3 = append(*c3, map[string]any{"Mounts": []map[string]any{{"Type": "bind", "Source": src}}})
		got, err := InspectInactiveScratchVolumes(context.Background(), InspectScratchInput{Engine: d3, VMID: "b-current", StateRoot: "/srv/octogee", Log: logs3.fn()})
		if err != nil || len(got) != 0 {
			t.Fatalf("kind %s got %v, %v", kind, got, err)
		}
	}

	for _, kind := range []string{"owner", "name", "driver", "mountpoint", "options"} {
		d4, logs4, _, _ := newScratchTest()
		cache := scratchVolFixture("b-old", "builder-cache")
		switch kind {
		case "owner":
			cache["Labels"].(map[string]any)["ai.octogee.computer-id"] = "b-other"
		case "name":
			cache["Name"] = "user-cache"
		case "driver":
			cache["Driver"] = "nfs"
		case "mountpoint":
			cache["Mountpoint"] = "/srv/octogee/user-home"
		case "options":
			cache["Options"] = map[string]any{"type": "none"}
		}
		d4.volumes[cache["Name"].(string)] = cache
		got, err := InspectInactiveScratchVolumes(context.Background(), InspectScratchInput{Engine: d4, VMID: "b-current", StateRoot: "/srv/octogee", Log: logs4.fn()})
		if err != nil || len(got) != 0 || !logs4.contains("retaining unverified scratch") {
			t.Fatalf("kind %s failed: got=%v err=%v logs=%+v", kind, got, err, logs4.entries)
		}
	}

	d5, logs5, _, _ := newScratchTest()
	cache5 := scratchVolFixture("b-old", "builder-cache")
	name5 := cache5["Name"].(string)
	d5.volumes[name5] = cache5
	for i := 0; i < 2; i++ {
		got, err := InspectInactiveScratchVolumes(context.Background(), InspectScratchInput{Engine: d5, VMID: "b-current", StateRoot: "/srv/octogee", Log: logs5.fn()})
		if err != nil || !reflect.DeepEqual(got, []string{name5}) {
			t.Fatalf("attempt %d: %v, %v", i, got, err)
		}
	}
	if !logs5.contains("exclusive writer custody unavailable") {
		t.Fatal("expected custody unavailable log")
	}

	d6, logs6, _, c6 := newScratchTest()
	cache6 := scratchVolFixture("b-old", "builder-cache")
	d6.volumes[cache6["Name"].(string)] = cache6
	*c6 = append(*c6, map[string]any{})
	if _, err := InspectInactiveScratchVolumes(context.Background(), InspectScratchInput{Engine: d6, VMID: "b-current", StateRoot: "/srv/octogee", Log: logs6.fn()}); err == nil || !strings.Contains(err.Error(), "container mounts") {
		t.Fatalf("expected container mounts error, got %v", err)
	}

	for _, status := range []int{403, 500} {
		d7, logs7, rep7, _ := newScratchTest()
		cache7 := scratchVolFixture("b-old", "builder-cache")
		n7 := cache7["Name"].(string)
		d7.volumes[n7] = cache7
		(*rep7)[n7] = status
		if _, err := InspectInactiveScratchVolumes(context.Background(), InspectScratchInput{Engine: d7, VMID: "b-current", StateRoot: "/srv/octogee", Log: logs7.fn()}); err == nil || !strings.Contains(err.Error(), "HTTP") {
			t.Fatalf("expected HTTP error, got %v", err)
		}
	}
}

// plantTree creates each path with its mode; a trailing slash makes a directory and
// "" is dir itself.
func plantTree(t *testing.T, dir string, modes map[string]os.FileMode) {
	t.Helper()
	for _, name := range slices.Sorted(maps.Keys(modes)) {
		p := filepath.Join(dir, name)
		if name == "" || strings.HasSuffix(name, "/") {
			if err := os.MkdirAll(p, 0o700); err != nil {
				t.Fatal(err)
			}
		} else {
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte("data"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Chmod(p, modes[name]); err != nil {
			t.Fatal(err)
		}
	}
}

// wantTree compares permissions and the sticky bit of each path, and the
// setgid bit where this file system keeps it. "" is dir itself.
func wantTree(t *testing.T, dir string, modes map[string]os.FileMode) {
	t.Helper()
	mask := os.ModePerm | os.ModeSticky
	if fsSupportsSetgid(t) {
		mask |= os.ModeSetgid
	}
	for name, want := range modes {
		info, err := os.Lstat(filepath.Join(dir, name))
		if err != nil {
			t.Errorf("lstat %q: %v", name, err)
		} else if got := info.Mode() & mask; got != want&mask {
			t.Errorf("%q mode = %v, want %v", name, got, want&mask)
		}
	}
}

// scratchRig records each permission helper that PrepareScratchVolumes runs.
type scratchRig struct {
	*fakeDocker
	helpers []map[string]any
	// work is what the helper does; nil succeeds without doing anything.
	work func(specs []string) error
}

func newScratchRig() *scratchRig {
	r := &scratchRig{fakeDocker: newFakeDocker()}
	r.override = r.helperRequest
	return r
}

func (r *scratchRig) helperRequest(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
	if method != http.MethodPost || !strings.Contains(reqPath, "octogee-scratch-permissions-") {
		return nil, false, nil
	}
	if strings.HasPrefix(reqPath, "/containers/create") {
		r.helpers = append(r.helpers, body.(map[string]any))
	}
	if strings.HasSuffix(reqPath, "/wait") && r.work != nil {
		code := 0
		if r.work(r.specs()) != nil {
			code = 1
		}
		return &DockerResponse{Status: 200, Body: map[string]any{"StatusCode": code}}, true, nil
	}
	return nil, false, nil
}

func (r *scratchRig) specs() []string {
	return r.helpers[len(r.helpers)-1]["Entrypoint"].([]string)[2:]
}

// prepare runs PrepareScratchVolumes and returns the specs the helper got, or
// "" when no helper ran.
func (r *scratchRig) prepare(t *testing.T, input PrepareScratchInput) (string, error) {
	t.Helper()
	before := len(r.helpers)
	input.Engine = r
	input.Image = cmp.Or(input.Image, "sha256:agent")
	input.VMID = cmp.Or(input.VMID, "4242")
	input.StateRoot = cmp.Or(input.StateRoot, "/srv/octogee")
	if input.Names == nil {
		input.Names = []string{"cache"}
	}
	err := PrepareScratchVolumes(t.Context(), input)
	switch len(r.helpers) - before {
	case 0:
		return "", err
	case 1:
		return strings.Join(r.specs(), " "), err
	}
	t.Fatalf("one call ran %d helpers", len(r.helpers)-before)
	return "", err
}

// onDisk makes the helper migrate dir, as this user instead of 1000:1000.
func onDisk(dir string) func([]string) error {
	return func(specs []string) error {
		spec := strings.Replace(specs[0], "/scratch-0", dir, 1)
		return RunScratchMigrationCLI([]string{strings.Replace(spec, ":1000:1000:", fmt.Sprintf(":%d:%d:", os.Getuid(), os.Getgid()), 1)})
	}
}

func forgetScratchState(mountpoint string) {
	globalScratchCoord.mu.Lock()
	defer globalScratchCoord.mu.Unlock()
	delete(globalScratchCoord.volumes, mountpoint)
}

func TestPrepareScratchVolumesRunsTheHelperOnlyWhenNeeded(t *testing.T) {
	type owners = map[string]ScratchOwnerPerm
	gateway := owners{"cache": {1000, 1000, 0o700}}
	shared := owners{"cache": {999, 998, 0o770}}
	const gatewaySpec, sharedSpec, defaultSpec = "/scratch-0:1000:1000:0700", "/scratch-0:999:998:0770", "/scratch-0:1000:1000:0755"
	type step struct {
		name     string
		names    []string
		owners   owners
		other    bool // uses a second agent's cache
		uncached bool
		drop     string // volume removed before the call
		restart  bool   // the agent restarts before the call
		fail     string // the helper, or the Docker request that fails
		want     string // specs given to the helper; "" means it does not run
	}
	two := []string{"a", "b"}
	both := owners{"a": {1000, 1000, 0o770}, "b": {1000, 1000, 0o770}}
	const bothSpec = "/scratch-0:1000:1000:0770 /scratch-1:1000:1000:0770"
	for name, steps := range map[string][]step{
		"no declared owner": {
			{name: "first", want: "octogee root-only"},
			{name: "again"},
			{name: "the volume is new", drop: "cache", want: "octogee root-only"},
			{name: "the default is now declared", owners: owners{"cache": {1000, 1000, 0o755}}, want: "/scratch-0:1000:1000:0755"},
		},
		"no declared owner after a restart": {
			{name: "first", want: "octogee root-only"},
			{name: "after a restart", restart: true, want: "octogee root-only"},
		},
		"another owner": {
			{name: "gateway", owners: gateway, want: gatewaySpec},
			{name: "gateway again", owners: gateway},
			{name: "other user", owners: owners{"cache": {999, 1000, 0o700}}, want: "/scratch-0:999:1000:0700"},
			{name: "shared", owners: shared, want: sharedSpec},
			{name: "shared again", owners: shared},
			{name: "mode without permissions", owners: owners{"cache": {999, 998, 0}}, want: "/scratch-0:999:998:0755"},
			{name: "the same as 0755", owners: owners{"cache": {999, 998, 0o755}}},
			{name: "setgid", owners: owners{"cache": {999, 998, os.ModeSetgid | 0o755}}, want: "/scratch-0:999:998:2755"},
			{name: "setgid again", owners: owners{"cache": {999, 998, os.ModeSetgid | 0o755}}},
			{name: "sticky", owners: owners{"cache": {999, 998, os.ModeSticky | 0o777}}, want: "/scratch-0:999:998:1777"},
			{name: "sticky again", owners: owners{"cache": {999, 998, os.ModeSticky | 0o777}}},
		},
		"only the sticky bit changes": {
			{name: "open to all", owners: owners{"cache": {999, 998, 0o777}}, want: "/scratch-0:999:998:0777"},
			{name: "sticky", owners: owners{"cache": {999, 998, os.ModeSticky | 0o777}}, want: "/scratch-0:999:998:1777"},
		},
		"a failed helper": {
			{name: "unrelated", names: []string{"b"}, owners: both, want: "/scratch-0:1000:1000:0770"},
			{name: "gateway", owners: gateway, want: gatewaySpec},
			{name: "shared fails", owners: shared, fail: "helper", want: sharedSpec},
			{name: "back to gateway", owners: gateway, want: gatewaySpec},
			{name: "gateway again", owners: gateway},
			{name: "unrelated again", names: []string{"b"}, owners: both},
		},
		"a failed helper is tried again": {
			{name: "gateway", owners: gateway, want: gatewaySpec},
			{name: "shared fails", owners: shared, fail: "helper", want: sharedSpec},
			{name: "shared once more", owners: shared, want: sharedSpec},
			{name: "shared again", owners: shared},
			{name: "back to gateway", owners: gateway, want: gatewaySpec},
		},
		"another agent process": {
			{name: "gateway", owners: gateway, want: gatewaySpec},
			{name: "uncached shared", owners: shared, uncached: true, want: sharedSpec},
			{name: "gateway back", owners: gateway, want: gatewaySpec},
			{name: "other cache shared", owners: shared, other: true, want: sharedSpec},
			{name: "gateway back again", owners: gateway, want: gatewaySpec},
			{name: "gateway again", owners: gateway},
		},
		"a declared owner is withdrawn": {
			{name: "gateway", owners: gateway, want: gatewaySpec},
			{name: "default", want: defaultSpec},
			{name: "default again"},
			{name: "shared fails", owners: shared, fail: "helper", want: sharedSpec},
			{name: "default after a restart", restart: true, want: defaultSpec},
			{name: "default again after the restart"},
			{name: "gateway once more", owners: gateway, want: gatewaySpec},
			{name: "the volume is new", drop: "cache", want: "octogee root-only"},
			{name: "the new volume again"},
		},
		"two volumes": {
			{name: "only one declared", names: two, owners: owners{"b": {999, 998, 0o770}}, want: "/scratch-0:1000:1000:0755:root /scratch-1:999:998:0770"},
			{name: "both declared", names: two, owners: both, want: bothSpec},
			{name: "again", names: two, owners: both},
			{name: "the first is new but the second cannot be read", names: two, owners: both, drop: "a", fail: "GET b"},
			{name: "after that", names: two, owners: both, want: bothSpec},
			{name: "the first is new but cannot be read", names: two, owners: both, drop: "a", fail: "GET a"},
			{name: "after that too", names: two, owners: both, want: bothSpec},
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newScratchRig()
			vm := "vm " + name
			cache, other, stateRoot := &ScratchPermissionCache{}, &ScratchPermissionCache{}, t.TempDir()
			for _, s := range steps {
				volume := func(short string) string {
					full, err := ScratchVolumeName(vm, short)
					if err != nil {
						t.Fatal(err)
					}
					return full
				}
				if s.drop != "" {
					delete(r.volumes, volume(s.drop))
				}
				if s.restart {
					cache = &ScratchPermissionCache{}
					forgetScratchState("/var/lib/docker/volumes/" + volume("cache") + "/_data")
				}
				r.work = nil
				if s.fail == "helper" {
					r.work = func([]string) error { return errors.New("stopped") }
				}
				r.override = func(ctx context.Context, method, reqPath string, body any, headers map[string]string) (*DockerResponse, bool, error) {
					if short, ok := strings.CutPrefix(s.fail, "GET "); ok && method == http.MethodGet && reqPath == "/volumes/"+volume(short) && r.volumes[volume(short)] != nil {
						return &DockerResponse{Status: 500, Body: "unavailable"}, true, nil
					}
					return r.helperRequest(ctx, method, reqPath, body, headers)
				}
				input := PrepareScratchInput{VMID: vm, StateRoot: stateRoot, Names: s.names, VolumeOwners: s.owners, ReadyCache: cache}
				if s.other {
					input.ReadyCache = other
				} else if s.uncached {
					input.ReadyCache = nil
				}
				got, err := r.prepare(t, input)
				if (err != nil) != (s.fail != "") {
					t.Fatalf("%s: err = %v", s.name, err)
				}
				if strings.Contains(got, "octogee-scratch-permissions") {
					got = "octogee root-only"
				}
				if got != s.want {
					t.Fatalf("%s: helper specs = %q, want %q", s.name, got, s.want)
				}
				if s.drop != "" && r.volumes[volume(s.drop)] == nil {
					t.Fatalf("%s: volume not created again", s.name)
				}
			}
		})
	}
}

// The volume is ready once the helper has run, so a helper that Docker cannot
// delete is reported and removed later, and the gateway starts.
func TestAPermissionHelperThatCannotBeDeletedIsReportedAndTheGatewayStarts(t *testing.T) {
	const helperName = "octogee-scratch-permissions-"
	for name, failure := range map[string]func() (*DockerResponse, error){
		"refused":     func() (*DockerResponse, error) { return &DockerResponse{Status: 500, Body: "device is busy"}, nil },
		"no response": func() (*DockerResponse, error) { return nil, errors.New("device is busy") },
	} {
		t.Run(name, func(t *testing.T) {
			b := bundleFixture()
			b.Volumes = append(b.Volumes, GatewayVmRuntimeVolume{Name: "builder-cache", Kind: "ephemeral"})
			b.Containers[0].Mounts = append(b.Containers[0].Mounts, GatewayVmRuntimeMount{Volume: "builder-cache", MountPath: "/work/cache"})
			h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
			var logs []string
			h.d.Log = func(line string, _ ...LogContext) { logs = append(logs, line) }
			ran, failing := false, true
			h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
				if !strings.Contains(reqPath, helperName) {
					return nil, false, nil
				}
				if method == http.MethodPost && strings.HasSuffix(reqPath, "/wait") {
					ran = true
				}
				if method == http.MethodDelete && ran && failing {
					resp, err := failure()
					return resp, true, err
				}
				return nil, false, nil
			}
			leftBehind := func() bool {
				for name := range h.docker.containers {
					if strings.HasPrefix(name, helperName) {
						return true
					}
				}
				return false
			}
			state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
			if err != nil {
				t.Fatalf("the gateway did not start: %v", err)
			}
			if gateway := h.docker.containers["octogee-gateway"]; gateway == nil || !gateway.Running {
				t.Fatal("the gateway is not running")
			}
			if !ran || !leftBehind() {
				t.Fatalf("helper ran = %v, left behind = %v", ran, leftBehind())
			}
			if all := strings.Join(logs, "\n"); !strings.Contains(all, helperName) || !strings.Contains(all, "device is busy") {
				t.Errorf("the helper that was left behind is not reported:\n%s", all)
			}

			failing = false
			h.d.scratchCache = ScratchPermissionCache{} // the agent restarts
			if _, err := ConvergeOnce(t.Context(), h.d, state, nil, nil); err != nil {
				t.Fatal(err)
			}
			if leftBehind() {
				t.Error("the next preparation did not remove the helper")
			}
		})
	}
}

// The agent runs in a container, so no path it can see exists on the Docker
// host: the helper must take the binary from the image unless a host path is set.
func TestScratchPermissionHelperContainer(t *testing.T) {
	full, err := ScratchVolumeName("4242", "cache")
	if err != nil {
		t.Fatal(err)
	}
	declared := map[string]ScratchOwnerPerm{"cache": {999, 998, 0o770}}
	const hostBinary = "/opt/octogee/bin/octogee-vm-gateway-agent"
	for _, tc := range []struct {
		name       string
		input      PrepareScratchInput
		entrypoint []string
		binds      []string
		caps       []string
	}{
		{
			name:       "binary of the image",
			input:      PrepareScratchInput{VolumeOwners: declared},
			entrypoint: []string{"/usr/local/bin/octogee-vm-gateway-agent", "--migrate-scratch", "/scratch-0:999:998:0770"},
			binds:      []string{full + ":/scratch-0"},
			caps:       []string{"CHOWN", "FOWNER", "DAC_READ_SEARCH", "FSETID"},
		},
		{
			name:       "binary of the host",
			input:      PrepareScratchInput{VolumeOwners: declared, MigrationBinaryHostPath: hostBinary},
			entrypoint: []string{"/.octogee-migrate-scratch", "--migrate-scratch", "/scratch-0:999:998:0770"},
			binds:      []string{full + ":/scratch-0", hostBinary + ":/.octogee-migrate-scratch:ro"},
			caps:       []string{"CHOWN", "FOWNER", "DAC_READ_SEARCH", "FSETID"},
		},
		{
			name:       "binary of the host, root only",
			input:      PrepareScratchInput{MigrationBinaryHostPath: hostBinary},
			entrypoint: []string{"/.octogee-migrate-scratch", "--migrate-scratch", "/scratch-0:1000:1000:0755:root"},
			binds:      []string{full + ":/scratch-0", hostBinary + ":/.octogee-migrate-scratch:ro"},
			caps:       []string{"CHOWN", "FOWNER", "DAC_READ_SEARCH", "FSETID"},
		},
		{
			name:       "no binary",
			entrypoint: []string{"sh", "-euc", `for dir in "$@"; do chown 1000:1000 "$dir" || exit 1; chmod 0755 "$dir" || exit 1; done`, "octogee-scratch-permissions", "/scratch-0"},
			binds:      []string{full + ":/scratch-0"},
			caps:       []string{"CHOWN", "FOWNER"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newScratchRig()
			tc.input.Image = "gateway:old"
			if _, err := r.prepare(t, tc.input); err != nil {
				t.Fatal(err)
			}
			want := map[string]any{
				"Image": "gateway:old", "User": "0:0", "NetworkDisabled": true, "Entrypoint": tc.entrypoint,
				"HostConfig": map[string]any{
					"Binds": tc.binds, "ReadonlyRootfs": true, "CapDrop": []string{"ALL"}, "CapAdd": tc.caps,
					"SecurityOpt": []string{"no-new-privileges"}, "RestartPolicy": map[string]string{"Name": "no"},
				},
			}
			if got := r.helpers[0]; !reflect.DeepEqual(got, want) {
				t.Fatalf("helper = %v\nwant %v", got, want)
			}
		})
	}

	t.Run("the shell command changes only the root and stops at the first failure", func(t *testing.T) {
		r := newScratchRig()
		if _, err := r.prepare(t, PrepareScratchInput{}); err != nil {
			t.Fatal(err)
		}
		entry := r.helpers[0]["Entrypoint"].([]string)
		script := strings.Replace(entry[2], "1000:1000", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()), 1)
		dir := t.TempDir()
		plantTree(t, dir, map[string]os.FileMode{"": 0o700, "private": 0o600})
		if out, err := exec.Command("/bin/sh", entry[1], script, entry[3], dir).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		wantTree(t, dir, map[string]os.FileMode{"": 0o755, "private": 0o600})
		next := t.TempDir()
		plantTree(t, next, map[string]os.FileMode{"": 0o700})
		if out, err := exec.Command("/bin/sh", entry[1], script, entry[3], filepath.Join(dir, "missing"), next).CombinedOutput(); err == nil {
			t.Fatalf("a missing volume was accepted: %s", out)
		}
		wantTree(t, next, map[string]os.FileMode{"": 0o700})
	})
}

func TestPrepareScratchVolumesRefusesBadInputBeforeDocker(t *testing.T) {
	maxID := int64(math.MaxUint32)
	for name, input := range map[string]PrepareScratchInput{
		"negative uid":           {VolumeOwners: map[string]ScratchOwnerPerm{"cache": {-1, 1000, 0o770}}},
		"negative gid":           {VolumeOwners: map[string]ScratchOwnerPerm{"cache": {1000, -1, 0o770}}},
		"uid that means no uid":  {VolumeOwners: map[string]ScratchOwnerPerm{"cache": {int(maxID), 1000, 0o770}}},
		"gid that means no gid":  {VolumeOwners: map[string]ScratchOwnerPerm{"cache": {1000, int(maxID), 0o770}}},
		"uid past 32 bits":       {VolumeOwners: map[string]ScratchOwnerPerm{"cache": {int(maxID + 1), 1000, 0o770}}},
		"gid past 32 bits":       {VolumeOwners: map[string]ScratchOwnerPerm{"cache": {1000, int(maxID + 1), 0o770}}},
		"relative host binary":   {MigrationBinaryHostPath: "relative/agent"},
		"host binary with colon": {MigrationBinaryHostPath: "/opt/bin:evil/agent"},
	} {
		r := newScratchRig()
		if _, err := r.prepare(t, input); err == nil || len(r.log) != 0 {
			t.Errorf("%s: err = %v after Docker requests %v", name, err, r.log)
		}
	}
}

func TestParseScratchMigrationSpec(t *testing.T) {
	for _, tc := range []struct {
		spec string
		want *scratchMigrationSpec
	}{
		{"/scratch-0:0:0:0755", &scratchMigrationSpec{"/scratch-0", 0, 0, 0o755, true}},
		{"/scratch-0:2147483647:2147483647:0755", &scratchMigrationSpec{"/scratch-0", math.MaxInt32, math.MaxInt32, 0o755, true}},
		{"/scratch-0:4294967294:4294967294:0755", &scratchMigrationSpec{"/scratch-0", int(int64(maxScratchID)), int(int64(maxScratchID)), 0o755, true}},
		{"/scratch-0:999:998:2750", &scratchMigrationSpec{"/scratch-0", 999, 998, os.ModeSetgid | 0o750, true}},
		{"/scratch-0:1000:1001:1777", &scratchMigrationSpec{"/scratch-0", 1000, 1001, os.ModeSticky | 0o777, true}},
		{"/scratch-0:999:998:3770", &scratchMigrationSpec{"/scratch-0", 999, 998, os.ModeSticky | os.ModeSetgid | 0o770, true}},
		{"/scratch-0:1000:1000:0755:root", &scratchMigrationSpec{"/scratch-0", 1000, 1000, 0o755, false}},
		{spec: "/scratch-0:-1:1000:0755"},
		{spec: "/scratch-0:1000:-1:0755"},
		{spec: "/scratch-0:4294967295:1000:0755"},
		{spec: "/scratch-0:1000:4294967295:0755"},
		{spec: "/scratch-0:4294967296:1000:0755"},
		{spec: "/scratch-0:1000:4294967296:0755"},
		{spec: "/scratch-0:999:998:0000"},
		{spec: "/scratch-0:999:998:1000"},
		{spec: "/scratch-0:999:998:2000"},
		{spec: "/scratch-0:999:998:4755"},
		{spec: "/scratch-0:999:998:6755"},
		{spec: "/scratch-0:999:998:0888"},
		{spec: "/scratch-0:999:998:0755:bogus"},
		{spec: "/scratch-0:998:0755"},
		{spec: "/scratch-0:0755"},
		{spec: "/scratch-0"},
		{spec: ":999:998:0755"},
		{spec: "scratch-0:999:998:0755"},
		{spec: ""},
	} {
		got, err := parseScratchMigrationSpec(tc.spec)
		if tc.want == nil {
			if err == nil {
				t.Errorf("%q = %+v, want an error", tc.spec, got)
			}
		} else if err != nil || got != *tc.want {
			t.Errorf("%q = %+v, %v, want %+v", tc.spec, got, err, *tc.want)
		}
	}
}

// Each refusal leaves the directory, and any directory named before it, alone.
func TestScratchMigrationRefusesBadTargetsUntouched(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()
	parent := t.TempDir()
	before := map[string]os.FileMode{"dir/": 0o700, "dir/file": 0o600}
	plantTree(t, parent, before)
	dir, link := filepath.Join(parent, "dir"), filepath.Join(parent, "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	t.Chdir(parent)
	maxID := int64(math.MaxUint32)
	for _, tc := range []struct {
		root     string
		uid, gid int
	}{
		{dir, -1, gid}, {dir, uid, -1},
		{dir, int(maxID), gid}, {dir, uid, int(maxID)}, {dir, int(maxID + 1), gid}, {dir, uid, int(maxID + 1)},
		{link, uid, gid}, {link + "/", uid, gid}, {link + "/.", uid, gid},
		{dir + "/", uid, gid}, {dir + "/.", uid, gid}, {dir + "/sub/..", uid, gid}, {"/" + dir, uid, gid},
		{"/", uid, gid}, {"", uid, gid}, {"dir", uid, gid}, {filepath.Join(dir, "missing"), uid, gid}, {filepath.Join(dir, "file"), uid, gid},
	} {
		if err := MigrateScratchDir(tc.root, tc.uid, tc.gid, 0o770); err == nil {
			t.Errorf("MigrateScratchDir(%q, %d, %d) succeeded", tc.root, tc.uid, tc.gid)
		}
		if err := RunScratchMigrationCLI([]string{fmt.Sprintf("%s:%d:%d:0770", tc.root, tc.uid, tc.gid)}); err == nil {
			t.Errorf("the command accepted %q %d:%d", tc.root, tc.uid, tc.gid)
		}
	}
	good := fmt.Sprintf("%s:%d:%d:0770", dir, uid, gid)
	if err := RunScratchMigrationCLI([]string{good, fmt.Sprintf("%s:4294967296:%d:0770", t.TempDir(), gid)}); err == nil {
		t.Error("a bad second target was accepted")
	}
	wantTree(t, parent, before)
	if err := RunScratchMigrationCLI([]string{fmt.Sprintf("%s:%d:%d:0770", filepath.Join(parent, "missing"), uid, gid), good}); err == nil {
		t.Error("a missing first volume was hidden by a good second one")
	}
	if err := RunScratchMigrationCLI(nil); err == nil {
		t.Error("no targets were accepted")
	}
}

func TestMigrateScratchDirModes(t *testing.T) {
	const sgid, sticky = os.ModeSetgid, os.ModeSticky
	files := map[string]os.FileMode{"sub/": 0o700, "sub/private": 0o600, "sub/public": 0o644, "sub/readonly": 0o400, "sub/run": 0o700, "sub/run-readonly": 0o500, "sub/run-public": 0o755}
	shared := map[string]os.FileMode{"": sgid | 0o770, "sub/": sgid | 0o770, "sub/private": 0o660, "sub/public": 0o664, "sub/readonly": 0o440, "sub/run": 0o770, "sub/run-readonly": 0o550, "sub/run-public": 0o775}
	for _, tc := range []struct {
		name   string
		before map[string]os.FileMode
		mode   string
		want   map[string]os.FileMode
	}{
		{"shared", files, "0770", shared},
		{"shared again", shared, "0770", shared},
		{"group may only read", shared, "2750", map[string]os.FileMode{"": sgid | 0o750, "sub/": sgid | 0o750, "sub/private": 0o640, "sub/public": 0o640, "sub/run": 0o750}},
		{"group may only read new files", map[string]os.FileMode{"file": 0o600}, "2750", map[string]os.FileMode{"": sgid | 0o750, "file": 0o600}},
		{"public again", map[string]os.FileMode{"sub/": 0o770, "sub/file": 0o660}, "0755", map[string]os.FileMode{"": 0o755, "sub/": 0o750, "sub/file": 0o640}},
		{"sticky", nil, "1777", map[string]os.FileMode{"": sticky | sgid | 0o777}},
		{"root only", map[string]os.FileMode{"sub/": 0o000, "other/": 0o700, "other/run": sticky | 0o755, "other/file": 0o664}, "0755:root",
			map[string]os.FileMode{"": 0o755, "sub/": 0o000, "other/": 0o700, "other/run": sticky | 0o755, "other/file": 0o664}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			plantTree(t, dir, map[string]os.FileMode{"": 0o700})
			plantTree(t, dir, tc.before)
			t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "sub"), 0o700) })
			owner := [2]int{os.Getuid(), os.Getgid()}
			inside := owner
			if os.Geteuid() == 0 {
				owner = [2]int{999, 998}
				if !strings.HasSuffix(tc.mode, ":root") {
					inside = owner
				}
			}
			if err := RunScratchMigrationCLI([]string{fmt.Sprintf("%s:%d:%d:%s", dir, owner[0], owner[1], tc.mode)}); err != nil {
				t.Fatal(err)
			}
			wantTree(t, dir, tc.want)
			for name := range tc.want {
				want := inside
				if name == "" {
					want = owner
				}
				info, err := os.Lstat(filepath.Join(dir, name))
				if err != nil {
					t.Fatal(err)
				}
				if st := info.Sys().(*syscall.Stat_t); int(st.Uid) != want[0] || int(st.Gid) != want[1] {
					t.Errorf("%q belongs to %d:%d, want %v", name, st.Uid, st.Gid, want)
				}
			}
		})
	}
	for mode, want := range map[os.FileMode]uint32{0o770: 0o2770, 0o700: 0o700, sticky | 0o777: 0o3777, sticky | 0o755: 0o1755, sgid | 0o750: 0o2750} {
		if got := sharedDirRootMode(mode); got != want {
			t.Errorf("root mode for %v = %04o, want %04o", mode, got, want)
		}
	}
}

// Linux drops setgid silently when the helper lacks a capability.
func TestMigrateScratchDirNoticesModeBitsTheKernelDropped(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    os.FileMode
		dropped uint32
		only    string
		wantErr string
	}{
		{"setgid of a subdirectory", 0o770, syscall.S_ISGID, "sub", `"sub"`},
		{"setgid of the root", 0o770, syscall.S_ISGID, "", "setgid"},
		{"setgid asked for", os.ModeSetgid | 0o750, syscall.S_ISGID, "", "setgid"},
		{"setgid not needed", 0o700, syscall.S_ISGID, "", ""},
		{"setgid not needed in a subdirectory", 0o700, syscall.S_ISGID, "sub", ""},
		{"sticky", os.ModeSticky | 0o777, syscall.S_ISVTX, "", "sticky"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.only != "" {
				plantTree(t, dir, map[string]os.FileMode{tc.only + "/": 0o700})
			}
			target, rootChanged := pathInodeKey(t, filepath.Join(dir, tc.only)), false
			root := pathInodeKey(t, dir)
			err := migrateScratchDirWithHooks(dir, os.Getuid(), os.Getgid(), tc.mode, scratchMigrateHooks{
				verifySetgid: tc.dropped == syscall.S_ISGID,
				fchmod: func(fd int, mode uint32) error {
					key := fdInodeKey(t, fd)
					if key == target {
						mode &^= tc.dropped
					} else if key == root {
						rootChanged = true
					}
					return syscall.Fchmod(fd, mode)
				},
			})
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), strings.Fields(tc.name)[0]) {
				t.Fatalf("err = %v, want it to name %s", err, tc.wantErr)
			}
			if rootChanged {
				t.Fatal("the root was opened up after a subdirectory failed")
			}
		})
	}
}

func fdInodeKey(t *testing.T, fd int) inodeKey {
	t.Helper()
	var st syscall.Stat_t
	if err := syscall.Fstat(fd, &st); err != nil {
		t.Error(err)
	}
	return inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}
}

// scratchOwners stands in for the kernel's owners, which only root may change.
// Everything belongs to 1000:1000 until the migration changes it.
type scratchOwners map[inodeKey][2]int

func (o scratchOwners) hooks(t *testing.T) scratchMigrateHooks {
	return scratchMigrateHooks{
		ownerOf: func(st *syscall.Stat_t) (int, int) {
			owner, ok := o[inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}]
			if !ok {
				return 1000, 1000
			}
			return owner[0], owner[1]
		},
		fchown: func(fd, uid, gid int) error {
			o[fdInodeKey(t, fd)] = [2]int{uid, gid}
			return nil
		},
	}
}

func replaceScratchFile(t *testing.T, target string) {
	staged := filepath.Join(t.TempDir(), "staged")
	if err := os.WriteFile(staged, []byte("replaced"), 0o600); err != nil {
		t.Error(err)
	}
	if err := os.Rename(staged, target); err != nil {
		t.Error(err)
	}
}

// A change the migration can still see is migrated on the next pass; a writer
// that never stops makes it give up instead of leaving private files behind.
func TestMigrateScratchDirHealsConcurrentChanges(t *testing.T) {
	create := func(t *testing.T, dir, victim string, n int) {
		if err := os.WriteFile(filepath.Join(dir, filepath.Dir(victim), fmt.Sprintf("late-%d", n)), []byte("replaced"), 0o600); err != nil {
			t.Error(err)
		}
	}
	replace := func(suffix string) func(*testing.T, string, string, int) {
		return func(t *testing.T, dir, victim string, _ int) {
			replaceScratchFile(t, filepath.Join(dir, victim, suffix))
		}
	}
	for _, tc := range []struct {
		name string
		tree map[string]os.FileMode
		hook string
		// The change happens when the last of these is reached, to the first one.
		// With none, it happens at every entry.
		at     []string
		change func(t *testing.T, dir, victim string, n int)
		// The entry is not reached again, so the change cannot repeat.
		single bool
	}{
		{"file created while walking", map[string]os.FileMode{"a": 0o600}, "afterLstat", nil, create, false},
		{"file replaced before it is opened", map[string]os.FileMode{"a": 0o600}, "afterLstat", []string{"a"}, replace(""), true},
		{"file replaced after it is opened", map[string]os.FileMode{"a": 0o600}, "afterOpen", []string{"a"}, replace(""), false},
		{"file replaced just before the change", map[string]os.FileMode{"a": 0o600}, "beforeMutate", []string{"a"}, replace(""), false},
		{"directory replaced after it is opened", map[string]os.FileMode{"sub/": 0o700}, "afterOpen", []string{"sub"}, func(t *testing.T, dir, victim string, _ int) {
			staged := t.TempDir()
			plantTree(t, staged, map[string]os.FileMode{"sub/inner": 0o600})
			if err := errors.Join(
				os.WriteFile(filepath.Join(staged, "sub", "inner"), []byte("replaced"), 0o600),
				os.RemoveAll(filepath.Join(dir, victim)),
				os.Rename(filepath.Join(staged, "sub"), filepath.Join(dir, victim)),
			); err != nil {
				t.Error(err)
			}
		}, false},
		{"finished file replaced", map[string]os.FileMode{"a": 0o600, "b": 0o600}, "afterLstat", []string{"a", "b"}, replace(""), true},
		{"finished file replaced two levels down", map[string]os.FileMode{"a/nested/deep": 0o600, "b/nested/deep": 0o600}, "afterLstat", []string{"a", "b"}, replace("nested/deep"), false},
		{"skipped link replaced by a file", map[string]os.FileMode{"a": 0o600}, "afterLstat", []string{"a"}, func(t *testing.T, dir, _ string, _ int) {
			replaceScratchFile(t, filepath.Join(dir, "link"))
		}, true},
		{"file created while verifying", map[string]os.FileMode{"a": 0o600}, "afterVerifyEntry", []string{"a"}, create, false},
		{"file created in a verified directory", map[string]os.FileMode{"a/file": 0o600, "b/file": 0o600}, "afterVerifyEntry", []string{"a", "b"}, func(t *testing.T, dir, victim string, n int) {
			create(t, dir, victim+"/file", n)
		}, false},
		{"mode changed in a rechecked directory", map[string]os.FileMode{"a/file": 0o600, "b/file": 0o600}, "afterRecheckDir", []string{"a", "b"}, func(t *testing.T, dir, victim string, _ int) {
			p := filepath.Join(dir, victim, "file")
			if err := errors.Join(os.WriteFile(p, []byte("replaced"), 0), os.Chmod(p, 0o600)); err != nil {
				t.Error(err)
			}
		}, false},
	} {
		for _, always := range []bool{false, true} {
			if always && tc.single {
				continue
			}
			t.Run(fmt.Sprintf("%s/always=%v", tc.name, always), func(t *testing.T) {
				dir := t.TempDir()
				outside := filepath.Join(t.TempDir(), "outside")
				plantTree(t, filepath.Dir(outside), map[string]os.FileMode{"outside": 0o600})
				plantTree(t, dir, tc.tree)
				if err := os.Symlink(outside, filepath.Join(dir, "link")); err != nil {
					t.Fatal(err)
				}
				owners := scratchOwners{}
				hooks := owners.hooks(t)
				first, changes := "", 0
				hook := func(rel string) {
					if tc.at != nil && !slices.Contains(tc.at, rel) {
						return
					}
					first = cmp.Or(first, rel)
					if (len(tc.at) > 1 && rel == first) || (changes > 0 && !always) {
						return
					}
					changes++
					tc.change(t, dir, first, changes)
				}
				switch tc.hook {
				case "afterLstat":
					hooks.afterLstat = hook
				case "afterOpen":
					hooks.afterOpen = hook
				case "beforeMutate":
					hooks.beforeMutate = hook
				case "afterVerifyEntry":
					hooks.afterVerifyEntry = hook
				case "afterRecheckDir":
					hooks.afterRecheckDir = hook
				}
				err := migrateScratchDirWithHooks(dir, 999, 998, 0o770, hooks)
				wantTree(t, filepath.Dir(outside), map[string]os.FileMode{"outside": 0o600})
				if _, changed := owners[pathInodeKey(t, outside)]; changed {
					t.Error("the migration followed a link out of the volume")
				}
				if always {
					if err == nil || !strings.Contains(err.Error(), "changed concurrently during migration") || changes < maxScratchMigrationPasses || (tc.at != nil && changes > maxScratchMigrationPasses) {
						t.Fatalf("err = %v after %d changes, want it to give up after %d", err, changes, maxScratchMigrationPasses)
					}
					return
				}
				if err != nil || changes != 1 {
					t.Fatalf("err = %v after %d changes", err, changes)
				}
				replaced := 0
				if err := filepath.WalkDir(dir, func(p string, entry os.DirEntry, err error) error {
					if err != nil || entry.Type()&os.ModeSymlink != 0 {
						return err
					}
					rel, want := strings.TrimPrefix(p, dir), os.ModeSetgid|0o770
					if !entry.IsDir() {
						want = 0o660
						if content, err := os.ReadFile(p); err != nil || string(content) == "replaced" {
							replaced++
						}
					}
					wantTree(t, dir, map[string]os.FileMode{rel: want})
					if got := owners[pathInodeKey(t, p)]; got != [2]int{999, 998} {
						t.Errorf("%q owner = %v, want 999:998", rel, got)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if replaced != 1 {
					t.Errorf("%d changed files are in place, want 1", replaced)
				}
			})
		}
	}
}

// Whatever leaves the volume during the migration keeps its owner and mode.
func TestMigrateScratchDirNeverChangesWhatIsOutside(t *testing.T) {
	rename := func(t *testing.T, from, to string) {
		if err := os.Rename(from, to); err != nil {
			t.Error(err)
		}
	}
	for _, tc := range []struct {
		name    string
		tree    map[string]os.FileMode
		links   [2]string // a hard link made before the migration, from and to
		hook    string
		at      []string
		act     func(t *testing.T, dir, outside, rel string)
		wantErr string
	}{
		{name: "file and directories replaced by links", tree: map[string]os.FileMode{"file": 0o600, "sub/": 0o700, "loop/": 0o700, "kept": 0o600},
			hook: "afterLstat", at: []string{"file", "sub", "loop"}, act: func(t *testing.T, dir, outside, rel string) {
				target := map[string]string{"file": filepath.Join(outside, "secret"), "sub": filepath.Join(outside, "private"), "loop": "."}[rel]
				if err := errors.Join(os.RemoveAll(filepath.Join(dir, rel)), os.Symlink(target, filepath.Join(dir, rel))); err != nil {
					t.Error(err)
				}
			}},
		{name: "parent moved away after opening", tree: map[string]os.FileMode{"parent/file": 0o600}, hook: "afterOpen", at: []string{"parent/file"},
			act:     func(t *testing.T, dir, outside, _ string) { rename(t, dir+"/parent", outside+"/parent") },
			wantErr: "moved outside migration root"},
		{name: "parent moved away before the change", tree: map[string]os.FileMode{"parent/file": 0o600}, hook: "beforeMutate", at: []string{"parent/file"},
			act:     func(t *testing.T, dir, outside, _ string) { rename(t, dir+"/parent", outside+"/parent") },
			wantErr: "moved outside migration root"},
		{name: "hard link made outside after opening", tree: map[string]os.FileMode{"file": 0o600}, hook: "afterOpen", at: []string{"file"},
			act: func(t *testing.T, dir, outside, _ string) {
				if err := os.Link(dir+"/file", outside+"/link"); err != nil {
					t.Error(err)
				}
			}, wantErr: "hard-linked"},
		{name: "one of two hard links moved away", tree: map[string]os.FileMode{"a": 0o600}, links: [2]string{"a", "b"}, hook: "afterOpen", at: []string{"a", "b"},
			act: func(t *testing.T, dir, outside, rel string) {
				if _, err := os.Lstat(outside + "/moved"); err != nil {
					rename(t, filepath.Join(dir, map[string]string{"a": "b", "b": "a"}[rel]), outside+"/moved")
				}
			}, wantErr: "hard-linked"},
		{name: "hard link from before", links: [2]string{"../outside/secret", "link"}, wantErr: "hard-linked"},
		{name: "root replaced", tree: map[string]os.FileMode{"file": 0o600}, hook: "afterLstat", at: []string{"file"},
			act: func(t *testing.T, dir, outside, _ string) {
				rename(t, dir, outside+"/old-root")
				rename(t, outside+"/private", dir)
			}, wantErr: "replaced"},
	} {
		for _, modeOnly := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/modeOnly=%v", tc.name, modeOnly), func(t *testing.T) {
				uid, gid := 999, 998
				if modeOnly {
					uid, gid = 1000, 1000 // what the files have
				}
				parent := t.TempDir()
				dir, outside := filepath.Join(parent, "volume"), filepath.Join(parent, "outside")
				plantTree(t, parent, map[string]os.FileMode{"volume/": 0o700, "outside/": 0o700, "outside/secret": 0o600, "outside/private/fresh": 0o600})
				plantTree(t, dir, tc.tree)
				if tc.links[0] != "" {
					if err := os.Link(filepath.Join(dir, tc.links[0]), filepath.Join(dir, tc.links[1])); err != nil {
						t.Fatal(err)
					}
				}
				owners, reached := scratchOwners{}, map[string]bool{}
				hooks := owners.hooks(t)
				chmodded := map[inodeKey]bool{}
				hooks.fchmod = func(fd int, mode uint32) error {
					chmodded[fdInodeKey(t, fd)] = true
					return syscall.Fchmod(fd, mode)
				}
				hook := func(rel string) {
					if slices.Contains(tc.at, rel) && !reached[rel] {
						reached[rel] = true
						tc.act(t, dir, outside, rel)
					}
				}
				switch tc.hook {
				case "afterLstat":
					hooks.afterLstat = hook
				case "afterOpen":
					hooks.afterOpen = hook
				case "beforeMutate":
					hooks.beforeMutate = hook
				}
				err := migrateScratchDirWithHooks(dir, uid, gid, 0o770, hooks)
				if tc.wantErr == "" {
					if err != nil || len(reached) != len(tc.at) {
						t.Fatalf("err = %v after %v", err, reached)
					}
					wantTree(t, dir, map[string]os.FileMode{"": os.ModeSetgid | 0o770, "kept": 0o660})
				} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				stay := []string{outside}
				if tc.wantErr == "replaced" {
					stay = append(stay, dir)
				}
				for _, root := range stay {
					if err := filepath.WalkDir(root, func(p string, entry os.DirEntry, err error) error {
						// These were changed while they were still inside the volume.
						if err != nil || strings.Contains(p, "old-root") || p == outside+"/parent" {
							return err
						}
						want := os.FileMode(0o600)
						if entry.IsDir() {
							want = 0o700
						}
						wantTree(t, p, map[string]os.FileMode{"": want})
						if owner, changed := owners[pathInodeKey(t, p)]; changed {
							t.Errorf("%s now belongs to %v", p, owner)
						}
						if chmodded[pathInodeKey(t, p)] {
							t.Errorf("%s had its mode changed", p)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	}
}

func TestMigrateScratchDirSkipsPipesWithoutBlocking(t *testing.T) {
	dir := t.TempDir()
	pipe := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	plantTree(t, dir, map[string]os.FileMode{"file": 0o600})
	done := make(chan [3]error, 1)
	go func() {
		owner := fmt.Sprintf(":%d:%d:", os.Getuid(), os.Getgid())
		done <- [3]error{
			RunScratchMigrationCLI([]string{pipe + owner + "0770"}),
			RunScratchMigrationCLI([]string{pipe + owner + "0755:root"}),
			RunScratchMigrationCLI([]string{dir + owner + "0770"}),
		}
	}()
	select {
	case errs := <-done:
		if errs[0] == nil || errs[1] == nil || errs[2] != nil {
			t.Fatalf("a pipe as volume = %v and %v, a pipe inside = %v", errs[0], errs[1], errs[2])
		}
	case <-time.After(10 * time.Second):
		t.Fatal("blocked on a pipe")
	}
	wantTree(t, dir, map[string]os.FileMode{"pipe": 0o600, "file": 0o660})
}

// An interrupted recursive change must be finished after a restart, when only
// the marker on disk, or the owner of a volume from before markers, shows it.
func TestPrepareScratchVolumesFinishesAnInterruptedRecursiveChange(t *testing.T) {
	const recursive = "/scratch-0:1000:1000:0755"
	for _, tc := range []struct {
		name  string
		first map[string]ScratchOwnerPerm
		want  string
	}{
		{"owner no longer declared", map[string]ScratchOwnerPerm{"cache": {999, 998, 0o770}}, "/scratch-0:999:998:0770"},
		{"volume from before the marker", nil, recursive},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vm := "vm " + tc.name
			full, err := ScratchVolumeName(vm, "cache")
			if err != nil {
				t.Fatal(err)
			}
			dockerRoot, stateRoot := t.TempDir(), t.TempDir()
			mount := filepath.Join(dockerRoot, "volumes", full, "_data")
			plantTree(t, mount, map[string]os.FileMode{"sub/": 0o770, "sub/file": 0o660})
			if tc.first == nil {
				// Leave an owner or mode that only an earlier declared owner sets.
				if os.Geteuid() == 0 {
					err = os.Chown(mount, 999, 998)
				} else {
					err = os.Chmod(mount, os.ModeSetgid|0o770)
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			r := newScratchRig()
			volume := scratchVolFixture(vm, "cache")
			volume["Mountpoint"] = mount
			r.volumes[full] = volume
			r.override = func(ctx context.Context, method, reqPath string, body any, headers map[string]string) (*DockerResponse, bool, error) {
				if reqPath == "/info" {
					return &DockerResponse{Status: 200, Body: map[string]any{"DockerRootDir": dockerRoot}}, true, nil
				}
				return r.helperRequest(ctx, method, reqPath, body, headers)
			}
			marked := false
			r.work = func([]string) error {
				marked = hasScratchRecursiveMarker(stateRoot, full)
				if os.Geteuid() == 0 {
					_ = os.Chown(mount, 1000, 1000)
				}
				return errors.Join(os.Chmod(mount, 0o755), errors.New("interrupted"))
			}
			got, err := r.prepare(t, PrepareScratchInput{VMID: vm, StateRoot: stateRoot, VolumeOwners: tc.first, ReadyCache: &ScratchPermissionCache{}})
			if err == nil || got != tc.want || !marked {
				t.Fatalf("interrupted helper = %q, %v, marked before it ran: %v", got, err, marked)
			}

			forgetScratchState(mount)
			restarted := &ScratchPermissionCache{}
			r.work = onDisk(mount)
			if got, err := r.prepare(t, PrepareScratchInput{VMID: vm, StateRoot: stateRoot, ReadyCache: restarted}); err != nil || got != recursive {
				t.Fatalf("after the restart the helper got %q, %v, want %q", got, err, recursive)
			}
			wantTree(t, mount, map[string]os.FileMode{"": 0o755, "sub/": 0o750, "sub/file": 0o640})
			if hasScratchRecursiveMarker(stateRoot, full) {
				t.Error("the marker is still there")
			}
		})
	}
}

func TestScratchRootOwnerNeedsReconcile(t *testing.T) {
	for _, tc := range []struct {
		uid, gid int
		mode     uint32
		want     bool
	}{
		{0, 0, 0o755, false}, {0, 0, 0o775, false}, {1000, 1000, 0o755, false}, {1000, 1000, 0o775, false},
		{0, 1000, 0o755, true}, {1000, 0, 0o755, true}, {999, 999, 0o700, true}, {999, 998, 0o770, true}, {1000, 1999, 0o770, true},
		{1000, 1000, 0o2770, runtime.GOOS == "linux"},
	} {
		if got := scratchRootOwnerNeedsReconcile(tc.uid, tc.gid, tc.mode); got != tc.want {
			t.Errorf("%d:%d %04o = %v, want %v", tc.uid, tc.gid, tc.mode, got, tc.want)
		}
	}
	if liveMountpointNeedsReconcile("/") || liveMountpointMatches("/", false, ScratchOwnerPerm{}) {
		t.Error("a new 0:0 volume must be repaired, at its root only")
	}
}

// A cached volume whose root was changed by hand is repaired, root only.
func TestPrepareScratchVolumesRepairsAChangedRoot(t *testing.T) {
	if uid, gid := os.Getuid(), os.Getgid(); (uid != 0 && uid != 1000) || gid != uid {
		t.Skip("needs a root directory owned by 0:0 or 1000:1000")
	}
	const vm = "vm changed root"
	full, err := ScratchVolumeName(vm, "cache")
	if err != nil {
		t.Fatal(err)
	}
	dockerRoot := t.TempDir()
	mount := filepath.Join(dockerRoot, "volumes", full, "_data")
	plantTree(t, mount, map[string]os.FileMode{"": 0o775})
	r := newScratchRig()
	volume := scratchVolFixture(vm, "cache")
	volume["Mountpoint"] = mount
	r.volumes[full] = volume
	r.override = func(ctx context.Context, method, reqPath string, body any, headers map[string]string) (*DockerResponse, bool, error) {
		if reqPath == "/info" {
			return &DockerResponse{Status: 200, Body: map[string]any{"DockerRootDir": dockerRoot}}, true, nil
		}
		return r.helperRequest(ctx, method, reqPath, body, headers)
	}
	cache := &ScratchPermissionCache{}
	cache.Record(map[string]string{vm + ":" + full: fmt.Sprintf("%s@g%d", mount, globalScratchCoord.generation(mount))})
	got, err := r.prepare(t, PrepareScratchInput{VMID: vm, MigrationBinaryHostPath: "/opt/agent", ReadyCache: cache})
	if want := "/scratch-0:1000:1000:0755:root"; err != nil || got != want {
		t.Fatalf("helper specs = %q, %v, want %q", got, err, want)
	}
}

func TestMigrateScratchDirHardLinks(t *testing.T) {
	for _, tc := range []struct{ name, first, second string }{
		{"in one directory", "a", "b"},
		{"across directories", "one/a", "two/b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			plantTree(t, dir, map[string]os.FileMode{tc.first: 0o600, filepath.Dir(tc.second) + "/": 0o700})
			if err := os.Link(filepath.Join(dir, tc.first), filepath.Join(dir, tc.second)); err != nil {
				t.Fatal(err)
			}
			if err := MigrateScratchDir(dir, os.Getuid(), os.Getgid(), 0o770); err != nil {
				t.Fatal(err)
			}
			wantTree(t, dir, map[string]os.FileMode{tc.first: 0o660, tc.second: 0o660})
			if pathInodeKey(t, filepath.Join(dir, tc.first)) != pathInodeKey(t, filepath.Join(dir, tc.second)) {
				t.Fatal("the two names no longer share one file")
			}
		})
	}
}

func scratchPrepareInBackground(ctx context.Context, d DockerEngine, vm string, cache *ScratchPermissionCache, owner ScratchOwnerPerm, stopServices func(context.Context) error) <-chan error {
	done := make(chan error, 1)
	go func() {
		done <- PrepareScratchVolumes(ctx, PrepareScratchInput{
			Engine: d, Image: "sha256:agent", VMID: vm, StateRoot: "/srv/octogee", Names: []string{"cache"},
			VolumeOwners: map[string]ScratchOwnerPerm{"cache": owner}, ReadyCache: cache, BeforeMigrate: stopServices,
		})
	}()
	return done
}

// One computer's volumes are changed by one helper at a time. Another computer
// does not wait, and a waiting caller can give up.
func TestPrepareScratchVolumesSerializesPerComputer(t *testing.T) {
	for _, stops := range []bool{false, true} {
		t.Run(fmt.Sprintf("stops services=%v", stops), func(t *testing.T) { scratchSerializes(t, stops) })
	}
}

func scratchSerializes(t *testing.T, stops bool) {
	synctest.Test(t, func(t *testing.T) {
		d := newFakeDocker()
		release := make(chan struct{})
		var mu sync.Mutex
		var steps []string
		holding, err := ScratchVolumeName("vm-a", "x")
		if err != nil {
			t.Fatal(err)
		}
		holding = "octogee-scratch-permissions-" + strings.Split(holding, "-")[2]
		d.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
			if method != http.MethodPost || !strings.Contains(reqPath, holding) {
				return nil, false, nil
			}
			if strings.HasPrefix(reqPath, "/containers/create") {
				mu.Lock()
				steps = append(steps, "start "+body.(map[string]any)["Entrypoint"].([]string)[2])
				mu.Unlock()
			}
			if strings.HasSuffix(reqPath, "/wait") {
				<-release
				mu.Lock()
				steps = append(steps, "end")
				mu.Unlock()
				return &DockerResponse{Status: 200, Body: map[string]any{"StatusCode": 0}}, true, nil
			}
			return nil, false, nil
		}
		var stopServices func(context.Context) error
		if stops {
			stopServices = func(context.Context) error {
				mu.Lock()
				defer mu.Unlock()
				steps = append(steps, "stop services")
				return nil
			}
		}
		cache := &ScratchPermissionCache{}
		gateway, shared := ScratchOwnerPerm{1000, 1000, 0o700}, ScratchOwnerPerm{999, 998, 0o770}
		first := scratchPrepareInBackground(t.Context(), d, "vm-a", cache, gateway, stopServices)
		synctest.Wait()
		ctx, giveUp := context.WithCancel(t.Context())
		impatient := scratchPrepareInBackground(ctx, d, "vm-a", cache, shared, stopServices)
		synctest.Wait()
		second := scratchPrepareInBackground(t.Context(), d, "vm-a", cache, shared, stopServices)
		synctest.Wait()
		if got := cache.waiterCount("vm-a"); got != 2 {
			t.Errorf("%d callers wait, want 2", got)
		}
		giveUp()
		if err := <-impatient; !errors.Is(err, context.Canceled) {
			t.Errorf("the caller that gave up got %v", err)
		}
		if got := cache.waiterCount("vm-a"); got != 1 {
			t.Errorf("%d callers wait after one gave up, want 1", got)
		}
		if err := <-scratchPrepareInBackground(t.Context(), d, "vm-b", cache, shared, nil); err != nil {
			t.Errorf("another computer: %v", err)
		}
		close(release)
		if err := errors.Join(<-first, <-second); err != nil {
			t.Error(err)
		}
		for _, owner := range []ScratchOwnerPerm{shared, gateway} {
			if err := <-scratchPrepareInBackground(t.Context(), d, "vm-a", cache, owner, stopServices); err != nil {
				t.Error(err)
			}
		}
		const stop, a, b = "stop services", "start /scratch-0:1000:1000:0700", "start /scratch-0:999:998:0770"
		want := []string{stop, a, "end", stop, b, "end", stop, a, "end"}
		if !stops {
			want = []string{a, "end", b, "end", a, "end"}
		}
		if !slices.Equal(steps, want) {
			t.Errorf("steps = %q, want %q", steps, want)
		}
		if len(cache.locks) != 0 {
			t.Errorf("%d locks are left", len(cache.locks))
		}
	})
}

func maxOpenFileDescriptor() int {
	maxFD := 32
	for _, fdDir := range []string{"/dev/fd", "/proc/self/fd"} {
		entries, err := os.ReadDir(fdDir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if n, err := strconv.Atoi(e.Name()); err == nil && n > maxFD {
				maxFD = n
			}
		}
		return maxFD
	}
	return maxFD
}

func TestMigrateScratchDirHardLinksAcrossManySubdirsUnderTightFDBudget(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()

	t.Run("migrates internal hard links across many distinct subdirs with bounded open FDs", func(t *testing.T) {
		const numSubdirs = 160
		dir := t.TempDir()
		var linkPaths []string
		var firstLink string
		for i := 0; i < numSubdirs; i++ {
			sub := filepath.Join(dir, fmt.Sprintf("sub-%03d", i))
			if err := os.Mkdir(sub, 0o700); err != nil {
				t.Fatal(err)
			}
			p := filepath.Join(sub, "shared.bin")
			if i == 0 {
				if err := os.WriteFile(p, []byte("many-links"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(p, 0o600); err != nil {
					t.Fatal(err)
				}
				firstLink = p
			} else {
				if err := os.Link(firstLink, p); err != nil {
					t.Fatal(err)
				}
			}
			linkPaths = append(linkPaths, p)
		}

		// Lower RLIMIT_NOFILE soft limit well below numSubdirs (and far below 2*numSubdirs)
		// so holding simultaneous open parent handles across all subdirs would hit EMFILE.
		var origLim syscall.Rlimit
		if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &origLim); err != nil {
			t.Skipf("Getrlimit(RLIMIT_NOFILE) unavailable: %v", err)
		}
		tightCur := uint64(maxOpenFileDescriptor() + 48)
		if tightCur >= uint64(numSubdirs) {
			t.Skipf("process already holds too many open FDs (tightCur=%d >= numSubdirs=%d)", tightCur, numSubdirs)
		}
		if tightCur < origLim.Cur {
			tightLim := syscall.Rlimit{Cur: tightCur, Max: origLim.Max}
			if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &tightLim); err != nil {
				t.Skipf("Setrlimit(RLIMIT_NOFILE, %d) refused by OS: %v", tightCur, err)
			}
			defer func() {
				_ = syscall.Setrlimit(syscall.RLIMIT_NOFILE, &origLim)
			}()
		}
		var effectiveLim syscall.Rlimit
		if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &effectiveLim); err != nil || effectiveLim.Cur >= uint64(numSubdirs) {
			t.Skipf("effective RLIMIT_NOFILE Cur=%d not strictly below numSubdirs=%d (err=%v)", effectiveLim.Cur, numSubdirs, err)
		}

		if err := MigrateScratchDir(dir, uid, gid, 0o770); err != nil {
			t.Fatalf("MigrateScratchDir across %d hard-linked subdirs under tight FD limit failed: %v", numSubdirs, err)
		}
		for _, p := range linkPaths {
			info, err := os.Lstat(p)
			if err != nil {
				t.Fatalf("lstat %s: %v", p, err)
			}
			if info.Mode().Perm() != 0o660 {
				t.Fatalf("%s perm = %04o, want 0660", p, info.Mode().Perm())
			}
		}
	})

	if os.Geteuid() != 0 {
		t.Run("propagates parent open resource/permission errors instead of misreporting external hard link", func(t *testing.T) {
			dir := t.TempDir()
			sub1 := filepath.Join(dir, "sub1")
			sub2 := filepath.Join(dir, "sub2")
			if err := os.Mkdir(sub1, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(sub2, 0o700); err != nil {
				t.Fatal(err)
			}
			link1 := filepath.Join(sub1, "f.txt")
			link2 := filepath.Join(sub2, "f.txt")
			if err := os.WriteFile(link1, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(link1, link2); err != nil {
				t.Fatal(err)
			}

			root, err := os.OpenRoot(dir)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			f, err := os.OpenFile(link1, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			var st syscall.Stat_t
			if err := syscall.Fstat(int(f.Fd()), &st); err != nil {
				t.Fatal(err)
			}
			links, err := countScratchTreeLinks(root, uint64(st.Dev))
			if err != nil {
				t.Fatal(err)
			}

			// Make sub2 unreadable before verifyInTreeHardLinks so opening sub2 fails with EACCES.
			if err := os.Chmod(sub2, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(sub2, 0o700) })

			err = verifyInTreeHardLinks(root, int(f.Fd()), "sub1/f.txt", &st, links)
			if err == nil {
				t.Fatal("expected verifyInTreeHardLinks to fail when sibling parent directory returns EACCES")
			}
			if !errors.Is(err, syscall.EACCES) {
				t.Fatalf("expected EACCES to be propagated, got %v", err)
			}
			if strings.Contains(err.Error(), "links outside scratch root") {
				t.Fatalf("unexpected misleading external hard-link error on EACCES: %v", err)
			}
		})
	}
}

func TestMigrateScratchDirRollbackRestoresOwnerBeforeMode(t *testing.T) {
	for _, initialMode := range []os.FileMode{0o755, 0o700} {
		for _, failOwnerRestore := range []bool{false, true} {
			t.Run(fmt.Sprintf("initial=%04o/failOwnerRestore=%v", initialMode, failOwnerRestore), func(t *testing.T) {
				dir := t.TempDir()
				if err := os.Chmod(dir, initialMode); err != nil {
					t.Fatal(err)
				}
				curUID, curGID := 1000, 1000
				var chownSeq [][2]int
				err := migrateScratchDirWithHooks(dir, 999, 998, 0o770, scratchMigrateHooks{
					ownerOf: func(*syscall.Stat_t) (int, int) { return curUID, curGID },
					fchown: func(_ int, uid, gid int) error {
						chownSeq = append(chownSeq, [2]int{uid, gid})
						if uid == 1000 && gid == 1000 && failOwnerRestore {
							return syscall.EPERM
						}
						curUID, curGID = uid, gid
						return nil
					},
					fchmod: func(int, uint32) error { return syscall.EIO },
				})
				if !errors.Is(err, syscall.EIO) {
					t.Fatalf("expected EIO, got %v", err)
				}
				if !reflect.DeepEqual(chownSeq, [][2]int{{999, 998}, {1000, 1000}}) {
					t.Fatalf("chown sequence = %v, want [[999 998] [1000 1000]]", chownSeq)
				}
				info, err := os.Lstat(dir)
				if err != nil {
					t.Fatalf("lstat dir: %v", err)
				}
				wantPerm := initialMode
				if failOwnerRestore {
					wantPerm = 0o700
				} else if curUID != 1000 || curGID != 1000 {
					t.Fatalf("owner = %d:%d, want restored 1000:1000", curUID, curGID)
				}
				if info.Mode().Perm() != wantPerm {
					t.Fatalf("dir perm = %04o, want %04o", info.Mode().Perm(), wantPerm)
				}
			})
		}
	}
}
