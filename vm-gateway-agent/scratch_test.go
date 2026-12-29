package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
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

func assertSharedDirMode(t *testing.T, dir string, checkSetgid bool) {
	t.Helper()
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat %s: %v", dir, err)
	}
	if info.Mode().Perm() != 0o770 {
		t.Fatalf("%s perm = %04o, want 0770", dir, info.Mode().Perm())
	}
	if checkSetgid && info.Mode()&os.ModeSetgid == 0 {
		t.Fatalf("%s mode = %v, want setgid bit (02770)", dir, info.Mode())
	}
}

func assertPathOwner(t *testing.T, p string, wantUID, wantGID int) {
	t.Helper()
	info, err := os.Lstat(p)
	if err != nil {
		t.Fatalf("lstat %s: %v", p, err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		t.Fatalf("lstat %s: missing syscall.Stat_t", p)
	}
	if int(st.Uid) != wantUID || int(st.Gid) != wantGID {
		t.Fatalf("%s owner = %d:%d, want %d:%d", p, st.Uid, st.Gid, wantUID, wantGID)
	}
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

func TestPrepareScratchVolumesCachesPermissionReadiness(t *testing.T) {
	d := newFakeDocker()
	createHelperCalls := 0
	d.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodPost && reqPath == "/volumes/create" {
			m := body.(map[string]any)
			name := m["Name"].(string)
			d.mu.Lock()
			d.volumes[name] = map[string]any{
				"Name":       name,
				"Driver":     m["Driver"],
				"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
				"Labels":     m["Labels"],
				"Options":    map[string]any{},
			}
			d.mu.Unlock()
			return &DockerResponse{Status: 201, Body: d.volumes[name]}, true, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasPrefix(reqPath, "/containers/create") {
			createHelperCalls++
		}
		return nil, false, nil
	}
	cache := &ScratchPermissionCache{}
	input := PrepareScratchInput{
		Engine:     d,
		Image:      "sha256:agent",
		VMID:       "4242",
		StateRoot:  "/srv/octogee",
		Names:      []string{"builder-cache"},
		ReadyCache: cache,
	}
	if err := PrepareScratchVolumes(context.Background(), input); err != nil {
		t.Fatalf("first PrepareScratchVolumes: %v", err)
	}
	if createHelperCalls != 1 {
		t.Fatalf("expected 1 permission helper run, got %d", createHelperCalls)
	}
	if err := PrepareScratchVolumes(context.Background(), input); err != nil {
		t.Fatalf("second PrepareScratchVolumes: %v", err)
	}
	if createHelperCalls != 1 {
		t.Fatalf("expected cached scratch permissions to skip helper on second tick, got %d", createHelperCalls)
	}

	fullName, _ := ScratchVolumeName("4242", "builder-cache")
	delete(d.volumes, fullName)
	if err := PrepareScratchVolumes(context.Background(), input); err != nil {
		t.Fatalf("third PrepareScratchVolumes after volume recreation: %v", err)
	}
	if createHelperCalls != 2 {
		t.Fatalf("expected recreated volume to re-run permission helper, got %d", createHelperCalls)
	}
}

func TestPrepareScratchVolumesMigratesContentsOnOwnerChange(t *testing.T) {
	d := newFakeDocker()
	var helperConfigs []map[string]any
	d.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodPost && reqPath == "/volumes/create" {
			m := body.(map[string]any)
			name := m["Name"].(string)
			d.mu.Lock()
			d.volumes[name] = map[string]any{
				"Name":       name,
				"Driver":     m["Driver"],
				"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
				"Labels":     m["Labels"],
				"Options":    map[string]any{},
			}
			d.mu.Unlock()
			return &DockerResponse{Status: 201, Body: d.volumes[name]}, true, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasPrefix(reqPath, "/containers/create") {
			helperConfigs = append(helperConfigs, body.(map[string]any))
		}
		return nil, false, nil
	}

	cache := &ScratchPermissionCache{}
	run := func(owner ScratchOwnerPerm) {
		t.Helper()
		err := PrepareScratchVolumes(context.Background(), PrepareScratchInput{
			Engine:       d,
			Image:        "sha256:agent",
			VMID:         "4242",
			StateRoot:    "/srv/octogee",
			Names:        []string{"builder-cache"},
			VolumeOwners: map[string]ScratchOwnerPerm{"builder-cache": owner},
			ReadyCache:   cache,
		})
		if err != nil {
			t.Fatalf("PrepareScratchVolumes(%+v): %v", owner, err)
		}
	}

	// Initial preparation under previous UID 1000:1000 (0700).
	run(ScratchOwnerPerm{UID: 1000, GID: 1000, Mode: 0o700})
	// Repeating the same owner hits the cache.
	run(ScratchOwnerPerm{UID: 1000, GID: 1000, Mode: 0o700})
	if len(helperConfigs) != 1 {
		t.Fatalf("expected 1 helper run before owner change, got %d", len(helperConfigs))
	}

	// Reusing the volume for UID 999:999 must invalidate cache and recursively migrate contents safely.
	run(ScratchOwnerPerm{UID: 999, GID: 999, Mode: 0o700})
	if len(helperConfigs) != 2 {
		t.Fatalf("expected owner change 1000->999 to re-run helper, got %d", len(helperConfigs))
	}
	cfg999 := helperConfigs[1]
	hc999 := cfg999["HostConfig"].(map[string]any)
	caps, _ := hc999["CapAdd"].([]string)
	wantCaps := []string{"CHOWN", "FOWNER", "DAC_READ_SEARCH", "FSETID"}
	if !reflect.DeepEqual(caps, wantCaps) {
		t.Fatalf("CapAdd = %v, want %v", caps, wantCaps)
	}
	entry999 := cfg999["Entrypoint"].([]string)
	want999 := []string{scratchMigrateImageBinary, "--migrate-scratch", "/scratch-0:999:999:0700"}
	if !reflect.DeepEqual(entry999, want999) {
		t.Fatalf("Entrypoint = %v, want %v", entry999, want999)
	}
	// The agent runs in a container, so no path it can see exists on the Docker
	// host. The helper shares the agent's image and must take the binary from it.
	binds999, _ := hc999["Binds"].([]string)
	for _, b := range binds999 {
		if strings.HasPrefix(b, "/") {
			t.Fatalf("helper bind-mounts the host path %q; Binds = %v", b, binds999)
		}
	}

	// Reusing the volume as shared (999:998, 0770) must invalidate cache and repair group bits on nested entries.
	run(ScratchOwnerPerm{UID: 999, GID: 998, Mode: 0o770})
	if len(helperConfigs) != 3 {
		t.Fatalf("expected owner change 999:999->999:998 to re-run helper, got %d", len(helperConfigs))
	}
	entryShared := helperConfigs[2]["Entrypoint"].([]string)
	wantShared := []string{scratchMigrateImageBinary, "--migrate-scratch", "/scratch-0:999:998:0770"}
	if !reflect.DeepEqual(entryShared, wantShared) {
		t.Fatalf("Entrypoint = %v, want %v", entryShared, wantShared)
	}

	// Execute the migration CLI against a real temp directory containing a private dir,
	// private file, and external symlink. When running as root, pre-chown fixtures to
	// foreign 1000:1000 and verify real kernel transitions to 999:998.
	scratchDir := t.TempDir()
	outsideFile := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideInfo, err := os.Lstat(outsideFile)
	if err != nil {
		t.Fatalf("lstat outsideFile: %v", err)
	}
	outsideSt := outsideInfo.Sys().(*syscall.Stat_t)
	wantOutsideUID, wantOutsideGID := int(outsideSt.Uid), int(outsideSt.Gid)
	privDir := filepath.Join(scratchDir, "private-dir")
	privFile := filepath.Join(privDir, "secret.txt")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(privFile, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(scratchDir, "link")); err != nil {
		t.Fatal(err)
	}

	wantUID, wantGID := os.Getuid(), os.Getgid()
	localSpec := strings.ReplaceAll(entryShared[2], "/scratch-0", scratchDir)
	if os.Geteuid() == 0 {
		for _, p := range []string{scratchDir, privDir, privFile, outsideFile} {
			if err := os.Chown(p, 1000, 1000); err != nil {
				t.Fatalf("chown %s to 1000:1000: %v", p, err)
			}
		}
		wantUID, wantGID = 999, 998
		wantOutsideUID, wantOutsideGID = 1000, 1000
	} else {
		localSpec = strings.ReplaceAll(localSpec, "999:998", fmt.Sprintf("%d:%d", wantUID, wantGID))
	}
	if err := RunScratchMigrationCLI([]string{localSpec}); err != nil {
		t.Fatalf("RunScratchMigrationCLI failed: %v", err)
	}
	checkSetgid := fsSupportsSetgid(t)
	assertSharedDirMode(t, scratchDir, checkSetgid)
	assertSharedDirMode(t, privDir, checkSetgid)
	assertPathOwner(t, scratchDir, wantUID, wantGID)
	assertPathOwner(t, privDir, wantUID, wantGID)
	assertPathOwner(t, privFile, wantUID, wantGID)
	assertPathOwner(t, outsideFile, wantOutsideUID, wantOutsideGID)
	if info, err := os.Stat(privFile); err != nil {
		t.Fatalf("stat privFile: %v", err)
	} else if info.Mode().Perm() != 0o660 {
		t.Fatalf("privFile perm = %04o, want 0660", info.Mode().Perm())
	}
	if info, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("stat outsideFile: %v", err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("outsideFile perm changed via symlink: %04o, want 0600", info.Mode().Perm())
	}

	// Also verify foreign-owner (1000:1000 -> 999:998) transition across root, nested dir,
	// and nested file via the fchown seam even when running unprivileged, while leaving
	// symlinked external targets untouched.
	seamRoot := t.TempDir()
	seamOutside := filepath.Join(t.TempDir(), "outside-seam")
	if err := os.WriteFile(seamOutside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	seamDir := filepath.Join(seamRoot, "nested")
	seamFile := filepath.Join(seamDir, "data.txt")
	if err := os.Mkdir(seamDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(seamFile, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(seamOutside, filepath.Join(seamRoot, "ext-link")); err != nil {
		t.Fatal(err)
	}
	rootKey := pathInodeKey(t, seamRoot)
	dirKey := pathInodeKey(t, seamDir)
	fileKey := pathInodeKey(t, seamFile)
	outsideKey := pathInodeKey(t, seamOutside)
	owners := map[inodeKey][2]int{
		rootKey:    {1000, 1000},
		dirKey:     {1000, 1000},
		fileKey:    {1000, 1000},
		outsideKey: {1000, 1000},
	}
	err = migrateScratchDirWithHooks(seamRoot, 999, 998, 0o770, scratchMigrateHooks{
		ownerOf: func(st *syscall.Stat_t) (int, int) {
			k := inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}
			if o, ok := owners[k]; ok {
				return o[0], o[1]
			}
			return int(st.Uid), int(st.Gid)
		},
		fchown: func(fd, uid, gid int) error {
			var st syscall.Stat_t
			if err := syscall.Fstat(fd, &st); err != nil {
				return err
			}
			owners[inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}] = [2]int{uid, gid}
			return nil
		},
	})
	if err != nil {
		t.Fatalf("migrateScratchDirWithHooks foreign owner seam: %v", err)
	}
	for label, k := range map[string]inodeKey{"root": rootKey, "nested dir": dirKey, "nested file": fileKey} {
		if got := owners[k]; got != [2]int{999, 998} {
			t.Fatalf("%s owner = %d:%d, want 999:998", label, got[0], got[1])
		}
	}
	if got := owners[outsideKey]; got != [2]int{1000, 1000} {
		t.Fatalf("symlinked outside file owner mutated to %d:%d, want 1000:1000", got[0], got[1])
	}
}

func TestPrepareScratchVolumesFailsOnEarlierVolumeError(t *testing.T) {
	firstMissing := filepath.Join(t.TempDir(), "missing-first-volume")
	secondValid := t.TempDir()
	uid, gid := os.Getuid(), os.Getgid()

	// Directly invoking the migration CLI with a failing first volume followed by a valid second must fail.
	err := RunScratchMigrationCLI([]string{
		fmt.Sprintf("%s:%d:%d:0770", firstMissing, uid, gid),
		fmt.Sprintf("%s:%d:%d:0770", secondValid, uid, gid),
	})
	if err == nil {
		t.Fatal("expected RunScratchMigrationCLI to fail when the first volume fails even if the second is valid")
	}

	// End-to-end through PrepareScratchVolumes: executing the helper entrypoint with volume 0 failing
	// and volume 1 succeeding must return an error and NOT record readiness in ReadyCache.
	d := newFakeDocker()
	mountMap := map[string]string{
		"/scratch-0": firstMissing,
		"/scratch-1": secondValid,
	}
	helperRuns := 0
	var lastEntrypoint []string
	d.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodPost && reqPath == "/volumes/create" {
			m := body.(map[string]any)
			name := m["Name"].(string)
			d.mu.Lock()
			d.volumes[name] = map[string]any{
				"Name":       name,
				"Driver":     m["Driver"],
				"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
				"Labels":     m["Labels"],
				"Options":    map[string]any{},
			}
			d.mu.Unlock()
			return &DockerResponse{Status: 201, Body: d.volumes[name]}, true, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasPrefix(reqPath, "/containers/create") {
			helperRuns++
			lastEntrypoint = body.(map[string]any)["Entrypoint"].([]string)
			return nil, false, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasSuffix(reqPath, "/wait") {
			args := make([]string, len(lastEntrypoint)-2)
			for i, spec := range lastEntrypoint[2:] {
				mapped := spec
				for from, to := range mountMap {
					mapped = strings.Replace(mapped, from+":", to+":", 1)
				}
				args[i] = mapped
			}
			code := 0
			if err := RunScratchMigrationCLI(args); err != nil {
				code = 1
			}
			return &DockerResponse{Status: 200, Body: map[string]any{"StatusCode": code}}, true, nil
		}
		return nil, false, nil
	}

	cache := &ScratchPermissionCache{}
	input := PrepareScratchInput{
		Engine:    d,
		Image:     "sha256:agent",
		VMID:      "4242",
		StateRoot: "/srv/octogee",
		Names:     []string{"vol-a", "vol-b"},
		VolumeOwners: map[string]ScratchOwnerPerm{
			"vol-a": {UID: uid, GID: gid, Mode: 0o770},
			"vol-b": {UID: uid, GID: gid, Mode: 0o770},
		},
		ReadyCache: cache,
	}
	if err := PrepareScratchVolumes(t.Context(), input); err == nil {
		t.Fatal("expected PrepareScratchVolumes to fail when first volume fails")
	}

	// Fixing volume 0 must still run the helper (failure was NOT cached).
	mountMap["/scratch-0"] = t.TempDir()
	if err := PrepareScratchVolumes(t.Context(), input); err != nil {
		t.Fatalf("PrepareScratchVolumes after fixing first volume: %v", err)
	}
	if helperRuns != 2 {
		t.Fatalf("expected 2 helper runs (uncached retry after partial failure), got %d", helperRuns)
	}
}

func TestMigrateScratchDirRejectsConcurrentSymlinkSwap(t *testing.T) {
	scratchDir := t.TempDir()
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "other-volume-secret")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	outsideSubdir := filepath.Join(outsideDir, "other-volume-dir")
	if err := os.Mkdir(outsideSubdir, 0o700); err != nil {
		t.Fatal(err)
	}

	privDir := filepath.Join(scratchDir, "priv-dir")
	privFile := filepath.Join(privDir, "priv.txt")
	if err := os.Mkdir(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(privFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}

	victimFile := filepath.Join(scratchDir, "victim-file")
	if err := os.WriteFile(victimFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	victimDir := filepath.Join(scratchDir, "victim-dir")
	if err := os.Mkdir(victimDir, 0o700); err != nil {
		t.Fatal(err)
	}
	loopDir := filepath.Join(scratchDir, "loop-dir")
	if err := os.Mkdir(loopDir, 0o700); err != nil {
		t.Fatal(err)
	}

	swapped := map[string]bool{}
	afterLstat := func(relPath string) {
		swap := func(victim, target string) {
			if err := os.RemoveAll(victim); err != nil {
				t.Errorf("remove %s before symlink swap: %v", victim, err)
				return
			}
			if err := os.Symlink(target, victim); err != nil {
				t.Errorf("symlink %s -> %s: %v", victim, target, err)
				return
			}
			swapped[relPath] = true
		}
		switch relPath {
		case "victim-file":
			swap(victimFile, outsideFile)
		case "victim-dir":
			swap(victimDir, outsideSubdir)
		case "loop-dir":
			swap(loopDir, ".")
		}
	}

	if err := migrateScratchDirWithHook(scratchDir, os.Getuid(), os.Getgid(), 0o770, afterLstat); err != nil {
		t.Fatalf("migrateScratchDirWithHook: %v", err)
	}
	for _, k := range []string{"victim-file", "victim-dir", "loop-dir"} {
		if !swapped[k] {
			t.Fatalf("expected hook to fire for %s", k)
		}
	}
	if info, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("stat outsideFile: %v", err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("outsideFile perm mutated through swapped symlink: mode=%04o", info.Mode().Perm())
	}
	if info, err := os.Stat(outsideSubdir); err != nil {
		t.Fatalf("stat outsideSubdir: %v", err)
	} else if info.Mode().Perm() != 0o700 {
		t.Fatalf("outsideSubdir perm mutated through swapped symlink: mode=%04o", info.Mode().Perm())
	}
	assertSharedDirMode(t, privDir, fsSupportsSetgid(t))
	if info, err := os.Stat(privFile); err != nil {
		t.Fatalf("stat privFile: %v", err)
	} else if info.Mode().Perm() != 0o660 {
		t.Fatalf("privFile perm = %04o, want 0660", info.Mode().Perm())
	}

	// Root itself being a symlink must be rejected and leave the target untouched.
	rootLink := filepath.Join(t.TempDir(), "root-link")
	if err := os.Symlink(outsideSubdir, rootLink); err != nil {
		t.Fatal(err)
	}
	if err := MigrateScratchDir(rootLink, os.Getuid(), os.Getgid(), 0o770); err == nil {
		t.Fatal("expected symlink root to be rejected")
	}
	if info, err := os.Stat(outsideSubdir); err != nil {
		t.Fatalf("stat outsideSubdir: %v", err)
	} else if info.Mode().Perm() != 0o700 {
		t.Fatalf("outsideSubdir perm mutated through symlink root: mode=%04o", info.Mode().Perm())
	}
}

func TestMigrateScratchDirSharedPermissionsAndSetgid(t *testing.T) {
	if got := sharedDirRootMode(0o770); got != 0o2770 {
		t.Fatalf("sharedDirRootMode(0770) = %04o, want 02770", got)
	}
	if got := sharedDirRootMode(0o700); got != 0o0700 {
		t.Fatalf("sharedDirRootMode(0700) = %04o, want 00700", got)
	}
	if got := sharedEntryMode(true, 0o700); got != 0o2770 {
		t.Fatalf("sharedEntryMode(dir, 0700) = %04o, want 02770", got)
	}
	if got := sharedEntryMode(false, 0o600); got != 0o0660 {
		t.Fatalf("sharedEntryMode(file, 0600) = %04o, want 00660", got)
	}
	if got := sharedEntryMode(false, 0o644); got != 0o0664 {
		t.Fatalf("sharedEntryMode(file, 0644) = %04o, want 00664", got)
	}
	if got := sharedEntryMode(false, 0o400); got != 0o0440 {
		t.Fatalf("sharedEntryMode(file, 0400) = %04o, want 00440", got)
	}
	if got := sharedEntryMode(false, 0o700); got != 0o0770 {
		t.Fatalf("sharedEntryMode(file, 0700) = %04o, want 00770", got)
	}
	if got := sharedEntryMode(false, 0o500); got != 0o0550 {
		t.Fatalf("sharedEntryMode(file, 0500) = %04o, want 00550", got)
	}

	scratchDir := t.TempDir()
	subDir := filepath.Join(scratchDir, "edge-sub")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name     string
		initMode os.FileMode
		wantPerm os.FileMode
	}{
		{"private-writable.txt", 0o600, 0o660},
		{"default-writable.txt", 0o644, 0o664},
		{"readonly.txt", 0o400, 0o440},
		{"exec-writable.sh", 0o700, 0o770},
		{"exec-readonly.sh", 0o500, 0o550},
	}
	for _, tc := range cases {
		p := filepath.Join(subDir, tc.name)
		if err := os.WriteFile(p, []byte("x"), tc.initMode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, tc.initMode); err != nil {
			t.Fatal(err)
		}
	}

	checkSetgid := fsSupportsSetgid(t)
	uid, gid := os.Getuid(), os.Getgid()
	// Run twice to verify rerunning shared migration (e.g. across container restarts)
	// preserves secondary-consumer write access and setgid inheritance.
	for run := 1; run <= 2; run++ {
		if err := MigrateScratchDir(scratchDir, uid, gid, 0o770); err != nil {
			t.Fatalf("run %d MigrateScratchDir: %v", run, err)
		}
		for _, dir := range []string{scratchDir, subDir} {
			assertSharedDirMode(t, dir, checkSetgid)
		}
		for _, tc := range cases {
			p := filepath.Join(subDir, tc.name)
			info, err := os.Stat(p)
			if err != nil {
				t.Fatalf("run %d stat %s: %v", run, tc.name, err)
			}
			if info.Mode().Perm() != tc.wantPerm {
				t.Fatalf("run %d %s perm = %04o, want %04o", run, tc.name, info.Mode().Perm(), tc.wantPerm)
			}
		}
	}
}

func TestMigrateScratchDirDetectsConcurrentFileCreation(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()

	t.Run("catches and migrates file created during traversal", func(t *testing.T) {
		dir := t.TempDir()
		initial := filepath.Join(dir, "initial.txt")
		if err := os.WriteFile(initial, []byte("a"), 0o600); err != nil {
			t.Fatal(err)
		}
		late := filepath.Join(dir, "late.txt")
		created := false
		err := migrateScratchDirWithHook(dir, uid, gid, 0o770, func(relPath string) {
			if relPath == "initial.txt" && !created {
				created = true
				_ = os.WriteFile(late, []byte("b"), 0o600)
			}
		})
		if err != nil {
			t.Fatalf("migrateScratchDirWithHook: %v", err)
		}
		if !created {
			t.Fatal("expected hook to create late.txt")
		}
		for _, p := range []string{initial, late} {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat %s: %v", p, err)
			}
			if info.Mode().Perm() != 0o660 {
				t.Fatalf("%s perm = %04o, want 0660", p, info.Mode().Perm())
			}
		}
	})

	t.Run("errors when active writer keeps creating files past max passes", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "seed.txt"), []byte("a"), 0o600); err != nil {
			t.Fatal(err)
		}
		seq := 0
		err := migrateScratchDirWithHook(dir, uid, gid, 0o770, func(string) {
			seq++
			_ = os.WriteFile(filepath.Join(dir, fmt.Sprintf("stream-%d.txt", seq)), []byte("x"), 0o600)
		})
		if err == nil || !strings.Contains(err.Error(), "changed concurrently during migration") {
			t.Fatalf("expected concurrent write error, got %v", err)
		}
	})
}

