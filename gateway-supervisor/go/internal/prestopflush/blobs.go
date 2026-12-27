package prestopflush

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
)

const (
	manifestObjectSuffix  = ".files/manifest.json"
	manifestObjectTail    = "/" + manifestObjectSuffix
	generationAbsent      = "0"
	blobSyncMaxConcurrent = 10
	blobSyncMaxSize       = 100 * 1024 * 1024
	manifestMaxBytes      = 10 * 1024 * 1024
	blobTransferTimeout   = 5 * time.Minute
)

var (
	sha256HexRe              = regexp.MustCompile(`^[a-f0-9]{64}$`)
	reservedManifestSegments = map[string]bool{
		"runtime-state": true,
		"__proto__":     true,
		"constructor":   true,
		"prototype":     true,
	}
	mimeTypesByExt = map[string]string{
		".png":  "image/png",
		".jpg":  "image/jpeg",
		".jpeg": "image/jpeg",
		".gif":  "image/gif",
		".webp": "image/webp",
		".svg":  "image/svg+xml",
		".pdf":  "application/pdf",
		".mp4":  "video/mp4",
		".webm": "video/webm",
		".zip":  "application/zip",
	}
)

type ManifestEntry struct {
	Type         string `json:"type"`
	GCSPath      string `json:"gcsPath"`
	Size         int64  `json:"size"`
	MimeType     string `json:"mimeType"`
	UploadedAt   string `json:"uploadedAt"`
	HasThumbnail *bool  `json:"hasThumbnail,omitempty"`
	SHA256       string `json:"sha256,omitempty"`
}

type Manifest map[string]ManifestEntry

type ManifestReadResult struct {
	Contents   string
	Generation string
}

type ManifestGenerationConflictError struct {
	ObjectPath string
}

func (e *ManifestGenerationConflictError) Error() string {
	return "manifest generation changed under us at " + e.ObjectPath
}

type ManifestStore interface {
	Read(ctx context.Context, objectPath string) (*ManifestReadResult, error)
	Write(ctx context.Context, objectPath, contents, ifGenerationMatch string) error
}

type BlobStore interface {
	ManifestFor(slug string) ManifestStore
	Download(ctx context.Context, slug, relPath, gcsPath, destination string, size int64) error
	Upload(ctx context.Context, slug, relPath, gcsPath, localPath, mimeType string, size int64) error
}

type LocalBlobFile struct {
	Path    string
	MtimeMs int64
	Size    int64
}

type DownloadAction struct {
	Path  string
	Entry ManifestEntry
}

type SkippedBlob struct {
	Path string
	Size int64
}

type BlobSyncActions struct {
	ToDownload      []DownloadAction
	ToUpload        []string
	ToDelete        []string
	SkippedDownload []SkippedBlob
	SkippedUpload   []SkippedBlob
}

