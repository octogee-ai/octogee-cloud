//go:build amd64 || arm64

package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestScratchMigrationRejectsInvalid64BitUIDGIDBounds(t *testing.T) {
	// 4294967294 (math.MaxUint32-1) is the largest valid 32-bit Linux UID/GID.
	maxValidSpec := fmt.Sprintf("/scratch-0:%d:%d:0755", uint64(math.MaxUint32-1), uint64(math.MaxUint32-1))
	parsed, err := parseScratchMigrationSpec(maxValidSpec)
	if err != nil {
		t.Fatalf("expected valid max 32-bit spec %q to parse, got %v", maxValidSpec, err)
	}
	if parsed.uid != math.MaxUint32-1 || parsed.gid != math.MaxUint32-1 {
		t.Fatalf("parsed uid:gid = %d:%d, want %d:%d", parsed.uid, parsed.gid, math.MaxUint32-1, math.MaxUint32-1)
	}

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
		{"maxuint32 uid (4294967295)", math.MaxUint32, gid},
		{"maxuint32 gid (4294967295)", uid, math.MaxUint32},
		{"overflow uid (4294967296)", math.MaxUint32 + 1, gid},
		{"overflow gid (4294967296)", uid, math.MaxUint32 + 1},
	} {
		if err := MigrateScratchDir(dir, tc.uid, tc.gid, 0o770); err == nil {
			t.Fatalf("expected MigrateScratchDir(%s) to fail", tc.name)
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

	d := newFakeDocker()
	dockerCalls := 0
	d.override = func(_ context.Context, _, _ string, _ any, _ map[string]string) (*DockerResponse, bool, error) {
		dockerCalls++
		return nil, false, nil
	}
	for _, badOwner := range []ScratchOwnerPerm{
		{UID: math.MaxUint32, GID: 1000, Mode: 0o770},
		{UID: 1000, GID: math.MaxUint32, Mode: 0o770},
		{UID: math.MaxUint32 + 1, GID: 1000, Mode: 0o770},
		{UID: 1000, GID: math.MaxUint32 + 1, Mode: 0o770},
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
			t.Fatalf("expected PrepareScratchVolumes(%+v) to reject out-of-bounds id", badOwner)
		}
	}
	if dockerCalls != 0 {
		t.Fatalf("expected 0 Docker API calls on out-of-bounds UID/GID, got %d", dockerCalls)
	}
}
