package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"slices"
	"strings"
	"syscall"
	"testing"
)

const sharedGID = 1999

func builderWithDesktop(desktop string) *GatewayVmRuntimeBundle {
	b := homeBundleFixture()
	b.Desktop = strPtr(desktop)
	b.Containers = append(b.Containers, GatewayVmRuntimeContainer{
		Name: GatewayDesktopNodeContainer, Image: b.Containers[0].Image, Env: map[string]string{},
	})
	return b
}

func lastOwner(afs *fakeAgentFs, path string) string {
	afs.mu.Lock()
	defer afs.mu.Unlock()
	owner := ""
	for _, call := range afs.chownCalls {
		if call.path == path {
			owner = fmt.Sprintf("%d:%d", call.uid, call.gid)
		}
	}
	return owner
}

func wantOwner(t *testing.T, afs *fakeAgentFs, want string, paths ...string) {
	t.Helper()
	for _, path := range paths {
		if owner := lastOwner(afs, path); owner != want {
			t.Fatalf("%s belongs to %q, want %q", path, owner, want)
		}
	}
}

func TestOnlyTheEdgeHasItsOwnUserOnABuilder(t *testing.T) {
	for _, desktop := range []string{"omarchy", "x11"} {
		t.Run(desktop, func(t *testing.T) {
			b := builderWithDesktop(desktop)
			h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
			if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err != nil {
				t.Fatal(err)
			}
			plan, err := PlanBundle(b, PlanContext{StateRoot: h.d.StateRoot, InstanceID: "4242", DesktopAuth: true, EdgeUser: true})
			if err != nil {
				t.Fatal(err)
			}
			if edge := h.started(t, EdgeContainer); edge.user != EdgeRuntimeUID || edge.spec != SpecVersion(plan.Services[1]) {
				t.Errorf("the edge started as %+v; code that the model drives runs as 1000 and must not read its credentials", edge)
			}
			for _, spec := range append(plan.Services, *plan.Init) {
				want := "1000:1000"
				if spec.Name == ContainerName(EdgeContainer) {
					want = EdgeRuntimeUID
				}
				if spec.Config.User != want {
					t.Errorf("%s runs as %s, want %s; an older VM image blocks the metadata server only for 1000, where the model's code runs", spec.Name, spec.Config.User, want)
				}
				wantPid := ""
				if spec.Name == ContainerName(GatewayDesktopNodeContainer) {
					wantPid = "host"
				}
				if spec.Config.HostConfig.PidMode != wantPid {
					t.Errorf("%s has pid mode %q, want %q: only the computer tool sees the desktop's processes", spec.Name, spec.Config.HostConfig.PidMode, wantPid)
				}
				sources := slices.Clone(*spec.Config.HostConfig.Binds)
				for _, mount := range spec.Config.HostConfig.Mounts {
					sources = append(sources, mount.Source)
				}
				for _, source := range sources {
					if strings.HasPrefix(source, "/run/octogee/") {
						t.Errorf("%s mounts %s, which an older VM image does not have", spec.Name, source)
					}
				}
			}
			if mode := h.afs.chmods[h.d.StateRoot+"/tokens"]; mode != 0o700 {
				t.Errorf("the tokens folder has mode %v; the desktop's user could read the computer's cloud token", mode)
			}
			home := h.d.StateRoot + "/volumes/data/.openclaw"
			for _, path := range []string{h.d.StateRoot + "/desktop-home/Documents", home, home + "/" + UserClaimFile} {
				if owner := lastOwner(h.afs, path); owner != "1000:1000" {
					t.Errorf("%s belongs to %q, want the person's user", path, owner)
				}
			}
		})
	}
}

func TestTheGatewayReadsTheDesktopsOwnPasswordFolder(t *testing.T) {
	for _, edgeUser := range []bool{false, true} {
		plan, err := PlanBundle(builderWithDesktop("omarchy"), PlanContext{StateRoot: "/srv/octogee", InstanceID: "4242", DesktopAuth: true, EdgeUser: edgeUser})
		if err != nil {
			t.Fatal(err)
		}
		want := DockerMount{Type: "bind", Source: "/run/user/1000/octogee-openclaw-vnc", Target: GatewayHostDesktopAuthDir, ReadOnly: true}
		if mounts := plan.Services[0].Config.HostConfig.Mounts; !slices.ContainsFunc(mounts, func(m DockerMount) bool { return m == want }) {
			t.Fatalf("gateway mounts = %+v, want %+v", mounts, want)
		}
		edge := slices.Clone(*plan.Services[1].Config.HostConfig.Binds)
		secret := "/run/octogee-desktop-control:/var/run/secrets/octogee-desktop-control:ro"
		if edgeUser {
			secret = EdgeViewRoot + "/desktop-control:/var/run/secrets/octogee-desktop-control:ro"
			for _, mount := range plan.Services[1].Config.HostConfig.Mounts {
				if mount.ReadOnly {
					edge = append(edge, mount.Source+":"+mount.Target+":ro")
				} else {
					edge = append(edge, mount.Source+":"+mount.Target)
				}
			}
			if !slices.Contains(plan.Services[1].Views, EdgeView{Name: "desktop-control", Source: "/run/octogee-desktop-control"}) {
				t.Fatalf("no view of the desktop's control secret: %+v", plan.Services[1].Views)
			}
		}
		if !slices.Contains(edge, secret) {
			t.Fatalf("the edge does not get the desktop's control secret: %v", edge)
		}
		for _, documents := range []string{"/srv/octogee/desktop-home/Documents", "/home/octo/Documents"} {
			if bindsReach(edge, documents) || slices.ContainsFunc(plan.Services[1].Views, func(v EdgeView) bool { return bindsReach([]string{v.Source}, documents) }) {
				t.Fatalf("the edge reaches the person's Documents: %v", edge)
			}
		}
	}
}

