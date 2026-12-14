package octoproject

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

const (
	defaultCustomersDir    = "/home/node/.openclaw/customers"
	manifestObjectSuffix   = ".files/manifest.json"
	projectManifestFile    = "manifest.json"
	projectStateDirectory  = ".octogee-state"
	workspaceMutationLock  = "octogee.workspace-mutation.lock"
	projectAssetOwnerError = "project asset materialization owner differs"
	blobDeadline           = 5 * time.Minute
	manifestMaxBytes       = 10 * 1024 * 1024
	maxExistingBlobBytes   = 512 * 1024 * 1024
	maxManifestEntries     = 20000
	freeSpaceHeadroomBytes = 128 * 1024 * 1024
	streamCopyBufSize      = 32 * 1024
	octoProjectUsage       = "usage: octo-project restore <project> <asset-path> [asset-path ...]"
)

var (
	sha256HexRe             = regexp.MustCompile(`^[a-f0-9]{64}$`)
	md5Base64Re             = regexp.MustCompile(`^[A-Za-z0-9+/]{22}==$`)
	gcsVersionRe            = regexp.MustCompile(`^[1-9]\d{0,19}$`)
	slugOrProjectRe         = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`)
	ownerProjectRe          = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	gitPointerRe            = regexp.MustCompile(`^gitdir: [^\n]+\n?$`)
	uuidCheckRe             = regexp.MustCompile(`^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$`)
	reservedManifestSegment = map[string]bool{
		"runtime-state": true,
		"__proto__":     true,
		"constructor":   true,
		"prototype":     true,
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

type HydrationClient interface {
	WorkspaceManifestReadURL(ctx context.Context, slug, projectSlug string) (fleetbroker.BlobSignedURL, error)
	BlobMaterializationReadURL(ctx context.Context, input fleetbroker.BlobMaterializationReadInput) (fleetbroker.BlobMaterialization, error)
}

type HydrateInput struct {
	Slug                 string
	Project              string
	Destination          string
	MaxBytes             int64
	PreserveExisting     bool
	AllowDeferred        bool
	Paths                []string
	MarkRestoreReady     bool
	RequireRestoredCheck bool
}

type HydrateResult struct {
	Bytes      int64
	Files      int
	Generation string
	Deferred   int
}

type Options struct {
	LookupEnv  func(string) string
	HTTPClient *http.Client
	Client     HydrationClient
	Stdout     io.Writer
	Stderr     io.Writer
}

func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func isBlobObjectVersion(version, storage string) bool {
	if storage == "s3" {
		if len(version) == 0 || len(version) > 1024 {
			return false
		}
		for i := 0; i < len(version); i++ {
			if version[i] < '!' || version[i] > '~' {
				return false
			}
		}
		return true
	}
	return gcsVersionRe.MatchString(version)
}

func manifestObjectPath(gcsPrefix string) string {
	return strings.TrimRight(gcsPrefix, "/") + "/" + manifestObjectSuffix
}

func isManifestPath(value string) bool {
	if len(value) == 0 || len(value) > 1024 || strings.HasPrefix(value, "/") ||
		strings.Contains(value, "\\") || strings.ContainsRune(value, '\x00') {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." || strings.HasPrefix(part, ".") || reservedManifestSegment[part] {
			return false
		}
	}
	return true
}

func parseManifest(objectPath, contents string) (Manifest, error) {
	tail := "/" + manifestObjectSuffix
	if !strings.HasSuffix(objectPath, tail) {
		return nil, fmt.Errorf("manifest at %s is unreadable: invalid manifest object path", objectPath)
	}
	gcsPrefix := objectPath[:len(objectPath)-len(tail)]

	var parsed any
	if err := json.Unmarshal([]byte(contents), &parsed); err != nil {
		return nil, fmt.Errorf("manifest at %s is unreadable: %s", objectPath, err.Error())
	}
	raw, ok := parsed.(map[string]any)
	if !ok || raw == nil {
		return nil, fmt.Errorf("manifest at %s is unreadable: expected a JSON object", objectPath)
	}

	out := make(Manifest, len(raw))
	for rel, rawEntry := range raw {
		em, ok := rawEntry.(map[string]any)
		if !ok || em == nil || !isManifestPath(rel) {
			return nil, fmt.Errorf("manifest at %s is unreadable: invalid entry at %s", objectPath, rel)
		}
		typ, _ := em["type"].(string)
		gcsPath, _ := em["gcsPath"].(string)
		mimeType, okMime := em["mimeType"].(string)
		uploadedAt, okUploaded := em["uploadedAt"].(string)
		sizeFloat, okSize := em["size"].(float64)
		if typ != "blob" || !okMime || !okUploaded || !okSize || sizeFloat < 0 ||
			sizeFloat != float64(int64(sizeFloat)) || sizeFloat > 9007199254740991 {
			return nil, fmt.Errorf("manifest at %s is unreadable: invalid entry at %s", objectPath, rel)
		}
		var hasThumb *bool
		if rawThumb, exists := em["hasThumbnail"]; exists {
			b, ok := rawThumb.(bool)
			if !ok {
				return nil, fmt.Errorf("manifest at %s is unreadable: invalid entry at %s", objectPath, rel)
			}
			hasThumb = &b
		}
		var shaStr string
		if rawSha, exists := em["sha256"]; exists {
			s, ok := rawSha.(string)
			if !ok || !sha256HexRe.MatchString(s) || gcsPath != gcsPrefix+"/.objects/"+s {
				return nil, fmt.Errorf("manifest at %s is unreadable: invalid entry at %s", objectPath, rel)
			}
			shaStr = s
		} else if gcsPath != gcsPrefix+"/"+rel {
			return nil, fmt.Errorf("manifest at %s is unreadable: invalid entry at %s", objectPath, rel)
		}
		out[rel] = ManifestEntry{
			Type:         "blob",
			GCSPath:      gcsPath,
			Size:         int64(sizeFloat),
			MimeType:     mimeType,
			UploadedAt:   uploadedAt,
			HasThumbnail: hasThumb,
			SHA256:       shaStr,
		}
	}
	return out, nil
}

func serializeManifest(m Manifest) (string, error) {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b) + "\n", nil
}

func readProjectFile(root, dirName, fileName string, createDir bool) (string, bool, error) {
	dirPath := filepath.Join(root, dirName)
	rootInfo, err := os.Lstat(root)
	if err != nil {
		return "", false, err
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return "", false, errors.New("project root is not a real directory")
	}
	if createDir {
		if err := os.Mkdir(dirPath, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return "", false, err
		}
	}
	dirInfo, err := os.Lstat(dirPath)
	if err != nil {
		if !createDir && errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return "", false, errors.New("project state directory is not a real directory")
	}
	loc := filepath.Join(dirPath, fileName)
	f, err := os.OpenFile(loc, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	if !info.Mode().IsRegular() || info.Size() > manifestMaxBytes {
		return "", false, errors.New("invalid project asset state file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, manifestMaxBytes+1))
	if err != nil {
		return "", false, err
	}
	if len(raw) > manifestMaxBytes {
		return "", false, errors.New("invalid project asset state file")
	}
	return string(raw), true, nil
}

func writeProjectFile(root, dirName, fileName, contents string, createDir, exclusive bool) error {
	dirPath := filepath.Join(root, dirName)
	if createDir {
		if err := os.Mkdir(dirPath, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	dirInfo, err := os.Lstat(dirPath)
	if err != nil {
		if !createDir && errors.Is(err, os.ErrNotExist) {
			return errors.New("project state directory is absent")
		}
		return err
	}
	if dirInfo.Mode()&os.ModeSymlink != 0 || !dirInfo.IsDir() {
		return errors.New("project state directory is not a real directory")
	}
	uid, err := newUUIDv4()
	if err != nil {
		return err
	}
	tmp := filepath.Join(dirPath, ".asset-state-"+uid)
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(contents)
	serr := f.Sync()
	cerr := f.Close()
	if werr != nil || serr != nil || cerr != nil {
		_ = os.Remove(tmp)
		if werr != nil {
			return werr
		}
		if serr != nil {
			return serr
		}
		return cerr
	}
	loc := filepath.Join(dirPath, fileName)
	var pubErr error
	if exclusive {
		pubErr = os.Link(tmp, loc)
	} else {
		pubErr = os.Rename(tmp, loc)
	}
	_ = os.Remove(tmp)
	return pubErr
}

func projectGitfileIdentity(root string) (string, bool, error) {
	loc := filepath.Join(root, ".git")
	f, err := os.OpenFile(loc, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", false, err
	}
	if info.IsDir() {
		return "", false, nil
	}
	if !info.Mode().IsRegular() || info.Size() > 8192 {
		return "", false, errors.New("invalid project Git pointer identity")
	}
	btimeNs, err := fileBirthtimeNs(f)
	if err != nil || btimeNs <= 0 {
		return "", false, errors.New("invalid project Git pointer identity")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 8193))
	if err != nil {
		return "", false, err
	}
	pointer := string(raw)
	if !gitPointerRe.MatchString(pointer) {
		return "", false, errors.New("invalid project Git pointer")
	}
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%d:", btimeNs)
	_, _ = io.WriteString(h, pointer)
	return hex.EncodeToString(h.Sum(nil)), true, nil
}

func projectCheckoutIdentity(root string, create bool) (string, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("project working set is not a directory")
	}
	if id, ok, err := projectGitfileIdentity(root); err != nil {
		return "", err
	} else if ok {
		return id, nil
	}
	contents, exists, err := readProjectFile(root, ".git", "octogee-checkout.json", create)
	if err != nil {
		return "", err
	}
	if !exists && create {
		id, err := newUUIDv4()
		if err != nil {
			return "", err
		}
		encoded, _ := json.Marshal(map[string]any{"version": 1, "id": id})
		if werr := writeProjectFile(root, ".git", "octogee-checkout.json", string(encoded), true, true); werr != nil && !errors.Is(werr, os.ErrExist) {
			return "", werr
		}
		contents, exists, err = readProjectFile(root, ".git", "octogee-checkout.json", false)
		if err != nil {
			return "", err
		}
		if !exists {
			return "", errors.New("project checkout identity disappeared")
		}
	}
	if !exists {
		return "", nil
	}
	var parsed struct {
		Version int    `json:"version"`
		ID      string `json:"id"`
	}
	if err := json.Unmarshal([]byte(contents), &parsed); err != nil || parsed.Version != 1 || !uuidCheckRe.MatchString(parsed.ID) {
		return "", errors.New("invalid project checkout identity")
	}
	return parsed.ID, nil
}

func withMaterializedProjectAssets(root, prefix string, use func(files Manifest) error) error {
	id, err := projectCheckoutIdentity(root, true)
	if err != nil {
		return err
	}
	parent := filepath.Dir(root)
	name := filepath.Base(root) + ".assets.json"
	contents, exists, err := readProjectFile(parent, projectStateDirectory, name, true)
	if err != nil {
		return err
	}
	var state struct {
		Version  int      `json:"version"`
		Prefix   string   `json:"prefix"`
		Identity string   `json:"identity"`
		Files    Manifest `json:"files"`
	}
	if !exists {
		state.Version = 1
		state.Prefix = prefix
		state.Files = Manifest{}
	} else {
		if err := json.Unmarshal([]byte(contents), &state); err != nil {
			return err
		}
		if state.Version != 1 || state.Prefix != prefix {
			return errors.New(projectAssetOwnerError)
		}
	}
	current := state.Identity == id
	files := Manifest{}
	if current && state.Files != nil {
		rawFiles, _ := json.Marshal(state.Files)
		files, err = parseManifest(manifestObjectPath(prefix), string(rawFiles))
		if err != nil {
			return err
		}
	}
	before, err := serializeManifest(files)
	if err != nil {
		return err
	}
	if err := use(files); err != nil {
		return err
	}
	after, err := serializeManifest(files)
	if err != nil {
		return err
	}
	if !current || after != before {
		if _, err := parseManifest(manifestObjectPath(prefix), after); err != nil {
			return err
		}
		encoded, err := json.Marshal(map[string]any{
			"version":  1,
			"prefix":   prefix,
			"identity": id,
			"files":    files,
		})
		if err != nil {
			return err
		}
		if err := writeProjectFile(parent, projectStateDirectory, name, string(encoded), true, false); err != nil {
			return err
		}
	}
	return nil
}

func projectMutationLeaseGitDir(workspaceDir, usersRoot string) (string, bool, error) {
	rel, err := filepath.Rel(filepath.Clean(usersRoot), filepath.Clean(workspaceDir))
	if err != nil {
		return "", false, nil
	}
	parts := strings.Split(rel, string(filepath.Separator))
	if len(parts) != 3 || parts[1] != "projects" || !slugOrProjectRe.MatchString(parts[0]) || !slugOrProjectRe.MatchString(parts[2]) {
		return "", false, nil
	}
	lockDir := filepath.Join(filepath.Dir(filepath.Clean(usersRoot)), "git-source-switch-locks", parts[0], parts[2]+".git")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		return "", false, err
	}
	return lockDir, true, nil
}

func acquireWorkspaceMutationLease(workspaceDir, usersRoot string) (*sysconfiglease.SyncLease, error) {
	gitDir, ok, err := projectMutationLeaseGitDir(workspaceDir, usersRoot)
	if err != nil {
		return nil, err
	}
	if !ok {
		gitDir = filepath.Join(workspaceDir, ".git")
		info, err := os.Stat(gitDir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, errors.New("workspace git metadata is missing")
			}
			return nil, err
		}
		if !info.IsDir() {
			return nil, errors.New("workspace git metadata is not a directory")
		}
	}
	lease, err := sysconfiglease.AcquireSyncLease(sysconfiglease.SyncLeaseOptions{
		OpenClawDir: gitDir,
		LockName:    workspaceMutationLock,
	})
	if err != nil {
		return nil, err
	}
	if lease == nil {
		return nil, errors.New("project restore requires the workspace mutation lease")
	}
	return lease, nil
}

func sameBlobStat(a, b os.FileInfo) bool {
	sa, oka := a.Sys().(*syscall.Stat_t)
	sb, okb := b.Sys().(*syscall.Stat_t)
	if !oka || !okb {
		return a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
	}
	return sa.Dev == sb.Dev && sa.Ino == sb.Ino && a.Size() == b.Size() &&
		a.ModTime().Equal(b.ModTime()) && statCtimeEqual(sa, sb)
}

func existingBlobSnapshot(destination string) (string, os.FileInfo, error) {
	f, err := os.OpenFile(destination, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil {
		return "", nil, err
	}
	if !before.Mode().IsRegular() || before.Size() > maxExistingBlobBytes {
		return "", nil, errors.New("invalid materialized project blob")
	}
	h := sha256.New()
	buf := make([]byte, streamCopyBufSize)
	if _, err := io.CopyBuffer(h, f, buf); err != nil {
		return "", nil, err
	}
	after, err := f.Stat()
	if err != nil {
		return "", nil, err
	}
	if !sameBlobStat(before, after) {
		return "", nil, errors.New("project blob changed while reading")
	}
	return hex.EncodeToString(h.Sum(nil)), before, nil
}

type blobDestination struct {
	destination string
	replacement os.FileInfo
	retained    *struct {
		sha256 string
		stat   os.FileInfo
	}
}

func prepareExistingBlob(destination, relative string, entry ManifestEntry, prior *ManifestEntry) (*blobDestination, error) {
	if prior != nil && prior.GCSPath == entry.GCSPath && prior.UploadedAt == entry.UploadedAt {
		return nil, nil
	}
	sha, st, err := existingBlobSnapshot(destination)
	if err != nil {
		return nil, err
	}
	if entry.SHA256 == sha && entry.Size == st.Size() {
		return nil, nil
	}
	if entry.SHA256 == "" && (prior == nil || prior.SHA256 == "") {
		return &blobDestination{
			destination: destination,
			retained: &struct {
				sha256 string
				stat   os.FileInfo
			}{sha256: sha, stat: st},
		}, nil
	}
	if prior == nil || prior.SHA256 == "" || prior.SHA256 != sha || prior.Size != st.Size() {
		return nil, fmt.Errorf("remote project asset conflicts with local work: %s", relative)
	}
	return &blobDestination{destination: destination, replacement: st}, nil
}

func prepareBlobPath(root, relative string, entry ManifestEntry, prior *ManifestEntry, preserveExisting bool) (*blobDestination, error) {
	parts := strings.Split(relative, "/")
	cur := root
	for _, seg := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, seg)
		if err := os.Mkdir(cur, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		info, err := os.Lstat(cur)
		if err != nil {
			return nil, err
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return nil, errors.New("project blob parent is a symlink or non-directory")
		}
	}
	dest := filepath.Join(root, filepath.FromSlash(relative))
	info, err := os.Lstat(dest)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &blobDestination{destination: dest}, nil
		}
		return nil, err
	}
	if preserveExisting && info.Mode().IsRegular() {
		return prepareExistingBlob(dest, relative, entry, prior)
	}
	return nil, errors.New("project blob would overwrite an existing committed file")
}

func doGetNoRedirect(ctx context.Context, httpClient *http.Client, rawURL string) (*http.Response, error) {
	if httpClient == nil {
		httpClient = &http.Client{}
	}
	cloned := *httpClient
	cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errors.New("redirect disallowed")
	}
	reqCtx, cancel := context.WithTimeout(ctx, blobDeadline)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	resp, err := cloned.Do(req)
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = &cancelBodyCloser{ReadCloser: resp.Body, cancel: cancel}
	return resp, nil
}

type cancelBodyCloser struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelBodyCloser) Close() error {
	err := c.ReadCloser.Close()
	c.cancel()
	return err
}

func generationHeaderName(storage string) string {
	if storage == "s3" {
		return "x-amz-version-id"
	}
	return "x-goog-generation"
}

func readVerifiedBlob(ctx context.Context, client HydrationClient, httpClient *http.Client, slug, blobPath, gcsPath string, size int64, sha256Expected string, workspace bool, consume func([]byte) error) (string, error) {
	signed, err := client.BlobMaterializationReadURL(ctx, fleetbroker.BlobMaterializationReadInput{
		Slug:   slug,
		Path:   blobPath,
		Size:   size,
		SHA256: sha256Expected, Workspace: workspace,
	})
	if err != nil {
		return "", err
	}
	if signed.Download.GCSPath != gcsPath || signed.Download.Method != http.MethodGet ||
		signed.Size != size || !isBlobObjectVersion(signed.Generation, signed.Download.Storage) ||
		!md5Base64Re.MatchString(signed.MD5Hash) {
		return "", errors.New("project blob broker identity mismatch")
	}
	resp, err := doGetNoRedirect(ctx, httpClient, signed.Download.URL)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("project blob download failed: %d", resp.StatusCode)
	}
	if resp.Header.Get(generationHeaderName(signed.Download.Storage)) != signed.Generation {
		return "", errors.New("project blob generation changed")
	}

	md5Hash := md5.New()
	shaHash := sha256.New()
	buf := make([]byte, streamCopyBufSize)
	var total int64
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			total += int64(n)
			if total > signed.Size {
				return "", errors.New("project blob exceeds byte quota")
			}
			_, _ = md5Hash.Write(buf[:n])
			_, _ = shaHash.Write(buf[:n])
			if consume != nil {
				if cerr := consume(buf[:n]); cerr != nil {
					return "", cerr
				}
			}
		}
		if errors.Is(rerr, io.EOF) {
			break
		}
		if rerr != nil {
			return "", rerr
		}
	}
	if total != signed.Size || base64.StdEncoding.EncodeToString(md5Hash.Sum(nil)) != signed.MD5Hash {
		return "", errors.New("project blob size or checksum mismatch")
	}
	digest := hex.EncodeToString(shaHash.Sum(nil))
	if sha256Expected != "" && digest != sha256Expected {
		return "", errors.New("project blob content hash mismatch")
	}
	return digest, nil
}

func downloadBlob(ctx context.Context, client HydrationClient, httpClient *http.Client, slug, project, relative string, entry ManifestEntry, dest blobDestination) error {
	staging, err := os.MkdirTemp(filepath.Dir(dest.destination), ".blob-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(staging) }()

	tmpFile := filepath.Join(staging, "contents")
	f, err := os.OpenFile(tmpFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	sha, dlErr := readVerifiedBlob(ctx, client, httpClient, slug, "projects/"+project+"/"+relative, entry.GCSPath, entry.Size, entry.SHA256, false, func(chunk []byte) error {
		_, werr := f.Write(chunk)
		return werr
	})
	syncErr := f.Sync()
	closeErr := f.Close()
	if dlErr != nil {
		return dlErr
	}
	if syncErr != nil {
		return syncErr
	}
	if closeErr != nil {
		return closeErr
	}

	if dest.retained != nil {
		if sha != dest.retained.sha256 {
			return fmt.Errorf("remote project asset conflicts with local work: %s", relative)
		}
		cur, err := os.Lstat(dest.destination)
		if err != nil || !sameBlobStat(dest.retained.stat, cur) {
			return errors.New("project blob changed during restoration")
		}
		return nil
	}
	if dest.replacement != nil {
		cur, err := os.Lstat(dest.destination)
		if err != nil || !sameBlobStat(dest.replacement, cur) {
			return errors.New("project blob changed during restoration")
		}
		return os.Rename(tmpFile, dest.destination)
	}
	return os.Link(tmpFile, dest.destination)
}

func hydrationManifest(ctx context.Context, client HydrationClient, httpClient *http.Client, input HydrateInput, prefix string) (Manifest, string, error) {
	contents, exists, err := readProjectFile(input.Destination, ".files", projectManifestFile, true)
	if err != nil {
		return nil, "", err
	}
	if exists {
		m, err := parseManifest(manifestObjectPath(prefix), contents)
		return m, "", err
	}
	signed, err := client.WorkspaceManifestReadURL(ctx, input.Slug, input.Project)
	if err != nil {
		return nil, "", err
	}
	resp, err := doGetNoRedirect(ctx, httpClient, signed.URL)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		ser, _ := serializeManifest(Manifest{})
		if err := writeProjectFile(input.Destination, ".files", projectManifestFile, ser, true, true); err != nil {
			return nil, "", err
		}
		return Manifest{}, "", nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, "", fmt.Errorf("project blob manifest failed: %d", resp.StatusCode)
	}
	generation := resp.Header.Get(generationHeaderName(signed.Storage))
	if generation == "" || !isBlobObjectVersion(generation, signed.Storage) {
		return nil, "", errors.New("project blob manifest lacks generation")
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, manifestMaxBytes+1))
	if err != nil {
		return nil, "", err
	}
	if len(raw) > manifestMaxBytes {
		return nil, "", errors.New("project blob exceeds byte quota")
	}
	m, err := parseManifest(manifestObjectPath(prefix), string(raw))
	if err != nil {
		return nil, "", err
	}
	ser, err := serializeManifest(m)
	if err != nil {
		return nil, "", err
	}
	if err := writeProjectFile(input.Destination, ".files", projectManifestFile, ser, true, true); err != nil {
		return nil, "", err
	}
	return m, generation, nil
}

func Hydrate(ctx context.Context, client HydrationClient, httpClient *http.Client, usersRoot string, input HydrateInput) (HydrateResult, error) {
	if usersRoot == "" {
		usersRoot = defaultCustomersDir
	}
	lease, err := acquireWorkspaceMutationLease(input.Destination, usersRoot)
	if err != nil {
		return HydrateResult{}, err
	}
	defer func() { _ = lease.Release() }()

	if !ownerProjectRe.MatchString(input.Slug) || !ownerProjectRe.MatchString(input.Project) || input.MaxBytes < 0 {
		return HydrateResult{}, errors.New("invalid project blob materialization scope or quota")
	}
	rootInfo, err := os.Lstat(input.Destination)
	if err != nil {
		return HydrateResult{}, err
	}
	if rootInfo.Mode()&os.ModeSymlink != 0 || !rootInfo.IsDir() {
		return HydrateResult{}, errors.New("project blob root is a symlink or non-directory")
	}
	prefix := fmt.Sprintf("customers/%s/projects/%s", input.Slug, input.Project)
	manifest, generation, err := hydrationManifest(ctx, client, httpClient, input, prefix)
	if err != nil {
		return HydrateResult{}, err
	}

	materialized := Manifest{}
	if err := withMaterializedProjectAssets(input.Destination, prefix, func(files Manifest) error {
		for k, v := range files {
			materialized[k] = v
		}
		return nil
	}); err != nil {
		return HydrateResult{}, err
	}

	selectedSet := make(map[string]bool, len(input.Paths))
	if input.Paths != nil {
		for _, p := range input.Paths {
			if _, ok := manifest[p]; !ok {
				return HydrateResult{}, errors.New("requested asset is not in the project manifest")
			}
			selectedSet[p] = true
		}
	}

	var keys []string
	for k := range manifest {
		if input.Paths == nil || selectedSet[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	if len(keys) > maxManifestEntries {
		return HydrateResult{}, errors.New("project blob manifest exceeds quota")
	}

	type pendingItem struct {
		relative string
		entry    ManifestEntry
		dest     blobDestination
	}
	var pending []pendingItem
	var totalBytes int64
	deferred := 0

	for _, rel := range keys {
		entry := manifest[rel]
		var priorPtr *ManifestEntry
		if p, ok := materialized[rel]; ok {
			priorPtr = &p
		}
		dest, err := prepareBlobPath(input.Destination, rel, entry, priorPtr, input.PreserveExisting)
		if err != nil {
			return HydrateResult{}, err
		}
		if dest == nil {
			materialized[rel] = entry
			continue
		}
		if input.Paths == nil && input.PreserveExisting && priorPtr != nil && priorPtr.GCSPath == entry.GCSPath && priorPtr.UploadedAt == entry.UploadedAt {
			continue
		}
		if entry.Size > maxExistingBlobBytes || totalBytes+entry.Size > input.MaxBytes {
			if input.AllowDeferred && dest.replacement == nil && dest.retained == nil {
				deferred++
				continue
			}
			return HydrateResult{}, errors.New("project blob manifest exceeds quota")
		}
		totalBytes += entry.Size
		pending = append(pending, pendingItem{relative: rel, entry: entry, dest: *dest})
	}

	downloadedCount := 0
	for _, item := range pending {
		if err := downloadBlob(ctx, client, httpClient, input.Slug, input.Project, item.relative, item.entry, item.dest); err != nil {
			return HydrateResult{}, err
		}
		materialized[item.relative] = item.entry
		if item.dest.retained == nil {
			downloadedCount++
		}
	}

	if err := withMaterializedProjectAssets(input.Destination, prefix, func(files Manifest) error {
		for k, v := range materialized {
			files[k] = v
		}
		return nil
	}); err != nil {
		return HydrateResult{}, err
	}

	if input.MarkRestoreReady {
		if err := markRestored(input); err != nil {
			return HydrateResult{}, err
		}
	}
	return HydrateResult{
		Bytes:      totalBytes,
		Files:      downloadedCount,
		Generation: generation,
		Deferred:   deferred,
	}, nil
}

func RunWithIO(ctx context.Context, args []string, opts Options) int {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	stdout := opts.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}

	run := func() error {
		var command, project string
		var paths []string
		if len(args) > 0 {
			command = args[0]
		}
		if len(args) > 1 {
			project = args[1]
		}
		if len(args) > 2 {
			paths = args[2:]
		}
		slug, err := identity.UserClaimSlug(lookup)
		if err != nil {
			return err
		}
		gatewayID := lookup("GATEWAY_ID")
		if command != "restore" || !identity.IsValidProjectID(project) || len(paths) == 0 || !identity.IsValidUsername(slug) || gatewayID == "" {
			return errors.New(octoProjectUsage)
		}
		customersDir := lookup("CUSTOMERS_DIR")
		if customersDir == "" {
			customersDir = defaultCustomersDir
		}
		destination := filepath.Join(customersDir, slug, "projects", project)
		maxBytes, err := assetBudget(destination)
		if err != nil {
			return err
		}
		client := opts.Client
		if client == nil {
			client = fleetbroker.NewClient(gatewayID, "", fleetbroker.ClientOptions{
				LookupEnv:  lookup,
				HTTPClient: opts.HTTPClient,
			})
		}
		res, err := Hydrate(ctx, client, opts.HTTPClient, customersDir, HydrateInput{
			Slug:             slug,
			Project:          project,
			Destination:      destination,
			MaxBytes:         maxBytes,
			PreserveExisting: true,
			Paths:            paths,
		})
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(stdout, "Restored %d assets (%d bytes). Existing local files retained.\n", res.Files, res.Bytes)
		return nil
	}

	if err := run(); err != nil {
		_, _ = fmt.Fprintln(stderr, err.Error())
		return 1
	}
	return 0
}

func Run(args []string) int {
	return RunWithIO(context.Background(), args, Options{})
}

func AcquireRestoreLease(dir, root, metadata string) (*sysconfiglease.SyncLease, error) {
	lock, ok, err := projectMutationLeaseGitDir(dir, root)
	if err != nil {
		return nil, err
	}
	if !ok {
		lock = metadata
	}
	lease, err := sysconfiglease.AcquireSyncLease(sysconfiglease.SyncLeaseOptions{OpenClawDir: lock, LockName: workspaceMutationLock})
	if err == nil && lease == nil {
		return nil, errors.New("workspace restore checkout is already in use")
	}
	return lease, err
}

func VerifyPinnedBlobs(ctx context.Context, client HydrationClient, httpClient *http.Client, slug, project, contents string) error {
	if !identity.IsValidUsername(slug) || project != "" && !identity.IsValidProjectID(project) || len(contents) > manifestMaxBytes {
		return errors.New("invalid pinned workspace manifest scope")
	}
	prefix := ""
	if project != "" {
		prefix = "projects/" + project + "/"
	}
	entries, err := parseManifest(manifestObjectPath(strings.TrimSuffix("customers/"+slug+"/"+prefix, "/")), contents)
	if err != nil {
		return err
	}
	if len(entries) > maxManifestEntries {
		return errors.New("pinned workspace manifest exceeds quota")
	}
	ctx, cancel := context.WithTimeout(ctx, blobDeadline)
	defer cancel()
	for rel, entry := range entries {
		if client == nil || entry.Size > maxExistingBlobBytes {
			return errors.New("pinned workspace blob cannot be verified")
		}
		if _, err := readVerifiedBlob(ctx, client, httpClient, slug, prefix+rel, entry.GCSPath, entry.Size, entry.SHA256, project == "", nil); err != nil {
			return err
		}
	}
	return nil
}
