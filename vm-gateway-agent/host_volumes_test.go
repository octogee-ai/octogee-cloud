package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

type statFileInfo struct {
	fs.FileInfo
	st *syscall.Stat_t
}

func (s statFileInfo) Sys() any { return s.st }

// A directory is walked only when nothing vouches for it: no cached result, or a
// root that is no longer the one that was cached. Services stop only when
// something in it has to change.
func TestEnsureHostDirStopsServicesOnlyForARealChange(t *testing.T) {
	type entry struct {
		uid, gid uint32
		mode     uint32
	}
	for _, target := range []struct {
		mode             os.FileMode
		gid              int
		root, dir, file  uint32
		badChild, badDir []entry
	}{
		{mode: 0o700, gid: DesktopGID, root: 0o700, dir: 0o700, file: 0o600,
			badChild: []entry{{999, DesktopGID, 0o600}, {DesktopUID, 999, 0o600}},
			badDir:   []entry{{999, DesktopGID, 0o700}, {DesktopUID, 999, 0o700}, {DesktopUID, DesktopGID, 0o755}}},
		{mode: 0o770, gid: sharedGID, root: 0o2770, dir: 0o2770, file: 0o660,
			badChild: []entry{{DesktopUID, DesktopGID, 0o660}, {DesktopUID, sharedGID, 0o600}, {DesktopUID, sharedGID, 0o664}},
			badDir:   []entry{{999, sharedGID, 0o2770}, {DesktopUID, DesktopGID, 0o2770}, {DesktopUID, sharedGID, 0o770}}},
	} {
		good := entry{DesktopUID, uint32(target.gid), target.file}
		goodRoot := entry{DesktopUID, uint32(target.gid), target.root}
		for _, warm := range []bool{false, true} {
			for _, newInode := range []bool{false, true} {
				for _, root := range append([]entry{goodRoot}, target.badDir...) {
					for _, child := range append([]entry{good}, target.badChild...) {
						name := fmt.Sprintf("%04o warm=%v new=%v root=%d:%d:%04o child=%d:%d:%04o", target.mode, warm, newInode, root.uid, root.gid, root.mode, child.uid, child.gid, child.mode)
						t.Run(name, func(t *testing.T) {
							h := newAgentHarness(nil, nil, nil, nil, nil, "")
							dir := h.d.StateRoot + "/volumes/data"
							sub, file, link := dir+"/sub", dir+"/sub/file", dir+"/link"
							h.afs.dirs[dir], h.afs.dirs[sub] = true, true
							h.afs.files[file] = fakeAgentFile{content: "x", mode: 0o600}
							h.afs.files[link] = fakeAgentFile{mode: os.ModeSymlink | 0o777}
							entries := map[string]entry{dir: goodRoot, sub: {DesktopUID, uint32(target.gid), target.dir}, file: good, link: {0, 0, 0o777}}
							inode, walks := uint64(1), 0
							var steps []string
							afs := &hookedAgentFs{
								AgentFs: h.afs,
								readDirFn: func(p string) ([]string, error) {
									walks++
									return h.afs.ReadDir(p)
								},
								lstatFn: func(p string) (fs.FileInfo, error) {
									info, err := h.afs.Lstat(p)
									if e, ok := entries[p]; ok && err == nil {
										st := &syscall.Stat_t{Uid: e.uid, Gid: e.gid, Ino: inode}
										setStatMode(&st.Mode, e.mode)
										return statFileInfo{FileInfo: info, st: st}, nil
									}
									return info, err
								},
								chownFn: func(p string, uid, gid int) error {
									steps = append(steps, "chown "+p)
									return h.afs.Chown(p, uid, gid)
								},
							}
							var cache hostDirPermissionCache
							stop := func() error {
								steps = append(steps, "stop")
								return nil
							}
							ensure := func() error {
								return ensureHostDirWithCache(afs, &cache, h.d.StateRoot, dir, DesktopUID, target.gid, target.mode, false, stop)
							}
							if warm {
								if err := ensure(); err != nil || len(steps) != 0 || walks == 0 {
									t.Fatalf("a compliant new directory: %v, steps %v, %d walks", err, steps, walks)
								}
							}
							entries[dir], entries[file], walks = root, child, 0
							if newInode {
								inode = 2
							}
							if err := ensure(); err != nil {
								t.Fatal(err)
							}
							vouched := warm && !newInode && root == goodRoot
							if walked := walks > 0; walked == vouched {
								t.Errorf("walked = %v, want %v", walked, !vouched)
							}
							if !vouched && (root != goodRoot || child != good) {
								if len(steps) < 2 || steps[0] != "stop" || slices.Contains(steps[1:], "stop") {
									t.Errorf("steps = %v, want one stop before the first change", steps)
								}
								wantOwner(t, h.afs, fmt.Sprintf("%d:%d", DesktopUID, target.gid), dir, sub, file)
							} else if len(steps) != 0 {
								t.Errorf("steps = %v, want none", steps)
							}
							if slices.Contains(steps, "chown "+link) {
								t.Error("changed the owner of a link")
							}
							entries[dir], entries[file], walks, steps = goodRoot, good, 0, nil
							if err := ensure(); err != nil || walks != 0 || len(steps) != 0 {
								t.Errorf("next time: %v, %d walks, steps %v, want the cached result", err, walks, steps)
							}
						})
					}
				}
			}
		}
	}
}