// Builders that ran the version with separate users have files that belong to 999.
func TestABuilderReturnsFromSeparateUsers(t *testing.T) {
	b := builderWithDesktop("omarchy")
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	documents, data := h.d.StateRoot+"/desktop-home/Documents", h.d.StateRoot+"/volumes/data"
	old := []string{documents, documents + "/notes", documents + "/notes/draft.md", data, data + "/.openclaw", data + "/.openclaw/openclaw.json"}
	for _, path := range old {
		if strings.HasSuffix(path, ".md") || strings.HasSuffix(path, ".json") {
			h.afs.files[path] = fakeAgentFile{content: "kept", mode: 0o600}
		} else {
			h.afs.dirs[path] = true
		}
	}
	copies := []string{
		h.d.StateRoot + "/tokens/desktop-control-edge/secret",
		h.d.StateRoot + "/edge-desktop-control/secret",
		"/run/octogee/gateway-openclaw-vnc/password",
	}
	for _, path := range copies {
		h.afs.files[path] = fakeAgentFile{content: "secret", mode: 0o400}
	}
	for name, user := range map[string]string{"octogee-gateway": "999:999", "octogee-gateway-edge": "999:998"} {
		h.docker.containers[name] = &fakeContainerEntry{Running: true, Config: map[string]any{"Image": "separate-users", "User": user, "HostConfig": map[string]any{}}}
	}
	var order []string
	pullFails := true
	h.docker.override = func(_ context.Context, method, reqPath string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
		if pullFails && method == http.MethodPost && strings.HasPrefix(reqPath, "/images/create") {
			return nil, true, errors.New("pull failed")
		}
		if method == http.MethodDelete && strings.HasPrefix(reqPath, "/containers/octogee-gateway?") {
			order = append(order, "stop")
		}
		if method == http.MethodPost && reqPath == "/containers/octogee-gateway/start" {
			order = append(order, "start")
		}
		return nil, false, nil
	}
	h.d.Fs = &hookedAgentFs{
		AgentFs: h.afs,
		lstatFn: func(path string) (fs.FileInfo, error) {
			info, err := h.afs.Lstat(path)
			if err != nil || !slices.Contains(old, path) || lastOwner(h.afs, path) != "" {
				return info, err
			}
			st := &syscall.Stat_t{Uid: 999, Gid: sharedGID, Mode: 0o660}
			if info.IsDir() {
				st.Mode = 0o2770
			}
			return statFileInfo{FileInfo: info, st: st}, nil
		},
		chownFn: func(path string, uid, gid int) error {
			if slices.Contains(old, path) {
				order = append(order, "chown")
			}
			return h.afs.Chown(path, uid, gid)
		},
	}
	if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err == nil {
		t.Fatal("the update went through without its image")
	}
	for _, path := range copies {
		if _, kept := h.afs.files[path]; !kept {
			t.Errorf("the running containers lost %s", path)
		}
	}
	pullFails = false
	if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, path := range old {
		if owner := lastOwner(h.afs, path); owner != "1000:1000" {
			t.Errorf("%s belongs to %q", path, owner)
		}
	}
	if got := h.afs.files[documents+"/notes/draft.md"].content; got != "kept" {
		t.Errorf("draft = %q", got)
	}
	for _, path := range []string{documents, data} {
		if got := h.afs.chmods[path]; got != 0o700 {
			t.Errorf("%s has mode %v, want 0700", path, got)
		}
	}
	for _, path := range copies {
		if _, left := h.afs.files[path]; left {
			t.Errorf("secret copy %s was left behind", path)
		}
	}
	if len(order) < 3 || order[0] != "stop" || order[len(order)-1] != "start" {
		t.Errorf("order = %v, want the old gateway stopped before any owner changes", order)
	}
}

