package main

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
)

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
	wantCaps := []string{"CHOWN", "FOWNER", "DAC_READ_SEARCH"}
	if !reflect.DeepEqual(caps, wantCaps) {
		t.Fatalf("CapAdd = %v, want %v", caps, wantCaps)
	}
	entry999 := cfg999["Entrypoint"].([]string)
	if len(entry999) != 3 || entry999[0] != "sh" || entry999[1] != "-ec" {
		t.Fatalf("unexpected Entrypoint: %v", entry999)
	}
	if !strings.Contains(entry999[2], "find /scratch-0 -xdev ! -type l -exec chown -h 999:999 {} +") ||
		!strings.Contains(entry999[2], "chmod 0700 /scratch-0") {
		t.Fatalf("unexpected recursive migration command: %q", entry999[2])
	}

	// Reusing the volume as shared (999:998, 0770) must invalidate cache and repair group bits on nested entries.
	run(ScratchOwnerPerm{UID: 999, GID: 998, Mode: 0o770})
	if len(helperConfigs) != 3 {
		t.Fatalf("expected owner change 999:999->999:998 to re-run helper, got %d", len(helperConfigs))
	}
	entryShared := helperConfigs[2]["Entrypoint"].([]string)[2]
	if !strings.Contains(entryShared, "chown -h 999:998 {} +") ||
		!strings.Contains(entryShared, "chmod 0770 /scratch-0") ||
		!strings.Contains(entryShared, "chmod g+rwX {} +") ||
		!strings.Contains(entryShared, "chmod g+r {} +") {
		t.Fatalf("unexpected shared migration command: %q", entryShared)
	}

	// Execute the generated shell command against a real temp directory containing a private dir,
	// private file, and external symlink (substituting current uid:gid for non-root test execution).
	scratchDir := t.TempDir()
	outsideFile := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outsideFile, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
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

	localCmd := strings.ReplaceAll(entryShared, "/scratch-0", scratchDir)
	localCmd = strings.ReplaceAll(localCmd, "999:998", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()))
	if out, err := exec.Command("sh", "-ec", localCmd).CombinedOutput(); err != nil {
		t.Fatalf("migration command failed: %v\noutput: %s\ncmd: %s", err, out, localCmd)
	}
	if info, err := os.Stat(privDir); err != nil {
		t.Fatalf("stat privDir: %v", err)
	} else if info.Mode().Perm() != 0o770 {
		t.Fatalf("privDir perm = %04o, want 0770", info.Mode().Perm())
	}
	if info, err := os.Stat(privFile); err != nil {
		t.Fatalf("stat privFile: %v", err)
	} else if info.Mode().Perm() != 0o640 {
		t.Fatalf("privFile perm = %04o, want 0640", info.Mode().Perm())
	}
	if info, err := os.Stat(outsideFile); err != nil {
		t.Fatalf("stat outsideFile: %v", err)
	} else if info.Mode().Perm() != 0o600 {
		t.Fatalf("outsideFile perm changed via symlink: %04o, want 0600", info.Mode().Perm())
	}
}