func TestEnsureHostDirDoesNotCacheAnUnfinishedChange(t *testing.T) {
	h := newAgentHarness(nil, nil, nil, nil, nil, "")
	dir := h.d.StateRoot + "/volumes/data"
	h.afs.dirs[dir], h.afs.dirs[dir+"/sub"] = true, true
	h.afs.files[dir+"/sub/file"] = fakeAgentFile{content: "x", mode: 0o600}
	owner, fail := uint32(999), true
	afs := &hookedAgentFs{
		AgentFs: h.afs,
		lstatFn: func(p string) (fs.FileInfo, error) {
			info, err := h.afs.Lstat(p)
			if err != nil {
				return nil, err
			}
			st := &syscall.Stat_t{Uid: DesktopUID, Gid: DesktopGID}
			setStatMode(&st.Mode, 0o700)
			if p == dir+"/sub/file" {
				st.Uid = owner
			}
			return statFileInfo{FileInfo: info, st: st}, nil
		},
		chownFn: func(p string, uid, gid int) error {
			if p != dir+"/sub/file" {
				return h.afs.Chown(p, uid, gid)
			}
			if fail {
				return errors.New("interrupted")
			}
			owner = uint32(uid)
			return nil
		},
	}
	var cache hostDirPermissionCache
	stops := 0
	ensure := func() error {
		return ensureHostDirWithCache(afs, &cache, h.d.StateRoot, dir, DesktopUID, DesktopGID, 0o700, false, func() error { stops++; return nil })
	}
	if err := ensure(); err == nil || !strings.Contains(err.Error(), "interrupted") {
		t.Fatalf("err = %v", err)
	}
	fail = false
	for range 2 {
		if err := ensure(); err != nil || owner != DesktopUID || stops != 2 {
			t.Fatalf("after the interruption: %v, owner %d, %d stops, want the change finished by the second", err, owner, stops)
		}
	}
}

// setStatMode works for both widths that Stat_t.Mode has.
func setStatMode[M uint16 | uint32](mode *M, value uint32) { *mode = M(value) }

