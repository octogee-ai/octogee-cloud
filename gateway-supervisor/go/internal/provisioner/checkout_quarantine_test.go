package provisioner

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestQuarantineWalkStaysInsideTheQuarantinedTree(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l := &LifecycleService{OpenClawDir: base}
	outside := filepath.Join(base, "outside")
	if err := os.WriteFile(outside, []byte("x"), 0644); err != nil {
		t.Fatal(err)
	}
	const files = 3000
	for attempt := range 3 {
		src := filepath.Join(base, fmt.Sprintf("tree-%d", attempt))
		objects := filepath.Join(src, "objects")
		if err := os.MkdirAll(objects, 0755); err != nil {
			t.Fatal(err)
		}
		for i := range files {
			if err := os.WriteFile(filepath.Join(objects, fmt.Sprintf("%05d", i)), nil, 0644); err != nil {
				t.Fatal(err)
			}
		}
		writer, err := os.OpenRoot(objects)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			for {
				if _, err := os.Lstat(src); os.IsNotExist(err) {
					break
				}
			}
			for i := files - 1; i >= 0; i-- {
				name := fmt.Sprintf("%05d", i)
				if writer.Remove(name) == nil {
					_ = writer.Symlink(outside, name)
				}
			}
		}()
		err = l.quarantineGitEntry("alice", filepath.Join(base, "workspace.git"), src)
		<-done
		writer.Close()
		if err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(outside); err != nil || info.Mode().Perm() != 0644 {
			t.Fatalf("attempt %d: quarantine changed a file outside its tree through a swapped symlink", attempt)
		}
	}
}
