package homearchive

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/klauspost/compress/zstd"
)

const (
	copyBufferSize       = 256 * 1024
	defaultUploadTimeout = 5 * time.Minute
)

type ArchiveResult struct {
	SizeBytes int64
	SHA256    string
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

func redactURLQuery(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		if idx := strings.IndexAny(raw, "?#"); idx >= 0 {
			return raw[:idx]
		}
		return raw
	}
	u.RawQuery = ""
	u.Fragment = ""
	u.User = nil
	return u.String()
}

func sanitizeHTTPError(err error) error {
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return fmt.Errorf("%s %s: %w", urlErr.Op, redactURLQuery(urlErr.URL), urlErr.Err)
	}
	return err
}

func newValidatedArchiveRequest(ctx context.Context, method, raw string, body io.Reader, client *http.Client) (*http.Request, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("archive URL is required")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, errors.New("invalid archive URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil, fmt.Errorf("unsupported archive URL scheme %q", u.Scheme)
	}
	if u.Host == "" {
		return nil, errors.New("archive URL host is required")
	}
	if u.User != nil {
		return nil, errors.New("archive URL must not contain userinfo")
	}
	if u.Fragment != "" {
		return nil, errors.New("archive URL must not contain a fragment")
	}

	host := strings.ToLower(u.Hostname())
	port := u.Port()
	var baseOrigin string
	switch {
	case scheme == "https" && port == "" && host == "storage.googleapis.com":
		baseOrigin = "https://storage.googleapis.com"
	case scheme == "https" && port == "443" && host == "storage.googleapis.com":
		baseOrigin = "https://storage.googleapis.com:443"
	case client != nil && scheme == "http" && host == "127.0.0.1" && port != "":
		parsedPort, pErr := strconv.Atoi(port)
		if pErr != nil || parsedPort <= 0 || parsedPort > 65535 {
			return nil, errors.New("archive URL port is invalid")
		}
		baseOrigin = fmt.Sprintf("http://127.0.0.1:%d", parsedPort)
	case client != nil && scheme == "http" && host == "::1" && port != "":
		parsedPort, pErr := strconv.Atoi(port)
		if pErr != nil || parsedPort <= 0 || parsedPort > 65535 {
			return nil, errors.New("archive URL port is invalid")
		}
		baseOrigin = fmt.Sprintf("http://[::1]:%d", parsedPort)
	default:
		return nil, fmt.Errorf("disallowed archive URL host %q", host)
	}

	req, err := http.NewRequestWithContext(ctx, method, baseOrigin, body)
	if err != nil {
		return nil, sanitizeHTTPError(err)
	}
	reqPath := u.Path
	if reqPath == "" {
		reqPath = "/"
	} else if !strings.HasPrefix(reqPath, "/") {
		reqPath = "/" + reqPath
	}
	req.URL.Path = reqPath
	req.URL.RawPath = u.RawPath
	req.URL.RawQuery = u.RawQuery
	return req, nil
}

// shouldExcludeRel returns true for transient caches, projected secrets, and
// ephemeral runtime markers that must never be archived into a home snapshot.
func shouldExcludeRel(rel string, absPath string) bool {
	cleaned := path.Clean(rel)
	if cleaned == "." || cleaned == "" {
		return false
	}
	if absPath == "/work/cache" || strings.HasPrefix(absPath, "/work/cache/") {
		return true
	}
	if cleaned == "work/cache" || strings.HasPrefix(cleaned, "work/cache/") {
		return true
	}
	if cleaned == ".openclaw/secrets" || strings.HasPrefix(cleaned, ".openclaw/secrets/") {
		return true
	}
	if cleaned == ".openclaw/prestop-finished" || strings.HasPrefix(cleaned, ".openclaw/prestop-finished/") {
		return true
	}
	if strings.HasPrefix(cleaned, ".octogee-restore-staging-") || cleaned == ".octogee-restore-committing" {
		return true
	}
	segments := strings.Split(cleaned, "/")
	for i, seg := range segments {
		if seg == ".npm-cache" || seg == ".cache" {
			return true
		}
		if seg == "node_modules" && i+1 < len(segments) && segments[i+1] == ".cache" {
			return true
		}
	}
	return false
}