func TestEnsureHostDirOnDisk(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()
	parent := t.TempDir()
	dir := filepath.Join(parent, "volumes", "data")
	private := map[string]os.FileMode{"": 0o700, "sub/": 0o700, "sub/file": 0o600}
	plant := func(at string) {
		plantTree(t, at, private)
		if err := errors.Join(os.Symlink("sub/file", filepath.Join(at, "current")), os.Symlink("missing", filepath.Join(at, "dangling"))); err != nil {
			t.Fatal(err)
		}
	}
	plant(dir)
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "sub"), 0o700) })
	var cache hostDirPermissionCache
	stops := 0
	ensure := func(mode os.FileMode) error {
		return ensureHostDirWithCache(osAgentFs{}, &cache, parent, dir, uid, gid, mode, false, func() error { stops++; return nil })
	}
	want := func(what string, mode os.FileMode, wantStops int) {
		t.Helper()
		if err := ensure(mode); err != nil || stops != wantStops {
			t.Fatalf("%s: %v, %d stops, want %d", what, err, stops, wantStops)
		}
	}
	want("compliant", 0o700, 0)
	plantTree(t, dir, map[string]os.FileMode{"sub/": 0})
	want("cached, without reading it", 0o700, 0)
	if os.Geteuid() != 0 {
		cache = hostDirPermissionCache{}
		if err := ensure(0o700); err == nil {
			t.Fatal("an unreadable directory passed")
		}
		if err := ensure(0o700); err == nil {
			t.Fatal("the failure was cached")
		}
		if stops != 2 {
			t.Fatalf("%d stops before two failed attempts, want one each", stops)
		}
		stops = 0
	}
	plantTree(t, dir, map[string]os.FileMode{"sub/": 0o700})
	want("readable again", 0o700, 0)
	shared := map[string]os.FileMode{"": os.ModeSetgid | 0o770, "sub/": os.ModeSetgid | 0o770, "sub/file": 0o660}
	want("shared", 0o770, 1)
	wantTree(t, dir, shared)
	if fsSupportsSetgid(t) {
		want("shared, cached", 0o770, 1)
		cache = hostDirPermissionCache{}
		want("shared, after a restart", 0o770, 1)
		for _, mode := range []os.FileMode{0o664, 0o600} {
			plantTree(t, dir, map[string]os.FileMode{"sub/file": mode})
			cache, stops = hostDirPermissionCache{}, 0
			want(fmt.Sprintf("one file is %04o", mode), 0o770, 1)
		}
		wantTree(t, dir, shared)
	}

	// Another directory in its place must not pass for the cached one.
	cache = hostDirPermissionCache{}
	if err := ensure(0o700); err != nil {
		t.Fatal(err)
	}
	restored := filepath.Join(parent, "restored")
	plant(restored)
	if err := errors.Join(os.Rename(dir, filepath.Join(parent, "old")), os.Rename(restored, dir)); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(dir); err != nil || cache.Has(dir, hostDirCacheShape(uid, gid, 0o700, info)) {
		t.Fatalf("the cache vouches for a directory it never saw (%v)", err)
	}
	stops = 0
	want("replaced by a compliant directory", 0o700, 0)
	if info, err := os.Lstat(dir); err != nil || !cache.Has(dir, hostDirCacheShape(uid, gid, 0o700, info)) {
		t.Fatalf("the new directory is not cached (%v)", err)
	}
}

// volumeFailureFs fails to hand over one volume and records when.
func volumeFailureFs(h *agentTestHarness, volume string, steps *[]string) *hookedAgentFs {
	dir := h.d.StateRoot + "/volumes/" + volume
	tokens := h.d.StateRoot + "/tokens/gateway-broker-sa-token"
	return &hookedAgentFs{
		AgentFs: h.afs,
		chownFn: func(p string, uid, gid int) error {
			if volume != "" && p == dir {
				*steps = append(*steps, "fail "+volume)
				return errors.New("cannot hand over " + volume)
			}
			if strings.HasPrefix(p, tokens) && uid == DesktopUID && gid == DesktopGID {
				*steps = append(*steps, "token "+strings.TrimPrefix(p, tokens))
			}
			return h.afs.Chown(p, uid, gid)
		},
		writeFileFn: func(p, content string, mode os.FileMode) error {
			if volume != "" && strings.HasPrefix(p, dir+"/") {
				*steps = append(*steps, "write into "+volume)
			}
			return h.afs.WriteFile(p, content, mode)
		},
	}
}

