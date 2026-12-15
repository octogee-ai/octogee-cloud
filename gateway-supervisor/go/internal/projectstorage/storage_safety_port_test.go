package projectstorage

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

type storageRoots struct {
	home, projects, source string
}

func newStorageRoots(t *testing.T) storageRoots {
	t.Helper()
	root := t.TempDir()
	r := storageRoots{home: filepath.Join(root, "home"), projects: filepath.Join(root, "projects")}
	r.source = filepath.Join(r.home, ".openclaw/customers/alice/projects/demo")
	for _, dir := range []string{r.source, r.projects} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func sameFilesystem(string, string) error { return nil }

func TestProjectStoragePreservesEveryProjectThatHoldsWork(t *testing.T) {
	for kind, written := range map[string]string{
		"file":         "demo/local.txt",
		"git-metadata": "demo/.git/HEAD",
		"asset-state":  ".octogee-state/demo.assets.json",
	} {
		t.Run(kind, func(t *testing.T) {
			r := newStorageRoots(t)
			mustWrite(t, filepath.Join(filepath.Dir(r.source), written), "keep")
			if err := PrepareUserProjectStorage(r.home, r.projects, "alice", sameFilesystem); err != nil {
				t.Fatal(err)
			}
			if info, err := os.Lstat(filepath.Join(r.projects, "projects/demo")); err != nil || !info.IsDir() {
				t.Fatalf("project not preserved: %v", err)
			}
			if got, err := os.ReadFile(filepath.Join(r.projects, "projects", written)); err != nil || string(got) != "keep" {
				t.Fatalf("%s = %q %v", written, got, err)
			}
		})
	}
}

func TestProjectStorageRefusesSymlinksAndForeignStateWithoutTouchingTheirTargets(t *testing.T) {
	for _, tc := range []struct {
		name       string
		copiedLink string
		prepare    func(t *testing.T, r storageRoots, foreign string)
	}{
		{"a symlinked project", "projects/demo", func(t *testing.T, r storageRoots, foreign string) {
			if err := os.RemoveAll(r.source); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(foreign, r.source); err != nil {
				t.Fatal(err)
			}
		}},
		{"a symlinked git directory", "projects/demo/.git", func(t *testing.T, r storageRoots, foreign string) {
			if err := os.Symlink(foreign, filepath.Join(r.source, ".git")); err != nil {
				t.Fatal(err)
			}
		}},
		{"a symlinked projects root", "", func(t *testing.T, r storageRoots, foreign string) {
			root := filepath.Dir(r.source)
			if err := os.RemoveAll(root); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(foreign, root); err != nil {
				t.Fatal(err)
			}
		}},
		{"a mount owned by another user", "", func(t *testing.T, r storageRoots, _ string) {
			mustWrite(t, filepath.Join(r.projects, ".octogee-storage.json"), `{"version":1,"slug":"bob"}`)
		}},
		{"an unverified mount holding work", "", func(t *testing.T, r storageRoots, _ string) {
			mustWrite(t, filepath.Join(r.projects, "demo/local.txt"), "keep")
		}},
		{"a file masquerading as the recovery directory", "", func(t *testing.T, r storageRoots, _ string) {
			mustWrite(t, filepath.Join(r.projects, "lost+found"), "existing work")
		}},
		{"a symlink masquerading as the recovery directory", "", func(t *testing.T, r storageRoots, _ string) {
			if err := os.Symlink(r.home, filepath.Join(r.projects, "lost+found")); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newStorageRoots(t)
			foreign := filepath.Join(t.TempDir(), "foreign")
			if err := os.MkdirAll(foreign, 0o755); err != nil {
				t.Fatal(err)
			}
			tc.prepare(t, r, foreign)
			before, _ := os.ReadDir(r.projects)
			if err := PrepareUserProjectStorage(r.home, r.projects, "alice", sameFilesystem); err == nil {
				t.Fatal("prepared storage over unsafe state")
			}
			if entries, _ := os.ReadDir(foreign); len(entries) != 0 {
				t.Fatalf("wrote into the symlink target: %v", entries)
			}
			after, _ := os.ReadDir(r.projects)
			names := func(es []os.DirEntry) []string {
				var out []string
				for _, e := range es {
					out = append(out, e.Name())
				}
				return out
			}
			if tc.copiedLink != "" {
				if info, err := os.Lstat(filepath.Join(r.projects, tc.copiedLink)); err != nil || info.Mode()&os.ModeSymlink == 0 {
					t.Fatalf("%s was not kept as the symlink it was: %v", tc.copiedLink, err)
				}
				return
			}
			if !slices.Equal(names(before), names(after)) {
				t.Fatalf("mount changed from %v to %v", names(before), names(after))
			}
		})
	}
}

func TestProjectStorageInitializesAVolumeAroundItsRecoveryDirectory(t *testing.T) {
	r := newStorageRoots(t)
	mustWrite(t, filepath.Join(r.projects, "lost+found/recovered-file"), "filesystem recovery data")
	if err := PrepareUserProjectStorage(r.home, r.projects, "alice", sameFilesystem); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(r.projects, "lost+found/recovered-file")); err != nil || string(got) != "filesystem recovery data" {
		t.Fatalf("recovery data %q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(r.projects, ".octogee-storage.json")); err != nil {
		t.Fatal(err)
	}
}