func TestTokensStayReadableWhileUsersChange(t *testing.T) {
	type user struct{ uid, gid int }
	users := []*user{nil, {999, 999}, {999, 998}, {EdgeUID, EdgeGID}, {1000, 1000}, {1000, 998}}
	// An edge with its own user reads through its view, as the person's user.
	// An edge of an earlier version ran as the same user and read directly.
	throughView := &user{EdgeUID, EdgeGID}
	for _, gateway := range users {
		for _, edge := range append(slices.Clone(users), throughView) {
			for _, starting := range []bool{false, true} {
				b := homeBundleFixture()
				b.Volumes = append(b.Volumes, GatewayVmRuntimeVolume{Name: "both", Kind: "identityToken"})
				h := newAgentHarness(nil, nil, nil, nil, nil, "")
				readers, pending := []user{}, map[string]bool{}
				for i, running := range []*user{gateway, edge} {
					b.Containers[i].Mounts = append(b.Containers[i].Mounts, GatewayVmRuntimeMount{Volume: "both", MountPath: "/both"})
					name := ContainerName(b.Containers[i].Name)
					if running == throughView {
						readers = append(readers, user{1000, 1000})
						h.docker.containers[name] = &fakeContainerEntry{Running: true, Config: map[string]any{"User": EdgeRuntimeUID, "HostConfig": map[string]any{
							"Mounts": []any{map[string]any{"Type": "bind", "Source": EdgeViewRoot + "/both", "Target": "/both"}},
						}}}
					} else if running != nil {
						readers = append(readers, *running)
						h.docker.containers[name] = &fakeContainerEntry{Running: true, Config: map[string]any{"User": fmt.Sprintf("%d:%d", running.uid, running.gid)}}
					} else if starting {
						pending[name] = true
						readers = append(readers, user{1000, 1000})
					}
				}
				uid, gid, dirMode, fileMode, err := tokenVolumeOwnerIDsWithPending(t.Context(), h.d, b, "both", pending)
				if err != nil {
					t.Fatal(err)
				}
				for _, reader := range readers {
					owner := reader.uid == uid && dirMode&0o500 == 0o500 && fileMode&0o400 != 0
					group := reader.gid == gid && dirMode&0o050 == 0o050 && fileMode&0o040 != 0
					if !owner && !group {
						t.Errorf("gateway=%v edge=%v starting=%v: %v cannot read a token of %d:%d %o/%o", gateway, edge, starting, reader, uid, gid, dirMode, fileMode)
					}
				}
				if fileMode&0o007 != 0 || dirMode&0o007 != 0 {
					t.Errorf("token open to everyone: %o/%o", dirMode, fileMode)
				}
			}
		}
	}
}

// PROD's Builders already belong to the person. The repair refuses folders with
// links to outside files or with a busy writer, so it must not run on them.
func TestAnUpdateLeavesFoldersOfThePersonAlone(t *testing.T) {
	b := builderWithDesktop("omarchy")
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	documents, data := h.d.StateRoot+"/desktop-home/Documents", h.d.StateRoot+"/volumes/data"
	theirs := []string{documents, documents + "/shared.sh", data}
	h.afs.dirs[documents], h.afs.dirs[data] = true, true
	h.afs.files[documents+"/shared.sh"] = fakeAgentFile{content: "kept", mode: 0o775}
	h.d.Fs = &hookedAgentFs{
		AgentFs: h.afs,
		lstatFn: func(path string) (fs.FileInfo, error) {
			info, err := h.afs.Lstat(path)
			if slices.Contains(theirs, path) && err == nil {
				return statFileInfo{FileInfo: info, st: &syscall.Stat_t{Uid: 1000, Gid: 1000, Mode: 0o755}}, nil
			}
			return info, err
		},
	}
	if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err != nil {
		t.Fatal(err)
	}
	for _, path := range theirs {
		if mode, changed := h.afs.chmods[path]; changed {
			t.Errorf("%s was changed to %v", path, mode)
		}
	}
}

func TestDocumentsThatCannotBeRepairedDoNotStopTheGateway(t *testing.T) {
	b := builderWithDesktop("omarchy")
	h := newAgentHarness(func() (int, any) { return runtimeReplyBody(b, nil) }, newAtomicClock(1_000), nil, nil, nil, "")
	documents := h.d.StateRoot + "/desktop-home/Documents"
	h.afs.dirs[documents] = true
	h.afs.files[documents+"/server.log"] = fakeAgentFile{content: "busy", mode: 0o600}
	h.d.Fs = &hookedAgentFs{
		AgentFs: h.afs,
		chownFn: func(path string, uid, gid int) error {
			if path == documents+"/server.log" {
				return errors.New("changed concurrently")
			}
			return h.afs.Chown(path, uid, gid)
		},
	}
	if _, err := ConvergeOnce(t.Context(), h.d, InitialAgentState(), nil, nil); err != nil {
		t.Fatal(err)
	}
	if c := h.docker.containers["octogee-gateway"]; c == nil || !c.Running {
		t.Fatalf("the gateway did not start: %+v", c)
	}
	if owner := lastOwner(h.afs, documents); owner != "1000:1000" {
		t.Fatalf("Documents belongs to %q", owner)
	}
}