// runServices starts every service of the plan as an earlier version left it.
func runServices(h *agentTestHarness, plan BundlePlan, current bool, user string) {
	for _, svc := range plan.Services {
		labels, image := svc.Config.Labels, svc.Config.Image
		if !current {
			labels, image = map[string]string{BundleVersionLabel: "v0", ContainerSpecLabel: "stale-" + svc.Name, InitSpecLabel: PlanInitSpec(plan)}, "old:v0"
		}
		as := svc.Config.User
		if svc.Name == "octogee-gateway" {
			as = user
		}
		h.docker.containers[svc.Name] = &fakeContainerEntry{Running: true, Config: map[string]any{"Image": image, "User": as, "Labels": labels, "HostConfig": map[string]any{}}}
	}
}

// A volume that cannot be prepared keeps down only the services that mount it.
func TestAFailedVolumeKeepsDownOnlyItsOwnServices(t *testing.T) {
	const gateway, edge = "octogee-gateway", "octogee-gateway-edge"
	for _, path := range []string{"new computer", "new version", "running"} {
		for _, volume := range []string{"data", "edge-broken"} {
			for _, tc := range []struct{ edgeMountsData, startFails bool }{{}, {startFails: true}, {edgeMountsData: true}, {edgeMountsData: true, startFails: true}} {
				if tc.startFails && (path != "running" || volume != "edge-broken") {
					continue
				}
				t.Run(fmt.Sprintf("%s/%s/edgeMountsData=%v/startFails=%v", path, volume, tc.edgeMountsData, tc.startFails), func(t *testing.T) {
					b := homeBundleFixture()
					if volume == "data" {
						b.Init = nil // it mounts the volume too, and then nothing may start
					}
					b.Volumes = append(b.Volumes, GatewayVmRuntimeVolume{Name: "builder-cache", Kind: "ephemeral"}, GatewayVmRuntimeVolume{Name: "edge-broken", Kind: "emptyDir"})
					b.Containers[0].Mounts = append(b.Containers[0].Mounts, GatewayVmRuntimeMount{Volume: "builder-cache", MountPath: "/work/cache"})
					b.Containers[1].Mounts = append(slices.DeleteFunc(b.Containers[1].Mounts, func(m GatewayVmRuntimeMount) bool { return m.Volume == "data" && !tc.edgeMountsData }),
						GatewayVmRuntimeMount{Volume: "edge-broken", MountPath: "/edge-cache"})
					h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
					plan, err := PlanBundle(b, PlanContext{StateRoot: h.d.StateRoot, InstanceID: "4242", DesktopAuth: true, EdgeUser: true})
					if err != nil {
						t.Fatal(err)
					}
					state := InitialAgentState()
					switch path {
					case "new version":
						runServices(h, plan, false, "999:999")
					case "running":
						if state, err = ConvergeOnce(t.Context(), h.d, state, nil, nil); err != nil {
							t.Fatal(err)
						}
						h.d.scratchCache, h.d.hostDirCache = ScratchPermissionCache{}, hostDirPermissionCache{}
					}
					var steps []string
					h.d.Fs = volumeFailureFs(h, volume, &steps)
					h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
						if method == http.MethodDelete && strings.HasPrefix(reqPath, "/containers/"+gateway+"?") {
							steps = append(steps, "stop")
						}
						if method == http.MethodPost && reqPath == "/containers/"+gateway+"/start" {
							steps = append(steps, "start")
							if tc.startFails {
								return nil, true, errors.New("cannot start")
							}
						}
						return nil, false, nil
					}
					_, err = ConvergeOnce(t.Context(), h.d, state, nil, nil)
					if err == nil || !strings.Contains(err.Error(), "cannot hand over "+volume) || strings.Contains(err.Error(), "cannot start") != tc.startFails {
						t.Fatalf("err = %v", err)
					}
					up := map[string]bool{gateway: volume != "data" && !tc.startFails, edge: volume == "data" && !tc.edgeMountsData}
					for i, name := range []string{gateway, edge} {
						c := h.docker.containers[name]
						if running := c != nil && c.Running; running != up[name] {
							t.Errorf("%s running = %v, want %v", name, running, up[name])
						} else if running {
							labels := fmt.Sprint(c.Config["Labels"])
							if spec := SpecVersion(plan.Services[i]); !strings.Contains(labels, spec) {
								t.Errorf("%s runs %s, want spec %s", name, labels, spec)
							}
						}
					}
					if slices.Contains(steps, "write into "+volume) {
						t.Errorf("wrote into the failed volume: %v", steps)
					}
					failed, started := slices.Index(steps, "fail "+volume), slices.Index(steps, "start")
					if (started >= 0) != (volume != "data") || started >= 0 && started < failed {
						t.Errorf("steps = %v, want the gateway started only after another service's volume failed", steps)
					}
					if stopped := slices.Index(steps, "stop"); path == "running" && (stopped < 0 || stopped > failed) {
						t.Errorf("steps = %v, want the gateway stopped first", steps)
					}
					if path == "new version" && volume != "data" {
						wantTokensBeforeStart(t, steps)
					}
				})
			}
		}
	}
}