// ArchiveHome streams the contents of homeDir as a tar.zst archive to w,
// returning compressed byte count and SHA-256 hex digest.
func ArchiveHome(ctx context.Context, homeDir string, w io.Writer) (ArchiveResult, error) {
	if strings.TrimSpace(homeDir) == "" {
		return ArchiveResult{}, errors.New("home directory is required")
	}
	realHome, err := filepath.EvalSymlinks(homeDir)
	if err != nil {
		return ArchiveResult{}, err
	}
	homeInfo, err := os.Lstat(realHome)
	if err != nil {
		return ArchiveResult{}, err
	}
	if !homeInfo.IsDir() {
		return ArchiveResult{}, fmt.Errorf("home path %q is not a directory", homeDir)
	}

	digest := sha256.New()
	cw := &countingWriter{w: io.MultiWriter(w, digest)}
	zw, err := zstd.NewWriter(cw, zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithEncoderConcurrency(zstdConcurrency()))
	if err != nil {
		return ArchiveResult{}, err
	}
	tw := tar.NewWriter(zw)
	buf := make([]byte, copyBufferSize)

	var walkDir func(absDir, relDir string) error
	walkDir = func(absDir, relDir string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := os.ReadDir(absDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		sort.Slice(entries, func(i, j int) bool {
			return entries[i].Name() < entries[j].Name()
		})
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := entry.Name()
			childAbs := filepath.Join(absDir, name)
			childRel := name
			if relDir != "" {
				childRel = relDir + "/" + name
			}
			if shouldExcludeRel(childRel, childAbs) {
				continue
			}
			info, err := os.Lstat(childAbs)
			if err != nil {
				if errors.Is(err, os.ErrNotExist) {
					continue
				}
				return err
			}
			mode := info.Mode()
			// Skip unix sockets, named pipes, devices, and other special files.
			if mode&(os.ModeSocket|os.ModeNamedPipe|os.ModeDevice|os.ModeCharDevice|os.ModeIrregular) != 0 {
				continue
			}
			if mode&os.ModeSymlink != 0 {
				target, linkErr := os.Readlink(childAbs)
				if linkErr != nil {
					if errors.Is(linkErr, os.ErrNotExist) {
						continue
					}
					return linkErr
				}
				// Only archive relative symlinks whose resolved path stays within realHome.
				// Image-projected absolute symlinks (e.g. .openclaw/extensions -> /octogee/extensions)
				// are recreated on boot by ProjectImagePlugins.
				if filepath.IsAbs(target) || !symlinkTargetWithinRoot(realHome, childRel, target) {
					continue
				}
				hdr, hdrErr := tar.FileInfoHeader(info, target)
				if hdrErr != nil {
					return hdrErr
				}
				hdr.Name = childRel
				hdr.Format = tar.FormatPAX
				if err := tw.WriteHeader(hdr); err != nil {
					return err
				}
				continue
			}
			if info.IsDir() {
				hdr, hdrErr := tar.FileInfoHeader(info, "")
				if hdrErr != nil {
					return hdrErr
				}
				hdr.Name = childRel + "/"
				hdr.Format = tar.FormatPAX
				if err := tw.WriteHeader(hdr); err != nil {
					return err
				}
				if err := walkDir(childAbs, childRel); err != nil {
					return err
				}
				continue
			}
			if !mode.IsRegular() {
				continue
			}
			f, openErr := os.OpenFile(childAbs, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
			if openErr != nil {
				if errors.Is(openErr, os.ErrNotExist) {
					continue
				}
				return openErr
			}
			openInfo, statErr := f.Stat()
			if statErr != nil {
				_ = f.Close()
				return statErr
			}
			if !openInfo.Mode().IsRegular() {
				_ = f.Close()
				continue
			}
			hdr, hdrErr := tar.FileInfoHeader(openInfo, "")
			if hdrErr != nil {
				_ = f.Close()
				return hdrErr
			}
			hdr.Name = childRel
			hdr.Size = openInfo.Size()
			hdr.Format = tar.FormatPAX
			if err := tw.WriteHeader(hdr); err != nil {
				_ = f.Close()
				return err
			}
			written, copyErr := io.CopyBuffer(tw, io.LimitReader(f, openInfo.Size()), buf)
			_ = f.Close()
			if copyErr != nil {
				return copyErr
			}
			if written != openInfo.Size() {
				return fmt.Errorf("file %s truncated while archiving (%d != %d)", childRel, written, openInfo.Size())
			}
		}
		return nil
	}

	if err := walkDir(realHome, ""); err != nil {
		_ = tw.Close()
		_ = zw.Close()
		return ArchiveResult{}, err
	}
	if err := tw.Close(); err != nil {
		_ = zw.Close()
		return ArchiveResult{}, err
	}
	if err := zw.Close(); err != nil {
		return ArchiveResult{}, err
	}
	return ArchiveResult{
		SizeBytes: cw.n,
		SHA256:    hex.EncodeToString(digest.Sum(nil)),
	}, nil
}

// UploadHomeArchive streams homeDir as tar.zst directly via HTTP PUT to putURL.
func UploadHomeArchive(ctx context.Context, homeDir, putURL string, client *http.Client) (ArchiveResult, error) {
	pr, pw := io.Pipe()
	req, err := newValidatedArchiveRequest(ctx, http.MethodPut, putURL, pr, client)
	if err != nil {
		_ = pr.Close()
		_ = pw.Close()
		return ArchiveResult{}, err
	}
	if client == nil {
		client = &http.Client{
			Timeout: defaultUploadTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	} else {
		cloned := *client
		cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		client = &cloned
	}

	type archiveOutcome struct {
		res ArchiveResult
		err error
	}
	doneCh := make(chan archiveOutcome, 1)
	go func() {
		res, err := ArchiveHome(ctx, homeDir, pw)
		if err != nil {
			_ = pw.CloseWithError(err)
		} else {
			_ = pw.Close()
		}
		doneCh <- archiveOutcome{res: res, err: err}
	}()

	req.Header.Set("Content-Type", "application/zstd")

	resp, doErr := client.Do(req)
	if doErr != nil {
		safeErr := sanitizeHTTPError(doErr)
		_ = pr.CloseWithError(safeErr)
		outcome := <-doneCh
		if outcome.err != nil && !errors.Is(outcome.err, io.ErrClosedPipe) && !errors.Is(outcome.err, safeErr) && !errors.Is(outcome.err, doErr) {
			return ArchiveResult{}, outcome.err
		}
		return ArchiveResult{}, safeErr
	}
	bodySnippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	_ = resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		statusErr := fmt.Errorf("archive PUT failed with HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(bodySnippet)))
		_ = pr.CloseWithError(statusErr)
		<-doneCh
		return ArchiveResult{}, statusErr
	}
	outcome := <-doneCh
	if outcome.err != nil {
		return ArchiveResult{}, outcome.err
	}
	return outcome.res, nil
}

// DownloadAndExtractHomeArchive fetches a tar.zst archive from downloadURL and
// safely extracts it into destDir.
func DownloadAndExtractHomeArchive(ctx context.Context, downloadURL, destDir string, client *http.Client) error {
	req, err := newValidatedArchiveRequest(ctx, http.MethodGet, downloadURL, nil, client)
	if err != nil {
		return err
	}
	if client == nil {
		client = &http.Client{
			Timeout: defaultUploadTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	} else {
		cloned := *client
		cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		client = &cloned
	}
	resp, err := client.Do(req)
	if err != nil {
		return sanitizeHTTPError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("snapshot download returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(snippet)))
	}
	return ExtractHomeArchive(ctx, resp.Body, destDir)
}

func validateCleanRelPath(raw string) (string, error) {
	trimmed := strings.TrimPrefix(raw, "./")
	trimmed = strings.TrimSuffix(trimmed, "/")
	if trimmed == "" || trimmed == "." {
		return "", nil
	}
	if strings.ContainsRune(raw, '\x00') || strings.HasPrefix(raw, "/") {
		return "", fmt.Errorf("invalid archive path %q", raw)
	}
	parts := strings.Split(trimmed, "/")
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

func symlinkTargetWithinRoot(realRoot, relLinkPath, linkTarget string) bool {
	if linkTarget == "" || strings.HasPrefix(linkTarget, "/") || filepath.IsAbs(linkTarget) || strings.ContainsRune(linkTarget, '\x00') {
		return false
	}
	sep := string(os.PathSeparator)
	rootPrefix := realRoot
	if !strings.HasSuffix(rootPrefix, sep) {
		rootPrefix += sep
	}
	linkDir := filepath.Dir(filepath.Join(realRoot, relLinkPath))
	resolved := filepath.Clean(filepath.Join(linkDir, linkTarget))
	if resolved != realRoot && !strings.HasPrefix(resolved, rootPrefix) {
		return false
	}
	return symlinkChainStaysWithinRoot(realRoot, relLinkPath, linkTarget)
}

// symlinkChainStaysWithinRoot resolves linkTarget relative to relLinkPath one
// path component at a time inside realRoot, following any existing symlinks on
// disk (up to maxDepth) so chained symlinks cannot escape realRoot even when
// the final target does not yet exist.
func symlinkChainStaysWithinRoot(realRoot, relLinkPath, linkTarget string) bool {
	const maxDepth = 40
	relDir := path.Dir(relLinkPath)
	if relDir == "." {
		relDir = ""
	}
	var queue []string
	if relDir != "" {
		queue = append(queue, strings.Split(relDir, "/")...)
	}
	queue = append(queue, strings.Split(linkTarget, "/")...)

	sep := string(os.PathSeparator)
	rootPrefix := realRoot
	if !strings.HasSuffix(rootPrefix, sep) {
		rootPrefix += sep
	}
	var resolved []string
	symlinksFollowed := 0
	for len(queue) > 0 {
		seg := queue[0]
		queue = queue[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			if len(resolved) == 0 {
				return false
			}
			resolved = resolved[:len(resolved)-1]
			continue
		}
		candidate := append(append([]string(nil), resolved...), seg)
		relCandidate := strings.Join(candidate, "/")
		absCandidate := filepath.Clean(filepath.Join(realRoot, relCandidate))
		if !strings.HasPrefix(absCandidate, rootPrefix) {
			return false
		}
		info, err := os.Lstat(absCandidate)
		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			symlinksFollowed++
			if symlinksFollowed > maxDepth {
				return false
			}
			nextTarget, readErr := os.Readlink(absCandidate)
			if readErr != nil || nextTarget == "" || strings.HasPrefix(nextTarget, "/") || filepath.IsAbs(nextTarget) || strings.ContainsRune(nextTarget, '\x00') {
				return false
			}
			expanded := strings.Split(nextTarget, "/")
			queue = append(expanded, queue...)
			continue
		}
		resolved = candidate
	}
	return true
}

type dirMeta struct {
	relPath string
	mode    fs.FileMode
	modTime time.Time
}

func ensureSafeParentDirsInRoot(root *os.Root, rel string) error {
	parts := strings.Split(rel, "/")
	if len(parts) <= 1 {
		return nil
	}
	cur := ""
	for _, part := range parts[:len(parts)-1] {
		if cur == "" {
			cur = part
		} else {
			cur = cur + "/" + part
		}
		info, err := root.Lstat(cur)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if mkErr := root.Mkdir(cur, 0o755); mkErr != nil && !errors.Is(mkErr, os.ErrExist) {
				return mkErr
			}
			info, err = root.Lstat(cur)
			if err != nil {
				return err
			}
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return fmt.Errorf("archive target parent is not a real directory: %s", cur)
		}
	}
	return nil
}

// ExtractHomeArchive streams zstd decompression and safe tar extraction into
// destDir, preventing path traversal and removing stale .sqlite-wal / .sqlite-shm
// files before writing .sqlite files.
func ExtractHomeArchive(ctx context.Context, r io.Reader, destDir string) error {
	if strings.TrimSpace(destDir) == "" {
		return errors.New("destination directory is required")
	}
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return err
	}
	realDest, err := filepath.EvalSymlinks(destDir)
	if err != nil {
		return err
	}
	destInfo, err := os.Lstat(realDest)
	if err != nil {
		return err
	}
	if destInfo.Mode()&os.ModeSymlink != 0 || !destInfo.IsDir() {
		return errors.New("destination is not a directory")
	}
	root, err := os.OpenRoot(realDest)
	if err != nil {
		return err
	}
	defer root.Close()

	zw, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(zstdConcurrency()))
	if err != nil {
		return err
	}
	defer zw.Close()

	tr := tar.NewReader(zw)
	buf := make([]byte, copyBufferSize)
	var dirs []dirMeta

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag == tar.TypeXHeader || hdr.Typeflag == tar.TypeXGlobalHeader || hdr.Typeflag == tar.TypeGNULongName || hdr.Typeflag == tar.TypeGNULongLink {
			continue
		}
		rawClean, err := validateCleanRelPath(hdr.Name)
		if err != nil {
			return err
		}
		if rawClean == "" {
			continue
		}

		target := filepath.Clean(filepath.Join(realDest, rawClean))
		if target == realDest || !strings.HasPrefix(target, realDest+string(os.PathSeparator)) {
			return fmt.Errorf("archive path escapes destination: %q", hdr.Name)
		}
		cleaned, err := filepath.Rel(realDest, target)
		if err != nil || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") {
			return fmt.Errorf("archive path escapes destination: %q", hdr.Name)
		}
		if err := ensureSafeParentDirsInRoot(root, cleaned); err != nil {
			return err
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			if info, err := root.Lstat(cleaned); err == nil {
				if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
					return fmt.Errorf("archive directory collides with non-directory: %s", cleaned)
				}
			} else if errors.Is(err, os.ErrNotExist) {
				if err := root.Mkdir(cleaned, 0o755); err != nil {
					return err
				}
			} else {
				return err
			}
			dirs = append(dirs, dirMeta{
				relPath: cleaned,
				mode:    fs.FileMode(hdr.Mode) & 0o777,
				modTime: hdr.ModTime,
			})

		case tar.TypeSymlink:
			resolvedLink := filepath.Clean(filepath.Join(filepath.Dir(target), hdr.Linkname))
			if resolvedLink != realDest && !strings.HasPrefix(resolvedLink, realDest+string(os.PathSeparator)) {
				return fmt.Errorf("archive symlink escapes destination: %q -> %q", cleaned, hdr.Linkname)
			}
			if !symlinkTargetWithinRoot(realDest, cleaned, hdr.Linkname) {
				return fmt.Errorf("archive symlink escapes destination: %q -> %q", cleaned, hdr.Linkname)
			}
			safeRelLink, relErr := filepath.Rel(filepath.Dir(target), resolvedLink)
			if relErr != nil {
				return relErr
			}
			if info, err := root.Lstat(cleaned); err == nil {
				if info.IsDir() {
					return fmt.Errorf("cannot replace directory %q with symlink", cleaned)
				}
				if err := root.Remove(cleaned); err != nil {
					return err
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if err := root.Symlink(safeRelLink, cleaned); err != nil {
				return err
			}
			if evaled, evalErr := filepath.EvalSymlinks(target); evalErr == nil {
				if evaled != realDest && !strings.HasPrefix(evaled, realDest+string(os.PathSeparator)) {
					_ = root.Remove(cleaned)
					return fmt.Errorf("archive symlink escapes destination: %q -> %q", cleaned, hdr.Linkname)
				}
			}

		case tar.TypeReg, tar.TypeRegA:
			if hdr.Size < 0 {
				return fmt.Errorf("invalid negative size for %s", cleaned)
			}
			// Remove stale SQLite WAL/SHM journals before writing any .sqlite file.
			if strings.HasSuffix(cleaned, ".sqlite") {
				_ = root.Remove(cleaned + "-wal")
				_ = root.Remove(cleaned + "-shm")
			}
			if info, err := root.Lstat(cleaned); err == nil {
				if info.Mode()&os.ModeSymlink != 0 || info.IsDir() {
					return fmt.Errorf("cannot overwrite non-regular target %s", cleaned)
				}
				if err := root.Remove(cleaned); err != nil {
					return err
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				return err
			}
			out, err := root.OpenFile(cleaned, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
			if err != nil {
				return err
			}
			written, copyErr := io.CopyBuffer(out, io.LimitReader(tr, hdr.Size+1), buf)
			closeErr := out.Close()
			if copyErr != nil {
				_ = root.Remove(cleaned)
				return copyErr
			}
			if closeErr != nil {
				_ = root.Remove(cleaned)
				return closeErr
			}
			if written != hdr.Size {
				_ = root.Remove(cleaned)
				return fmt.Errorf("archive entry %s truncated", cleaned)
			}
			mode := fs.FileMode(hdr.Mode) & 0o777
			if mode == 0 {
				mode = 0o600
			}
			if err := root.Chmod(cleaned, mode); err != nil {
				return err
			}
			if !hdr.ModTime.IsZero() {
				_ = root.Chtimes(cleaned, hdr.ModTime, hdr.ModTime)
			}

		default:
			return fmt.Errorf("unsupported tar entry type %q for %q", hdr.Typeflag, hdr.Name)
		}
	}

	if _, err := io.CopyBuffer(io.Discard, zw, buf); err != nil {
		return err
	}

	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		if d.mode != 0 {
			_ = root.Chmod(d.relPath, d.mode)
		}
		if !d.modTime.IsZero() {
			_ = root.Chtimes(d.relPath, d.modTime, d.modTime)
		}
	}
	return nil
}