func TestPrepareScratchVolumesInvalidatesCacheBeforeMigration(t *testing.T) {
	d := newFakeDocker()
	helperRuns := 0
	failNextWait := false
	d.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodPost && reqPath == "/volumes/create" {
			m := body.(map[string]any)
			name := m["Name"].(string)
			d.mu.Lock()
			d.volumes[name] = map[string]any{
				"Name":       name,
				"Driver":     m["Driver"],
				"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
				"Labels":     m["Labels"],
				"Options":    map[string]any{},
			}
			d.mu.Unlock()
			return &DockerResponse{Status: 201, Body: d.volumes[name]}, true, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasPrefix(reqPath, "/containers/create") {
			helperRuns++
			return nil, false, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasSuffix(reqPath, "/wait") {
			code := 0
			if failNextWait {
				failNextWait = false
				code = 1
			}
			return &DockerResponse{Status: 200, Body: map[string]any{"StatusCode": code}}, true, nil
		}
		return nil, false, nil
	}

	cache := &ScratchPermissionCache{}
	ownerA := ScratchOwnerPerm{UID: 1000, GID: 1000, Mode: 0o700}
	ownerB := ScratchOwnerPerm{UID: 999, GID: 998, Mode: 0o770}
	run := func(name string, owner ScratchOwnerPerm) error {
		return PrepareScratchVolumes(context.Background(), PrepareScratchInput{
			Engine:       d,
			Image:        "sha256:agent",
			VMID:         "4242",
			StateRoot:    "/srv/octogee",
			Names:        []string{name},
			VolumeOwners: map[string]ScratchOwnerPerm{name: owner},
			ReadyCache:   cache,
		})
	}

	// Prepare an unrelated volume and target volume under owner A.
	if err := run("other-cache", ownerA); err != nil {
		t.Fatalf("other-cache A: %v", err)
	}
	if err := run("builder-cache", ownerA); err != nil {
		t.Fatalf("builder-cache initial A: %v", err)
	}
	if helperRuns != 2 {
		t.Fatalf("expected 2 helper runs, got %d", helperRuns)
	}
	// Repeat A hits cache.
	if err := run("builder-cache", ownerA); err != nil {
		t.Fatalf("builder-cache cached A: %v", err)
	}
	if helperRuns != 2 {
		t.Fatalf("expected cache hit for A, got %d helper runs", helperRuns)
	}

	// Migration A -> B fails after starting (volume may now have mixed ownership).
	failNextWait = true
	if err := run("builder-cache", ownerB); err == nil {
		t.Fatal("expected A->B migration to fail")
	}
	if helperRuns != 3 {
		t.Fatalf("expected 3 helper runs after failed B, got %d", helperRuns)
	}

	// Reverting desired owner back to A must NOT reuse the stale A cache entry.
	if err := run("builder-cache", ownerA); err != nil {
		t.Fatalf("builder-cache recovery A: %v", err)
	}
	if helperRuns != 4 {
		t.Fatalf("expected stale A cache entry to be invalidated before failed B, got %d helper runs", helperRuns)
	}

	// Once recovery A succeeds, A is cached again; unrelated other-cache stayed cached.
	if err := run("builder-cache", ownerA); err != nil {
		t.Fatalf("builder-cache re-cached A: %v", err)
	}
	if err := run("other-cache", ownerA); err != nil {
		t.Fatalf("other-cache still cached A: %v", err)
	}
	if helperRuns != 4 {
		t.Fatalf("expected cache hits after recovery, got %d helper runs", helperRuns)
	}
}

func TestMigrateScratchDirVerifiesSetgidPreserved(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()
	stripSetgidFchmod := func(fd int, mode uint32) error {
		return syscall.Fchmod(fd, mode&^syscall.S_ISGID)
	}

	t.Run("errors when kernel strips setgid on subdirectory", func(t *testing.T) {
		dir := t.TempDir()
		subPath := filepath.Join(dir, "sub")
		if err := os.Mkdir(subPath, 0o700); err != nil {
			t.Fatal(err)
		}
		rootKey := pathInodeKey(t, dir)
		subKey := pathInodeKey(t, subPath)
		strippedSub := false
		rootChmodCalls := 0
		err := migrateScratchDirWithHooks(dir, uid, gid, 0o770, scratchMigrateHooks{
			fchmod: func(fd int, mode uint32) error {
				var st syscall.Stat_t
				if err := syscall.Fstat(fd, &st); err != nil {
					return err
				}
				k := inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}
				if k == subKey {
					strippedSub = true
					return syscall.Fchmod(fd, mode&^syscall.S_ISGID)
				}
				if k == rootKey {
					rootChmodCalls++
				}
				return syscall.Fchmod(fd, mode)
			},
			verifySetgid: true,
		})
		if err == nil || !strings.Contains(err.Error(), "setgid") || !strings.Contains(err.Error(), `"sub"`) {
			t.Fatalf("expected setgid preservation error on subdir \"sub\", got %v", err)
		}
		if !strippedSub {
			t.Fatal("expected fchmod hook to strip setgid on sub")
		}
		if rootChmodCalls != 0 {
			t.Fatalf("expected failure on subdir before root chmod, got %d root chmod calls", rootChmodCalls)
		}
	})

	t.Run("errors when kernel strips setgid on root directory", func(t *testing.T) {
		dir := t.TempDir()
		err := migrateScratchDirWithHooks(dir, uid, gid, 0o770, scratchMigrateHooks{
			fchmod:       stripSetgidFchmod,
			verifySetgid: true,
		})
		if err == nil || !strings.Contains(err.Error(), "setgid") {
			t.Fatalf("expected setgid preservation error on root, got %v", err)
		}
	})

	t.Run("private directory does not require setgid", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
		err := migrateScratchDirWithHooks(dir, uid, gid, 0o700, scratchMigrateHooks{
			fchmod:       stripSetgidFchmod,
			verifySetgid: true,
		})
		if err != nil {
			t.Fatalf("expected private directory migration to succeed, got %v", err)
		}
	})

	if fsSupportsSetgid(t) {
		t.Run("succeeds when kernel preserves setgid", func(t *testing.T) {
			dir := t.TempDir()
			sub := filepath.Join(dir, "sub")
			if err := os.Mkdir(sub, 0o700); err != nil {
				t.Fatal(err)
			}
			err := migrateScratchDirWithHooks(dir, uid, gid, 0o770, scratchMigrateHooks{
				verifySetgid: true,
			})
			if err != nil {
				t.Fatalf("expected migration with preserved setgid to succeed, got %v", err)
			}
			assertSharedDirMode(t, dir, true)
			assertSharedDirMode(t, sub, true)
		})
	}
}

func TestMigrateScratchDirRetriesAtomicRenameOver(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()

	stageFile := func(t *testing.T, stageDir, name string, mode os.FileMode) (string, uint64) {
		t.Helper()
		p := filepath.Join(stageDir, name)
		if err := os.WriteFile(p, []byte("replacement"), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		return p, uint64(info.Sys().(*syscall.Stat_t).Ino)
	}

	t.Run("migrates replacement file renamed over between open and Lstat", func(t *testing.T) {
		dir := t.TempDir()
		stageDir := t.TempDir()
		target := filepath.Join(dir, "target.txt")
		if err := os.WriteFile(target, []byte("original"), 0o600); err != nil {
			t.Fatal(err)
		}
		var wantIno uint64
		swapped := false
		err := migrateScratchDirWithHooks(dir, uid, gid, 0o770, scratchMigrateHooks{
			afterOpen: func(relPath string) {
				if relPath == "target.txt" && !swapped {
					swapped = true
					staged, ino := stageFile(t, stageDir, "new.txt", 0o600)
					wantIno = ino
					if err := os.Rename(staged, target); err != nil {
						t.Errorf("rename over target: %v", err)
					}
				}
			},
		})
		if err != nil {
			t.Fatalf("migrateScratchDirWithHooks: %v", err)
		}
		if !swapped {
			t.Fatal("expected afterOpen hook to rename over target.txt")
		}
		info, err := os.Lstat(target)
		if err != nil {
			t.Fatalf("lstat target: %v", err)
		}
		st := info.Sys().(*syscall.Stat_t)
		if uint64(st.Ino) != wantIno {
			t.Fatalf("target inode = %d, want replacement inode %d", st.Ino, wantIno)
		}
		if int(st.Uid) != uid || int(st.Gid) != gid {
			t.Fatalf("target owner = %d:%d, want %d:%d", st.Uid, st.Gid, uid, gid)
		}
		if info.Mode().Perm() != 0o660 {
			t.Fatalf("replacement target perm = %04o, want 0660", info.Mode().Perm())
		}
	})

	t.Run("migrates replacement file renamed over between initial Lstat and open", func(t *testing.T) {
		dir := t.TempDir()
		stageDir := t.TempDir()
		target := filepath.Join(dir, "target.txt")
		if err := os.WriteFile(target, []byte("original"), 0o600); err != nil {
			t.Fatal(err)
		}
		var wantIno uint64
		swapped := false
		err := migrateScratchDirWithHook(dir, uid, gid, 0o770, func(relPath string) {
			if relPath == "target.txt" && !swapped {
				swapped = true
				staged, ino := stageFile(t, stageDir, "new.txt", 0o600)
				wantIno = ino
				if err := os.Rename(staged, target); err != nil {
					t.Errorf("rename over target: %v", err)
				}
			}
		})
		if err != nil {
			t.Fatalf("migrateScratchDirWithHook: %v", err)
		}
		if !swapped {
			t.Fatal("expected afterLstat hook to rename over target.txt")
		}
		info, err := os.Lstat(target)
		if err != nil {
			t.Fatalf("lstat target: %v", err)
		}
		st := info.Sys().(*syscall.Stat_t)
		if uint64(st.Ino) != wantIno {
			t.Fatalf("target inode = %d, want replacement inode %d", st.Ino, wantIno)
		}
		if int(st.Uid) != uid || int(st.Gid) != gid {
			t.Fatalf("target owner = %d:%d, want %d:%d", st.Uid, st.Gid, uid, gid)
		}
		if info.Mode().Perm() != 0o660 {
			t.Fatalf("replacement target perm = %04o, want 0660", info.Mode().Perm())
		}
	})

	t.Run("migrates replacement directory renamed over between open and Lstat", func(t *testing.T) {
		dir := t.TempDir()
		stageDir := t.TempDir()
		sub := filepath.Join(dir, "sub")
		if err := os.Mkdir(sub, 0o700); err != nil {
			t.Fatal(err)
		}
		stagedSub := filepath.Join(stageDir, "sub-new")
		if err := os.Mkdir(stagedSub, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stagedSub, "inner.txt"), []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}
		swapped := false
		err := migrateScratchDirWithHooks(dir, uid, gid, 0o770, scratchMigrateHooks{
			afterOpen: func(relPath string) {
				if relPath == "sub" && !swapped {
					swapped = true
					if err := os.Remove(sub); err != nil {
						t.Errorf("remove old sub: %v", err)
						return
					}
					if err := os.Rename(stagedSub, sub); err != nil {
						t.Errorf("rename replacement sub: %v", err)
					}
				}
			},
		})
		if err != nil {
			t.Fatalf("migrateScratchDirWithHooks: %v", err)
		}
		if !swapped {
			t.Fatal("expected afterOpen hook to replace sub directory")
		}
		assertSharedDirMode(t, sub, fsSupportsSetgid(t))
		info, err := os.Lstat(filepath.Join(sub, "inner.txt"))
		if err != nil {
			t.Fatalf("lstat inner.txt: %v", err)
		}
		if info.Mode().Perm() != 0o660 {
			t.Fatalf("inner.txt perm = %04o, want 0660", info.Mode().Perm())
		}
	})

	t.Run("fails closed when rename-over churn exceeds pass limit", func(t *testing.T) {
		dir := t.TempDir()
		stageDir := t.TempDir()
		target := filepath.Join(dir, "target.txt")
		if err := os.WriteFile(target, []byte("v0"), 0o600); err != nil {
			t.Fatal(err)
		}
		seq := 0
		err := migrateScratchDirWithHooks(dir, uid, gid, 0o770, scratchMigrateHooks{
			afterOpen: func(relPath string) {
				if relPath == "target.txt" {
					seq++
					staged, _ := stageFile(t, stageDir, fmt.Sprintf("v%d.txt", seq), 0o600)
					if err := os.Rename(staged, target); err != nil {
						t.Errorf("rename over target: %v", err)
					}
				}
			},
		})
		if err == nil || !strings.Contains(err.Error(), "changed concurrently during migration") {
			t.Fatalf("expected concurrent migration error after max passes, got %v", err)
		}
		if seq != maxScratchMigrationPasses {
			t.Fatalf("expected %d rename-over passes before failing closed, got %d", maxScratchMigrationPasses, seq)
		}
	})
}

