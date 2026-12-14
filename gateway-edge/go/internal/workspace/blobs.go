package workspace

import (
	"bytes"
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
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/workspacegit"
)

const (
	BinarySniffBytes      = 8000
	MaxDivertedBlobBytes  = 100 * 1024 * 1024
	MaxManifestBytes      = 10 * 1024 * 1024
	MaxManifestEntries    = 20_000
	MaxMaterializedBytes  = 512 * 1024 * 1024
	ManifestObjectSuffix  = ".files/manifest.json"
	ProjectStateDirectory = ".octogee-state"
	retainedSnapshotMax   = 100_000
)

var (
	neverDivertPrefixes = []string{".blobs/", ".files/", ".git/"}
	reservedManifestSeg = map[string]bool{"runtime-state": true, "__proto__": true, "constructor": true, "prototype": true}
	hexSHA256Re         = regexp.MustCompile(`^[a-f0-9]{64}$`)
	base64MD5Re         = regexp.MustCompile(`^[A-Za-z0-9+/]{22}==$`)
	uuidPatternRe       = regexp.MustCompile(`^[0-9a-f]{8}-(?:[0-9a-f]{4}-){3}[0-9a-f]{12}$`)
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

type BlobTarget struct {
	Slug        string
	ProjectSlug *string
	GCSPrefix   string
}

type DivertedBlob struct {
	Path string `json:"path"`
	Size int64  `json:"size"`
}

type DivertResult struct {
	Diverted    []DivertedBlob
	Failures    []string
	FailedPaths []string
}

type SignedBlobURL struct {
	URL             string            `json:"url"`
	Method          string            `json:"method"`
	GCSPath         string            `json:"gcsPath"`
	Storage         string            `json:"storage,omitempty"`
	RequiredHeaders map[string]string `json:"requiredHeaders,omitempty"`
}

type BlobMaterialization struct {
	Download   SignedBlobURL `json:"download"`
	Generation string        `json:"generation"`
	Size       int64         `json:"size"`
	MD5Hash    string        `json:"md5Hash"`
}

type StoredBlob struct {
	GCSPath        string `json:"gcsPath"`
	Size           int64  `json:"size"`
	SHA256         string `json:"sha256,omitempty"`
	ThumbnailURL   string `json:"thumbnailUrl,omitempty"`
	ThumbnailError string `json:"thumbnailError,omitempty"`
}

type BlobStoreFunc func(ctx context.Context, target BlobTarget, relPath string, contents []byte, mimeType string, immutable bool) (StoredBlob, error)

type BrokerBlobClient interface {
	UploadProjectBlob(ctx context.Context, target BlobTarget, contents []byte, mimeType string) (StoredBlob, error)
	UploadWorkspaceBlob(ctx context.Context, target BlobTarget, relPath string, contents []byte, mimeType string) (StoredBlob, error)
	ManifestReadURL(ctx context.Context, slug, projectSlug string) (SignedBlobURL, error)
	MaterializationReadURL(ctx context.Context, slug, path string, size int64, sha256Hex string, workspace bool) (BlobMaterialization, error)
}

type HTTPBrokerBlobClient struct {
	BaseURL string
	Client  *http.Client
	Getenv  func(string) string
}

func (c *HTTPBrokerBlobClient) getenv(k string) string {
	if c.Getenv != nil {
		return c.Getenv(k)
	}
	return os.Getenv(k)
}

func (c *HTTPBrokerBlobClient) httpClient() *http.Client {
	if c.Client != nil {
		return c.Client
	}
	return http.DefaultClient
}

func (c *HTTPBrokerBlobClient) brokerPost(ctx context.Context, route string, body map[string]any, hdrs http.Header, out any) error {
	base := strings.TrimRight(c.BaseURL, "/")
	if base == "" {
		return errors.New("fleet broker URL is required")
	}
	payloadMap := map[string]any{"gatewayId": c.getenv("GATEWAY_ID")}
	for k, v := range body {
		payloadMap[k] = v
	}
	raw, _ := json.Marshal(payloadMap)
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	for k, vals := range hdrs {
		for _, v := range vals {
			h.Add(k, v)
		}
	}
	resp, err := auth.InternalFetch(ctx, http.MethodPost, base+"/internal/fleet/blob/"+route, h, raw, auth.InternalFetchOptions{
		Client:  c.httpClient(),
		Timeout: 120 * time.Second,
		Getenv:  c.getenv,
	})
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("project asset %s failed: HTTP %d", route, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
}

func isBlobObjectVersion(generation, storage string) bool {
	if generation == "" {
		return false
	}
	if storage == "s3" {
		return len(generation) <= 256
	}
	for _, r := range generation {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func (c *HTTPBrokerBlobClient) isBlobDestination(upload SignedBlobURL, u *url.URL) bool {
	if u.User != nil {
		return false
	}
	if upload.Storage != "s3" {
		return u.Scheme == "https" && u.Hostname() == "storage.googleapis.com"
	}
	endpoint := strings.TrimSpace(c.getenv("BLOB_S3_PUBLIC_ENDPOINT"))
	if endpoint == "" {
		return false
	}
	epURL, err := url.Parse(endpoint)
	if err != nil {
		return false
	}
	return u.Scheme == epURL.Scheme && u.Host == epURL.Host
}

func (c *HTTPBrokerBlobClient) assertUploadCapability(upload SignedBlobURL, gcsPath, md5Hash string, size int64) error {
	u, err := url.Parse(upload.URL)
	if err != nil {
		return errors.New("project asset upload identity mismatch")
	}
	writeOnce := upload.RequiredHeaders["x-goog-if-generation-match"] == "0"
	if upload.Storage == "s3" {
		writeOnce = upload.RequiredHeaders["if-none-match"] == "*"
	}
	if upload.GCSPath != gcsPath || upload.Method != http.MethodPut || !c.isBlobDestination(upload, u) || !writeOnce ||
		upload.RequiredHeaders["content-md5"] != md5Hash || upload.RequiredHeaders["content-length"] != strconv.FormatInt(size, 10) {
		return errors.New("project asset upload identity mismatch")
	}
	return nil
}

func (c *HTTPBrokerBlobClient) UploadProjectBlob(ctx context.Context, target BlobTarget, contents []byte, mimeType string) (StoredBlob, error) {
	if target.ProjectSlug == nil || *target.ProjectSlug == "" || target.GCSPrefix != fmt.Sprintf("customers/%s/projects/%s", target.Slug, *target.ProjectSlug) {
		return StoredBlob{}, errors.New("invalid project asset scope")
	}
	sum256 := sha256.Sum256(contents)
	shaHex := hex.EncodeToString(sum256[:])
	sumMD5 := md5.Sum(contents)
	md5B64 := base64.StdEncoding.EncodeToString(sumMD5[:])
	gcsPath := fmt.Sprintf("%s/.objects/%s", target.GCSPrefix, shaHex)
	sidecarHdrs, err := auth.SidecarBrokerHeaders("", c.getenv)
	if err != nil {
		return StoredBlob{}, err
	}
	var upload SignedBlobURL
	if err := c.brokerPost(ctx, "project/upload-url", map[string]any{
		"slug":        target.Slug,
		"projectSlug": *target.ProjectSlug,
		"sha256":      shaHex,
		"size":        len(contents),
		"md5Hash":     md5B64,
		"mimeType":    mimeType,
	}, sidecarHdrs, &upload); err != nil {
		return StoredBlob{}, err
	}
	if err := c.assertUploadCapability(upload, gcsPath, md5B64, int64(len(contents))); err != nil {
		return StoredBlob{}, err
	}
	putCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(putCtx, http.MethodPut, upload.URL, bytes.NewReader(contents))
	if err != nil {
		return StoredBlob{}, err
	}
	for k, v := range upload.RequiredHeaders {
		req.Header.Set(k, v)
	}
	req.Header.Set("Content-Type", mimeType)
	noRedirectClient := *c.httpClient()
	noRedirectClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	putResp, err := noRedirectClient.Do(req)
	if err != nil {
		return StoredBlob{}, err
	}
	_ = putResp.Body.Close()
	if (putResp.StatusCode < 200 || putResp.StatusCode >= 300) && putResp.StatusCode != http.StatusPreconditionFailed {
		return StoredBlob{}, fmt.Errorf("project asset upload failed: HTTP %d", putResp.StatusCode)
	}
	credHdrs, err := auth.GatewayCredentialHeaders("", c.getenv)
	if err != nil {
		return StoredBlob{}, err
	}
	var verified BlobMaterialization
	if err := c.brokerPost(ctx, "materialization/read-url", map[string]any{
		"slug":   target.Slug,
		"path":   fmt.Sprintf("projects/%s/asset", *target.ProjectSlug),
		"sha256": shaHex,
		"size":   len(contents),
	}, credHdrs, &verified); err != nil {
		return StoredBlob{}, err
	}
	if verified.Download.GCSPath != gcsPath || verified.Size != int64(len(contents)) || verified.MD5Hash != md5B64 ||
		!isBlobObjectVersion(verified.Generation, verified.Download.Storage) {
		return StoredBlob{}, errors.New("project asset upload checksum mismatch")
	}
	return StoredBlob{GCSPath: gcsPath, SHA256: shaHex, Size: int64(len(contents))}, nil
}

func (c *HTTPBrokerBlobClient) UploadWorkspaceBlob(ctx context.Context, target BlobTarget, relPath string, contents []byte, mimeType string) (StoredBlob, error) {
	if target.ProjectSlug != nil || target.GCSPrefix != "customers/"+target.Slug || !IsManifestPath(relPath) ||
		relPath == "projects" || strings.HasPrefix(relPath, "projects/") || len(contents) > MaxDivertedBlobBytes {
		return StoredBlob{}, errors.New("invalid workspace blob scope")
	}
	sidecarHdrs, err := auth.SidecarBrokerHeaders("", c.getenv)
	if err != nil {
		return StoredBlob{}, err
	}
	var bodyBuf bytes.Buffer
	mw := multipart.NewWriter(&bodyBuf)
	_ = mw.WriteField("slug", target.Slug)
	_ = mw.WriteField("path", relPath)
	partHdr := make(textproto.MIMEHeader)
	partHdr.Set("Content-Disposition", `form-data; name="file"; filename="workspace-blob"`)
	partHdr.Set("Content-Type", mimeType)
	fw, err := mw.CreatePart(partHdr)
	if err != nil {
		return StoredBlob{}, err
	}
	if _, err := fw.Write(contents); err != nil {
		return StoredBlob{}, err
	}
	if err := mw.Close(); err != nil {
		return StoredBlob{}, err
	}
	h := make(http.Header)
	for k, vals := range sidecarHdrs {
		for _, v := range vals {
			h.Add(k, v)
		}
	}
	h.Set("Content-Type", mw.FormDataContentType())
	base := strings.TrimRight(c.BaseURL, "/")
	resp, err := auth.InternalFetch(ctx, http.MethodPost, base+"/internal/fleet/blob/workspace/upload", h, bodyBuf.Bytes(), auth.InternalFetchOptions{
		Client:  c.httpClient(),
		Timeout: 120 * time.Second,
		Getenv:  c.getenv,
	})
	if err != nil {
		return StoredBlob{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return StoredBlob{}, fmt.Errorf("workspace blob upload failed: HTTP %d", resp.StatusCode)
	}
	var res StoredBlob
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&res); err != nil {
		return StoredBlob{}, errors.New("workspace blob upload acknowledgement mismatch")
	}
	expectedPath := target.GCSPrefix + "/" + relPath
	if res.GCSPath != expectedPath || res.Size != int64(len(contents)) {
		return StoredBlob{}, errors.New("workspace blob upload acknowledgement mismatch")
	}
	return res, nil
}

func (c *HTTPBrokerBlobClient) ManifestReadURL(ctx context.Context, slug, projectSlug string) (SignedBlobURL, error) {
	hdrs, err := auth.GatewayCredentialHeaders("", c.getenv)
	if err != nil {
		return SignedBlobURL{}, err
	}
	body := map[string]any{"slug": slug}
	if projectSlug != "" {
		body["projectSlug"] = projectSlug
	}
	var out SignedBlobURL
	route := "manifest/read-url"
	if projectSlug != "" {
		route = "materialization/" + route
	}
	err = c.brokerPost(ctx, route, body, hdrs, &out)
	return out, err
}

func (c *HTTPBrokerBlobClient) MaterializationReadURL(ctx context.Context, slug, p string, size int64, sha256Hex string, workspace bool) (BlobMaterialization, error) {
	hdrs, err := auth.GatewayCredentialHeaders("", c.getenv)
	if err != nil {
		return BlobMaterialization{}, err
	}
	body := map[string]any{
		"slug": slug,
		"path": p,
		"size": size,
	}
	if sha256Hex != "" {
		body["sha256"] = sha256Hex
	}
	if workspace {
		body["workspace"] = true
	}
	var out BlobMaterialization
	err = c.brokerPost(ctx, "materialization/read-url", body, hdrs, &out)
	return out, err
}

func LooksBinary(sample []byte) bool {
	limit := len(sample)
	if limit > BinarySniffBytes {
		limit = BinarySniffBytes
	}
	return bytes.IndexByte(sample[:limit], 0) >= 0
}

func IsDivertablePath(relPath string) bool {
	if relPath == "" || strings.HasPrefix(relPath, "/") || strings.ContainsRune(relPath, '\x00') {
		return false
	}
	for _, seg := range strings.Split(relPath, "/") {
		if seg == ".." || seg == "." || seg == "" {
			return false
		}
	}
	for _, p := range neverDivertPrefixes {
		if strings.HasPrefix(relPath, p) {
			return false
		}
	}
	return true
}

func IsManifestPath(value string) bool {
	if value == "" || len(value) > 1024 || strings.HasPrefix(value, "/") || strings.ContainsRune(value, '\\') || strings.ContainsRune(value, '\x00') {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if part == "" || part == "." || part == ".." || strings.HasPrefix(part, ".") || reservedManifestSeg[part] {
			return false
		}
	}
	return true
}

func ParseManifest(objectPath, contents string) (Manifest, error) {
	tail := "/" + ManifestObjectSuffix
	if !strings.HasSuffix(objectPath, tail) {
		return nil, fmt.Errorf("manifest at %s is unreadable: invalid manifest object path", objectPath)
	}
	gcsPrefix := strings.TrimSuffix(objectPath, tail)
	var raw map[string]ManifestEntry
	if err := json.Unmarshal([]byte(contents), &raw); err != nil {
		return nil, fmt.Errorf("manifest at %s is unreadable: %w", objectPath, err)
	}
	if raw == nil {
		return nil, fmt.Errorf("manifest at %s is unreadable: expected a JSON object", objectPath)
	}
	for p, entry := range raw {
		if !IsManifestPath(p) || entry.Type != "blob" || entry.Size < 0 || entry.MimeType == "" || entry.UploadedAt == "" {
			return nil, fmt.Errorf("manifest at %s is unreadable: invalid entry at %s", objectPath, p)
		}
		if entry.SHA256 == "" {
			if entry.GCSPath != gcsPrefix+"/"+p {
				return nil, fmt.Errorf("manifest at %s is unreadable: invalid entry at %s", objectPath, p)
			}
		} else {
			if !hexSHA256Re.MatchString(entry.SHA256) || entry.GCSPath != gcsPrefix+"/.objects/"+entry.SHA256 {
				return nil, fmt.Errorf("manifest at %s is unreadable: invalid entry at %s", objectPath, p)
			}
		}
	}
	return Manifest(raw), nil
}

func SerializeManifest(m Manifest) (string, error) {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return "", err
	}
	return string(b) + "\n", nil
}

func MimeTypeForPath(relPath string) string {
	ext := strings.ToLower(filepath.Ext(relPath))
	if ext != "" {
		if t := mime.TypeByExtension(ext); t != "" {
			return t
		}
	}
	switch ext {
	case ".png":
		return "image/png"
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".webp":
		return "image/webp"
	case ".pdf":
		return "application/pdf"
	case ".zip":
		return "application/zip"
	default:
		return "application/octet-stream"
	}
}

type fileSnap struct {
	size     int64
	modTime  int64
	dev, ino uint64
	changed  syscall.Timespec
}

func snapFromInfo(fi os.FileInfo) fileSnap {
	s := fileSnap{size: fi.Size(), modTime: fi.ModTime().UnixNano()}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		s.dev, s.ino, s.changed = uint64(st.Dev), st.Ino, workspacegit.ChangeTime(st)
	}
	return s
}

var (
	retainedMu    sync.Mutex
	retainedCache = map[string]struct {
		snap     fileSnap
		manifest ManifestEntry
	}{}
)

func openConfinedRegularFile(rootDir, relPath string) (*os.File, string, os.FileInfo, error) {
	if !IsDivertablePath(relPath) {
		return nil, "", nil, errors.New("path is outside the user workspace")
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, "", nil, err
	}
	st, err := os.Lstat(absRoot)
	if err != nil || st.Mode()&os.ModeSymlink != 0 || !st.IsDir() {
		return nil, "", nil, errors.New("symlink or non-directory path component, not diverted")
	}
	parts := strings.Split(relPath, "/")
	cur := absRoot
	for _, seg := range parts[:len(parts)-1] {
		cur = filepath.Join(cur, seg)
		ist, err := os.Lstat(cur)
		if err != nil {
			return nil, "", nil, err
		}
		if ist.Mode()&os.ModeSymlink != 0 || !ist.IsDir() {
			return nil, "", nil, errors.New("symlink or non-directory path component, not diverted")
		}
	}
	target := filepath.Join(cur, parts[len(parts)-1])
	lst, err := os.Lstat(target)
	if err != nil {
		return nil, "", nil, err
	}
	if lst.Mode()&os.ModeSymlink != 0 {
		return nil, "", nil, errors.New("symlink or non-directory path component, not diverted")
	}
	f, err := os.OpenFile(target, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, "", nil, err
	}
	fst, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, "", nil, err
	}
	return f, target, fst, nil
}

func atomicWriteFile(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func ReadProjectAssetManifest(root, gcsPrefix string) (Manifest, bool, error) {
	p := filepath.Join(root, ".files", "manifest.json")
	data, err := os.ReadFile(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, nil
		}
		return nil, false, err
	}
	m, err := ParseManifest(gcsPrefix+"/"+ManifestObjectSuffix, string(data))
	if err != nil {
		return nil, false, err
	}
	return m, true, nil
}

func ReadMaterializedProjectAssets(root, gcsPrefix string) (Manifest, error) {
	id, err := projectCheckoutIdentity(root, false)
	if os.IsNotExist(err) {
		return Manifest{}, nil
	}
	if err != nil {
		return nil, err
	}
	return readMaterializedAssets(root, gcsPrefix, id)
}

func readMaterializedAssets(root, gcsPrefix, id string) (Manifest, error) {
	assetsPath := filepath.Join(filepath.Dir(root), ProjectStateDirectory, filepath.Base(root)+".assets.json")
	raw, err := os.ReadFile(assetsPath)
	if err != nil {
		if os.IsNotExist(err) {
			return Manifest{}, nil
		}
		return nil, err
	}
	var state struct {
		Version  int             `json:"version"`
		Prefix   string          `json:"prefix"`
		Identity string          `json:"identity"`
		Files    json.RawMessage `json:"files"`
	}
	if err := json.Unmarshal(raw, &state); err != nil || state.Version != 1 || state.Prefix != gcsPrefix {
		return Manifest{}, errors.New("project asset materialization owner differs")
	}
	if state.Identity != id {
		return Manifest{}, nil
	}
	return ParseManifest(gcsPrefix+"/"+ManifestObjectSuffix, string(state.Files))
}

func writeMaterializedProjectAssets(root, gcsPrefix, identity string, files Manifest) error {
	assetsPath := filepath.Join(filepath.Dir(root), ProjectStateDirectory, filepath.Base(root)+".assets.json")
	raw, err := json.Marshal(map[string]any{
		"version":  1,
		"prefix":   gcsPrefix,
		"identity": identity,
		"files":    files,
	})
	if err != nil {
		return err
	}
	return atomicWriteFile(assetsPath, raw, 0o600)
}

func projectCheckoutIdentity(root string, create bool) (string, error) {
	gitPath := filepath.Join(root, ".git")
	if id, ok, err := workspacegit.ProjectGitfileIdentity(root); ok || err != nil {
		return id, err
	}
	if _, err := os.Lstat(gitPath); err != nil {
		return "", err
	}
	idPath := filepath.Join(gitPath, "octogee-checkout.json")
	raw, err := os.ReadFile(idPath)
	if err != nil {
		if !os.IsNotExist(err) || !create {
			return "", err
		}
		var b [16]byte
		_, _ = io.ReadFull(rand.Reader, b[:])
		b[6] = (b[6] & 0x0f) | 0x40
		b[8] = (b[8] & 0x3f) | 0x80
		hx := hex.EncodeToString(b[:])
		id := hx[0:8] + "-" + hx[8:12] + "-" + hx[12:16] + "-" + hx[16:20] + "-" + hx[20:32]
		raw, _ = json.Marshal(map[string]any{"version": 1, "id": id})
		if err := atomicWriteFile(idPath, raw, 0o600); err != nil {
			return "", err
		}
	}
	var parsed struct {
		Version int    `json:"version"`
		ID      string `json:"id"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Version != 1 || !uuidPatternRe.MatchString(parsed.ID) {
		return "", errors.New("invalid project checkout identity")
	}
	return parsed.ID, nil
}

func ReadProjectRestoreState(root, slug, project string) (string, error) {
	// The isolated supervisor writes the checkout ID and restore receipt
	// during PrepareAssets. A missing ID is pending, a malformed one is an error.
	identity, err := projectCheckoutIdentity(root, false)
	if err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err != nil || identity == "" {
		return "unrestored", nil
	}
	readyPath := filepath.Join(filepath.Dir(root), ProjectStateDirectory, filepath.Base(root)+".json")
	raw, err := os.ReadFile(readyPath)
	if err != nil {
		if os.IsNotExist(err) {
			return "unrestored", nil
		}
		return "", err
	}
	var state projectRestoreReceipt
	if err := json.Unmarshal(raw, &state); err != nil {
		return "", err
	}
	if state.Version != 1 || state.Slug != slug || state.Project != project {
		return "", errors.New("project restore owner differs")
	}
	if state.Checkout != identity {
		return "unrestored", nil
	}
	manifestBytes, err := os.ReadFile(filepath.Join(root, ".files", "manifest.json"))
	var manifestStr *string
	if err == nil {
		s := string(manifestBytes)
		manifestStr = &s
	}
	if projectAssetVersion(identity, manifestStr) == state.Identity {
		return "ready", nil
	}
	return "manifest-changed", nil
}

func projectAssetVersion(checkout string, manifest *string) string {
	raw, _ := json.Marshal([]any{checkout, manifest})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func DivertWorktreeBinaries(
	ctx context.Context,
	runner GitRunner,
	store BlobStoreFunc,
	customerDir string,
	target BlobTarget,
	retainLocalFiles bool,
	excludePaths []string,
) DivertResult {
	entries, gerr := GitStatus(ctx, runner, customerDir, true)
	if gerr != nil {
		return DivertResult{Failures: []string{"git status failed: " + string(gerr.Code)}}
	}
	var res DivertResult
	var assets *projectAssetEdit
	var manifest Manifest
	if retainLocalFiles {
		var err error
		assets, err = beginProjectAssets(customerDir, target.GCSPrefix)
		if err != nil {
			return DivertResult{Failures: []string{err.Error()}, FailedPaths: []string{ManifestObjectSuffix}}
		}
		manifest = assets.manifest
	}
	candidateSet := map[string]bool{}
	for _, e := range entries {
		if e.Change != "deleted" {
			candidateSet[e.Path] = true
		}
	}
	for k := range manifest {
		candidateSet[k] = true
	}
	allExcludes := append([]string{OpenClawScratchPath}, excludePaths...)

	for name := range candidateSet {
		skip := false
		for _, ex := range allExcludes {
			if name == ex || strings.HasPrefix(name, ex+"/") {
				skip = true
				break
			}
		}
		if skip || !IsDivertablePath(name) {
			continue
		}
		_, known := manifest[name]
		blob, err := divertSingleBinary(ctx, store, customerDir, name, target, assets, known)
		if err != nil {
			if known && os.IsNotExist(err) {
				continue
			}
			res.Failures = append(res.Failures, fmt.Sprintf("%s: %v", name, err))
			res.FailedPaths = append(res.FailedPaths, name)
			continue
		}
		if blob != nil {
			res.Diverted = append(res.Diverted, *blob)
		}
	}
	if assets != nil && len(res.Failures) == 0 {
		if err := assets.save(); err != nil {
			res.Failures = append(res.Failures, err.Error())
			res.FailedPaths = append(res.FailedPaths, ManifestObjectSuffix)
		}
	}
	return res
}

func divertSingleBinary(
	ctx context.Context,
	store BlobStoreFunc,
	customerDir, relPath string,
	target BlobTarget,
	assets *projectAssetEdit,
	knownAsset bool,
) (*DivertedBlob, error) {
	f, fullPath, beforeStat, err := openConfinedRegularFile(customerDir, relPath)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if !beforeStat.Mode().IsRegular() {
		return nil, nil
	}
	if beforeStat.Size() > MaxDivertedBlobBytes {
		return nil, fmt.Errorf("%d bytes exceeds the blob limit", beforeStat.Size())
	}
	cacheKey := customerDir + "\x00" + target.GCSPrefix + "\x00" + relPath
	snap := snapFromInfo(beforeStat)
	if assets != nil && knownAsset {
		retainedMu.Lock()
		cached, ok := retainedCache[cacheKey]
		retainedMu.Unlock()
		if ok && cached.snap == snap && sameAsset(cached.manifest, assets.manifest[relPath]) && sameAsset(cached.manifest, assets.local[relPath]) {
			return &DivertedBlob{Path: relPath, Size: beforeStat.Size()}, nil
		}
	}

	contents, err := io.ReadAll(io.LimitReader(f, MaxDivertedBlobBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(contents)) > MaxDivertedBlobBytes {
		return nil, fmt.Errorf("%d bytes exceeds the blob limit", len(contents))
	}
	afterStat, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if int64(len(contents)) != beforeStat.Size() || snapFromInfo(afterStat) != snap {
		return nil, errors.New("file changed while reading")
	}
	if !knownAsset && !LooksBinary(contents) {
		return nil, nil
	}
	mimeType := MimeTypeForPath(relPath)

	if assets != nil {
		sum256 := sha256.Sum256(contents)
		shaHex := hex.EncodeToString(sum256[:])
		entry, exists := assets.manifest[relPath]
		if !exists || entry.SHA256 != shaHex {
			stored, err := store(ctx, target, relPath, contents, mimeType, true)
			if err != nil {
				return nil, err
			}
			latest, err := os.Lstat(fullPath)
			if err != nil || !os.SameFile(latest, afterStat) || snapFromInfo(latest) != snap {
				return nil, errors.New("file changed during remote save")
			}
			if stored.SHA256 != shaHex || stored.Size != int64(len(contents)) || stored.GCSPath != target.GCSPrefix+"/.objects/"+shaHex {
				return nil, errors.New("project asset upload identity mismatch")
			}
			entry = ManifestEntry{
				Type:       "blob",
				GCSPath:    stored.GCSPath,
				SHA256:     stored.SHA256,
				Size:       stored.Size,
				MimeType:   mimeType,
				UploadedAt: time.Now().UTC().Format(time.RFC3339Nano),
			}
			assets.manifest[relPath] = entry
		}
		assets.local[relPath] = entry
		retainedMu.Lock()
		if len(retainedCache) >= retainedSnapshotMax {
			for k := range retainedCache {
				delete(retainedCache, k)
				break
			}
		}
		retainedCache[cacheKey] = struct {
			snap     fileSnap
			manifest ManifestEntry
		}{snap: snap, manifest: entry}
		retainedMu.Unlock()
		return &DivertedBlob{Path: relPath, Size: beforeStat.Size()}, nil
	}

	stagingDir, err := os.MkdirTemp(filepath.Dir(customerDir), ".octogee-diversion-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(stagingDir)
	stagedPath := filepath.Join(stagingDir, "payload")
	if err := os.Rename(fullPath, stagedPath); err != nil {
		return nil, err
	}
	stagedStat, err := os.Lstat(stagedPath)
	// Moving to the staging directory itself advances ctime.
	if err != nil || !stagedStat.Mode().IsRegular() || !os.SameFile(stagedStat, afterStat) || stagedStat.Size() != snap.size || stagedStat.ModTime().UnixNano() != snap.modTime {
		_ = os.Link(stagedPath, fullPath)
		return nil, errors.New("file changed before diversion")
	}
	if _, err := store(ctx, target, relPath, contents, mimeType, false); err != nil {
		_ = os.Link(stagedPath, fullPath)
		return nil, err
	}
	_ = os.Remove(stagedPath)
	return &DivertedBlob{Path: relPath, Size: beforeStat.Size()}, nil
}

func VerifyPinnedWorkspaceBlobs(ctx context.Context, client BrokerBlobClient, httpClient *http.Client, slug, project, manifestContents string) error {
	if !IsValidUsername(slug) || (project != "" && !IsValidProjectID(project)) {
		return errors.New("invalid pinned workspace blob scope")
	}
	prefix := "customers/" + slug
	if project != "" {
		prefix = fmt.Sprintf("customers/%s/projects/%s", slug, project)
	}
	manifest, err := ParseManifest(prefix+"/"+ManifestObjectSuffix, manifestContents)
	if err != nil {
		return err
	}
	if len(manifest) > MaxManifestEntries {
		return errors.New("pinned workspace blob manifest exceeds quota")
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	for relPath, entry := range manifest {
		if err := readPinnedBlob(ctx, client, httpClient, slug, project, relPath, entry, io.Discard); err != nil {
			return err
		}
	}
	return nil
}

// Export and restore verify the same object version and checksums before using its contents.
func (c *HTTPBrokerBlobClient) ReadPinnedBlob(ctx context.Context, slug, project, name string, entry ManifestEntry) ([]byte, error) {
	var b bytes.Buffer
	if err := readPinnedBlob(ctx, c, c.httpClient(), slug, project, name, entry, &b); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

func readPinnedBlob(ctx context.Context, client BrokerBlobClient, httpClient *http.Client, slug, project, relPath string, entry ManifestEntry, output io.Writer) error {
	if entry.Size > MaxMaterializedBytes {
		return errors.New("pinned workspace blob exceeds object size limit")
	}
	reqPath := relPath
	workspace := true
	if project != "" {
		reqPath = "projects/" + project + "/" + relPath
		workspace = false
	}
	signed, err := client.MaterializationReadURL(ctx, slug, reqPath, entry.Size, entry.SHA256, workspace)
	if err != nil {
		return err
	}
	if signed.Download.GCSPath != entry.GCSPath || signed.Download.Method != http.MethodGet ||
		signed.Size != entry.Size || !isBlobObjectVersion(signed.Generation, signed.Download.Storage) ||
		!base64MD5Re.MatchString(signed.MD5Hash) {
		return errors.New("project blob broker identity mismatch")
	}
	dlReq, err := http.NewRequestWithContext(ctx, http.MethodGet, signed.Download.URL, nil)
	if err != nil {
		return err
	}
	if c, ok := client.(*HTTPBrokerBlobClient); ok && !c.isBlobDestination(signed.Download, dlReq.URL) {
		return errors.New("workspace blob destination mismatch")
	}
	noRedirect := *httpClient
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	dlResp, err := noRedirect.Do(dlReq)
	if err != nil {
		return err
	}
	genHdr := "x-goog-generation"
	if signed.Download.Storage == "s3" {
		genHdr = "x-amz-version-id"
	}
	if dlResp.StatusCode < 200 || dlResp.StatusCode >= 300 {
		_ = dlResp.Body.Close()
		return fmt.Errorf("project blob download failed: %d", dlResp.StatusCode)
	}
	if dlResp.Header.Get(genHdr) != signed.Generation {
		_ = dlResp.Body.Close()
		return errors.New("project blob generation changed")
	}
	hMD5 := md5.New()
	h256 := sha256.New()
	n, err := io.Copy(io.MultiWriter(hMD5, h256, output), io.LimitReader(dlResp.Body, signed.Size+1))
	_ = dlResp.Body.Close()
	if err != nil {
		return err
	}
	if n != signed.Size || base64.StdEncoding.EncodeToString(hMD5.Sum(nil)) != signed.MD5Hash {
		return errors.New("project blob size or checksum mismatch")
	}
	if entry.SHA256 != "" && hex.EncodeToString(h256.Sum(nil)) != entry.SHA256 {
		return errors.New("project blob content hash mismatch")
	}
	return nil
}

func (c *HTTPBrokerBlobClient) ReadExportManifest(ctx context.Context, slug, project string) (Manifest, error) {
	key := "customers/" + slug + "/"
	if project != "" {
		key += "projects/" + project + "/"
	}
	key += ManifestObjectSuffix
	signed, err := c.ManifestReadURL(ctx, slug, project)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, signed.URL, nil)
	if err != nil || signed.Method != http.MethodGet || signed.GCSPath != key || !c.isBlobDestination(signed, req.URL) {
		return nil, errors.New("workspace manifest destination mismatch")
	}
	client := *c.httpClient()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return Manifest{}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("workspace manifest read failed: %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, MaxManifestBytes+1))
	if err != nil || len(raw) > MaxManifestBytes {
		return nil, errors.New("invalid workspace manifest")
	}
	return ParseManifest(key, string(raw))
}
