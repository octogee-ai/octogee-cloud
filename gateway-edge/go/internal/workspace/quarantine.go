package workspace

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
)

var (
	renameCheckout   = os.Rename
	copyCheckoutFile = copyRegularCheckoutFile
)

const maxQuarantineCopyPasses = 8

func replaceQuarantinedCheckout(ctx context.Context, logger *logging.Logger, dest, staging, quarantine string) error {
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
	retired := filepath.Join(filepath.Dir(dest), retiredCheckoutPrefix(dest)+hex.EncodeToString(suffix[:]))
	if err := renameCheckout(dest, retired); err != nil {
		return err
	}
	if err := renameCheckout(staging, dest); err != nil {
		if restoreErr := renameCheckout(retired, dest); restoreErr != nil {
			return fmt.Errorf("checkout replacement failed and the previous checkout remains at %s: %w", retired, errors.Join(err, restoreErr))
		}
		return err
	}
	finishRetiredCheckout(ctx, logger, retired, quarantine)
	return nil
}

func retiredCheckoutPrefix(dest string) string {
	return "." + filepath.Base(dest) + "-retired-"
}

var retiredCheckoutSuffix = regexp.MustCompile("^[0-9a-f]{16}$")

func retiredCheckouts(dest string) []string {
	entries, err := os.ReadDir(filepath.Dir(dest))
	if err != nil {
		return nil
	}
	prefix := retiredCheckoutPrefix(dest)
	var out []string
	for _, entry := range entries {
		suffix, ok := strings.CutPrefix(entry.Name(), prefix)
		if ok && entry.IsDir() && retiredCheckoutSuffix.MatchString(suffix) {
			out = append(out, filepath.Join(filepath.Dir(dest), entry.Name()))
		}
	}
	return out
}

func settleRetiredCheckouts(ctx context.Context, logger *logging.Logger, dest, quarantineDir string) {
	for _, retired := range retiredCheckouts(dest) {
		quarantine := filepath.Join(quarantineDir, filepath.Base(dest)+"-"+strings.TrimPrefix(filepath.Base(retired), retiredCheckoutPrefix(dest)))
		if err := os.RemoveAll(quarantine); err != nil {
			logger.Warn("workspace-git: previous checkout left in place", logging.Fields{"path": retired, "message": err.Error()})
			continue
		}
		finishRetiredCheckout(ctx, logger, retired, quarantine)
	}
}

func finishRetiredCheckout(ctx context.Context, logger *logging.Logger, retired, quarantine string) {
	skipped, err := copyCheckoutUntilStable(ctx, retired, quarantine)
	if len(skipped) > 0 {
		logger.Warn("workspace-git: checkout quarantine skipped sockets and pipes", logging.Fields{"path": retired, "skipped": skipped})
	}
	if err == nil {
		err = os.RemoveAll(retired)
	} else {
		err = errors.Join(err, os.RemoveAll(quarantine))
	}
	if err != nil {
		logger.Warn("workspace-git: previous checkout left in place", logging.Fields{"path": retired, "message": err.Error()})
	}
}

type copiedEntry struct {
	mode    fs.FileMode
	size    int64
	modTime time.Time
	link    string
}

func copyCheckoutUntilStable(ctx context.Context, source, target string) ([]string, error) {
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		return nil, err
	}
	if err := os.Mkdir(target, 0o700); err != nil {
		return nil, err
	}
	copied := make(map[string]copiedEntry)
	skipped := make(map[string]bool)
	for pass := 0; pass < maxQuarantineCopyPasses; pass++ {
		changed, err := copyCheckoutPass(ctx, source, target, copied, skipped)
		if err != nil {
			return slices.Sorted(maps.Keys(skipped)), err
		}
		if !changed {
			return slices.Sorted(maps.Keys(skipped)), nil
		}
	}
	return slices.Sorted(maps.Keys(skipped)), errors.New("checkout kept changing while it was quarantined")
}

func copyCheckoutPass(ctx context.Context, source, target string, copied map[string]copiedEntry, skipped map[string]bool) (bool, error) {
	changed := false
	seen := make(map[string]bool, len(copied))
	err := filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			if path != source && errors.Is(err, fs.ErrNotExist) {
				changed = true
				return nil
			}
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(source, path)
		if err != nil || rel == "." {
			return err
		}
		vanished := func(err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				changed = true
				return nil
			}
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return vanished(err)
		}
		current := copiedEntry{mode: info.Mode()}
		if info.Mode()&fs.ModeSymlink != 0 {
			if current.link, err = os.Readlink(path); err != nil {
				return vanished(err)
			}
		} else if info.Mode().IsRegular() {
			current.size, current.modTime = info.Size(), info.ModTime()
		}
		seen[rel] = true
		previous, ok := copied[rel]
		if ok && previous.mode == current.mode && previous.size == current.size &&
			previous.modTime.Equal(current.modTime) && previous.link == current.link {
			return nil
		}
		dest := filepath.Join(target, rel)
		if ok && (!info.IsDir() || previous.mode.Type() != current.mode.Type()) {
			if err := os.RemoveAll(dest); err != nil {
				return err
			}
			for name := range copied {
				if name == rel || strings.HasPrefix(name, rel+string(filepath.Separator)) {
					delete(copied, name)
					delete(skipped, name)
				}
			}
		}
		delete(skipped, rel)
		if info.Mode()&(fs.ModeSocket|fs.ModeNamedPipe) != 0 {
			skipped[rel] = true
		} else if err := copyCheckoutEntry(ctx, path, dest, rel, info, current.link, copied); err != nil {
			return vanished(err)
		}
		copied[rel] = current
		changed = true
		return nil
	})
	if err != nil {
		return changed, err
	}
	for rel := range copied {
		if seen[rel] {
			continue
		}
		if err := os.RemoveAll(filepath.Join(target, rel)); err != nil {
			return changed, err
		}
		delete(copied, rel)
		delete(skipped, rel)
		changed = true
	}
	return changed, nil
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
