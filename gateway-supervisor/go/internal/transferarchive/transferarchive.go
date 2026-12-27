package transferarchive

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
)

const CopyBufferSize = 256 * 1024

func zstdConcurrency() int {
	n := runtime.GOMAXPROCS(0)
	if n < 1 {
		return 1
	}
	if n > 4 {
		return 4
	}
	return n
}

type Source struct {
	Cwd  string
	Path string
}

type ExportOptions struct {
	Root     string
	Sources  []Source
	Exclude  func(relPath string, info os.FileInfo) bool
	MaxBytes int64
	MaxFiles int
}

type ExportStats struct {
	Files        int
	FileBytes    int64
	ArchiveBytes int64
	SHA256       string
}

type RestoreOptions struct {
	DestDir        string
	MaxBytes       int64
	MaxFiles       int
	ExpectedSHA256 string
}

type RestoreStats struct {
	Files        int
	Bytes        int64
	ArchiveBytes int64
	SHA256       string
}

type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}

func validateCleanRelPath(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, '\x00') || strings.Contains(raw, "\\") || strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("invalid archive path %q", raw)
	}
	parts := strings.Split(strings.TrimSuffix(raw, "/"), "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", fmt.Errorf("invalid archive path %q", raw)
		}
	}
	cleaned := path.Clean(strings.Join(parts, "/"))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", fmt.Errorf("invalid archive path %q", raw)
	}
	return cleaned, nil
}

func ensureRealDirChain(root string, rel string) (string, error) {
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	if filepath.Clean(realRoot) != filepath.Clean(root) {
		return "", fmt.Errorf("archive root %q is not canonical", root)
	}
	rootInfo, err := os.Lstat(realRoot)
	if err != nil {
		return "", err
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return "", fmt.Errorf("archive root %q is not a directory", root)
	}
	cur := realRoot
	parts := strings.Split(rel, "/")
	for i, part := range parts {
		cur = filepath.Join(cur, part)
		info, err := os.Lstat(cur)
		if err != nil {
			return "", err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("archive source path contains symlink %q", cur)
		}
		if i < len(parts)-1 && !info.IsDir() {
			return "", fmt.Errorf("archive source ancestor is not a directory %q", cur)
		}
	}
	return cur, nil
}

func openRegularNoFollow(filePath string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(filePath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("unsupported non-regular file %q", filePath)
	}
	return f, info, nil
}