func wantTokensBeforeStart(t *testing.T, steps []string) {
	t.Helper()
	started := slices.Index(steps, "start")
	for _, token := range []string{"token ", "token /token"} {
		if i := slices.Index(steps, token); i < 0 || started < 0 || i > started {
			t.Errorf("steps = %q, want the gateway's tokens handed over before it starts", steps)
		}
	}
}

func TestARestartedGatewayGetsItsTokensFirst(t *testing.T) {
	b := bundleFixture()
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	plan, err := PlanBundle(b, PlanContext{StateRoot: h.d.StateRoot, InstanceID: "4242", DesktopAuth: true})
	if err != nil {
		t.Fatal(err)
	}
	runServices(h, plan, true, "999:999")
	var steps []string
	h.d.Fs = volumeFailureFs(h, "", &steps)
	h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodPost && reqPath == "/containers/octogee-gateway/start" {
			steps = append(steps, "start")
		}
		return nil, false, nil
	}
	if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err != nil {
		t.Fatal(err)
	}
	wantTokensBeforeStart(t, steps)
}

func TestAServiceComesBackWhenTheNextOneCannotBeRemoved(t *testing.T) {
	b := bundleFixture()
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	plan, err := PlanBundle(b, PlanContext{StateRoot: h.d.StateRoot, InstanceID: "4242", DesktopAuth: true})
	if err != nil {
		t.Fatal(err)
	}
	runServices(h, plan, false, "1000:1000")
	// The volume both mount is ready, so only the new version removes them.
	h.d.hostDirCache.Record(h.d.StateRoot+"/volumes/data", fmt.Sprintf("%d:%d:%04o", DesktopUID, DesktopGID, 0o700))
	h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodDelete && strings.HasPrefix(reqPath, "/containers/octogee-gateway-edge?") {
			return &DockerResponse{Status: 500, Body: map[string]any{"message": "busy"}}, true, nil
		}
		return nil, false, nil
	}
	if _, err = ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err == nil || !strings.Contains(err.Error(), "HTTP 500") {
		t.Fatalf("err = %v", err)
	}
	gw := h.docker.containers["octogee-gateway"]
	if gw == nil || !gw.Running || !strings.Contains(fmt.Sprint(gw.Config["Labels"]), SpecVersion(plan.Services[0])) {
		t.Fatalf("the gateway = %+v, want it running the new version", gw)
	}
}

