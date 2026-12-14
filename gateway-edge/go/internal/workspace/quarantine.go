package workspace

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

var (
	renameCheckout   = os.Rename
	copyCheckoutFile = copyRegularCheckoutFile
)

const maxQuarantineCopyPasses = 8

func replaceQuarantinedCheckout(ctx context.Context, dest, staging, quarantine string) error {
	err := renameCheckout(dest, quarantine)
	if err != nil && !errors.Is(err, syscall.EXDEV) {
		return err
	}
	if err == nil {
		return os.Rename(staging, dest)
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	retired := filepath.Join(filepath.Dir(dest), "."+filepath.Base(dest)+"-retired-"+hex.EncodeToString(suffix[:]))
	if err := os.Rename(dest, retired); err != nil {
		return err
	}
	if err := os.Rename(staging, dest); err != nil {
		return errors.Join(err, os.Rename(retired, dest))
	}
	if err := copyCheckoutUntilStable(ctx, retired, quarantine); err != nil {
		return errors.Join(err, os.RemoveAll(quarantine))
	}
	return os.RemoveAll(retired)
}

type copiedEntry struct {
	mode    fs.FileMode
	size    int64
	modTime time.Time
	link    string
}

func copyCheckoutUntilStable(ctx context.Context, source, target string) error {
	if err := os.Mkdir(target, 0o700); err != nil {
		return err
	}
	copied := make(map[string]copiedEntry)
	for pass := 0; pass < maxQuarantineCopyPasses; pass++ {
		changed, err := copyCheckoutPass(ctx, source, target, copied)
		if err != nil {
			return err
		}
		if !changed {
			return nil
		}
	}
	return errors.New("checkout kept changing while it was quarantined")
}

func copyCheckoutPass(ctx context.Context, source, target string, copied map[string]copiedEntry) (bool, error) {
	changed := false
	err := filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(source, path)
		if err != nil || rel == "." {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		current := copiedEntry{mode: info.Mode()}
		if info.Mode()&fs.ModeSymlink != 0 {
			if current.link, err = os.Readlink(path); err != nil {
				return err
			}
		} else if info.Mode().IsRegular() {
			current.size, current.modTime = info.Size(), info.ModTime()
		}
		if previous, ok := copied[rel]; ok && previous.mode == current.mode && previous.size == current.size &&
			previous.modTime.Equal(current.modTime) && previous.link == current.link {
			return nil
		}
		dest := filepath.Join(target, rel)
		if _, ok := copied[rel]; ok && !info.IsDir() {
			if err := os.Remove(dest); err != nil {
				return err
			}
		}
		if err := copyCheckoutEntry(ctx, path, dest, rel, info, current.link, copied); err != nil {
			return err
		}
		copied[rel] = current
		changed = true
		return nil
	})
	return changed, err
}

func copyCheckoutEntry(ctx context.Context, path, dest, rel string, info fs.FileInfo, link string, copied map[string]copiedEntry) error {
	switch mode := info.Mode(); {
	case mode.IsDir():
		if _, ok := copied[rel]; ok {
			return os.Chmod(dest, mode.Perm())
		}
		return os.Mkdir(dest, mode.Perm())
	case mode&fs.ModeSymlink != 0:
		return os.Symlink(link, dest)
	case mode.IsRegular():
		return copyCheckoutFile(ctx, path, dest, info)
	default:
		return fmt.Errorf("checkout quarantine cannot copy %s", rel)
	}
}

func copyRegularCheckoutFile(ctx context.Context, source, target string, info fs.FileInfo) error {
	in, err := os.OpenFile(source, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(out, contextReader{ctx: ctx, reader: in})
	if err := errors.Join(copyErr, out.Close()); err != nil {
		return err
	}
	if err := os.Chmod(target, info.Mode().Perm()); err != nil {
		return err
	}
	return os.Chtimes(target, info.ModTime(), info.ModTime())
}

type contextReader struct {
	ctx    context.Context
	reader io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.reader.Read(p)
}