func Export(ctx context.Context, w io.Writer, opts ExportOptions) (ExportStats, error) {
	if len(opts.Sources) == 0 {
		return ExportStats{}, errors.New("no archive sources provided")
	}
	var canonicalRoot string
	if opts.Root != "" {
		r, err := filepath.EvalSymlinks(opts.Root)
		if err != nil {
			return ExportStats{}, err
		}
		if filepath.Clean(r) != filepath.Clean(opts.Root) {
			return ExportStats{}, errors.New("archive root is not canonical")
		}
		canonicalRoot = r
	}

	digest := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(w, digest)}
	zw, err := zstd.NewWriter(cw, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(zstdConcurrency()))
	if err != nil {
		return ExportStats{}, err
	}
	tw := tar.NewWriter(zw)

	buf := make([]byte, CopyBufferSize)
	seen := make(map[string]struct{})
	var stats ExportStats
	entries := 0

	var writeEntry func(absPath, relPath string) error
	writeEntry = func(absPath, relPath string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		info, err := os.Lstat(absPath)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("symlinks are not permitted in archive: %s", relPath)
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported file type in archive: %s", relPath)
		}
		if opts.Exclude != nil && opts.Exclude(relPath, info) {
			return nil
		}
		if _, dup := seen[relPath]; dup {
			return nil
		}
		seen[relPath] = struct{}{}

		entries++
		if opts.MaxFiles > 0 && entries > opts.MaxFiles {
			return errors.New("archive export exceeds entry limit")
		}

		if info.IsDir() {
			hdr, err := tar.FileInfoHeader(info, "")
			if err != nil {
				return err
			}
			hdr.Name = relPath + "/"
			hdr.Format = tar.FormatPAX
			if err := tw.WriteHeader(hdr); err != nil {
				return err
			}
			dirEntries, err := os.ReadDir(absPath)
			if err != nil {
				return err
			}
			sort.Slice(dirEntries, func(i, j int) bool {
				return dirEntries[i].Name() < dirEntries[j].Name()
			})
			for _, child := range dirEntries {
				if err := writeEntry(filepath.Join(absPath, child.Name()), relPath+"/"+child.Name()); err != nil {
					return err
				}
			}
			return nil
		}

		f, openedInfo, err := openRegularNoFollow(absPath)
		if err != nil {
			return err
		}
		defer f.Close()

		size := openedInfo.Size()
		if opts.MaxBytes > 0 && stats.FileBytes+size > opts.MaxBytes {
			return errors.New("archive export exceeds byte limit")
		}
		hdr, err := tar.FileInfoHeader(openedInfo, "")
		if err != nil {
			return err
		}
		hdr.Name = relPath
		hdr.Size = size
		hdr.Format = tar.FormatPAX
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		written, err := io.CopyBuffer(tw, io.LimitReader(f, size+1), buf)
		if err != nil {
			return err
		}
		if written != size {
			return fmt.Errorf("archive file %s changed during export", relPath)
		}
		stats.Files++
		stats.FileBytes += written
		return nil
	}

	for _, src := range opts.Sources {
		if canonicalRoot != "" && filepath.Clean(src.Cwd) != canonicalRoot {
			_ = tw.Close()
			_ = zw.Close()
			return ExportStats{}, fmt.Errorf("archive source cwd %q does not match root", src.Cwd)
		}
		rel, err := validateCleanRelPath(filepath.ToSlash(src.Path))
		if err != nil {
			_ = tw.Close()
			_ = zw.Close()
			return ExportStats{}, err
		}
		abs, err := ensureRealDirChain(src.Cwd, rel)
		if err != nil {
			_ = tw.Close()
			_ = zw.Close()
			return ExportStats{}, err
		}
		if err := writeEntry(abs, rel); err != nil {
			_ = tw.Close()
			_ = zw.Close()
			return ExportStats{}, err
		}
	}

	if err := tw.Close(); err != nil {
		_ = zw.Close()
		return ExportStats{}, err
	}
	if err := zw.Close(); err != nil {
		return ExportStats{}, err
	}
	stats.ArchiveBytes = cw.n
	stats.SHA256 = hex.EncodeToString(digest.Sum(nil))
	return stats, nil
}

type dirMeta struct {
	absPath string
	mode    fs.FileMode
	modTime time.Time
}

func ensureSafeParentDirs(realDest, rel string, seenDirs map[string]struct{}) (string, error) {
	parts := strings.Split(rel, "/")
	cur := realDest
	for _, part := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, part)
		if _, ok := seenDirs[cur]; ok {
			continue
		}
		info, err := os.Lstat(cur)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return "", err
			}
			if mkErr := os.Mkdir(cur, 0o700); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return "", mkErr
			}
			info, err = os.Lstat(cur)
			if err != nil {
				return "", err
			}
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", fmt.Errorf("archive target parent is not a real directory: %s", cur)
		}
		seenDirs[cur] = struct{}{}
	}
	return filepath.Join(cur, parts[len(parts)-1]), nil
}

