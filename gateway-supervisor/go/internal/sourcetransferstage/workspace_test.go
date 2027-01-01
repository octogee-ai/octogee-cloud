package sourcetransferstage

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestWorkspaceIdentityCustody(t *testing.T) {
	for _, source := range []bool{false, true} {
		name := "target"
		if source {
			name = "source"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			root, err := filepath.EvalSymlinks(t.TempDir())
			check(err)
			ids := []string{"octogee-alice-coach", "octogee-alice-proj-app1-coach", "octogee-alice-proj-app2-coach"}
			p := WorkspacePlan{Root: root, Slug: "alice", Agents: ids, Private: map[string]bool{ids[2]: true}, Current: func(ctx context.Context) error { return ctx.Err() },
				Custody: IdentityCustody{MigrationID: "mig-test", UID: "u1", GatewayID: "shared-a", PodUID: "pod1"}}
			epoch := int64(0)
			if source {
				p.Custody.Epoch = &epoch
			}
			dirs, err := p.paths()
			check(err)
			if dirs[ids[2]] != filepath.Join(root, "customers/alice/.system/project-coaches/app2") {
				t.Fatal(dirs)
			}
			for _, path := range dirs {
				check(os.MkdirAll(path, 0700))
			}
			file := func(i int) string { return filepath.Join(dirs[ids[i]], identityFile) }
			write := func(i int, data string) { t.Helper(); check(os.WriteFile(file(i), []byte(data), 0600)) }
			write(0, "original")
			write(1, "")
			snapshot, err := p.Capture(ctx)
			check(err)
			encoded, err := json.Marshal(snapshot)
			check(err)
			var staged WorkspaceIdentities
			check(json.Unmarshal(encoded, &staged))
			if staged.Files[2].Content != nil || staged.Files[1].Content == nil || *staged.Files[1].Content != "" {
				t.Fatal(string(encoded))
			}
			write(0, "replaced")
			check(os.Remove(file(1)))
			write(2, "created")
			staged.PodUID = "new"
			if err := p.Restore(ctx, staged); err == nil {
				t.Fatal("accepted changed pod")
			}
			staged.PodUID = snapshot.PodUID
			wrong := "0000"
			staged.Files[1].SHA256 = &wrong
			if err := p.Restore(ctx, staged); err == nil {
				t.Fatal("accepted damaged identity")
			}
			raw, err := os.ReadFile(file(0))
			if err != nil || string(raw) != "replaced" {
				t.Fatal("partially restored before verifying roster")
			}
			check(p.Restore(ctx, snapshot))
			check(p.Restore(ctx, snapshot))
			for i, v := range []string{"original", ""} {
				data, err := os.ReadFile(file(i))
				if err != nil || string(data) != v {
					t.Fatal(i, err)
				}
			}
			if _, err := os.Lstat(file(2)); !os.IsNotExist(err) {
				t.Fatal("new identity survived rollback", err)
			}
			for kind, create := range map[string]func() error{
				"symbolic link": func() error { return os.Symlink(file(0), file(2)) },
				"hard link":     func() error { return os.Link(file(0), file(2)) },
				"named pipe":    func() error { return syscall.Mkfifo(file(2), 0600) },
				"oversized file": func() error {
					return errors.Join(os.WriteFile(file(2), nil, 0600), os.Truncate(file(2), identityByteLimit+1))
				},
			} {
				check(create())
				if _, err := p.Capture(ctx); err == nil {
					t.Fatalf("captured a %s as an identity", kind)
				}
				check(os.Remove(file(2)))
			}
			write(1, "modified")
			n := 0
			p.Current = func(context.Context) error {
				n++
				if n == 2 {
					check(os.Rename(dirs[ids[1]], dirs[ids[1]]+"-old"))
					check(os.Mkdir(dirs[ids[1]], 0700))
					write(1, "replacement")
				}
				return nil
			}
			if err := p.Restore(ctx, snapshot); err == nil {
				t.Fatal("restored into a replaced directory")
			}
			raw, err = os.ReadFile(file(1))
			if err != nil || string(raw) != "replacement" {
				t.Fatal("replacement overwritten", err)
			}
		})
	}
}