func IsManifestPath(value string) bool {
	if len(value) == 0 || len(value) > 1024 || strings.HasPrefix(value, "/") || strings.Contains(value, `\`) || strings.ContainsRune(value, 0) {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." || strings.HasPrefix(part, ".") || reservedManifestSegments[part] {
			return false
		}
	}
	return true
}

func GCSPrefixForSlug(slug string) string {
	return "customers/" + slug
}

func ManifestObjectPath(gcsPrefix string) string {
	return strings.TrimRight(gcsPrefix, "/") + "/" + manifestObjectSuffix
}

func ParseManifest(objectPath, contents string) (Manifest, error) {
	if !strings.HasSuffix(objectPath, manifestObjectTail) {
		return nil, fmt.Errorf("manifest at %s is unreadable: invalid manifest object path", objectPath)
	}
	gcsPrefix := strings.TrimSuffix(objectPath, manifestObjectTail)
	var rawObj any
	if err := json.Unmarshal([]byte(contents), &rawObj); err != nil {
		return nil, fmt.Errorf("manifest at %s is unreadable: %v", objectPath, err)
	}
	rawMap, ok := rawObj.(map[string]any)
	if !ok || rawMap == nil {
		return nil, fmt.Errorf("manifest at %s is unreadable: expected a JSON object", objectPath)
	}
	manifest := make(Manifest, len(rawMap))
	for relPath, val := range rawMap {
		if !IsManifestPath(relPath) {
			return nil, fmt.Errorf("manifest at %s is unreadable: invalid entry at %s", objectPath, relPath)
		}
		entryMap, ok := val.(map[string]any)
		if !ok || entryMap == nil {
			return nil, fmt.Errorf("manifest at %s is unreadable: invalid entry at %s", objectPath, relPath)
		}
		typ, _ := entryMap["type"].(string)
		gcsPath, _ := entryMap["gcsPath"].(string)
		mimeType, okMime := entryMap["mimeType"].(string)
		uploadedAt, okUp := entryMap["uploadedAt"].(string)
		sizeF, okSize := entryMap["size"].(float64)
		if typ != "blob" || !okMime || !okUp || !okSize || sizeF < 0 || sizeF != float64(int64(sizeF)) {
			return nil, fmt.Errorf("manifest at %s is unreadable: invalid entry at %s", objectPath, relPath)
		}
		var sha string
		if rawSHA, exists := entryMap["sha256"]; exists && rawSHA != nil {
			s, ok := rawSHA.(string)
			if !ok || !sha256HexRe.MatchString(s) || gcsPath != gcsPrefix+"/.objects/"+s {
				return nil, fmt.Errorf("manifest at %s is unreadable: invalid entry at %s", objectPath, relPath)
			}
			sha = s
		} else if gcsPath != gcsPrefix+"/"+relPath {
			return nil, fmt.Errorf("manifest at %s is unreadable: invalid entry at %s", objectPath, relPath)
		}
		var thumbPtr *bool
		if rawThumb, exists := entryMap["hasThumbnail"]; exists {
			b, ok := rawThumb.(bool)
			if !ok {
				return nil, fmt.Errorf("manifest at %s is unreadable: invalid entry at %s", objectPath, relPath)
			}
			thumbPtr = &b
		}
		manifest[relPath] = ManifestEntry{
			Type:         "blob",
			GCSPath:      gcsPath,
			Size:         int64(sizeF),
			MimeType:     mimeType,
			UploadedAt:   uploadedAt,
			HasThumbnail: thumbPtr,
			SHA256:       sha,
		}
	}
	return manifest, nil
}

func SerializeManifest(manifest Manifest) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(manifest); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func ReadManifest(ctx context.Context, store ManifestStore, gcsPrefix string) (Manifest, error) {
	objPath := ManifestObjectPath(gcsPrefix)
	found, err := store.Read(ctx, objPath)
	if err != nil || found == nil {
		return Manifest{}, err
	}
	return ParseManifest(objPath, found.Contents)
}

func PutManifestEntries(ctx context.Context, store ManifestStore, gcsPrefix string, entries Manifest) error {
	if len(entries) == 0 {
		return nil
	}
	objPath := ManifestObjectPath(gcsPrefix)
	serialized, err := SerializeManifest(entries)
	if err != nil {
		return err
	}
	if _, err := ParseManifest(objPath, serialized); err != nil {
		return err
	}
	var lastConflict *ManifestGenerationConflictError
	for attempt := 0; attempt < 3; attempt++ {
		found, err := store.Read(ctx, objPath)
		if err != nil {
			return err
		}
		manifest := Manifest{}
		gen := generationAbsent
		if found != nil {
			manifest, err = ParseManifest(objPath, found.Contents)
			if err != nil {
				return err
			}
			gen = found.Generation
		}
		for k, v := range entries {
			manifest[k] = v
		}
		nextContents, err := SerializeManifest(manifest)
		if err != nil {
			return err
		}
		if _, err := ParseManifest(objPath, nextContents); err != nil {
			return err
		}
		err = store.Write(ctx, objPath, nextContents, gen)
		if err == nil {
			return nil
		}
		var conflict *ManifestGenerationConflictError
		if !errors.As(err, &conflict) {
			return err
		}
		lastConflict = conflict
	}
	if lastConflict != nil {
		return lastConflict
	}
	return &ManifestGenerationConflictError{ObjectPath: objPath}
}

func ComputeBlobSyncActions(manifest Manifest, localFiles []LocalBlobFile, prevSyncedPaths []string, maxSize int64) BlobSyncActions {
	if maxSize <= 0 {
		maxSize = blobSyncMaxSize
	}
	var actions BlobSyncActions
	manifestPaths := make([]string, 0, len(manifest))
	for k := range manifest {
		manifestPaths = append(manifestPaths, k)
	}
	sort.Strings(manifestPaths)
	manifestSet := make(map[string]bool, len(manifestPaths))
	for _, p := range manifestPaths {
		manifestSet[p] = true
	}
	prevSet := make(map[string]bool, len(prevSyncedPaths))
	for _, p := range prevSyncedPaths {
		prevSet[p] = true
	}
	localByPath := make(map[string]LocalBlobFile, len(localFiles))
	for _, f := range localFiles {
		localByPath[f.Path] = f
	}
	for _, blobPath := range manifestPaths {
		entry := manifest[blobPath]
		if entry.Type != "blob" {
			continue
		}
		if entry.Size > maxSize {
			actions.SkippedDownload = append(actions.SkippedDownload, SkippedBlob{Path: blobPath, Size: entry.Size})
			continue
		}
		local, exists := localByPath[blobPath]
		uploadedTime, _ := time.Parse(time.RFC3339Nano, entry.UploadedAt)
		if !exists || uploadedTime.UnixMilli() > local.MtimeMs {
			actions.ToDownload = append(actions.ToDownload, DownloadAction{Path: blobPath, Entry: entry})
		}
	}
	for _, local := range localFiles {
		if manifestSet[local.Path] || prevSet[local.Path] {
			continue
		}
		if local.Size > maxSize {
			actions.SkippedUpload = append(actions.SkippedUpload, SkippedBlob{Path: local.Path, Size: local.Size})
			continue
		}
		actions.ToUpload = append(actions.ToUpload, local.Path)
	}
	for _, prevPath := range prevSyncedPaths {
		if !manifestSet[prevPath] {
			if _, exists := localByPath[prevPath]; exists {
				actions.ToDelete = append(actions.ToDelete, prevPath)
			}
		}
	}
	return actions
}

func mimeTypeForPath(relPath string) string {
	ext := strings.ToLower(filepath.Ext(relPath))
	if mime, ok := mimeTypesByExt[ext]; ok {
		return mime
	}
	return "application/octet-stream"
}

func listFilesRecursive(dir, base string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		full := filepath.Join(dir, entry.Name())
		if entry.IsDir() {
			out = append(out, listFilesRecursive(full, base)...)
		} else {
			if rel, err := filepath.Rel(base, full); err == nil {
				out = append(out, filepath.ToSlash(rel))
			}
		}
	}
	return out
}

func discoverLocalFiles(blobsDir string) []LocalBlobFile {
	relPaths := listFilesRecursive(blobsDir, blobsDir)
	var files []LocalBlobFile
	for _, rel := range relPaths {
		info, err := os.Lstat(filepath.Join(blobsDir, filepath.FromSlash(rel)))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		files = append(files, LocalBlobFile{
			Path:    rel,
			MtimeMs: info.ModTime().UnixMilli(),
			Size:    info.Size(),
		})
	}
	return files
}

func withBlobDirectory(root string, parts []string, create bool, op func(dir string) error) error {
	var opened []*os.File
	defer func() {
		for i := len(opened) - 1; i >= 0; i-- {
			_ = opened[i].Close()
		}
	}()
	dir := root
	flags := syscall.O_RDONLY | syscall.O_NOFOLLOW
	for _, part := range parts {
		next := filepath.Join(dir, part)
		if create {
			if err := os.Mkdir(next, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
		}
		f, err := os.OpenFile(next, flags, 0)
		if err != nil {
			return err
		}
		info, sErr := f.Stat()
		if sErr != nil {
			_ = f.Close()
			return sErr
		}
		if !info.IsDir() {
			_ = f.Close()
			return errors.New("blob path component is not a directory")
		}
		opened = append(opened, f)
		if runtime.GOOS == "linux" {
			dir = fmt.Sprintf("/proc/self/fd/%d", f.Fd())
		} else {
			dir = next
		}
	}
	return op(dir)
}

func loadPrevSyncState(syncStatePath string, logFn func(string)) []string {
	f, err := os.OpenFile(syncStatePath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			logFn(fmt.Sprintf("⚠ [blob-sync] could not load sync state: %v", err))
		}
		return nil
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		logFn("⚠ [blob-sync] could not load sync state: invalid blob sync state file")
		return nil
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Nlink != 1 {
		logFn("⚠ [blob-sync] could not load sync state: invalid blob sync state file")
		return nil
	}
	raw, err := io.ReadAll(f)
	if err != nil {
		logFn(fmt.Sprintf("⚠ [blob-sync] could not load sync state: %v", err))
		return nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err != nil {
		logFn(fmt.Sprintf("⚠ [blob-sync] could not load sync state: %v", err))
		return nil
	}
	for _, key := range list {
		if !IsManifestPath(key) {
			logFn("⚠ [blob-sync] could not load sync state: invalid blob sync state entries")
			return nil
		}
	}
	return list
}

func formatMB(size int64) string {
	return fmt.Sprintf("%.1f", float64(size)/1024.0/1024.0)
}

func BlobSyncForSlug(ctx context.Context, customersDir, slug string, store BlobStore, strict bool, logFn func(string)) error {
	if logFn == nil {
		logFn = func(string) {}
	}
	if !IsManifestPath(slug) || strings.Contains(slug, "/") {
		return errors.New("invalid blob workspace slug")
	}
	if err := os.MkdirAll(customersDir, 0o755); err != nil {
		return err
	}
	realCustomers, err := filepath.EvalSymlinks(customersDir)
	if err != nil {
		return err
	}
	return withBlobDirectory(realCustomers, []string{slug, ".blobs"}, true, func(blobsDir string) error {
		mStore := store.ManifestFor(slug)
		manifest, err := ReadManifest(ctx, mStore, GCSPrefixForSlug(slug))
		if err != nil {
			return err
		}
		syncStatePath := filepath.Join(blobsDir, ".sync-state.json")
		prevSynced := loadPrevSyncState(syncStatePath, logFn)
		localFiles := discoverLocalFiles(blobsDir)
		actions := ComputeBlobSyncActions(manifest, localFiles, prevSynced, blobSyncMaxSize)

		for _, s := range actions.SkippedDownload {
			logFn(fmt.Sprintf("⚠ [blob-sync] %s: skipping %s (%sMB > %sMB)", slug, s.Path, formatMB(s.Size), formatMB(blobSyncMaxSize)))
		}
		for _, s := range actions.SkippedUpload {
			logFn(fmt.Sprintf("⚠ [blob-sync] %s: skipping upload %s (%sMB > %sMB)", slug, s.Path, formatMB(s.Size), formatMB(blobSyncMaxSize)))
		}

		dlCount, dlFailures := runDownloads(ctx, slug, blobsDir, actions.ToDownload, store, logFn)
		ulCount, ulFailures, recorded := runUploads(ctx, slug, blobsDir, actions.ToUpload, store, logFn)
		var allFailures []string
		allFailures = append(allFailures, dlFailures...)
		allFailures = append(allFailures, ulFailures...)
		if strict && len(allFailures) > 0 {
			return errors.New(strings.Join(allFailures, "; "))
		}
		cleanupCount, err := runBlobCleanup(blobsDir, actions.ToDelete)
		if err != nil {
			return err
		}
		if ulCount > 0 {
			if err := PutManifestEntries(ctx, mStore, GCSPrefixForSlug(slug), recorded); err != nil {
				return err
			}
			for k, v := range recorded {
				manifest[k] = v
			}
		}
		keys := make([]string, 0, len(manifest))
		for k := range manifest {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		syncStateBytes, _ := json.Marshal(keys)
		if err := atomicfile.ReplaceFileAtomically(syncStatePath, syncStateBytes, 0o600); err != nil {
			return err
		}
		if dlCount > 0 || ulCount > 0 || cleanupCount > 0 {
			logFn(fmt.Sprintf("[blob-sync] %s: downloaded=%d uploaded=%d cleaned=%d", slug, dlCount, ulCount, cleanupCount))
		}
		return nil
	})
}

func syncBlobSlugs(ctx context.Context, customersDir string, slugs []string, storeForSlug func(string) BlobStore, strict bool, logFn func(string)) error {
	if logFn == nil {
		logFn = func(string) {}
	}
	var failures []string
	for _, slug := range slugs {
		info, sErr := os.Lstat(filepath.Join(customersDir, slug))
		if sErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		if err := BlobSyncForSlug(ctx, customersDir, slug, storeForSlug(slug), strict, logFn); err != nil {
			logFn(fmt.Sprintf("⚠ [blob-sync] %s: %v", slug, err))
			failures = append(failures, fmt.Sprintf("%s: %v", slug, err))
		}
	}
	if strict && len(failures) > 0 {
		return fmt.Errorf("[blob-sync] durable flush failed: %s", strings.Join(failures, "; "))
	}
	return nil
}

func BlobSyncAll(ctx context.Context, customersDir string, storeForSlug func(string) BlobStore, strict bool, logFn func(string)) error {
	entries, err := os.ReadDir(customersDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	slugs := make([]string, 0, len(entries))
	for _, entry := range entries {
		slugs = append(slugs, entry.Name())
	}
	return syncBlobSlugs(ctx, customersDir, slugs, storeForSlug, strict, logFn)
}

func runDownloads(ctx context.Context, slug, blobsDir string, queue []DownloadAction, store BlobStore, logFn func(string)) (int, []string) {
	var mu sync.Mutex
	count := 0
	var failures []string
	for i := 0; i < len(queue); i += blobSyncMaxConcurrent {
		end := i + blobSyncMaxConcurrent
		if end > len(queue) {
			end = len(queue)
		}
		var wg sync.WaitGroup
		for _, item := range queue[i:end] {
			wg.Add(1)
			go func(item DownloadAction) {
				defer wg.Done()
				parts := strings.Split(item.Path, "/")
				name := parts[len(parts)-1]
				dirs := parts[:len(parts)-1]
				err := withBlobDirectory(blobsDir, dirs, true, func(dir string) error {
					dest := filepath.Join(dir, name)
					if info, sErr := os.Lstat(dest); sErr == nil {
						st, ok := info.Sys().(*syscall.Stat_t)
						if !info.Mode().IsRegular() || (ok && st.Nlink != 1) {
							return errors.New("unsafe blob destination")
						}
					}
					return store.Download(ctx, slug, item.Path, item.Entry.GCSPath, dest, item.Entry.Size)
				})
				mu.Lock()
				if err != nil {
					logFn(fmt.Sprintf("⚠ [blob-sync] %s: failed to download %s: %v", slug, item.Path, err))
					failures = append(failures, fmt.Sprintf("download %s: %v", item.Path, err))
				} else {
					count++
				}
				mu.Unlock()
			}(item)
		}
		wg.Wait()
	}
	return count, failures
}

func runUploads(ctx context.Context, slug, blobsDir string, queue []string, store BlobStore, logFn func(string)) (int, []string, Manifest) {
	var mu sync.Mutex
	count := 0
	var failures []string
	recorded := Manifest{}
	slots := make(chan struct{}, blobSyncMaxConcurrent)
	var wg sync.WaitGroup
	for _, relPath := range queue {
		if !IsManifestPath(relPath) {
			continue
		}
		wg.Add(1)
		go func(relPath string) {
			defer wg.Done()
			slots <- struct{}{}
			defer func() { <-slots }()
			parts := strings.Split(relPath, "/")
			name := parts[len(parts)-1]
			dirs := parts[:len(parts)-1]
			var entry *ManifestEntry
			err := withBlobDirectory(blobsDir, dirs, false, func(dir string) error {
				localPath := filepath.Join(dir, name)
				info, err := os.Lstat(localPath)
				if err != nil || !info.Mode().IsRegular() {
					return nil
				}
				gcsPath := fmt.Sprintf("customers/%s/%s", slug, relPath)
				mimeType := mimeTypeForPath(relPath)
				if err := store.Upload(ctx, slug, relPath, gcsPath, localPath, mimeType, info.Size()); err != nil {
					return err
				}
				entry = &ManifestEntry{
					Type:       "blob",
					GCSPath:    gcsPath,
					Size:       info.Size(),
					MimeType:   mimeType,
					UploadedAt: time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
				}
				return nil
			})
			mu.Lock()
			if err != nil {
				logFn(fmt.Sprintf("⚠ [blob-sync] %s: failed to upload %s: %v", slug, relPath, err))
				failures = append(failures, fmt.Sprintf("upload %s: %v", relPath, err))
			} else if entry != nil {
				recorded[relPath] = *entry
				count++
			}
			mu.Unlock()
		}(relPath)
	}
	wg.Wait()
	return count, failures, recorded
}

func runBlobCleanup(blobsDir string, toDelete []string) (int, error) {
	count := 0
	for _, relPath := range toDelete {
		parts := strings.Split(relPath, "/")
		name := parts[len(parts)-1]
		dirs := parts[:len(parts)-1]
		err := withBlobDirectory(blobsDir, dirs, false, func(dir string) error {
			if err := os.Remove(filepath.Join(dir, name)); err != nil {
				if errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			count++
			return nil
		})
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return count, err
		}
	}
	return count, nil
}

type BrokeredBlobStore struct {
	Broker     *fleetbroker.Client
	HTTPClient *http.Client
}

func NewBrokeredBlobStore(broker *fleetbroker.Client, transport http.RoundTripper) *BrokeredBlobStore {
	c := &http.Client{
		Transport: transport,
		Timeout:   blobTransferTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return errors.New("redirects are disallowed during blob transfer")
		},
	}
	return &BrokeredBlobStore{Broker: broker, HTTPClient: c}
}

func (b *BrokeredBlobStore) ManifestFor(slug string) ManifestStore {
	return &brokeredManifestStore{store: b, slug: slug}
}

type brokeredManifestStore struct {
	store *BrokeredBlobStore
	slug  string
}

func (m *brokeredManifestStore) Read(ctx context.Context, objectPath string) (*ManifestReadResult, error) {
	signed, err := m.store.Broker.WorkspaceManifestReadURL(ctx, m.slug, "")
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, signed.Method, signed.URL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := m.store.HTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return nil, fmt.Errorf("manifest read %s failed: %d %s", m.slug, resp.StatusCode, string(raw))
	}
	genHeader := "x-goog-generation"
	if signed.Storage == "s3" {
		genHeader = "etag"
	}
	gen := resp.Header.Get(genHeader)
	if gen == "" {
		return nil, fmt.Errorf("manifest read %s returned no generation for %s", m.slug, objectPath)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return &ManifestReadResult{Contents: string(body), Generation: gen}, nil
}

func (m *brokeredManifestStore) Write(ctx context.Context, objectPath, contents, ifGenerationMatch string) error {
	size := int64(len(contents))
	if size <= 0 || size > manifestMaxBytes {
		return errors.New("invalid manifest size")
	}
	signed, err := m.store.Broker.WorkspaceManifestWriteURL(ctx, m.slug, ifGenerationMatch, size)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, signed.Method, signed.URL, strings.NewReader(contents))
	if err != nil {
		return err
	}
	req.Header.Set("content-type", "application/json")
	for k, v := range signed.RequiredHeaders {
		req.Header.Set(k, v)
	}
	resp, err := m.store.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusPreconditionFailed {
		return &ManifestGenerationConflictError{ObjectPath: objectPath}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("manifest write %s failed: %d %s", m.slug, resp.StatusCode, string(raw))
	}
	return nil
}

func (b *BrokeredBlobStore) Download(ctx context.Context, slug, relPath, _ string, destination string, size int64) error {
	if size < 0 || size > blobSyncMaxSize {
		return errors.New("invalid blob transfer size")
	}
	signed, err := b.Broker.BlobDownloadURL(ctx, slug, relPath)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, signed.Method, signed.URL, nil)
	if err != nil {
		return err
	}
	resp, err := b.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("blob download %s/%s failed: %d %s", slug, relPath, resp.StatusCode, string(raw))
	}
	staging, err := os.MkdirTemp(filepath.Dir(destination), ".blob-sync-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	tempPath := filepath.Join(staging, "contents")
	f, err := os.OpenFile(tempPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	limited := io.LimitReader(resp.Body, size+1)
	written, copyErr := io.Copy(f, limited)
	closeErr := f.Close()
	if copyErr != nil {
		return copyErr
	}
	if closeErr != nil {
		return closeErr
	}
	if written > size {
		return errors.New("blob download exceeds manifest size")
	}
	if written != size {
		return errors.New("blob download does not match manifest size")
	}
	return os.Rename(tempPath, destination)
}

func (b *BrokeredBlobStore) Upload(ctx context.Context, slug, relPath, _ string, localPath, mimeType string, size int64) error {
	if size < 0 || size > blobSyncMaxSize {
		return errors.New("invalid blob transfer size")
	}
	f, err := os.OpenFile(localPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	before, err := f.Stat()
	if err != nil {
		return err
	}
	st, ok := before.Sys().(*syscall.Stat_t)
	if !before.Mode().IsRegular() || (ok && st.Nlink != 1) || before.Size() != size {
		return errors.New("blob upload source is not a regular file of the expected size")
	}
	buf := make([]byte, size+1)
	total := 0
	for total < len(buf) {
		n, rErr := f.Read(buf[total:])
		total += n
		if errors.Is(rErr, io.EOF) {
			break
		}
		if rErr != nil {
			return rErr
		}
	}
	after, err := f.Stat()
	if err != nil {
		return err
	}
	if int64(total) != size || !after.ModTime().Equal(before.ModTime()) {
		return errors.New("blob upload source changed during read")
	}
	signed, err := b.Broker.BlobUploadURL(ctx, slug, relPath, mimeType, size)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, signed.Method, signed.URL, bytes.NewReader(buf[:total]))
	if err != nil {
		return err
	}
	req.Header.Set("content-type", mimeType)
	for k, v := range signed.RequiredHeaders {
		req.Header.Set(k, v)
	}
	resp, err := b.HTTPClient.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("blob upload %s/%s failed: %d %s", slug, relPath, resp.StatusCode, string(raw))
	}
	return nil
}