// Files that the desktop user made, and links, are no reason to stop anything.
func TestARestartedAgentLeavesReadyVolumesAlone(t *testing.T) {
	b := bundleFixture()
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	state, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	data, documents := h.d.StateRoot+"/volumes/data", h.d.StateRoot+"/desktop-home/Documents"
	maps.Copy(h.afs.dirs, map[string]bool{data: true, documents: true, documents + "/from-desktop": true})
	maps.Copy(h.afs.files, map[string]fakeAgentFile{
		data + "/state.json":                 {content: "{}", mode: 0o600},
		data + "/latest.json":                {mode: os.ModeSymlink | 0o777},
		documents + "/link.md":               {mode: os.ModeSymlink | 0o777},
		documents + "/from-desktop/note.txt": {content: "note", mode: 0o660},
	})
	ready := &hookedAgentFs{AgentFs: h.afs, lstatFn: func(p string) (fs.FileInfo, error) {
		info, err := h.afs.Lstat(p)
		if err != nil || !(strings.HasPrefix(p, h.d.StateRoot+"/volumes/") || strings.HasPrefix(p, documents)) {
			return info, err
		}
		st := &syscall.Stat_t{Uid: DesktopUID, Gid: DesktopGID}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			st.Uid, st.Gid = 0, 0
		case info.IsDir():
			setStatMode(&st.Mode, 0o700)
		default:
			setStatMode(&st.Mode, uint32(info.Mode().Perm()))
		}
		return statFileInfo{FileInfo: info, st: st}, nil
	}}
	h.d.Fs = ready
	h.d.hostDirCache = hostDirPermissionCache{}
	var removed []string
	h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodDelete && strings.HasPrefix(reqPath, "/containers/") {
			removed = append(removed, reqPath)
		}
		return nil, false, nil
	}
	if _, err := ConvergeOnce(t.Context(), h.d, state, nil, nil); err != nil || len(removed) != 0 {
		t.Fatalf("after a restart: %v, removed %v", err, removed)
	}
	h.d.Fs = &hookedAgentFs{AgentFs: ready, lstatFn: func(p string) (fs.FileInfo, error) {
		if p == data {
			return fakeFileInfo{name: "data", mode: os.ModeSymlink | 0o777}, nil
		}
		return ready.Lstat(p)
	}}
	if ok, err := hostDirTreeCompliantAgentFs(h.d.Fs, data, DesktopUID, DesktopGID, 0o700); err != nil || ok {
		t.Fatalf("a link in place of the volume = %v, %v", ok, err)
	}
}

// Only a volume that the agent made for this computer may be handed to its services.
func TestAnExistingScratchVolumeHasToBeThisComputers(t *testing.T) {
	b := bundleFixture()
	b.Volumes = append(b.Volumes, GatewayVmRuntimeVolume{Name: "builder-cache", Kind: "ephemeral"})
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := preflightVolumes(t.Context(), h.d, b, "4242"); err != nil {
		t.Fatalf("its own volume: %v", err)
	}
	full, err := ScratchVolumeName("4242", "builder-cache")
	if err != nil {
		t.Fatal(err)
	}
	own := h.docker.volumes[full]
	for name, change := range map[string]map[string]any{
		"driver":           {"Driver": "nfs"},
		"place":            {"Mountpoint": "/elsewhere/_data"},
		"mount options":    {"Options": map[string]string{"device": "/dev/sdb"}},
		"other computer":   {"Labels": map[string]string{"ai.octogee.computer-id": "4243", "ai.octogee.storage": "ephemeral"}},
		"other storage":    {"Labels": map[string]string{"ai.octogee.computer-id": "4242", "ai.octogee.storage": "durable"}},
		"nobody's storage": {"Labels": map[string]string{}},
	} {
		volume := maps.Clone(own)
		maps.Copy(volume, change)
		h.docker.volumes[full] = volume
		if err := preflightVolumes(t.Context(), h.d, b, "4242"); err == nil || !strings.Contains(err.Error(), "unverified owner") {
			t.Errorf("%s: %v, want a refusal", name, err)
		}
	}
}