func TestPrepareScratchVolumesUndeclaredDefaultIsRootOnly(t *testing.T) {
	d := newFakeDocker()
	var helperConfigs []map[string]any
	d.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodPost && reqPath == "/volumes/create" {
			m := body.(map[string]any)
			name := m["Name"].(string)
			d.mu.Lock()
			d.volumes[name] = map[string]any{
				"Name":       name,
				"Driver":     m["Driver"],
				"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
				"Labels":     m["Labels"],
				"Options":    map[string]any{},
			}
			d.mu.Unlock()
			return &DockerResponse{Status: 201, Body: d.volumes[name]}, true, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasPrefix(reqPath, "/containers/create") {
			helperConfigs = append(helperConfigs, body.(map[string]any))
		}
		return nil, false, nil
	}

	cache := &ScratchPermissionCache{}
	err := PrepareScratchVolumes(context.Background(), PrepareScratchInput{
		Engine:    d,
		Image:     "sha256:agent",
		VMID:      "4242",
		StateRoot: "/srv/octogee",
		Names:     []string{"default-cache", "owned-cache"},
		VolumeOwners: map[string]ScratchOwnerPerm{
			"owned-cache": {UID: 999, GID: 998, Mode: 0o770},
		},
		ReadyCache: cache,
	})
	if err != nil {
		t.Fatalf("PrepareScratchVolumes mixed undeclared/declared: %v", err)
	}
	if len(helperConfigs) != 1 {
		t.Fatalf("expected 1 helper run, got %d", len(helperConfigs))
	}
	entry := helperConfigs[0]["Entrypoint"].([]string)
	wantEntry := []string{
		scratchMigrateImageBinary,
		"--migrate-scratch",
		"/scratch-0:1000:1000:0755:root",
		"/scratch-1:999:998:0770",
	}
	if !reflect.DeepEqual(entry, wantEntry) {
		t.Fatalf("Entrypoint = %v, want %v", entry, wantEntry)
	}

	// Declaring an explicit owner for default-cache (even 1000:1000:0755) must miss the
	// undeclared cache entry and emit a recursive spec without :root.
	err = PrepareScratchVolumes(context.Background(), PrepareScratchInput{
		Engine:    d,
		Image:     "sha256:agent",
		VMID:      "4242",
		StateRoot: "/srv/octogee",
		Names:     []string{"default-cache"},
		VolumeOwners: map[string]ScratchOwnerPerm{
			"default-cache": {UID: 1000, GID: 1000, Mode: 0o755},
		},
		ReadyCache: cache,
	})
	if err != nil {
		t.Fatalf("PrepareScratchVolumes explicit default-cache: %v", err)
	}
	if len(helperConfigs) != 2 {
		t.Fatalf("expected declaring VolumeOwners to re-run helper, got %d runs", len(helperConfigs))
	}
	wantExplicit := []string{scratchMigrateImageBinary, "--migrate-scratch", "/scratch-0:1000:1000:0755"}
	if got := helperConfigs[1]["Entrypoint"].([]string); !reflect.DeepEqual(got, wantExplicit) {
		t.Fatalf("explicit Entrypoint = %v, want %v", got, wantExplicit)
	}

	// Execute the undeclared :root spec against a real directory containing a nested
	// unreadable directory (simulating foreign-owned container data) and files with
	// special mode bits; only the root directory may be touched.
	rootDir := t.TempDir()
	if err := os.Chmod(rootDir, 0o700); err != nil {
		t.Fatal(err)
	}
	foreignDir := filepath.Join(rootDir, "foreign-subtree")
	if err := os.Mkdir(foreignDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(foreignDir, "data"), []byte("foreign"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(foreignDir, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(foreignDir, 0o700) })

	nestedDir := filepath.Join(rootDir, "nested")
	if err := os.Mkdir(nestedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	specialFile := filepath.Join(nestedDir, "special-bin")
	if err := os.WriteFile(specialFile, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	specialMode := os.ModeSticky | 0o755
	if os.Geteuid() == 0 {
		if err := os.Chown(specialFile, 65534, 65534); err != nil {
			t.Fatal(err)
		}
		specialMode |= os.ModeSetuid
	}
	if err := os.Chmod(specialFile, specialMode); err != nil {
		t.Fatal(err)
	}
	privateFile := filepath.Join(nestedDir, "private.txt")
	if err := os.WriteFile(privateFile, []byte("priv"), 0o600); err != nil {
		t.Fatal(err)
	}

	uid, gid := os.Getuid(), os.Getgid()
	localSpec := strings.ReplaceAll(entry[2], "/scratch-0", rootDir)
	localSpec = strings.ReplaceAll(localSpec, "1000:1000", fmt.Sprintf("%d:%d", uid, gid))
	if err := RunScratchMigrationCLI([]string{localSpec}); err != nil {
		t.Fatalf("RunScratchMigrationCLI root-only failed: %v", err)
	}

	if info, err := os.Stat(rootDir); err != nil {
		t.Fatalf("stat rootDir: %v", err)
	} else if info.Mode().Perm() != 0o755 {
		t.Fatalf("rootDir perm = %04o, want 0755", info.Mode().Perm())
	}
	if info, err := os.Lstat(foreignDir); err != nil {
		t.Fatalf("lstat foreignDir: %v", err)
	} else if info.Mode().Perm() != 0o000 {
		t.Fatalf("foreignDir perm mutated = %04o, want 0000", info.Mode().Perm())
	}
	if info, err := os.Lstat(specialFile); err != nil {
		t.Fatalf("lstat specialFile: %v", err)
	} else {
		if info.Mode()&(os.ModeSticky|os.ModeSetuid|os.ModePerm) != specialMode {
			t.Fatalf("specialFile mode mutated = %v, want %v", info.Mode(), specialMode)
		}
		if os.Geteuid() == 0 {
			st := info.Sys().(*syscall.Stat_t)
			if st.Uid != 65534 || st.Gid != 65534 {
				t.Fatalf("specialFile owner mutated = %d:%d, want 65534:65534", st.Uid, st.Gid)
			}
		}
	}
	if info, err := os.Lstat(privateFile); err != nil {
		t.Fatalf("lstat privateFile: %v", err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("privateFile perm mutated = %04o, want 0600", info.Mode().Perm())
	}

	// Verify directly that rootOnly never visits any child entries.
	if err := migrateScratchDirWithHooks(rootDir, uid, gid, 0o755, scratchMigrateHooks{
		rootOnly: true,
		afterLstat: func(relPath string) {
			t.Fatalf("rootOnly migration unexpectedly walked child %q", relPath)
		},
	}); err != nil {
		t.Fatalf("migrateScratchDirWithHooks(rootOnly): %v", err)
	}
}

func TestMigrateScratchDirRetriesRenameOverAlreadyCompletedSibling(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()

	stageFile := func(t *testing.T, stageDir, name string, mode os.FileMode) (string, uint64) {
		t.Helper()
		p := filepath.Join(stageDir, name)
		if err := os.WriteFile(p, []byte("fresh-unmigrated"), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		return p, uint64(info.Sys().(*syscall.Stat_t).Ino)
	}

	t.Run("migrates replacement renamed over an earlier already-completed sibling", func(t *testing.T) {
		dir := t.TempDir()
		stageDir := t.TempDir()
		for _, name := range []string{"a.txt", "b.txt"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("orig"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		var firstSibling string
		var wantIno uint64
		swapped := false
		err := migrateScratchDirWithHook(dir, uid, gid, 0o770, func(relPath string) {
			if firstSibling == "" {
				firstSibling = relPath
				return
			}
			// By the time the second sibling runs, firstSibling is already in completed.
			if relPath != firstSibling && !swapped {
				swapped = true
				staged, ino := stageFile(t, stageDir, "replacement.txt", 0o600)
				wantIno = ino
				if err := os.Rename(staged, filepath.Join(dir, firstSibling)); err != nil {
					t.Errorf("rename over completed sibling %s: %v", firstSibling, err)
				}
			}
		})
		if err != nil {
			t.Fatalf("migrateScratchDirWithHook: %v", err)
		}
		if !swapped || firstSibling == "" {
			t.Fatalf("expected hook to replace already-completed sibling (first=%q swapped=%v)", firstSibling, swapped)
		}

		info, err := os.Lstat(filepath.Join(dir, firstSibling))
		if err != nil {
			t.Fatalf("lstat %s: %v", firstSibling, err)
		}
		st := info.Sys().(*syscall.Stat_t)
		if uint64(st.Ino) != wantIno {
			t.Fatalf("%s inode = %d, want replacement inode %d", firstSibling, st.Ino, wantIno)
		}
		if int(st.Uid) != uid || int(st.Gid) != gid {
			t.Fatalf("%s owner = %d:%d, want %d:%d", firstSibling, st.Uid, st.Gid, uid, gid)
		}
		if info.Mode().Perm() != 0o660 {
			t.Fatalf("%s replacement perm = %04o, want 0660", firstSibling, info.Mode().Perm())
		}
		for _, name := range []string{"a.txt", "b.txt"} {
			fi, err := os.Lstat(filepath.Join(dir, name))
			if err != nil {
				t.Fatalf("lstat %s: %v", name, err)
			}
			if fi.Mode().Perm() != 0o660 {
				t.Fatalf("%s perm = %04o, want 0660", name, fi.Mode().Perm())
			}
		}
	})

	t.Run("migrates regular file renamed over a previously skipped symlink sibling", func(t *testing.T) {
		dir := t.TempDir()
		stageDir := t.TempDir()
		outside := filepath.Join(t.TempDir(), "outside.txt")
		if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		linkPath := filepath.Join(dir, "entry")
		if err := os.Symlink(outside, linkPath); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "sibling.txt"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}

		var wantIno uint64
		swapped := false
		err := migrateScratchDirWithHook(dir, uid, gid, 0o770, func(relPath string) {
			if relPath == "sibling.txt" && !swapped {
				swapped = true
				staged, ino := stageFile(t, stageDir, "real.txt", 0o600)
				wantIno = ino
				if err := os.Rename(staged, linkPath); err != nil {
					t.Errorf("rename over symlink: %v", err)
				}
			}
		})
		if err != nil {
			t.Fatalf("migrateScratchDirWithHook: %v", err)
		}
		if !swapped {
			t.Fatal("expected hook to fire on sibling.txt")
		}
		info, err := os.Lstat(linkPath)
		if err != nil {
			t.Fatalf("lstat replaced entry: %v", err)
		}
		st := info.Sys().(*syscall.Stat_t)
		if uint64(st.Ino) != wantIno {
			t.Fatalf("entry inode = %d, want %d", st.Ino, wantIno)
		}
		if info.Mode().Perm() != 0o660 {
			t.Fatalf("replaced entry perm = %04o, want 0660", info.Mode().Perm())
		}
		if outInfo, err := os.Stat(outside); err != nil {
			t.Fatalf("stat outside file: %v", err)
		} else if outInfo.Mode().Perm() != 0o600 {
			t.Fatalf("outside file mutated: perm=%04o", outInfo.Mode().Perm())
		}
	})
}

func TestScratchMigrationPreservesModeSetgid(t *testing.T) {
	parsed, err := parseScratchMigrationSpec("/scratch-0:999:998:2750")
	if err != nil {
		t.Fatalf("parseScratchMigrationSpec(2750): %v", err)
	}
	wantParsed := scratchMigrationSpec{
		target:    "/scratch-0",
		uid:       999,
		gid:       998,
		mode:      os.ModeSetgid | 0o750,
		recursive: true,
	}
	if parsed != wantParsed {
		t.Fatalf("parsed = %+v, want %+v", parsed, wantParsed)
	}

	rootParsed, err := parseScratchMigrationSpec("/scratch-0:1000:1000:0755:root")
	if err != nil {
		t.Fatalf("parseScratchMigrationSpec(0755:root): %v", err)
	}
	if rootParsed.recursive || rootParsed.mode != 0o755 {
		t.Fatalf("rootParsed = %+v, want recursive=false mode=0755", rootParsed)
	}

	for _, bad := range []string{
		"/scratch-0:999:998:0000",
		"/scratch-0:999:998:1000",
		"/scratch-0:999:998:2000",
		"/scratch-0:999:998:4755",
		"/scratch-0:999:998:6755",
		"/scratch-0:999:998:0755:bogus",
	} {
		if _, err := parseScratchMigrationSpec(bad); err == nil {
			t.Fatalf("expected parseScratchMigrationSpec(%q) to fail", bad)
		}
	}

	d := newFakeDocker()
	var helperConfigs []map[string]any
	d.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodPost && reqPath == "/volumes/create" {
			m := body.(map[string]any)
			name := m["Name"].(string)
			d.mu.Lock()
			d.volumes[name] = map[string]any{
				"Name":       name,
				"Driver":     m["Driver"],
				"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
				"Labels":     m["Labels"],
				"Options":    map[string]any{},
			}
			d.mu.Unlock()
			return &DockerResponse{Status: 201, Body: d.volumes[name]}, true, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasPrefix(reqPath, "/containers/create") {
			helperConfigs = append(helperConfigs, body.(map[string]any))
		}
		return nil, false, nil
	}

	cache := &ScratchPermissionCache{}
	run := func(mode os.FileMode) {
		t.Helper()
		err := PrepareScratchVolumes(context.Background(), PrepareScratchInput{
			Engine:    d,
			Image:     "sha256:agent",
			VMID:      "4242",
			StateRoot: "/srv/octogee",
			Names:     []string{"shared-ro"},
			VolumeOwners: map[string]ScratchOwnerPerm{
				"shared-ro": {UID: 999, GID: 998, Mode: mode},
			},
			ReadyCache: cache,
		})
		if err != nil {
			t.Fatalf("PrepareScratchVolumes(%v): %v", mode, err)
		}
	}

	run(0o750)
	run(os.ModeSetgid | 0o750)
	run(os.ModeSetgid | 0o750) // cache hit
	if len(helperConfigs) != 2 {
		t.Fatalf("expected 2 helper runs (0750 -> 2750, then cache hit), got %d", len(helperConfigs))
	}
	wantFirst := []string{scratchMigrateImageBinary, "--migrate-scratch", "/scratch-0:999:998:0750"}
	if got := helperConfigs[0]["Entrypoint"].([]string); !reflect.DeepEqual(got, wantFirst) {
		t.Fatalf("first Entrypoint = %v, want %v", got, wantFirst)
	}
	wantSetgid := []string{scratchMigrateImageBinary, "--migrate-scratch", "/scratch-0:999:998:2750"}
	if got := helperConfigs[1]["Entrypoint"].([]string); !reflect.DeepEqual(got, wantSetgid) {
		t.Fatalf("setgid Entrypoint = %v, want %v", got, wantSetgid)
	}

	// Execute the 2750 CLI spec on a real directory: root gets 0750 (+ setgid when supported),
	// while nested private files remain 0600 (not group-writable 070).
	dir := t.TempDir()
	nestedFile := filepath.Join(dir, "note.txt")
	if err := os.WriteFile(nestedFile, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	uid, gid := os.Getuid(), os.Getgid()
	localSpec := strings.ReplaceAll(wantSetgid[2], "/scratch-0", dir)
	localSpec = strings.ReplaceAll(localSpec, "999:998", fmt.Sprintf("%d:%d", uid, gid))
	if err := RunScratchMigrationCLI([]string{localSpec}); err != nil {
		t.Fatalf("RunScratchMigrationCLI(2750): %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if info.Mode().Perm() != 0o750 {
		t.Fatalf("dir perm = %04o, want 0750", info.Mode().Perm())
	}
	if fsSupportsSetgid(t) && info.Mode()&os.ModeSetgid == 0 {
		t.Fatalf("dir mode = %v, want setgid bit (02750)", info.Mode())
	}
	if fInfo, err := os.Stat(nestedFile); err != nil {
		t.Fatalf("stat nestedFile: %v", err)
	} else if fInfo.Mode().Perm() != 0o600 {
		t.Fatalf("nestedFile perm = %04o, want 0600", fInfo.Mode().Perm())
	}

	// Verify setgid verification triggers for explicit ModeSetgid|0750 when stripped by kernel.
	err = migrateScratchDirWithHooks(dir, uid, gid, os.ModeSetgid|0o750, scratchMigrateHooks{
		fchmod: func(fd int, mode uint32) error {
			return syscall.Fchmod(fd, mode&^syscall.S_ISGID)
		},
		verifySetgid: true,
	})
	if err == nil || !strings.Contains(err.Error(), "setgid") {
		t.Fatalf("expected setgid verification error for ModeSetgid|0750, got %v", err)
	}
}

func TestPrepareScratchVolumesSerializesConcurrentMigrations(t *testing.T) {
	d := newFakeDocker()
	var (
		activeHelpers atomic.Int32
		overlap       atomic.Bool
		mu            sync.Mutex
		appliedSpecs  []string
	)
	inWaitA := make(chan struct{})
	releaseWaitA := make(chan struct{})
	var closeInWaitA sync.Once
	var closeReleaseWaitA sync.Once
	releaseA := func() {
		closeReleaseWaitA.Do(func() { close(releaseWaitA) })
	}
	t.Cleanup(releaseA)

	d.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodPost && reqPath == "/volumes/create" {
			m := body.(map[string]any)
			name := m["Name"].(string)
			vol := map[string]any{
				"Name":       name,
				"Driver":     m["Driver"],
				"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
				"Labels":     m["Labels"],
				"Options":    map[string]any{},
			}
			d.mu.Lock()
			d.volumes[name] = vol
			d.mu.Unlock()
			return &DockerResponse{Status: 201, Body: vol}, true, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasPrefix(reqPath, "/containers/create") {
			if activeHelpers.Add(1) > 1 {
				overlap.Store(true)
			}
			ep := body.(map[string]any)["Entrypoint"].([]string)
			mu.Lock()
			appliedSpecs = append(appliedSpecs, ep[2])
			mu.Unlock()
			return nil, false, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasSuffix(reqPath, "/wait") {
			mu.Lock()
			cur := appliedSpecs[len(appliedSpecs)-1]
			mu.Unlock()
			if strings.HasSuffix(cur, ":1000:1000:0700") {
				closeInWaitA.Do(func() { close(inWaitA) })
				<-releaseWaitA
			}
			activeHelpers.Add(-1)
			return &DockerResponse{Status: 200, Body: map[string]any{"StatusCode": 0}}, true, nil
		}
		return nil, false, nil
	}

	bAtLock := make(chan struct{})
	var closeBAtLock sync.Once
	cache := &ScratchPermissionCache{
		onLockWait: func(vmID string) {
			if vmID == "4242" {
				closeBAtLock.Do(func() { close(bAtLock) })
			}
		},
	}
	ownerA := ScratchOwnerPerm{UID: 1000, GID: 1000, Mode: 0o700}
	ownerB := ScratchOwnerPerm{UID: 999, GID: 998, Mode: 0o770}

	var activeBeforeMigrate atomic.Int32
	var beforeMigrateOverlap atomic.Bool
	bEnteredBeforeMigrate := make(chan struct{})
	var closeBEntered sync.Once

	run := func(owner ScratchOwnerPerm, isB bool) error {
		return PrepareScratchVolumes(context.Background(), PrepareScratchInput{
			Engine:       d,
			Image:        "sha256:agent",
			VMID:         "4242",
			StateRoot:    "/srv/octogee",
			Names:        []string{"builder-cache"},
			VolumeOwners: map[string]ScratchOwnerPerm{"builder-cache": owner},
			ReadyCache:   cache,
			BeforeMigrate: func(context.Context) error {
				if activeBeforeMigrate.Add(1) > 1 {
					beforeMigrateOverlap.Store(true)
				}
				if isB {
					closeBEntered.Do(func() { close(bEnteredBeforeMigrate) })
				}
				activeBeforeMigrate.Add(-1)
				return nil
			},
		})
	}

	errChA := make(chan error, 1)
	go func() {
		errChA <- run(ownerA, false)
	}()

	select {
	case <-inWaitA:
	case err := <-errChA:
		t.Fatalf("PrepareScratchVolumes A exited before helper wait: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for PrepareScratchVolumes A to enter helper wait")
	}

	errChB := make(chan error, 1)
	go func() {
		errChB <- run(ownerB, true)
	}()

	// Synchronize with B reaching opMu.Lock before asserting it stays blocked while A runs.
	select {
	case <-bAtLock:
	case err := <-errChB:
		t.Fatalf("PrepareScratchVolumes B exited before lock wait: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for PrepareScratchVolumes B to reach opMu.Lock")
	}

	// While A is blocked inside helper /wait, B must stay blocked on cache serialization
	// and must not enter BeforeMigrate or overlap helper execution.
	select {
	case <-bEnteredBeforeMigrate:
		t.Fatal("concurrent PrepareScratchVolumes B entered BeforeMigrate while A was still migrating")
	case err := <-errChB:
		t.Fatalf("concurrent PrepareScratchVolumes B returned while A was still migrating: %v", err)
	case <-time.After(30 * time.Millisecond):
	}

	releaseA()

	select {
	case err := <-errChA:
		if err != nil {
			t.Fatalf("PrepareScratchVolumes A: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for PrepareScratchVolumes A to finish")
	}
	select {
	case err := <-errChB:
		if err != nil {
			t.Fatalf("PrepareScratchVolumes B: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for PrepareScratchVolumes B to finish")
	}
	if overlap.Load() || beforeMigrateOverlap.Load() {
		t.Fatalf("detected overlapping concurrent migrations (helper=%v beforeMigrate=%v)", overlap.Load(), beforeMigrateOverlap.Load())
	}

	mu.Lock()
	gotSpecs := append([]string(nil), appliedSpecs...)
	mu.Unlock()
	wantSpecs := []string{"/scratch-0:1000:1000:0700", "/scratch-0:999:998:0770"}
	if !reflect.DeepEqual(gotSpecs, wantSpecs) {
		t.Fatalf("appliedSpecs = %v, want %v", gotSpecs, wantSpecs)
	}

	// Final cache entry must reflect B (last applied), so B hits cache while A misses.
	if err := run(ownerB, false); err != nil {
		t.Fatalf("cached B check: %v", err)
	}
	mu.Lock()
	runsAfterB := len(appliedSpecs)
	mu.Unlock()
	if runsAfterB != 2 {
		t.Fatalf("expected B to hit cache after serialized A->B, got %d helper runs", runsAfterB)
	}
	if err := run(ownerA, false); err != nil {
		t.Fatalf("re-applying A after B: %v", err)
	}
	mu.Lock()
	gotAfterReapplyA := append([]string(nil), appliedSpecs...)
	mu.Unlock()
	wantAfterReapplyA := []string{
		"/scratch-0:1000:1000:0700",
		"/scratch-0:999:998:0770",
		"/scratch-0:1000:1000:0700",
	}
	if !reflect.DeepEqual(gotAfterReapplyA, wantAfterReapplyA) {
		t.Fatalf("expected A to miss cache and trigger 3rd helper run, appliedSpecs = %v, want %v", gotAfterReapplyA, wantAfterReapplyA)
	}
}

func TestMigrateScratchDirRevalidatesDeepSubtrees(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()

	stageFile := func(t *testing.T, stageDir, name string, mode os.FileMode) (string, uint64) {
		t.Helper()
		p := filepath.Join(stageDir, name)
		if err := os.WriteFile(p, []byte("deep-replacement"), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		return p, uint64(info.Sys().(*syscall.Stat_t).Ino)
	}

	t.Run("catches and migrates file replaced two levels below an already-completed top-level sibling", func(t *testing.T) {
		dir := t.TempDir()
		stageDir := t.TempDir()
		for _, top := range []string{"dirA", "dirB"} {
			nested := filepath.Join(dir, top, "nested")
			if err := os.MkdirAll(nested, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(nested, "deep.txt"), []byte("orig"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		var firstTopDir string
		var wantIno uint64
		swapped := false
		err := migrateScratchDirWithHook(dir, uid, gid, 0o770, func(relPath string) {
			if relPath != "dirA" && relPath != "dirB" {
				return
			}
			if firstTopDir == "" {
				firstTopDir = relPath
				return
			}
			// By the time the second top-level dir starts, firstTopDir and its entire
			// nested subtree have already completed; renaming deep.txt only updates
			// firstTopDir/nested's ctime, not firstTopDir's ctime.
			if relPath != firstTopDir && !swapped {
				swapped = true
				staged, ino := stageFile(t, stageDir, "deep-new.txt", 0o600)
				wantIno = ino
				target := filepath.Join(dir, firstTopDir, "nested", "deep.txt")
				if err := os.Rename(staged, target); err != nil {
					t.Errorf("rename deep.txt: %v", err)
				}
			}
		})
		if err != nil {
			t.Fatalf("migrateScratchDirWithHook: %v", err)
		}
		if !swapped || firstTopDir == "" {
			t.Fatalf("expected deep replacement hook to fire (firstTopDir=%q swapped=%v)", firstTopDir, swapped)
		}

		target := filepath.Join(dir, firstTopDir, "nested", "deep.txt")
		info, err := os.Lstat(target)
		if err != nil {
			t.Fatalf("lstat %s: %v", target, err)
		}
		st := info.Sys().(*syscall.Stat_t)
		if uint64(st.Ino) != wantIno {
			t.Fatalf("deep.txt inode = %d, want replacement inode %d", st.Ino, wantIno)
		}
		if int(st.Uid) != uid || int(st.Gid) != gid {
			t.Fatalf("deep.txt owner = %d:%d, want %d:%d", st.Uid, st.Gid, uid, gid)
		}
		if info.Mode().Perm() != 0o660 {
			t.Fatalf("deep.txt replacement perm = %04o, want 0660", info.Mode().Perm())
		}
	})

	t.Run("fails closed when deep subtree keeps mutating past max passes", func(t *testing.T) {
		dir := t.TempDir()
		stageDir := t.TempDir()
		for _, top := range []string{"dirA", "dirB"} {
			nested := filepath.Join(dir, top, "nested")
			if err := os.MkdirAll(nested, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(nested, "deep.txt"), []byte("orig"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		var firstTopDir string
		seq := 0
		err := migrateScratchDirWithHook(dir, uid, gid, 0o770, func(relPath string) {
			if relPath != "dirA" && relPath != "dirB" {
				return
			}
			if firstTopDir == "" {
				firstTopDir = relPath
				return
			}
			if relPath != firstTopDir {
				seq++
				staged, _ := stageFile(t, stageDir, fmt.Sprintf("deep-v%d.txt", seq), 0o600)
				target := filepath.Join(dir, firstTopDir, "nested", "deep.txt")
				if err := os.Rename(staged, target); err != nil {
					t.Errorf("rename deep.txt: %v", err)
				}
			}
		})
		if err == nil || !strings.Contains(err.Error(), "changed concurrently during migration") {
			t.Fatalf("expected fail-closed concurrent migration error on deep churn, got %v", err)
		}
	})
}

func TestMigrateScratchDirHardLinks(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()

	t.Run("rejects external hard link without mutating outside target", func(t *testing.T) {
		scratchDir := t.TempDir()
		outsideFile := filepath.Join(t.TempDir(), "outside-secret.txt")
		if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(outsideFile, 0o600); err != nil {
			t.Fatal(err)
		}
		origOutsideInfo, err := os.Lstat(outsideFile)
		if err != nil {
			t.Fatalf("lstat outsideFile: %v", err)
		}
		origOutsideSt := origOutsideInfo.Sys().(*syscall.Stat_t)
		origOutsideUID, origOutsideGID := int(origOutsideSt.Uid), int(origOutsideSt.Gid)

		extLink := filepath.Join(scratchDir, "linked.txt")
		if err := os.Link(outsideFile, extLink); err != nil {
			t.Fatal(err)
		}

		err = MigrateScratchDir(scratchDir, uid, gid, 0o770)
		if err == nil || !strings.Contains(err.Error(), "hard-linked") {
			t.Fatalf("expected external hard-link error, got %v", err)
		}
		info, err := os.Lstat(outsideFile)
		if err != nil {
			t.Fatalf("lstat outsideFile: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("outsideFile perm mutated through hard link: %04o, want 0600", info.Mode().Perm())
		}
		assertPathOwner(t, outsideFile, origOutsideUID, origOutsideGID)
	})

	t.Run("accepts two in-tree hard links in one directory without ctime churn", func(t *testing.T) {
		scratchDir := t.TempDir()
		link1 := filepath.Join(scratchDir, "link1.txt")
		link2 := filepath.Join(scratchDir, "link2.txt")
		if err := os.WriteFile(link1, []byte("shared-data"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(link1, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(link1, link2); err != nil {
			t.Fatal(err)
		}

		if err := MigrateScratchDir(scratchDir, uid, gid, 0o770); err != nil {
			t.Fatalf("MigrateScratchDir with in-tree hard links in same dir: %v", err)
		}
		info1, err := os.Lstat(link1)
		if err != nil {
			t.Fatalf("lstat link1: %v", err)
		}
		info2, err := os.Lstat(link2)
		if err != nil {
			t.Fatalf("lstat link2: %v", err)
		}
		if info1.Mode().Perm() != 0o660 || info2.Mode().Perm() != 0o660 {
			t.Fatalf("hard link perms = (%04o, %04o), want (0660, 0660)", info1.Mode().Perm(), info2.Mode().Perm())
		}
		st1 := info1.Sys().(*syscall.Stat_t)
		st2 := info2.Sys().(*syscall.Stat_t)
		if st1.Ino != st2.Ino || st1.Nlink != 2 {
			t.Fatalf("expected preserved 2-link inode, got ino=(%d,%d) nlink=%d", st1.Ino, st2.Ino, st1.Nlink)
		}
	})

	t.Run("rejects external hard link created after open before mutating mode or owner", func(t *testing.T) {
		scratchDir := t.TempDir()
		outsideDir := t.TempDir()
		target := filepath.Join(scratchDir, "target.txt")
		if err := os.WriteFile(target, []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(target, 0o600); err != nil {
			t.Fatal(err)
		}
		outsideLink := filepath.Join(outsideDir, "escaped-link.txt")
		targetKey := pathInodeKey(t, target)

		linked := false
		fchownCalled := false
		fchmodCalled := false
		err := migrateScratchDirWithHooks(scratchDir, 999, 998, 0o770, scratchMigrateHooks{
			afterOpen: func(relPath string) {
				if relPath == "target.txt" && !linked {
					linked = true
					if err := os.Link(target, outsideLink); err != nil {
						t.Errorf("create external hard link: %v", err)
					}
				}
			},
			ownerOf: func(st *syscall.Stat_t) (int, int) {
				if (inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}) == targetKey {
					return 1000, 1000
				}
				return 999, 998
			},
			fchown: func(fd, wantUID, wantGID int) error {
				var st syscall.Stat_t
				if err := syscall.Fstat(fd, &st); err != nil {
					return err
				}
				if (inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}) == targetKey {
					fchownCalled = true
				}
				return nil
			},
			fchmod: func(fd int, mode uint32) error {
				var st syscall.Stat_t
				if err := syscall.Fstat(fd, &st); err != nil {
					return err
				}
				if (inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}) == targetKey {
					fchmodCalled = true
				}
				return syscall.Fchmod(fd, mode)
			},
		})
		if err == nil || !strings.Contains(err.Error(), "hard-linked") {
			t.Fatalf("expected external hard-link error on concurrent link after open, got %v", err)
		}
		if !linked {
			t.Fatal("expected afterOpen hook to create external hard link")
		}
		if fchownCalled || fchmodCalled {
			t.Fatalf("expected no mutation on externally linked file (fchown=%v fchmod=%v)", fchownCalled, fchmodCalled)
		}
		info, err := os.Lstat(outsideLink)
		if err != nil {
			t.Fatalf("lstat outsideLink: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("outsideLink perm mutated to %04o, want 0600", info.Mode().Perm())
		}
		assertPathOwner(t, outsideLink, uid, gid)
	})

	t.Run("rejects two internal hard links when one is moved outside scratch tree before mutation", func(t *testing.T) {
		scratchDir := t.TempDir()
		outsideDir := t.TempDir()
		link1 := filepath.Join(scratchDir, "link1.txt")
		link2 := filepath.Join(scratchDir, "link2.txt")
		if err := os.WriteFile(link1, []byte("shared-secret"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(link1, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(link1, link2); err != nil {
			t.Fatal(err)
		}
		movedOutside := filepath.Join(outsideDir, "moved-outside.txt")
		sharedKey := pathInodeKey(t, link1)

		moved := false
		fchownCalled := false
		fchmodCalled := false
		err := migrateScratchDirWithHooks(scratchDir, 999, 998, 0o770, scratchMigrateHooks{
			afterOpen: func(relPath string) {
				if moved {
					return
				}
				switch relPath {
				case "link1.txt":
					moved = true
					if err := os.Rename(link2, movedOutside); err != nil {
						t.Errorf("move link2 outside scratch tree: %v", err)
					}
				case "link2.txt":
					moved = true
					if err := os.Rename(link1, movedOutside); err != nil {
						t.Errorf("move link1 outside scratch tree: %v", err)
					}
				}
			},
			ownerOf: func(st *syscall.Stat_t) (int, int) {
				if (inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}) == sharedKey {
					return 1000, 1000
				}
				return 999, 998
			},
			fchown: func(fd, wantUID, wantGID int) error {
				var st syscall.Stat_t
				if err := syscall.Fstat(fd, &st); err != nil {
					return err
				}
				if (inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}) == sharedKey {
					fchownCalled = true
				}
				return nil
			},
			fchmod: func(fd int, mode uint32) error {
				var st syscall.Stat_t
				if err := syscall.Fstat(fd, &st); err != nil {
					return err
				}
				if (inodeKey{dev: uint64(st.Dev), ino: uint64(st.Ino)}) == sharedKey {
					fchmodCalled = true
				}
				return syscall.Fchmod(fd, mode)
			},
		})
		if err == nil || !strings.Contains(err.Error(), "hard-linked") {
			t.Fatalf("expected hard-linked error when one internal link moved outside scratch tree, got %v", err)
		}
		if !moved {
			t.Fatal("expected afterOpen hook to move sibling hard link outside scratch tree")
		}
		if fchownCalled || fchmodCalled {
			t.Fatalf("expected no mutation on moved hard-linked inode (fchown=%v fchmod=%v)", fchownCalled, fchmodCalled)
		}
		info, err := os.Lstat(movedOutside)
		if err != nil {
			t.Fatalf("lstat movedOutside: %v", err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Fatalf("movedOutside perm mutated to %04o, want 0600", info.Mode().Perm())
		}
		assertPathOwner(t, movedOutside, uid, gid)
	})

	t.Run("accepts two in-tree hard links across subdirectories", func(t *testing.T) {
		scratchDir := t.TempDir()
		sub1 := filepath.Join(scratchDir, "sub1")
		sub2 := filepath.Join(scratchDir, "sub2")
		if err := os.Mkdir(sub1, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(sub2, 0o700); err != nil {
			t.Fatal(err)
		}
		link1 := filepath.Join(sub1, "a.txt")
		link2 := filepath.Join(sub2, "b.txt")
		if err := os.WriteFile(link1, []byte("cross-dir"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(link1, link2); err != nil {
			t.Fatal(err)
		}

		if err := MigrateScratchDir(scratchDir, uid, gid, 0o770); err != nil {
			t.Fatalf("MigrateScratchDir with cross-subdir in-tree hard links: %v", err)
		}
		for _, p := range []string{link1, link2} {
			info, err := os.Lstat(p)
			if err != nil {
				t.Fatalf("lstat %s: %v", p, err)
			}
			if info.Mode().Perm() != 0o660 {
				t.Fatalf("%s perm = %04o, want 0660", p, info.Mode().Perm())
			}
		}
	})
}

func TestMigrateScratchDirDowngradeRevokesGroupWrite(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()
	scratchDir := t.TempDir()
	subDir := filepath.Join(scratchDir, "nested")
	if err := os.Mkdir(subDir, 0o700); err != nil {
		t.Fatal(err)
	}
	fileGroupRW := filepath.Join(subDir, "shared.txt")
	fileWorldR := filepath.Join(subDir, "world.txt")
	fileExec := filepath.Join(subDir, "run.sh")
	for _, f := range []struct {
		path string
		mode os.FileMode
	}{
		{fileGroupRW, 0o600},
		{fileWorldR, 0o644},
		{fileExec, 0o755},
	} {
		if err := os.WriteFile(f.path, []byte("x"), f.mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(f.path, f.mode); err != nil {
			t.Fatal(err)
		}
	}

	// First populate as a group-writable shared 0770 volume.
	if err := MigrateScratchDir(scratchDir, uid, gid, 0o770); err != nil {
		t.Fatalf("initial 0770 migration: %v", err)
	}
	checkSetgid := fsSupportsSetgid(t)
	assertSharedDirMode(t, scratchDir, checkSetgid)
	assertSharedDirMode(t, subDir, checkSetgid)
	if info, err := os.Stat(fileGroupRW); err != nil {
		t.Fatalf("stat fileGroupRW after 0770: %v", err)
	} else if info.Mode().Perm() != 0o660 {
		t.Fatalf("fileGroupRW after 0770 = %04o, want 0660", info.Mode().Perm())
	}
	if info, err := os.Stat(fileWorldR); err != nil {
		t.Fatalf("stat fileWorldR after 0770: %v", err)
	} else if info.Mode().Perm() != 0o664 {
		t.Fatalf("fileWorldR after 0770 = %04o, want 0664", info.Mode().Perm())
	}
	if info, err := os.Stat(fileExec); err != nil {
		t.Fatalf("stat fileExec after 0770: %v", err)
	} else if info.Mode().Perm() != 0o775 {
		t.Fatalf("fileExec after 0770 = %04o, want 0775", info.Mode().Perm())
	}

	// Downgrade to 2750 (group read-only + setgid): group-write and world bits must be stripped recursively.
	if err := MigrateScratchDir(scratchDir, uid, gid, os.ModeSetgid|0o750); err != nil {
		t.Fatalf("downgrade 0770 -> 2750 migration: %v", err)
	}
	for _, d := range []string{scratchDir, subDir} {
		info, err := os.Stat(d)
		if err != nil {
			t.Fatalf("stat %s: %v", d, err)
		}
		if info.Mode().Perm() != 0o750 {
			t.Fatalf("%s perm after 2750 downgrade = %04o, want 0750", d, info.Mode().Perm())
		}
		if checkSetgid && info.Mode()&os.ModeSetgid == 0 {
			t.Fatalf("%s mode after 2750 downgrade = %v, want setgid bit", d, info.Mode())
		}
	}
	for _, tc := range []struct {
		path string
		want os.FileMode
	}{
		{fileGroupRW, 0o640},
		{fileWorldR, 0o640},
		{fileExec, 0o750},
	} {
		info, err := os.Stat(tc.path)
		if err != nil {
			t.Fatalf("stat %s: %v", tc.path, err)
		}
		if info.Mode().Perm() != tc.want {
			t.Fatalf("%s perm after 2750 downgrade = %04o, want %04o", tc.path, info.Mode().Perm(), tc.want)
		}
	}
}

func TestMigrateScratchDirRejectsFIFOWithoutBlocking(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()

	t.Run("migration root FIFO fails immediately", func(t *testing.T) {
		fifoRoot := filepath.Join(t.TempDir(), "root.fifo")
		if err := syscall.Mkfifo(fifoRoot, 0o600); err != nil {
			t.Fatalf("mkfifo %s: %v", fifoRoot, err)
		}
		done := make(chan error, 1)
		go func() {
			done <- MigrateScratchDir(fifoRoot, uid, gid, 0o770)
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("expected FIFO migration root to fail")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("MigrateScratchDir blocked on FIFO root")
		}

		// Also verify root-only CLI spec rejects FIFO root immediately.
		rootSpec := fmt.Sprintf("%s:%d:%d:0755:root", fifoRoot, uid, gid)
		doneRoot := make(chan error, 1)
		go func() {
			doneRoot <- RunScratchMigrationCLI([]string{rootSpec})
		}()
		select {
		case err := <-doneRoot:
			if err == nil {
				t.Fatal("expected root-only CLI migration on FIFO root to fail")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("RunScratchMigrationCLI blocked on FIFO root")
		}
	})

	t.Run("nested FIFO is skipped without blocking", func(t *testing.T) {
		dir := t.TempDir()
		nestedFIFO := filepath.Join(dir, "pipe.fifo")
		if err := syscall.Mkfifo(nestedFIFO, 0o600); err != nil {
			t.Fatalf("mkfifo %s: %v", nestedFIFO, err)
		}
		normalFile := filepath.Join(dir, "ok.txt")
		if err := os.WriteFile(normalFile, []byte("ok"), 0o600); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() {
			done <- MigrateScratchDir(dir, uid, gid, 0o770)
		}()
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("MigrateScratchDir with nested FIFO failed: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("MigrateScratchDir blocked on nested FIFO")
		}
		if info, err := os.Lstat(normalFile); err != nil {
			t.Fatalf("lstat normalFile: %v", err)
		} else if info.Mode().Perm() != 0o660 {
			t.Fatalf("normalFile perm = %04o, want 0660", info.Mode().Perm())
		}
		if info, err := os.Lstat(nestedFIFO); err != nil {
			t.Fatalf("lstat nestedFIFO: %v", err)
		} else if info.Mode().Perm() != 0o600 {
			t.Fatalf("nestedFIFO perm mutated = %04o, want 0600", info.Mode().Perm())
		}
	})
}

func TestPrepareScratchVolumesInvalidatesRecreatedVolumeOnLaterVolumeError(t *testing.T) {
	d := newFakeDocker()
	fullVolA, err := ScratchVolumeName("4242", "vol-a")
	if err != nil {
		t.Fatal(err)
	}
	fullVolB, err := ScratchVolumeName("4242", "vol-b")
	if err != nil {
		t.Fatal(err)
	}

	helperRuns := 0
	failGetVolB := false
	failPostCreateGetVolA := false
	createdVolA := false
	var helperBinds [][]string
	d.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodGet && reqPath == "/volumes/"+fullVolB && failGetVolB {
			return &DockerResponse{Status: 500, Body: "transient volume B inspect error"}, true, nil
		}
		if method == http.MethodGet && reqPath == "/volumes/"+fullVolA && failPostCreateGetVolA && createdVolA {
			failPostCreateGetVolA = false
			return &DockerResponse{Status: 500, Body: "transient post-create inspect error"}, true, nil
		}
		if method == http.MethodPost && reqPath == "/volumes/create" {
			m := body.(map[string]any)
			name := m["Name"].(string)
			vol := map[string]any{
				"Name":       name,
				"Driver":     m["Driver"],
				"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
				"Labels":     m["Labels"],
				"Options":    map[string]any{},
			}
			d.mu.Lock()
			d.volumes[name] = vol
			d.mu.Unlock()
			if name == fullVolA {
				createdVolA = true
			}
			return &DockerResponse{Status: 201, Body: vol}, true, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasPrefix(reqPath, "/containers/create") {
			helperRuns++
			cfg := body.(map[string]any)
			binds := cfg["HostConfig"].(map[string]any)["Binds"].([]string)
			helperBinds = append(helperBinds, append([]string(nil), binds...))
		}
		return nil, false, nil
	}
	assertHelperTargetedBoth := func(runIdx int) {
		t.Helper()
		if runIdx >= len(helperBinds) {
			t.Fatalf("missing helper run %d (have %d)", runIdx, len(helperBinds))
		}
		binds := helperBinds[runIdx]
		hasA, hasB := false, false
		for _, b := range binds {
			if b == fullVolA+":/scratch-0" {
				hasA = true
			}
			if b == fullVolB+":/scratch-1" {
				hasB = true
			}
		}
		if !hasA || !hasB {
			t.Fatalf("helper run %d binds = %v, want both %s:/scratch-0 and %s:/scratch-1", runIdx, binds, fullVolA, fullVolB)
		}
	}

	cache := &ScratchPermissionCache{}
	input := PrepareScratchInput{
		Engine:    d,
		Image:     "sha256:agent",
		VMID:      "4242",
		StateRoot: "/srv/octogee",
		Names:     []string{"vol-a", "vol-b"},
		VolumeOwners: map[string]ScratchOwnerPerm{
			"vol-a": {UID: 1000, GID: 1000, Mode: 0o770},
			"vol-b": {UID: 1000, GID: 1000, Mode: 0o770},
		},
		ReadyCache: cache,
	}

	if err := PrepareScratchVolumes(context.Background(), input); err != nil {
		t.Fatalf("initial PrepareScratchVolumes: %v", err)
	}
	if helperRuns != 1 {
		t.Fatalf("expected 1 helper run initially, got %d", helperRuns)
	}
	if err := PrepareScratchVolumes(context.Background(), input); err != nil {
		t.Fatalf("cached PrepareScratchVolumes: %v", err)
	}
	if helperRuns != 1 {
		t.Fatalf("expected cache hit on second call, got %d helper runs", helperRuns)
	}

	// Delete vol-a so it is recreated, while vol-b transiently fails preparation.
	d.mu.Lock()
	delete(d.volumes, fullVolA)
	d.mu.Unlock()
	failGetVolB = true
	if err := PrepareScratchVolumes(context.Background(), input); err == nil {
		t.Fatal("expected PrepareScratchVolumes to fail when vol-b inspect fails")
	}
	if helperRuns != 1 {
		t.Fatalf("expected helper not to run when vol-b fails, got %d runs", helperRuns)
	}
	d.mu.Lock()
	_, volARecreated := d.volumes[fullVolA]
	d.mu.Unlock()
	if !volARecreated {
		t.Fatal("expected vol-a to have been recreated before vol-b failed")
	}

	// Next call sees both volumes already existing: vol-a must NOT take a stale cache hit.
	failGetVolB = false
	if err := PrepareScratchVolumes(context.Background(), input); err != nil {
		t.Fatalf("retry PrepareScratchVolumes after vol-b recovers: %v", err)
	}
	if helperRuns != 2 {
		t.Fatalf("expected recreated vol-a to miss cache and re-run helper, got %d helper runs", helperRuns)
	}
	assertHelperTargetedBoth(1)

	// Also verify immediate invalidation when vol-a is recreated and its own post-create inspect fails.
	d.mu.Lock()
	delete(d.volumes, fullVolA)
	d.mu.Unlock()
	createdVolA = false
	failPostCreateGetVolA = true
	if err := PrepareScratchVolumes(context.Background(), input); err == nil {
		t.Fatal("expected PrepareScratchVolumes to fail on transient post-create inspect error")
	}
	if err := PrepareScratchVolumes(context.Background(), input); err != nil {
		t.Fatalf("retry PrepareScratchVolumes after post-create inspect error: %v", err)
	}
	if helperRuns != 3 {
		t.Fatalf("expected recreated vol-a after post-create inspect failure to re-run helper, got %d helper runs", helperRuns)
	}
	assertHelperTargetedBoth(2)
}

func TestMigrateScratchDirDetectsRootReplacementDuringTraversal(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()

	t.Run("rejects root renamed and replaced during traversal without marking replacement migrated", func(t *testing.T) {
		parent := t.TempDir()
		rootDir := filepath.Join(parent, "root")
		movedDir := filepath.Join(parent, "moved-old-root")
		replacementDir := filepath.Join(parent, "replacement-stage")

		if err := os.Mkdir(rootDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rootDir, "seed.txt"), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(replacementDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(replacementDir, "fresh.txt"), []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}

		replaced := false
		err := migrateScratchDirWithHook(rootDir, uid, gid, 0o770, func(relPath string) {
			if relPath == "seed.txt" && !replaced {
				replaced = true
				if err := os.Rename(rootDir, movedDir); err != nil {
					t.Errorf("rename old root away: %v", err)
					return
				}
				if err := os.Rename(replacementDir, rootDir); err != nil {
					t.Errorf("rename replacement root into place: %v", err)
				}
			}
		})
		if err == nil || !strings.Contains(err.Error(), "replaced") {
			t.Fatalf("expected root replacement error, got %v", err)
		}
		if !replaced {
			t.Fatal("expected hook to replace rootDir during traversal")
		}
		if info, err := os.Lstat(rootDir); err != nil {
			t.Fatalf("lstat replacement rootDir: %v", err)
		} else if info.Mode().Perm() != 0o700 {
			t.Fatalf("replacement rootDir perm = %04o, want 0700", info.Mode().Perm())
		}
		if info, err := os.Lstat(filepath.Join(rootDir, "fresh.txt")); err != nil {
			t.Fatalf("lstat replacement fresh.txt: %v", err)
		} else if info.Mode().Perm() != 0o600 {
			t.Fatalf("replacement fresh.txt perm = %04o, want 0600", info.Mode().Perm())
		}
	})

	t.Run("PrepareScratchVolumes does not cache readiness when root is replaced during migration", func(t *testing.T) {
		parent := t.TempDir()
		rootDir := filepath.Join(parent, "root")
		movedDir := filepath.Join(parent, "moved-old-root")
		replacementDir := filepath.Join(parent, "replacement-stage")

		if err := os.Mkdir(rootDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(rootDir, "seed.txt"), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(replacementDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(replacementDir, "fresh.txt"), []byte("new"), 0o600); err != nil {
			t.Fatal(err)
		}

		d := newFakeDocker()
		helperRuns := 0
		replaceOnFirstRun := true
		d.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
			if method == http.MethodPost && reqPath == "/volumes/create" {
				m := body.(map[string]any)
				name := m["Name"].(string)
				d.mu.Lock()
				d.volumes[name] = map[string]any{
					"Name":       name,
					"Driver":     m["Driver"],
					"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
					"Labels":     m["Labels"],
					"Options":    map[string]any{},
				}
				d.mu.Unlock()
				return &DockerResponse{Status: 201, Body: d.volumes[name]}, true, nil
			}
			if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasPrefix(reqPath, "/containers/create") {
				helperRuns++
				return nil, false, nil
			}
			if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasSuffix(reqPath, "/wait") {
				var hook func(string)
				if replaceOnFirstRun {
					replaceOnFirstRun = false
					hook = func(relPath string) {
						if relPath == "seed.txt" {
							_ = os.Rename(rootDir, movedDir)
							_ = os.Rename(replacementDir, rootDir)
						}
					}
				}
				code := 0
				if err := migrateScratchDirWithHook(rootDir, uid, gid, 0o770, hook); err != nil {
					code = 1
				}
				return &DockerResponse{Status: 200, Body: map[string]any{"StatusCode": code}}, true, nil
			}
			return nil, false, nil
		}

		cache := &ScratchPermissionCache{}
		input := PrepareScratchInput{
			Engine:    d,
			Image:     "sha256:agent",
			VMID:      "4242",
			StateRoot: "/srv/octogee",
			Names:     []string{"builder-cache"},
			VolumeOwners: map[string]ScratchOwnerPerm{
				"builder-cache": {UID: uid, GID: gid, Mode: 0o770},
			},
			ReadyCache: cache,
		}
		if err := PrepareScratchVolumes(context.Background(), input); err == nil {
			t.Fatal("expected PrepareScratchVolumes to fail when root is replaced during migration")
		}
		if helperRuns != 1 {
			t.Fatalf("expected 1 helper run on initial failed attempt, got %d", helperRuns)
		}

		// Subsequent call must NOT hit ReadyCache and must migrate the replacement tree.
		if err := PrepareScratchVolumes(context.Background(), input); err != nil {
			t.Fatalf("retry PrepareScratchVolumes on replacement tree: %v", err)
		}
		if helperRuns != 2 {
			t.Fatalf("expected 2 helper runs after failed root replacement, got %d", helperRuns)
		}
		assertSharedDirMode(t, rootDir, fsSupportsSetgid(t))
		if info, err := os.Lstat(filepath.Join(rootDir, "fresh.txt")); err != nil {
			t.Fatalf("lstat migrated fresh.txt: %v", err)
		} else if info.Mode().Perm() != 0o660 {
			t.Fatalf("migrated fresh.txt perm = %04o, want 0660", info.Mode().Perm())
		}

		// Once converged, readiness is cached.
		if err := PrepareScratchVolumes(context.Background(), input); err != nil {
			t.Fatalf("cached PrepareScratchVolumes: %v", err)
		}
		if helperRuns != 2 {
			t.Fatalf("expected cache hit after convergence, got %d helper runs", helperRuns)
		}
	})
}

func TestScratchMigrationRejectsInvalidUIDGIDBounds(t *testing.T) {
	// Boundary values valid on both 32-bit and 64-bit platforms.
	for _, spec := range []string{
		"/scratch-0:0:0:0755",
		fmt.Sprintf("/scratch-0:%d:%d:0755", math.MaxInt32, math.MaxInt32),
	} {
		if _, err := parseScratchMigrationSpec(spec); err != nil {
			t.Fatalf("expected valid spec %q to parse, got %v", spec, err)
		}
	}

	// Negative IDs, 4294967295 (0xffffffff = unchanged in chown), and >= 4294967296 (truncates to 0)
	// must be rejected on all architectures.
	invalidSpecs := []string{
		"/scratch-0:-1:1000:0755",
		"/scratch-0:1000:-1:0755",
		"/scratch-0:4294967295:1000:0755",
		"/scratch-0:1000:4294967295:0755",
		"/scratch-0:4294967296:1000:0755",
		"/scratch-0:1000:4294967296:0755",
	}
	for _, spec := range invalidSpecs {
		if _, err := parseScratchMigrationSpec(spec); err == nil {
			t.Fatalf("expected parseScratchMigrationSpec(%q) to fail", spec)
		}
	}

	// Verify MigrateScratchDir and RunScratchMigrationCLI reject out-of-bounds UID/GID
	// BEFORE modifying any files.
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "untouched.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(file, 0o600); err != nil {
		t.Fatal(err)
	}
	uid, gid := os.Getuid(), os.Getgid()
	for _, tc := range []struct {
		name     string
		uid, gid int
	}{
		{"negative uid", -1, gid},
		{"negative gid", uid, -1},
	} {
		if err := MigrateScratchDir(dir, tc.uid, tc.gid, 0o770); err == nil {
			t.Fatalf("expected MigrateScratchDir(%s) to fail", tc.name)
		}
		if err := RunScratchMigrationCLI([]string{fmt.Sprintf("%s:%d:%d:0770", dir, tc.uid, tc.gid)}); err == nil {
			t.Fatalf("expected RunScratchMigrationCLI(%s) to fail", tc.name)
		}
		if info, err := os.Lstat(dir); err != nil {
			t.Fatalf("lstat dir after %s: %v", tc.name, err)
		} else if info.Mode().Perm() != 0o700 {
			t.Fatalf("dir perm modified after rejected %s: %04o", tc.name, info.Mode().Perm())
		}
		if info, err := os.Lstat(file); err != nil {
			t.Fatalf("lstat file after %s: %v", tc.name, err)
		} else if info.Mode().Perm() != 0o600 {
			t.Fatalf("file perm modified after rejected %s: %04o", tc.name, info.Mode().Perm())
		}
	}
	for _, rawSpec := range []string{
		fmt.Sprintf("%s:4294967295:%d:0770", dir, gid),
		fmt.Sprintf("%s:%d:4294967295:0770", dir, uid),
		fmt.Sprintf("%s:4294967296:%d:0770", dir, gid),
		fmt.Sprintf("%s:%d:4294967296:0770", dir, uid),
	} {
		if err := RunScratchMigrationCLI([]string{rawSpec}); err == nil {
			t.Fatalf("expected RunScratchMigrationCLI(%q) to fail", rawSpec)
		}
		if info, err := os.Lstat(file); err != nil {
			t.Fatalf("lstat file after %q: %v", rawSpec, err)
		} else if info.Mode().Perm() != 0o600 {
			t.Fatalf("file perm modified after rejected %q: %04o", rawSpec, info.Mode().Perm())
		}
	}

	// Verify RunScratchMigrationCLI validates all specs before migrating the first directory.
	secondDir := t.TempDir()
	err := RunScratchMigrationCLI([]string{
		fmt.Sprintf("%s:%d:%d:0770", dir, uid, gid),
		fmt.Sprintf("%s:4294967296:%d:0770", secondDir, gid),
	})
	if err == nil {
		t.Fatal("expected RunScratchMigrationCLI to fail when second spec has invalid uid 4294967296")
	}
	if info, err := os.Lstat(file); err != nil {
		t.Fatalf("lstat file after multi-spec rejection: %v", err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("first dir file mutated before invalid second spec rejected: %04o", info.Mode().Perm())
	}

	// Verify PrepareScratchVolumes rejects negative VolumeOwners before touching Docker.
	d := newFakeDocker()
	dockerCalls := 0
	d.override = func(_ context.Context, _, _ string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
		dockerCalls++
		return nil, false, nil
	}
	for _, badOwner := range []ScratchOwnerPerm{
		{UID: -1, GID: 1000, Mode: 0o770},
		{UID: 1000, GID: -1, Mode: 0o770},
	} {
		err := PrepareScratchVolumes(context.Background(), PrepareScratchInput{
			Engine:       d,
			Image:        "sha256:agent",
			VMID:         "4242",
			StateRoot:    "/srv/octogee",
			Names:        []string{"builder-cache"},
			VolumeOwners: map[string]ScratchOwnerPerm{"builder-cache": badOwner},
		})
		if err == nil {
			t.Fatalf("expected PrepareScratchVolumes(%+v) to reject negative id", badOwner)
		}
	}
	if dockerCalls != 0 {
		t.Fatalf("expected 0 Docker API calls on negative UID/GID, got %d", dockerCalls)
	}
}

func TestPrepareScratchVolumesLegacyRootOnlyAndMountedMigrationBinary(t *testing.T) {
	d := newFakeDocker()
	var helperConfigs []map[string]any
	d.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodPost && reqPath == "/volumes/create" {
			m := body.(map[string]any)
			name := m["Name"].(string)
			d.mu.Lock()
			d.volumes[name] = map[string]any{
				"Name":       name,
				"Driver":     m["Driver"],
				"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
				"Labels":     m["Labels"],
				"Options":    map[string]any{},
			}
			d.mu.Unlock()
			return &DockerResponse{Status: 201, Body: d.volumes[name]}, true, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasPrefix(reqPath, "/containers/create") {
			helperConfigs = append(helperConfigs, body.(map[string]any))
		}
		return nil, false, nil
	}

	// (a) Root-only preparation without VolumeOwners uses the legacy POSIX shell command
	// so workload/legacy helper images lacking vm-gateway-agent work without bind-mounting it.
	err := PrepareScratchVolumes(context.Background(), PrepareScratchInput{
		Engine:    d,
		Image:     "legacy-gateway:old",
		VMID:      "4242",
		StateRoot: "/srv/octogee",
		Names:     []string{"builder-cache"},
	})
	if err != nil {
		t.Fatalf("legacy root-only PrepareScratchVolumes: %v", err)
	}
	if len(helperConfigs) != 1 {
		t.Fatalf("expected 1 helper config, got %d", len(helperConfigs))
	}
	legacyEntry := helperConfigs[0]["Entrypoint"].([]string)
	if len(legacyEntry) < 5 || legacyEntry[0] != "sh" || legacyEntry[1] != "-euc" || legacyEntry[4] != "/scratch-0" {
		t.Fatalf("expected legacy sh root-only entrypoint, got %v", legacyEntry)
	}
	for _, arg := range legacyEntry {
		if strings.Contains(arg, "migrate-scratch") || strings.Contains(arg, "octogee-vm-gateway-agent") {
			t.Fatalf("legacy root-only entrypoint unexpectedly depends on migration binary: %v", legacyEntry)
		}
	}
	legacyBinds := helperConfigs[0]["HostConfig"].(map[string]any)["Binds"].([]string)
	if len(legacyBinds) != 1 || strings.Contains(legacyBinds[0], scratchMigrateContainerPath) {
		t.Fatalf("expected only volume bind in legacy root-only mode, got %v", legacyBinds)
	}

	// Execute the legacy shell script against a real temp dir (substituting current uid:gid)
	// and verify only the root directory mode changes while nested files stay untouched.
	rootDir := t.TempDir()
	if err := os.Chmod(rootDir, 0o700); err != nil {
		t.Fatal(err)
	}
	nestedFile := filepath.Join(rootDir, "private.txt")
	if err := os.WriteFile(nestedFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(nestedFile, 0o600); err != nil {
		t.Fatal(err)
	}
	localScript := strings.ReplaceAll(legacyEntry[2], "1000:1000", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()))
	cmd := exec.Command(legacyEntry[0], legacyEntry[1], localScript, legacyEntry[3], rootDir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("legacy root-only shell command failed: %v (%s)", err, string(out))
	}
	if info, err := os.Lstat(rootDir); err != nil {
		t.Fatalf("lstat rootDir: %v", err)
	} else if info.Mode().Perm() != 0o755 {
		t.Fatalf("rootDir perm = %04o, want 0755", info.Mode().Perm())
	}
	if info, err := os.Lstat(nestedFile); err != nil {
		t.Fatalf("lstat nestedFile: %v", err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("nestedFile perm mutated by legacy root-only helper = %04o, want 0600", info.Mode().Perm())
	}

	// Multi-volume failure propagation: when chown fails on the first target and the last
	// target is valid, the legacy shell loop must exit nonzero immediately (must NOT swallow
	// chown failure on the left of && under POSIX errexit).
	missingFirstDir := filepath.Join(t.TempDir(), "missing-vol-1")
	validSecondDir := t.TempDir()
	if err := os.Chmod(validSecondDir, 0o700); err != nil {
		t.Fatal(err)
	}
	failCmd := exec.Command(legacyEntry[0], legacyEntry[1], localScript, legacyEntry[3], missingFirstDir, validSecondDir)
	if out, err := failCmd.CombinedOutput(); err == nil {
		t.Fatalf("expected legacy shell script to exit nonzero when first volume chown fails (output=%q)", string(out))
	}
	if info, err := os.Lstat(validSecondDir); err != nil {
		t.Fatalf("lstat validSecondDir: %v", err)
	} else if info.Mode().Perm() != 0o700 {
		t.Fatalf("validSecondDir perm = %04o after first volume failed, want untouched 0700", info.Mode().Perm())
	}

	// (b) Custom VolumeOwners bind-mounts the host migration executable read-only at
	// /.octogee-migrate-scratch:ro and invokes /.octogee-migrate-scratch --migrate-scratch.
	hostBin := "/opt/octogee/bin/octogee-vm-gateway-agent"
	err = PrepareScratchVolumes(context.Background(), PrepareScratchInput{
		Engine:                  d,
		Image:                   "legacy-gateway:old",
		VMID:                    "4242",
		StateRoot:               "/srv/octogee",
		Names:                   []string{"builder-cache"},
		VolumeOwners:            map[string]ScratchOwnerPerm{"builder-cache": {UID: 999, GID: 998, Mode: 0o770}},
		MigrationBinaryHostPath: hostBin,
	})
	if err != nil {
		t.Fatalf("custom VolumeOwners PrepareScratchVolumes: %v", err)
	}
	if len(helperConfigs) != 2 {
		t.Fatalf("expected 2 helper configs, got %d", len(helperConfigs))
	}
	migEntry := helperConfigs[1]["Entrypoint"].([]string)
	wantMigEntry := []string{scratchMigrateContainerPath, "--migrate-scratch", "/scratch-0:999:998:0770"}
	if !reflect.DeepEqual(migEntry, wantMigEntry) {
		t.Fatalf("migration Entrypoint = %v, want %v", migEntry, wantMigEntry)
	}
	migBinds := helperConfigs[1]["HostConfig"].(map[string]any)["Binds"].([]string)
	wantBinBind := hostBin + ":" + scratchMigrateContainerPath + ":ro"
	foundBinBind := false
	for _, b := range migBinds {
		if b == wantBinBind {
			foundBinBind = true
			break
		}
	}
	if !foundBinBind {
		t.Fatalf("expected bind %q in Binds = %v", wantBinBind, migBinds)
	}

	// Reject invalid MigrationBinaryHostPath values before contacting Docker.
	for _, badPath := range []string{"relative/agent", "/opt/bin:evil/agent"} {
		badDocker := newFakeDocker()
		dockerCalls := 0
		badDocker.override = func(_ context.Context, _, _ string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
			dockerCalls++
			return nil, false, nil
		}
		err := PrepareScratchVolumes(context.Background(), PrepareScratchInput{
			Engine:                  badDocker,
			Image:                   "legacy-gateway:old",
			VMID:                    "4242",
			StateRoot:               "/srv/octogee",
			Names:                   []string{"builder-cache"},
			MigrationBinaryHostPath: badPath,
		})
		if err == nil {
			t.Fatalf("expected invalid MigrationBinaryHostPath %q to fail", badPath)
		}
		if dockerCalls != 0 {
			t.Fatalf("expected 0 Docker requests for invalid MigrationBinaryHostPath %q, got %d", badPath, dockerCalls)
		}
	}
}

func TestPrepareScratchVolumesLockRespectsContextAndPerVMIsolation(t *testing.T) {
	d := newFakeDocker()
	inWaitA := make(chan struct{})
	releaseWaitA := make(chan struct{})
	var closeInWaitA sync.Once
	var closeReleaseWaitA sync.Once
	releaseA := func() {
		closeReleaseWaitA.Do(func() { close(releaseWaitA) })
	}
	t.Cleanup(releaseA)

	sumA := fmt.Sprintf("octogee-scratch-permissions-%s", func() string {
		n, _ := ScratchVolumeName("vm-a", "builder-cache")
		// prefix is octogee-scratch-<16hex>-builder-cache
		parts := strings.Split(n, "-")
		return parts[2]
	}())

	d.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodPost && reqPath == "/volumes/create" {
			m := body.(map[string]any)
			name := m["Name"].(string)
			vol := map[string]any{
				"Name":       name,
				"Driver":     m["Driver"],
				"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
				"Labels":     m["Labels"],
				"Options":    map[string]any{},
			}
			d.mu.Lock()
			d.volumes[name] = vol
			d.mu.Unlock()
			return &DockerResponse{Status: 201, Body: vol}, true, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, sumA) && strings.HasSuffix(reqPath, "/wait") {
			closeInWaitA.Do(func() { close(inWaitA) })
			<-releaseWaitA
			return &DockerResponse{Status: 200, Body: map[string]any{"StatusCode": 0}}, true, nil
		}
		return nil, false, nil
	}

	waiterBlocked := make(chan struct{})
	var closeWaiterBlocked sync.Once
	cache := &ScratchPermissionCache{
		onLockWait: func(vmID string) {
			if vmID == "vm-a" {
				closeWaiterBlocked.Do(func() { close(waiterBlocked) })
			}
		},
	}

	errChA := make(chan error, 1)
	go func() {
		errChA <- PrepareScratchVolumes(context.Background(), PrepareScratchInput{
			Engine:       d,
			Image:        "sha256:agent",
			VMID:         "vm-a",
			StateRoot:    "/srv/octogee",
			Names:        []string{"builder-cache"},
			VolumeOwners: map[string]ScratchOwnerPerm{"builder-cache": {UID: 1000, GID: 1000, Mode: 0o700}},
			ReadyCache:   cache,
		})
	}()

	select {
	case <-inWaitA:
	case err := <-errChA:
		t.Fatalf("vm-a exited before helper wait: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for vm-a to enter helper wait")
	}

	// (a) A waiter for the SAME VM must abort promptly when its context is canceled
	// AFTER registering as blocked on vm-a's held lock.
	cancelCtx, cancelWaiter := context.WithCancel(context.Background())
	defer cancelWaiter()
	errChWaiter := make(chan error, 1)
	go func() {
		errChWaiter <- PrepareScratchVolumes(cancelCtx, PrepareScratchInput{
			Engine:       d,
			Image:        "sha256:agent",
			VMID:         "vm-a",
			StateRoot:    "/srv/octogee",
			Names:        []string{"builder-cache"},
			VolumeOwners: map[string]ScratchOwnerPerm{"builder-cache": {UID: 999, GID: 998, Mode: 0o770}},
			ReadyCache:   cache,
		})
	}()

	select {
	case <-waiterBlocked:
	case err := <-errChWaiter:
		t.Fatalf("same-VM waiter exited before registering as blocked: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for same-VM waiter to register as blocked")
	}
	if got := cache.waiterCount("vm-a"); got != 1 {
		t.Fatalf("expected 1 blocked waiter registered on vm-a before cancel, got %d", got)
	}

	cancelWaiter()
	select {
	case err := <-errChWaiter:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled from canceled waiter, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled waiter remained blocked while vm-a held the lock")
	}
	if got := cache.waiterCount("vm-a"); got != 0 {
		t.Fatalf("expected 0 blocked waiters on vm-a after cancel, got %d", got)
	}

	// (b) A migration for a DIFFERENT VM (vm-b) must NOT be blocked by vm-a holding its lock.
	errChOtherVM := make(chan error, 1)
	go func() {
		errChOtherVM <- PrepareScratchVolumes(context.Background(), PrepareScratchInput{
			Engine:       d,
			Image:        "sha256:agent",
			VMID:         "vm-b",
			StateRoot:    "/srv/octogee",
			Names:        []string{"builder-cache"},
			VolumeOwners: map[string]ScratchOwnerPerm{"builder-cache": {UID: 999, GID: 998, Mode: 0o770}},
			ReadyCache:   cache,
		})
	}()
	select {
	case err := <-errChOtherVM:
		if err != nil {
			t.Fatalf("different-VM migration vm-b failed: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("different-VM migration vm-b was blocked by vm-a")
	}

	releaseA()
	select {
	case err := <-errChA:
		if err != nil {
			t.Fatalf("vm-a failed after release: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for vm-a to finish")
	}

	// Verify idle per-VM lock entries are reclaimed from cache.locks after unlock.
	cache.mu.Lock()
	remainingLocks := len(cache.locks)
	cache.mu.Unlock()
	if remainingLocks != 0 {
		t.Fatalf("expected 0 idle vmLock entries after unlock, got %d", remainingLocks)
	}
}

func TestScratchMigrationPreservesModeSticky(t *testing.T) {
	parsed, err := parseScratchMigrationSpec("/scratch-0:1000:1000:1777")
	if err != nil {
		t.Fatalf("parseScratchMigrationSpec(1777): %v", err)
	}
	wantParsed := scratchMigrationSpec{
		target:    "/scratch-0",
		uid:       1000,
		gid:       1000,
		mode:      os.ModeSticky | 0o777,
		recursive: true,
	}
	if parsed != wantParsed {
		t.Fatalf("parsed = %+v, want %+v", parsed, wantParsed)
	}
	if got := scratchPosixMode(os.ModeSticky | 0o777); got != 0o1777 {
		t.Fatalf("scratchPosixMode(ModeSticky|0777) = %04o, want 1777", got)
	}
	if got := sharedDirRootMode(os.ModeSticky | 0o777); got != 0o3777 {
		t.Fatalf("sharedDirRootMode(ModeSticky|0777) = %04o, want 3777", got)
	}
	if got := sharedDirRootMode(os.ModeSticky | 0o755); got != 0o1755 {
		t.Fatalf("sharedDirRootMode(ModeSticky|0755) = %04o, want 1755", got)
	}

	d := newFakeDocker()
	var helperConfigs []map[string]any
	d.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodPost && reqPath == "/volumes/create" {
			m := body.(map[string]any)
			name := m["Name"].(string)
			d.mu.Lock()
			d.volumes[name] = map[string]any{
				"Name":       name,
				"Driver":     m["Driver"],
				"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
				"Labels":     m["Labels"],
				"Options":    map[string]any{},
			}
			d.mu.Unlock()
			return &DockerResponse{Status: 201, Body: d.volumes[name]}, true, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasPrefix(reqPath, "/containers/create") {
			helperConfigs = append(helperConfigs, body.(map[string]any))
		}
		return nil, false, nil
	}

	cache := &ScratchPermissionCache{}
	run := func(mode os.FileMode) {
		t.Helper()
		err := PrepareScratchVolumes(context.Background(), PrepareScratchInput{
			Engine:    d,
			Image:     "sha256:agent",
			VMID:      "4242",
			StateRoot: "/srv/octogee",
			Names:     []string{"shared-tmp"},
			VolumeOwners: map[string]ScratchOwnerPerm{
				"shared-tmp": {UID: 1000, GID: 1000, Mode: mode},
			},
			ReadyCache: cache,
		})
		if err != nil {
			t.Fatalf("PrepareScratchVolumes(%v): %v", mode, err)
		}
	}

	run(0o777)
	run(os.ModeSticky | 0o777)
	run(os.ModeSticky | 0o777) // cache hit
	if len(helperConfigs) != 2 {
		t.Fatalf("expected 2 helper runs (0777 -> 1777, then cache hit), got %d", len(helperConfigs))
	}
	wantSticky := []string{scratchMigrateImageBinary, "--migrate-scratch", "/scratch-0:1000:1000:1777"}
	if got := helperConfigs[1]["Entrypoint"].([]string); !reflect.DeepEqual(got, wantSticky) {
		t.Fatalf("sticky Entrypoint = %v, want %v", got, wantSticky)
	}

	// Execute the 1777 CLI spec on a real directory and verify sticky bit + 0777 are applied.
	dir := t.TempDir()
	uid, gid := os.Getuid(), os.Getgid()
	localSpec := strings.ReplaceAll(wantSticky[2], "/scratch-0", dir)
	localSpec = strings.ReplaceAll(localSpec, "1000:1000", fmt.Sprintf("%d:%d", uid, gid))
	if err := RunScratchMigrationCLI([]string{localSpec}); err != nil {
		t.Fatalf("RunScratchMigrationCLI(1777): %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if info.Mode().Perm() != 0o777 {
		t.Fatalf("dir perm = %04o, want 0777", info.Mode().Perm())
	}
	if info.Mode()&os.ModeSticky == 0 {
		t.Fatalf("dir mode = %v, want sticky bit (01777)", info.Mode())
	}

	// Verify sticky verification fails when fchmod strips S_ISVTX.
	err = migrateScratchDirWithHooks(dir, uid, gid, os.ModeSticky|0o777, scratchMigrateHooks{
		fchmod: func(fd int, mode uint32) error {
			return syscall.Fchmod(fd, mode&^syscall.S_ISVTX)
		},
	})
	if err == nil || !strings.Contains(err.Error(), "sticky") {
		t.Fatalf("expected sticky preservation error, got %v", err)
	}
}

func TestMigrateScratchDirDetectsFileCreatedDuringVerification(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()

	t.Run("catches and migrates file created mid-verification walk", func(t *testing.T) {
		dir := t.TempDir()
		seed := filepath.Join(dir, "seed.txt")
		if err := os.WriteFile(seed, []byte("seed"), 0o600); err != nil {
			t.Fatal(err)
		}
		late := filepath.Join(dir, "created-during-verify.txt")
		created := false
		err := migrateScratchDirWithHooks(dir, uid, gid, 0o770, scratchMigrateHooks{
			afterVerifyEntry: func(relPath string) {
				if relPath == "seed.txt" && !created {
					created = true
					if err := os.WriteFile(late, []byte("late"), 0o600); err != nil {
						t.Errorf("write late file during verification: %v", err)
					}
					_ = os.Chmod(late, 0o600)
				}
			},
		})
		if err != nil {
			t.Fatalf("migrateScratchDirWithHooks: %v", err)
		}
		if !created {
			t.Fatal("expected afterVerifyEntry hook to create late file during verification")
		}
		info, err := os.Lstat(late)
		if err != nil {
			t.Fatalf("lstat late file: %v", err)
		}
		if info.Mode().Perm() != 0o660 {
			t.Fatalf("late file created during verification perm = %04o, want 0660", info.Mode().Perm())
		}
	})

	t.Run("fails closed when files are continuously created during verification", func(t *testing.T) {
		dir := t.TempDir()
		seed := filepath.Join(dir, "seed.txt")
		if err := os.WriteFile(seed, []byte("seed"), 0o600); err != nil {
			t.Fatal(err)
		}
		seq := 0
		err := migrateScratchDirWithHooks(dir, uid, gid, 0o770, scratchMigrateHooks{
			afterVerifyEntry: func(relPath string) {
				if relPath == "seed.txt" {
					seq++
					p := filepath.Join(dir, fmt.Sprintf("verify-stream-%d.txt", seq))
					_ = os.WriteFile(p, []byte("stream"), 0o600)
					_ = os.Chmod(p, 0o600)
				}
			},
		})
		if err == nil || !strings.Contains(err.Error(), "changed concurrently during migration") {
			t.Fatalf("expected concurrent migration failure when verification keeps observing new files, got %v", err)
		}
		if seq != maxScratchMigrationPasses {
			t.Fatalf("expected %d verification passes before failing closed, got %d", maxScratchMigrationPasses, seq)
		}
	})
}

func TestMigrateScratchDirRejectsTrailingSlashAndNonCanonicalRoot(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()
	targetDir := t.TempDir()
	if err := os.Chmod(targetDir, 0o700); err != nil {
		t.Fatal(err)
	}
	targetFile := filepath.Join(targetDir, "secret.txt")
	if err := os.WriteFile(targetFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(targetFile, 0o600); err != nil {
		t.Fatal(err)
	}

	linkParent := t.TempDir()
	linkPath := filepath.Join(linkParent, "link")
	if err := os.Symlink(targetDir, linkPath); err != nil {
		t.Fatal(err)
	}

	// Also verify a relative path pointing to an EXISTING directory is rejected untouched.
	relParent := t.TempDir()
	relDir := filepath.Join(relParent, "rel-dir")
	if err := os.Mkdir(relDir, 0o700); err != nil {
		t.Fatal(err)
	}
	relFile := filepath.Join(relDir, "keep.txt")
	if err := os.WriteFile(relFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(relFile, 0o600); err != nil {
		t.Fatal(err)
	}
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	if err := os.Chdir(relParent); err != nil {
		t.Fatalf("chdir %s: %v", relParent, err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	badRoots := []string{
		linkPath + "/",
		linkPath + "/.",
		targetDir + "/",
		targetDir + "/.",
		targetDir + "/sub/..",
		"/" + targetDir,
		"/",
		"",
		"rel-dir",
	}
	for _, bad := range badRoots {
		if err := MigrateScratchDir(bad, uid, gid, 0o770); err == nil {
			t.Fatalf("expected MigrateScratchDir(%q) to fail", bad)
		}
		if bad != "" {
			spec := fmt.Sprintf("%s:%d:%d:0770", bad, uid, gid)
			if err := RunScratchMigrationCLI([]string{spec}); err == nil {
				t.Fatalf("expected RunScratchMigrationCLI(%q) to fail", spec)
			}
		}
	}

	// Verify symlink target directory, relative directory, and their nested files were never mutated.
	if info, err := os.Lstat(targetDir); err != nil {
		t.Fatalf("lstat targetDir: %v", err)
	} else if info.Mode().Perm() != 0o700 {
		t.Fatalf("targetDir perm mutated via trailing-slash symlink = %04o, want 0700", info.Mode().Perm())
	}
	if info, err := os.Lstat(targetFile); err != nil {
		t.Fatalf("lstat targetFile: %v", err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("targetFile perm mutated via trailing-slash symlink = %04o, want 0600", info.Mode().Perm())
	}
	if info, err := os.Lstat(relDir); err != nil {
		t.Fatalf("lstat relDir: %v", err)
	} else if info.Mode().Perm() != 0o700 {
		t.Fatalf("relDir perm mutated via relative path = %04o, want 0700", info.Mode().Perm())
	}
	if info, err := os.Lstat(relFile); err != nil {
		t.Fatalf("lstat relFile: %v", err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("relFile perm mutated via relative path = %04o, want 0600", info.Mode().Perm())
	}
}

func TestMigrateScratchDirDetectsNestedFileCreatedInEarlierSubdirDuringVerification(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()

	t.Run("detects and migrates nested file created in already-verified subdir while walking sibling subdir", func(t *testing.T) {
		dir := t.TempDir()
		for _, sub := range []string{"subA", "subB"} {
			subPath := filepath.Join(dir, sub)
			if err := os.Mkdir(subPath, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(subPath, "seed.txt"), []byte("seed"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		var firstVerifiedSub string
		var latePath string
		created := false
		err := migrateScratchDirWithHooks(dir, uid, gid, 0o770, scratchMigrateHooks{
			afterVerifyEntry: func(relPath string) {
				if relPath == "subA" || relPath == "subB" {
					if firstVerifiedSub == "" {
						firstVerifiedSub = relPath
					}
					return
				}
				// Once firstVerifiedSub has already finished verification, create a new
				// private file inside firstVerifiedSub while the sibling subdir is being verified.
				if firstVerifiedSub != "" && !created && !strings.HasPrefix(relPath, firstVerifiedSub+"/") {
					created = true
					latePath = filepath.Join(dir, firstVerifiedSub, "late-nested.txt")
					if err := os.WriteFile(latePath, []byte("late"), 0o600); err != nil {
						t.Errorf("write late-nested.txt: %v", err)
					}
					_ = os.Chmod(latePath, 0o600)
				}
			},
		})
		if err != nil {
			t.Fatalf("migrateScratchDirWithHooks: %v", err)
		}
		if !created || latePath == "" {
			t.Fatalf("expected hook to create late-nested.txt inside %q during sibling verification", firstVerifiedSub)
		}
		info, err := os.Lstat(latePath)
		if err != nil {
			t.Fatalf("lstat %s: %v", latePath, err)
		}
		if info.Mode().Perm() != 0o660 {
			t.Fatalf("%s perm = %04o, want 0660", latePath, info.Mode().Perm())
		}
	})

	t.Run("fails closed when nested files keep appearing in earlier subdir during sibling verification", func(t *testing.T) {
		dir := t.TempDir()
		for _, sub := range []string{"subA", "subB"} {
			subPath := filepath.Join(dir, sub)
			if err := os.Mkdir(subPath, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(subPath, "seed.txt"), []byte("seed"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		var firstVerifiedSub string
		seq := 0
		createdThisPass := 0
		err := migrateScratchDirWithHooks(dir, uid, gid, 0o770, scratchMigrateHooks{
			afterVerifyEntry: func(relPath string) {
				if relPath == "subA" || relPath == "subB" {
					if firstVerifiedSub == "" {
						firstVerifiedSub = relPath
					}
					if relPath != firstVerifiedSub {
						createdThisPass = 0
					}
					return
				}
				if firstVerifiedSub != "" && createdThisPass == 0 && !strings.HasPrefix(relPath, firstVerifiedSub+"/") {
					createdThisPass++
					seq++
					p := filepath.Join(dir, firstVerifiedSub, fmt.Sprintf("late-nested-%d.txt", seq))
					_ = os.WriteFile(p, []byte("late"), 0o600)
					_ = os.Chmod(p, 0o600)
				}
			},
		})
		if err == nil || !strings.Contains(err.Error(), "changed concurrently during migration") {
			t.Fatalf("expected fail-closed concurrent migration error, got %v", err)
		}
		if seq != maxScratchMigrationPasses {
			t.Fatalf("expected %d verification passes before failing closed, got %d", maxScratchMigrationPasses, seq)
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

func TestPrepareScratchVolumesCrossCacheAndNilCacheInvalidation(t *testing.T) {
	d := newFakeDocker()
	var (
		mu       sync.Mutex
		runSpecs []string
	)
	d.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodPost && reqPath == "/volumes/create" {
			m := body.(map[string]any)
			name := m["Name"].(string)
			vol := map[string]any{
				"Name":       name,
				"Driver":     m["Driver"],
				"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
				"Labels":     m["Labels"],
				"Options":    map[string]any{},
			}
			d.mu.Lock()
			d.volumes[name] = vol
			d.mu.Unlock()
			return &DockerResponse{Status: 201, Body: vol}, true, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasPrefix(reqPath, "/containers/create") {
			ep := body.(map[string]any)["Entrypoint"].([]string)
			mu.Lock()
			runSpecs = append(runSpecs, ep[2])
			mu.Unlock()
		}
		return nil, false, nil
	}

	cache1 := &ScratchPermissionCache{}
	cache2 := &ScratchPermissionCache{}
	ownerA := ScratchOwnerPerm{UID: 1000, GID: 1000, Mode: 0o700}
	ownerB := ScratchOwnerPerm{UID: 999, GID: 998, Mode: 0o770}

	run := func(cache *ScratchPermissionCache, owner ScratchOwnerPerm) {
		t.Helper()
		err := PrepareScratchVolumes(context.Background(), PrepareScratchInput{
			Engine:       d,
			Image:        "sha256:agent",
			VMID:         "vm-cross-cache",
			StateRoot:    "/srv/octogee",
			Names:        []string{"builder-cache"},
			VolumeOwners: map[string]ScratchOwnerPerm{"builder-cache": owner},
			ReadyCache:   cache,
		})
		if err != nil {
			t.Fatalf("PrepareScratchVolumes(%+v): %v", owner, err)
		}
	}

	// 1. Caller 1 prepares V for owner A with cache1 -> cached.
	run(cache1, ownerA)
	run(cache1, ownerA)
	if len(runSpecs) != 1 {
		t.Fatalf("expected 1 helper run for cached owner A, got %d (%v)", len(runSpecs), runSpecs)
	}

	// 2. Caller 2 migrates the same volume V to owner B with ReadyCache == nil.
	run(nil, ownerB)
	if len(runSpecs) != 2 {
		t.Fatalf("expected 2 helper runs after nil-cache owner B, got %d (%v)", len(runSpecs), runSpecs)
	}

	// 3. Caller 1 requests owner A again with cache1: MUST detect the intervening migration and re-migrate back to A!
	run(cache1, ownerA)
	if len(runSpecs) != 3 {
		t.Fatalf("expected cache1 to invalidate after nil-cache owner B migration, got %d (%v)", len(runSpecs), runSpecs)
	}

	// 4. Caller 2 migrates V to owner B using a distinct cache2, then Caller 1 requests owner A with cache1 again.
	run(cache2, ownerB)
	run(cache1, ownerA)
	wantSpecs := []string{
		"/scratch-0:1000:1000:0700",
		"/scratch-0:999:998:0770",
		"/scratch-0:1000:1000:0700",
		"/scratch-0:999:998:0770",
		"/scratch-0:1000:1000:0700",
	}
	if !reflect.DeepEqual(runSpecs, wantSpecs) {
		t.Fatalf("runSpecs = %v, want %v", runSpecs, wantSpecs)
	}

	// 5. After re-migrating back to A, repeating A with cache1 hits cache again.
	run(cache1, ownerA)
	if len(runSpecs) != 5 {
		t.Fatalf("expected cache1 hit after re-converging on A, got %d runs", len(runSpecs))
	}
}

func TestPrepareScratchVolumesRevertFromDeclaredOwnerReconcilesDescendants(t *testing.T) {
	stateRoot := t.TempDir()
	volDir := t.TempDir()
	nestedDir := filepath.Join(volDir, "nested")
	if err := os.Mkdir(nestedDir, 0o700); err != nil {
		t.Fatal(err)
	}
	nestedFile := filepath.Join(nestedDir, "artifact.txt")
	if err := os.WriteFile(nestedFile, []byte("data"), 0o600); err != nil {
		t.Fatal(err)
	}

	d := newFakeDocker()
	var helperConfigs []map[string]any
	interruptFirstRun := true
	uid, gid := os.Getuid(), os.Getgid()

	d.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
		if method == http.MethodPost && reqPath == "/volumes/create" {
			m := body.(map[string]any)
			name := m["Name"].(string)
			vol := map[string]any{
				"Name":       name,
				"Driver":     m["Driver"],
				"Mountpoint": "/var/lib/docker/volumes/" + name + "/_data",
				"Labels":     m["Labels"],
				"Options":    map[string]any{},
			}
			d.mu.Lock()
			d.volumes[name] = vol
			d.mu.Unlock()
			return &DockerResponse{Status: 201, Body: vol}, true, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasPrefix(reqPath, "/containers/create") {
			helperConfigs = append(helperConfigs, body.(map[string]any))
			return nil, false, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasSuffix(reqPath, "/wait") {
			if interruptFirstRun {
				interruptFirstRun = false
				// Simulate an interrupted declared-owner migration that mutated descendants
				// (0660/0770) before failing prior to updating the root directory.
				_ = os.Chmod(nestedDir, 0o770)
				_ = os.Chmod(nestedFile, 0o660)
				return &DockerResponse{Status: 200, Body: map[string]any{"StatusCode": 1}}, true, nil
			}
			lastEp := helperConfigs[len(helperConfigs)-1]["Entrypoint"].([]string)
			if len(lastEp) < 3 || lastEp[0] != scratchMigrateImageBinary || lastEp[1] != "--migrate-scratch" {
				return &DockerResponse{Status: 200, Body: map[string]any{"StatusCode": 1}}, true, nil
			}
			localSpec := strings.ReplaceAll(lastEp[2], "/scratch-0", volDir)
			localSpec = strings.ReplaceAll(localSpec, "1000:1000", fmt.Sprintf("%d:%d", uid, gid))
			code := 0
			if err := RunScratchMigrationCLI([]string{localSpec}); err != nil {
				code = 1
			}
			return &DockerResponse{Status: 200, Body: map[string]any{"StatusCode": code}}, true, nil
		}
		return nil, false, nil
	}

	// Step 1: Declared-owner migration starts and is interrupted mid-walk.
	err := PrepareScratchVolumes(context.Background(), PrepareScratchInput{
		Engine:       d,
		Image:        "sha256:agent",
		VMID:         "vm-revert-default",
		StateRoot:    stateRoot,
		Names:        []string{"builder-cache"},
		VolumeOwners: map[string]ScratchOwnerPerm{"builder-cache": {UID: 999, GID: 998, Mode: 0o770}},
		ReadyCache:   &ScratchPermissionCache{},
	})
	if err == nil {
		t.Fatal("expected interrupted declared-owner migration to fail")
	}

	// Simulate an agent restart: wipe in-process state for this mountpoint so durable
	// StateRoot marker must drive recursive reconciliation back to 1000:1000.
	fullName, _ := ScratchVolumeName("vm-revert-default", "builder-cache")
	mp := "/var/lib/docker/volumes/" + fullName + "/_data"
	globalScratchCoord.mu.Lock()
	delete(globalScratchCoord.volumes, mp)
	globalScratchCoord.mu.Unlock()

	// Step 2: Subsequent preparation removes VolumeOwners (reverting to default 1000:1000).
	freshCache := &ScratchPermissionCache{}
	err = PrepareScratchVolumes(context.Background(), PrepareScratchInput{
		Engine:     d,
		Image:      "sha256:agent",
		VMID:       "vm-revert-default",
		StateRoot:  stateRoot,
		Names:      []string{"builder-cache"},
		ReadyCache: freshCache,
	})
	if err != nil {
		t.Fatalf("revert to default PrepareScratchVolumes failed: %v", err)
	}
	if len(helperConfigs) != 2 {
		t.Fatalf("expected 2 helper runs, got %d", len(helperConfigs))
	}
	revertEp := helperConfigs[1]["Entrypoint"].([]string)
	wantRevertEp := []string{scratchMigrateImageBinary, "--migrate-scratch", "/scratch-0:1000:1000:0755"}
	if !reflect.DeepEqual(revertEp, wantRevertEp) {
		t.Fatalf("revert Entrypoint = %v, want recursive %v (no :root)", revertEp, wantRevertEp)
	}

	// Verify descendants were recursively reconciled (group-write stripped: 0660 -> 0640, 0770 -> 0750)
	// and root directory is 0755.
	for _, tc := range []struct {
		path string
		want os.FileMode
	}{
		{volDir, 0o755},
		{nestedDir, 0o750},
		{nestedFile, 0o640},
	} {
		info, err := os.Lstat(tc.path)
		if err != nil {
			t.Fatalf("lstat %s: %v", tc.path, err)
		}
		if info.Mode().Perm() != tc.want {
			t.Fatalf("%s perm after revert = %04o, want %04o", tc.path, info.Mode().Perm(), tc.want)
		}
	}

	// Once reconciled back to default, repeating default hits freshCache.
	if err := PrepareScratchVolumes(context.Background(), PrepareScratchInput{
		Engine:     d,
		Image:      "sha256:agent",
		VMID:       "vm-revert-default",
		StateRoot:  stateRoot,
		Names:      []string{"builder-cache"},
		ReadyCache: freshCache,
	}); err != nil {
		t.Fatalf("cached default PrepareScratchVolumes after revert: %v", err)
	}
	if len(helperConfigs) != 2 {
		t.Fatalf("expected cache hit after default reconciliation, got %d helper runs", len(helperConfigs))
	}
}

func TestMigrateScratchDirRejectsParentMovedOutsideRootBeforeMutation(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()

	for _, hookPoint := range []string{"afterOpen", "beforeMutate"} {
		t.Run("parent moved outside root at "+hookPoint, func(t *testing.T) {
			scratchDir := t.TempDir()
			outsideDir := t.TempDir()
			parentDir := filepath.Join(scratchDir, "moved-parent")
			if err := os.Mkdir(parentDir, 0o700); err != nil {
				t.Fatal(err)
			}
			childFile := filepath.Join(parentDir, "secret.txt")
			if err := os.WriteFile(childFile, []byte("secret"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(childFile, 0o600); err != nil {
				t.Fatal(err)
			}

			escapedParent := filepath.Join(outsideDir, "moved-parent")
			moved := false
			moveOut := func(relPath string) {
				if relPath == "moved-parent/secret.txt" && !moved {
					moved = true
					if err := os.Rename(parentDir, escapedParent); err != nil {
						t.Errorf("rename parent outside root: %v", err)
					}
				}
			}
			hooks := scratchMigrateHooks{}
			if hookPoint == "afterOpen" {
				hooks.afterOpen = moveOut
			} else {
				hooks.beforeMutate = moveOut
			}

			err := migrateScratchDirWithHooks(scratchDir, uid, gid, 0o770, hooks)
			if err == nil || !strings.Contains(err.Error(), "moved outside migration root") {
				t.Fatalf("expected parent-moved error, got %v", err)
			}
			if !moved {
				t.Fatalf("expected %s hook to move parent outside root", hookPoint)
			}

			escapedChild := filepath.Join(escapedParent, "secret.txt")
			if info, err := os.Lstat(escapedChild); err != nil {
				t.Fatalf("lstat escapedChild: %v", err)
			} else if info.Mode().Perm() != 0o600 {
				t.Fatalf("escapedChild perm mutated outside scratch root = %04o, want untouched 0600", info.Mode().Perm())
			}
		})
	}
}

func TestMigrateScratchDirDetectsChmodDuringRecheckVerifiedDirs(t *testing.T) {
	uid, gid := os.Getuid(), os.Getgid()

	t.Run("detects and repairs chmod on earlier subdir during sibling recheck", func(t *testing.T) {
		dir := t.TempDir()
		for _, sub := range []string{"sub-a", "sub-b"} {
			subPath := filepath.Join(dir, sub)
			if err := os.Mkdir(subPath, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(subPath, "file.txt"), []byte("data"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		var firstRechecked string
		chmodded := false
		err := migrateScratchDirWithHooks(dir, uid, gid, 0o770, scratchMigrateHooks{
			afterRecheckDir: func(relDir string) {
				if relDir != "sub-a" && relDir != "sub-b" {
					return
				}
				if firstRechecked == "" {
					firstRechecked = relDir
					return
				}
				// While the second sibling subdir finishes recheck, chmod the file in
				// the already-rechecked first subdir back to 0600 (updating only file
				// ctime/mode, NOT parent directory mtime/ctime or entry list!).
				if relDir != firstRechecked && !chmodded {
					chmodded = true
					if err := os.Chmod(filepath.Join(dir, firstRechecked, "file.txt"), 0o600); err != nil {
						t.Errorf("chmod %s/file.txt: %v", firstRechecked, err)
					}
				}
			},
		})
		if err != nil {
			t.Fatalf("migrateScratchDirWithHooks: %v", err)
		}
		if !chmodded || firstRechecked == "" {
			t.Fatalf("expected afterRecheckDir hook to chmod file in %q", firstRechecked)
		}
		target := filepath.Join(dir, firstRechecked, "file.txt")
		if info, err := os.Lstat(target); err != nil {
			t.Fatalf("lstat %s: %v", target, err)
		} else if info.Mode().Perm() != 0o660 {
			t.Fatalf("%s perm after retry = %04o, want 0660", target, info.Mode().Perm())
		}
	})

	t.Run("fails closed on persistent chmod during sibling recheck", func(t *testing.T) {
		dir := t.TempDir()
		for _, sub := range []string{"sub-a", "sub-b"} {
			subPath := filepath.Join(dir, sub)
			if err := os.Mkdir(subPath, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(subPath, "file.txt"), []byte("data"), 0o600); err != nil {
				t.Fatal(err)
			}
		}

		var firstRechecked string
		chmodCount := 0
		err := migrateScratchDirWithHooks(dir, uid, gid, 0o770, scratchMigrateHooks{
			afterRecheckDir: func(relDir string) {
				if relDir != "sub-a" && relDir != "sub-b" {
					return
				}
				if firstRechecked == "" {
					firstRechecked = relDir
					return
				}
				if relDir != firstRechecked {
					chmodCount++
					_ = os.Chmod(filepath.Join(dir, firstRechecked, "file.txt"), 0o600)
				}
			},
		})
		if err == nil || !strings.Contains(err.Error(), "changed concurrently during migration") {
			t.Fatalf("expected fail-closed concurrent migration error on persistent chmod, got %v", err)
		}
		if chmodCount != maxScratchMigrationPasses {
			t.Fatalf("expected %d recheck passes before failing closed, got %d", maxScratchMigrationPasses, chmodCount)
		}
	})
}

func TestPrepareScratchVolumesUndeclaredRootMismatchStaysRootOnly(t *testing.T) {
	// Verify classification of untouched (0:0 / 1000:1000) vs prior declared-owner roots.
	for _, tc := range []struct {
		name string
		uid  int
		gid  int
		mode uint32
		want bool
	}{
		{name: "fresh-docker-0:0-0755", uid: 0, gid: 0, mode: 0o755, want: false},
		{name: "fresh-docker-0:0-0775", uid: 0, gid: 0, mode: 0o775, want: false},
		{name: "default-1000:1000-0755", uid: 1000, gid: 1000, mode: 0o755, want: false},
		{name: "default-1000:1000-0775", uid: 1000, gid: 1000, mode: 0o775, want: false},
		{name: "legacy-gateway-999:999", uid: 999, gid: 999, mode: 0o700, want: true},
		{name: "legacy-gw-edge-999:998", uid: 999, gid: 998, mode: 0o770, want: true},
		{name: "legacy-shared-999:1999", uid: 999, gid: 1999, mode: 0o770, want: true},
		{name: "legacy-shared-1000:1999", uid: 1000, gid: 1999, mode: 0o770, want: true},
	} {
		if got := scratchRootOwnerNeedsReconcile(tc.uid, tc.gid, tc.mode); got != tc.want {
			t.Fatalf("%s: scratchRootOwnerNeedsReconcile(%d,%d,%04o) = %v, want %v", tc.name, tc.uid, tc.gid, tc.mode, got, tc.want)
		}
	}
	if runtime.GOOS == "linux" && !scratchRootOwnerNeedsReconcile(1000, 1000, 0o2770) {
		t.Fatal("expected Linux setgid 02770 root on 1000:1000 to require recursive reconciliation")
	}
	// Real OS root "/" (owned by 0:0) does not trigger recursive reconciliation yet mismatches 1000:1000.
	if liveMountpointNeedsReconcile("/") {
		t.Fatal("expected untouched 0:0 directory '/' to stay root-only")
	}
	if liveMountpointMatches("/", false, ScratchOwnerPerm{}) {
		t.Fatal("expected 0:0 directory '/' to mismatch undeclared 1000:1000 target")
	}

	// Verify :root CLI spec repairs root mode while leaving nested descendants untouched.
	mp := t.TempDir()
	nested := filepath.Join(mp, "nested.txt")
	if err := os.Chmod(mp, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nested, []byte("keep"), 0o664); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(nested, 0o664); err != nil {
		t.Fatal(err)
	}
	localSpec := fmt.Sprintf("%s:%d:%d:0755:root", mp, os.Getuid(), os.Getgid())
	if err := RunScratchMigrationCLI([]string{localSpec}); err != nil {
		t.Fatalf("RunScratchMigrationCLI(:root): %v", err)
	}
	if info, err := os.Lstat(mp); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("mp perm = %v (err=%v), want 0755", info, err)
	}
	if info, err := os.Lstat(nested); err != nil || info.Mode().Perm() != 0o664 {
		t.Fatalf("nested perm = %v (err=%v), want untouched 0664", info, err)
	}

	// Verify PrepareScratchVolumes uses root-only helper (:root and legacy sh) on untouched undeclared volumes.
	dockerRoot := "/var/lib/docker"
	vmID := "vm-undeclared-root-mismatch"
	fullName, _ := ScratchVolumeName(vmID, "builder-cache")
	volMP := fmt.Sprintf("%s/volumes/%s/_data", dockerRoot, fullName)
	useRealMP := (os.Getuid() == 0 && os.Getgid() == 0) || (os.Getuid() == 1000 && os.Getgid() == 1000)
	if useRealMP {
		dockerRoot = t.TempDir()
		volMP = filepath.Join(dockerRoot, "volumes", fullName, "_data")
		if err := os.MkdirAll(volMP, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(volMP, 0o775); err != nil {
			t.Fatal(err)
		}
	}
	d := newFakeDocker()
	d.volumes[fullName] = map[string]any{
		"Name": fullName, "Driver": "local", "Mountpoint": volMP, "Options": map[string]any{},
		"Labels": map[string]any{"ai.octogee.computer-id": vmID, "ai.octogee.storage": "ephemeral"},
	}
	var entrypoints [][]string
	d.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
		if reqPath == "/info" {
			return &DockerResponse{Status: 200, Body: map[string]any{"DockerRootDir": dockerRoot}}, true, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasPrefix(reqPath, "/containers/create") {
			entrypoints = append(entrypoints, append([]string(nil), body.(map[string]any)["Entrypoint"].([]string)...))
		}
		return nil, false, nil
	}
	cache := &ScratchPermissionCache{}
	if useRealMP {
		cache.Record(map[string]string{vmID + ":" + fullName: fmt.Sprintf("%s@g%d", volMP, globalScratchCoord.generation(volMP))})
	}
	if err := PrepareScratchVolumes(context.Background(), PrepareScratchInput{
		Engine: d, Image: "sha256:agent", VMID: vmID, StateRoot: t.TempDir(),
		Names: []string{"builder-cache"}, MigrationBinaryHostPath: "/opt/octogee/bin/octogee-vm-gateway-agent", ReadyCache: cache,
	}); err != nil {
		t.Fatalf("PrepareScratchVolumes: %v", err)
	}
	wantEp := []string{scratchMigrateContainerPath, "--migrate-scratch", "/scratch-0:1000:1000:0755:root"}
	if len(entrypoints) != 1 || !reflect.DeepEqual(entrypoints[0], wantEp) {
		t.Fatalf("entrypoints = %v, want root-only %v", entrypoints, wantEp)
	}
	if err := PrepareScratchVolumes(context.Background(), PrepareScratchInput{
		Engine: d, Image: "legacy:old", VMID: vmID, StateRoot: t.TempDir(), Names: []string{"builder-cache"}, ReadyCache: &ScratchPermissionCache{},
	}); err != nil {
		t.Fatalf("legacy root-only repair: %v", err)
	}
	if len(entrypoints) != 2 || entrypoints[1][0] != "sh" {
		t.Fatalf("expected legacy sh root-only helper on untouched undeclared volume, got %v", entrypoints)
	}
}

func TestPrepareScratchVolumesLegacyMigratedWithoutMarkerReconcilesRecursively(t *testing.T) {
	dockerRoot := t.TempDir()
	stateRoot := t.TempDir()
	vmID := "vm-legacy-no-marker"
	fullName, _ := ScratchVolumeName(vmID, "builder-cache")
	mp := filepath.Join(dockerRoot, "volumes", fullName, "_data")
	nestedDir := filepath.Join(mp, "sub")
	nestedFile := filepath.Join(nestedDir, "artifact.bin")
	if err := os.MkdirAll(nestedDir, 0o770); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(nestedDir, 0o770); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(nestedFile, []byte("legacy-data"), 0o660); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(nestedFile, 0o660); err != nil {
		t.Fatal(err)
	}
	// Ensure live root reflects a prior declared-owner migration on any host UID:
	// as root, chown to 999:998; as 1000:1000 on Linux, set S_ISGID (02770); on other non-root UIDs (e.g. 501:20, 1001:127)
	// the live UID:GID is already non-default (neither 0:0 nor 1000:1000).
	if os.Geteuid() == 0 {
		if err := os.Chown(mp, 999, 998); err != nil {
			t.Fatal(err)
		}
	} else if os.Getuid() == 1000 && os.Getgid() == 1000 {
		if err := os.Chmod(mp, os.ModeSetgid|0o770); err != nil {
			t.Fatal(err)
		}
	}

	d := newFakeDocker()
	d.volumes[fullName] = map[string]any{
		"Name": fullName, "Driver": "local", "Mountpoint": mp, "Options": map[string]any{},
		"Labels": map[string]any{"ai.octogee.computer-id": vmID, "ai.octogee.storage": "ephemeral"},
	}

	var entrypoints [][]string
	markerExistedBeforeMutate := false
	interruptFirstRun := true
	uid, gid := os.Getuid(), os.Getgid()
	d.override = func(_ context.Context, method, reqPath string, body any, _ map[string]string) (*DockerResponse, bool, error) {
		if reqPath == "/info" {
			return &DockerResponse{Status: 200, Body: map[string]any{"DockerRootDir": dockerRoot}}, true, nil
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasPrefix(reqPath, "/containers/create") {
			entrypoints = append(entrypoints, append([]string(nil), body.(map[string]any)["Entrypoint"].([]string)...))
		}
		if method == http.MethodPost && strings.Contains(reqPath, "octogee-scratch-permissions-") && strings.HasSuffix(reqPath, "/wait") {
			if interruptFirstRun {
				interruptFirstRun = false
				markerExistedBeforeMutate = hasScratchRecursiveMarker(stateRoot, fullName)
				// Simulate an interrupted reconciliation that cleared root setgid / updated root before failing.
				if os.Geteuid() == 0 {
					_ = os.Chown(mp, 1000, 1000)
				}
				_ = os.Chmod(mp, 0o755)
				return &DockerResponse{Status: 200, Body: map[string]any{"StatusCode": 1}}, true, nil
			}
			lastEp := entrypoints[len(entrypoints)-1]
			localSpec := strings.ReplaceAll(lastEp[2], "/scratch-0", mp)
			localSpec = strings.ReplaceAll(localSpec, "1000:1000", fmt.Sprintf("%d:%d", uid, gid))
			code := 0
			if err := RunScratchMigrationCLI([]string{localSpec}); err != nil {
				code = 1
			}
			return &DockerResponse{Status: 200, Body: map[string]any{"StatusCode": code}}, true, nil
		}
		return nil, false, nil
	}

	// Ensure no persistent recursive marker and no in-memory state exist (simulating legacy pre-marker volume across restart).
	if hasScratchRecursiveMarker(stateRoot, fullName) {
		t.Fatal("precondition failed: expected no persistent recursive marker")
	}
	globalScratchCoord.mu.Lock()
	delete(globalScratchCoord.volumes, mp)
	globalScratchCoord.mu.Unlock()

	// Step 1: Undeclared PrepareScratchVolumes sees live non-default root without a marker,
	// persists the migration intent marker BEFORE running the helper, and fails mid-run.
	err := PrepareScratchVolumes(context.Background(), PrepareScratchInput{
		Engine: d, Image: "sha256:agent", VMID: vmID, StateRoot: stateRoot,
		Names: []string{"builder-cache"}, ReadyCache: &ScratchPermissionCache{},
	})
	if err == nil {
		t.Fatal("expected first interrupted reconciliation run to fail")
	}
	if !markerExistedBeforeMutate {
		t.Fatal("expected migration intent marker to be persisted BEFORE helper mutated descendants")
	}
	wantRecursive := []string{scratchMigrateImageBinary, "--migrate-scratch", "/scratch-0:1000:1000:0755"}
	if len(entrypoints) != 1 || !reflect.DeepEqual(entrypoints[0], wantRecursive) {
		t.Fatalf("first entrypoint = %v, want recursive %v", entrypoints, wantRecursive)
	}

	// Step 2: Simulate agent restart (wipe in-memory coordinator & cache);
	// persisted intent marker must still drive recursive reconciliation of descendants.
	globalScratchCoord.mu.Lock()
	delete(globalScratchCoord.volumes, mp)
	globalScratchCoord.mu.Unlock()

	if err := PrepareScratchVolumes(context.Background(), PrepareScratchInput{
		Engine: d, Image: "sha256:agent", VMID: vmID, StateRoot: stateRoot,
		Names: []string{"builder-cache"}, ReadyCache: &ScratchPermissionCache{},
	}); err != nil {
		t.Fatalf("second reconciliation PrepareScratchVolumes: %v", err)
	}
	if len(entrypoints) != 2 || !reflect.DeepEqual(entrypoints[1], wantRecursive) {
		t.Fatalf("second entrypoint = %v, want recursive %v", entrypoints, wantRecursive)
	}
	if hasScratchRecursiveMarker(stateRoot, fullName) {
		t.Fatal("expected recursive marker to be removed after successful reconciliation back to default")
	}
	for _, tc := range []struct {
		path string
		want os.FileMode
	}{
		{mp, 0o755},
		{nestedDir, 0o750},
		{nestedFile, 0o640},
	} {
		info, err := os.Lstat(tc.path)
		if err != nil {
			t.Fatalf("lstat %s: %v", tc.path, err)
		}
		if info.Mode().Perm() != tc.want {
			t.Fatalf("%s perm after recursive revert = %04o, want %04o", tc.path, info.Mode().Perm(), tc.want)
		}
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