func Restore(ctx context.Context, r io.Reader, opts RestoreOptions) (RestoreStats, error) {
	if opts.DestDir == "" {
		return RestoreStats{}, errors.New("destination directory is required")
	}
	if err := os.MkdirAll(opts.DestDir, 0o700); err != nil {
		return RestoreStats{}, err
	}
	realDest, err := filepath.EvalSymlinks(opts.DestDir)
	if err != nil {
		return RestoreStats{}, err
	}
	destInfo, err := os.Lstat(realDest)
	if err != nil {
		return RestoreStats{}, err
	}
	if destInfo.Mode()&os.ModeSymlink != 0 || !destInfo.IsDir() {
		return RestoreStats{}, errors.New("destination is not a directory")
	}

	digest := sha256.New()
	cr := &countingReader{r: io.TeeReader(r, digest)}
	zw, err := zstd.NewReader(cr, zstd.WithDecoderConcurrency(zstdConcurrency()))
	if err != nil {
		return RestoreStats{}, err
	}
	defer zw.Close()

	tr := tar.NewReader(zw)
	buf := make([]byte, CopyBufferSize)
	var stats RestoreStats
	var dirs []dirMeta
	seenDirs := map[string]struct{}{realDest: {}}
	entries := 0

	for {
		if err := ctx.Err(); err != nil {
			return RestoreStats{}, err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return RestoreStats{}, err
		}

		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeGNULongName || hdr.Typeflag == tar.TypeGNULongLink {
			continue
		}
		if hdr.Typeflag != tar.TypeDir && hdr.Typeflag != tar.TypeReg {
			return RestoreStats{}, fmt.Errorf("unsupported tar entry type %q for %q", hdr.Typeflag, hdr.Name)
		}

		entries++
		if opts.MaxFiles > 0 && entries > opts.MaxFiles {
			return RestoreStats{}, errors.New("archive restore exceeds entry limit")
		}

		cleaned, err := validateCleanRelPath(hdr.Name)
		if err != nil {
			return RestoreStats{}, err
		}
		target, err := ensureSafeParentDirs(realDest, cleaned, seenDirs)
		if err != nil {
			return RestoreStats{}, err
		}
		relCheck, err := filepath.Rel(realDest, target)
		if err != nil || relCheck == "." || relCheck == ".." || strings.HasPrefix(relCheck, ".."+string(filepath.Separator)) {
			return RestoreStats{}, fmt.Errorf("archive path escapes destination: %q", hdr.Name)
		}

		if hdr.Typeflag == tar.TypeDir {
			if info, err := os.Lstat(target); err == nil {
				if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
					return RestoreStats{}, fmt.Errorf("archive directory collides with non-directory: %s", cleaned)
				}
			} else if errors.Is(err, os.ErrNotExist) {
				if err := os.Mkdir(target, 0o700); err != nil {
					return RestoreStats{}, err
				}
			} else {
				return RestoreStats{}, err
			}
			seenDirs[target] = struct{}{}
			dirs = append(dirs, dirMeta{
				absPath: target,
				mode:    fs.FileMode(hdr.Mode) & 0o777,
				modTime: hdr.ModTime,
			})
			continue
		}

		if hdr.Size < 0 {
			return RestoreStats{}, fmt.Errorf("invalid negative size for %s", cleaned)
		}
		if opts.MaxBytes > 0 && stats.Bytes+hdr.Size > opts.MaxBytes {
			return RestoreStats{}, errors.New("archive restore exceeds byte limit")
		}

		if info, err := os.Lstat(target); err == nil {
			if info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
				return RestoreStats{}, fmt.Errorf("cannot overwrite non-regular target %s", cleaned)
			}
			if err := os.Remove(target); err != nil {
				return RestoreStats{}, err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return RestoreStats{}, err
		}

		out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			return RestoreStats{}, err
		}
		limit := hdr.Size + 1
		if opts.MaxBytes > 0 && opts.MaxBytes-stats.Bytes+1 < limit {
			limit = opts.MaxBytes - stats.Bytes + 1
		}
		written, copyErr := io.CopyBuffer(out, io.LimitReader(tr, limit), buf)
		closeErr := out.Close()
		if copyErr != nil {
			_ = os.Remove(target)
			return RestoreStats{}, copyErr
		}
		if closeErr != nil {
			_ = os.Remove(target)
			return RestoreStats{}, closeErr
		}
		if opts.MaxBytes > 0 && stats.Bytes+written > opts.MaxBytes {
			_ = os.Remove(target)
			return RestoreStats{}, errors.New("archive restore exceeds byte limit")
		}
		if written != hdr.Size {
			_ = os.Remove(target)
			return RestoreStats{}, fmt.Errorf("archive entry %s truncated", cleaned)
		}
		if err := os.Chmod(target, fs.FileMode(hdr.Mode)&0o777); err != nil {
			return RestoreStats{}, err
		}
		if !hdr.ModTime.IsZero() {
			_ = os.Chtimes(target, hdr.ModTime, hdr.ModTime)
		}
		stats.Files++
		stats.Bytes += written
	}

	if _, err := io.CopyBuffer(io.Discard, zw, buf); err != nil {
		return RestoreStats{}, err
	}

	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		if err := os.Chmod(d.absPath, d.mode); err != nil {
			return RestoreStats{}, err
		}
		if !d.modTime.IsZero() {
			_ = os.Chtimes(d.absPath, d.modTime, d.modTime)
		}
	}

	stats.ArchiveBytes = cr.n
	stats.SHA256 = hex.EncodeToString(digest.Sum(nil))
	if opts.ExpectedSHA256 != "" && !strings.EqualFold(stats.SHA256, opts.ExpectedSHA256) {
		return RestoreStats{}, fmt.Errorf("archive sha256 mismatch: got %s want %s", stats.SHA256, opts.ExpectedSHA256)
	}
	return stats, nil
}
