package edgeroutes

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

const (
	maxAgentExportFiles      = 100
	maxAgentExportFileBytes  = 32 * 1024 * 1024
	maxAgentExportTotalBytes = 128 * 1024 * 1024
)

var (
	exportIDRe           = regexp.MustCompile(`^export-[a-z0-9-]{1,80}$`)
	exportApprovalHashRe = regexp.MustCompile(`^[a-f0-9]{64}$`)
	sqliteFileRe         = regexp.MustCompile(`(?i)\.(?:sqlite(?:3)?|db)(?:-(?:wal|shm|journal))?$`)
)

var exportExcludedDirs = map[string]bool{
	".files":         true,
	".thumbs":        true,
	".objects":       true,
	".octogee-state": true,
	"node_modules":   true,
	"runtime-state":  true,
}

var exportChangedPreviewErrors = map[string]bool{
	"authored export source content changed; preview again":  true,
	"destination changed; preview again":                     true,
	"destination changed before publication; preview again":  true,
	"authored export source authority changed":               true,
	"authored export snapshot changed":                       true,
	"authored export preview expired":                        true,
	"export repository permission or default branch changed": true,
}

var exportPreviewUnavailableErrors = map[string]bool{
	"destination path conflict":                     true,
	"Choose an existing writable GitHub repository": true,
	"Choose an existing repository with a commit on its default branch; empty repositories are not supported": true,
	"repository is too large for a complete conflict preview":                                                 true,
	"authored export exceeds capture limit":                                                                   true,
	"authored asset exceeds export size limit":                                                                true,
	"authored file exceeds export size limit":                                                                 true,
	"Authored export supports at most 100 files":                                                              true,
	"authored export contains secret findings":                                                                true,
	"workspace mutation is in progress":                                                                       true,
}

var errExportScanTimeout = &AgentImportError{Code: "export_scan_timeout", Message: "This workspace is too large to scan in time. Remove large files from the agent workspace, then try again."}

type AgentExportRuntime interface {
	Agents(ctx context.Context) (any, error)
	Repos(ctx context.Context) (any, error)
	Latest(ctx context.Context) (any, error)
	Preview(ctx context.Context, agentID, owner, repo string) (any, error)
	Apply(ctx context.Context, id, approvalHash string) (any, error)
}

type AgentExportsConfig struct {
	CreateRuntime  func(gatewayID, authorization string) AgentExportRuntime
	LocalGatewayID func() string
	AuthMW         func(http.Handler) http.Handler
	Getenv         func(string) string
	HTTPClient     *http.Client
	TokenPath      string
	GitleaksBin    string
	GitleaksConfig string
}

func AuthoredAgentPath(name string, defaultAgentWorkspace bool) bool {
	if !allowedImportWorkspacePath(name) {
		return false
	}
	parts := strings.Split(name, "/")
	if defaultAgentWorkspace && strings.EqualFold(parts[0], "projects") {
		return false
	}
	for _, p := range parts {
		if exportExcludedDirs[strings.ToLower(p)] {
			return false
		}
	}
	return !sqliteFileRe.MatchString(name)
}

func CanonicalExportJSON(val any) ([]byte, error) {
	switch v := val.(type) {
	case nil, bool, string:
		return json.Marshal(v)
	case int:
		return json.Marshal(v)
	case int64:
		return json.Marshal(v)
	case float64:
		return json.Marshal(v)
	case json.Number:
		return []byte(v.String()), nil
	case []any:
		var buf strings.Builder
		buf.WriteByte('[')
		for i, item := range v {
			if i > 0 {
				buf.WriteByte(',')
			}
			b, err := CanonicalExportJSON(item)
			if err != nil {
				return nil, err
			}
			buf.Write(b)
		}
		buf.WriteByte(']')
		return []byte(buf.String()), nil
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var buf strings.Builder
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			kb, _ := json.Marshal(k)
			vb, err := CanonicalExportJSON(v[k])
			if err != nil {
				return nil, err
			}
			buf.Write(kb)
			buf.WriteByte(':')
			buf.Write(vb)
		}
		buf.WriteByte('}')
		return []byte(buf.String()), nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		var normalized any
		dec := json.NewDecoder(strings.NewReader(string(b)))
		dec.UseNumber()
		if err := dec.Decode(&normalized); err != nil {
			return nil, err
		}
		return CanonicalExportJSON(normalized)
	}
}

func ExportDigest(val any) (string, error) {
	b, err := CanonicalExportJSON(val)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

type exportFile struct {
	Path   string
	Mode   string
	SHA256 string
	Size   int
	staged string
}

type exportCapture struct {
	files         []exportFile
	digest        string
	assetIdentity string
	staging       string
}

func (c *exportCapture) Close() error {
	return os.RemoveAll(c.staging)
}

const exportEntryPrefix = `{"content":"`

type exportEntryFields struct {
	Mode   string `json:"mode"`
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int    `json:"size"`
}

func exportEntrySuffix(f exportFile) []byte {
	fields, _ := json.Marshal(exportEntryFields{Mode: f.Mode, Path: f.Path, SHA256: f.SHA256, Size: f.Size})
	return append([]byte(`",`), fields[1:]...)
}

func writeExportFiles(w io.Writer, files []exportFile) error {
	if _, err := io.WriteString(w, "["); err != nil {
		return err
	}
	for i, f := range files {
		if i > 0 {
			if _, err := io.WriteString(w, ","); err != nil {
				return err
			}
		}
		if err := writeExportEntry(w, f); err != nil {
			return err
		}
	}
	_, err := io.WriteString(w, "]")
	return err
}

func writeExportEntry(w io.Writer, f exportFile) error {
	src, err := os.Open(f.staged)
	if err != nil {
		return err
	}
	defer src.Close()
	if _, err := io.WriteString(w, exportEntryPrefix); err != nil {
		return err
	}
	enc := base64.NewEncoder(base64.StdEncoding, w)
	n, err := io.Copy(enc, src)
	if err != nil {
		return err
	}
	if err := enc.Close(); err != nil {
		return err
	}
	if n != int64(f.Size) {
		return errors.New("authored file changed during capture")
	}
	_, err = w.Write(exportEntrySuffix(f))
	return err
}

func exportFilesDigest(files []exportFile) (string, error) {
	h := sha256.New()
	if err := writeExportFiles(h, files); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func stageExportFile(staging, name string) (*os.File, string, error) {
	dest := filepath.Join(staging, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
		return nil, "", err
	}
	out, err := os.OpenFile(dest, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	return out, dest, err
}

type exportCandidate struct {
	rel  string
	info fs.FileInfo
}

func capturePinnedFiles(dir *os.Root, defaultAgentWorkspace bool, staging string) ([]exportFile, string, error) {
	var candidates []exportCandidate
	err := fs.WalkDir(dir.FS(), ".", func(rel string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if !AuthoredAgentPath(rel, defaultAgentWorkspace) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 || (!d.IsDir() && !d.Type().IsRegular()) {
			return errors.New("authored export requires regular files, never symlinks")
		}
		if d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() > maxAgentExportFileBytes {
			return errors.New("authored file exceeds export size limit")
		}
		if len(candidates) >= maxAgentExportFiles {
			return errors.New("authored export exceeds capture limit")
		}
		candidates = append(candidates, exportCandidate{rel: rel, info: info})
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].rel < candidates[j].rel })
	digest := sha256.New()
	files := make([]exportFile, 0, len(candidates))
	digest.Write([]byte("["))
	var totalBytes int64
	for i, c := range candidates {
		if i > 0 {
			digest.Write([]byte(","))
		}
		f, err := captureExportFile(dir, c, staging, digest)
		if err != nil {
			return nil, "", err
		}
		totalBytes += int64(f.Size)
		if totalBytes > maxAgentExportTotalBytes {
			return nil, "", errors.New("authored export exceeds capture limit")
		}
		files = append(files, f)
	}
	digest.Write([]byte("]"))
	return files, hex.EncodeToString(digest.Sum(nil)), nil
}

func captureExportFile(dir *os.Root, c exportCandidate, staging string, digest io.Writer) (f exportFile, err error) {
	f = exportFile{Path: c.rel, Mode: "100644"}
	if c.info.Mode()&0o111 != 0 {
		f.Mode = "100755"
	}
	file, err := dir.Open(c.rel)
	if err != nil {
		return f, err
	}
	defer file.Close()
	before, err := file.Stat()
	if err != nil || !before.Mode().IsRegular() || !os.SameFile(before, c.info) {
		return f, errors.New("authored file changed during capture")
	}
	sum := sha256.New()
	enc := base64.NewEncoder(base64.StdEncoding, digest)
	sink := io.MultiWriter(sum, enc)
	var out *os.File
	if staging != "" {
		out, f.staged, err = stageExportFile(staging, c.rel)
		if err != nil {
			return f, err
		}
		defer func() {
			if closeErr := out.Close(); err == nil {
				err = closeErr
			}
		}()
		sink = io.MultiWriter(sum, enc, out)
	}
	if _, err := io.WriteString(digest, exportEntryPrefix); err != nil {
		return f, err
	}
	n, err := io.Copy(sink, io.LimitReader(file, maxAgentExportFileBytes+1))
	if err != nil {
		return f, err
	}
	if n > maxAgentExportFileBytes {
		return f, errors.New("authored file exceeds export size limit")
	}
	if err := enc.Close(); err != nil {
		return f, err
	}
	after, err := file.Stat()
	if err != nil || !os.SameFile(after, before) || before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) || n != before.Size() || after.Size() != before.Size() {
		return f, errors.New("authored file changed during capture")
	}
	f.Size = int(n)
	f.SHA256 = hex.EncodeToString(sum.Sum(nil))
	_, err = digest.Write(exportEntrySuffix(f))
	return f, err
}

type defaultAgentExportRuntime struct {
	store          *httpAgentImportStore
	getenv         func(string) string
	gitleaksBin    string
	gitleaksConfig string
	limiter        *exportLimiter
}

func newDefaultAgentExportRuntime(gatewayID, authorization string, cfg AgentExportsConfig, limiter *exportLimiter) AgentExportRuntime {
	getenv := getenvOrDefault(cfg.Getenv)
	rawBase := strings.TrimSpace(getenv("AGENT_IMPORT_BROKER_URL"))
	if rawBase == "" {
		rawBase = strings.TrimSpace(getenv("OPENCLAW_RUNTIME_BROKER_URL"))
	}
	base, _ := trustedBrokerBaseURL(rawBase, getenv)
	return &defaultAgentExportRuntime{
		store: &httpAgentImportStore{
			baseURL:       base,
			authorization: authorization,
			gatewayID:     gatewayID,
			tokenPath:     cfg.TokenPath,
			httpClient:    cfg.HTTPClient,
			getenv:        getenv,
		},
		getenv:         getenv,
		gitleaksBin:    cfg.GitleaksBin,
		gitleaksConfig: cfg.GitleaksConfig,
		limiter:        limiter,
	}
}

func (rt *defaultAgentExportRuntime) Agents(ctx context.Context) (any, error) {
	return rt.store.ExportRequest(ctx, http.MethodGet, "/exports/agents", nil, nil)
}

func (rt *defaultAgentExportRuntime) Repos(ctx context.Context) (any, error) {
	if _, err := rt.Agents(ctx); err != nil {
		return nil, err
	}
	return rt.store.jsonRequest(ctx, http.MethodGet, "/github/sources", nil, nil)
}

func (rt *defaultAgentExportRuntime) Latest(ctx context.Context) (any, error) {
	return rt.store.ExportRequest(ctx, http.MethodGet, "/exports/records/latest", nil, nil)
}

func (rt *defaultAgentExportRuntime) authorizeExportSource(ctx context.Context, agentID string) (map[string]any, error) {
	b, _ := json.Marshal(map[string]string{"agentId": agentID})
	raw, err := rt.store.ExportRequest(ctx, http.MethodPost, "/exports/authorize", map[string]string{"content-type": "application/json"}, b)
	if err != nil {
		return nil, err
	}
	m, ok := toMap(raw)
	if !ok {
		return nil, errors.New("authored export source authority invalid")
	}
	return m, nil
}

func (rt *defaultAgentExportRuntime) captureSnapshot(ctx context.Context, source map[string]any) (*exportCapture, error) {
	slug, _ := source["slug"].(string)
	proj, _ := source["project"].(string)
	root := strings.TrimSpace(rt.getenv("CUSTOMERS_DIR"))
	if root == "" {
		root = "/home/node/.openclaw/customers"
	}
	var dir string
	var ok bool
	if proj != "" {
		dir, ok = workspace.ResolveProjectDir(root, slug, proj)
	} else {
		dir, ok = workspace.ResolveUserDir(root, slug)
	}
	if !ok || dir == "" {
		return nil, errors.New("agent workspace is not available on this gateway")
	}
	if err := rt.assertExportSource(ctx, source); err != nil {
		return nil, err
	}
	pinned, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer pinned.Close()
	rootStat, err := pinned.Stat(".")
	if err != nil {
		return nil, err
	}
	release, ok := workspace.AcquireWorkspaceMutationLease(dir)
	if !ok {
		return nil, errors.New("workspace mutation is in progress")
	}
	defer release()
	client := &workspace.HTTPBrokerBlobClient{BaseURL: rt.store.baseURL, Client: rt.store.httpClient, Getenv: rt.getenv}
	assets, err := readExportAssets(ctx, client, dir, slug, proj)
	if err != nil {
		return nil, err
	}
	assetID, err := ExportDigest(assets)
	if err != nil {
		return nil, err
	}
	staging, err := os.MkdirTemp("", "octogee-agent-export-")
	if err != nil {
		return nil, err
	}
	capture := &exportCapture{staging: staging, assetIdentity: assetID}
	captured := false
	defer func() {
		if !captured {
			capture.Close()
		}
	}()
	local, localDigest, err := capturePinnedFiles(pinned, proj == "", staging)
	if err != nil {
		return nil, err
	}
	capture.files, err = mergeExportAssets(ctx, client, slug, proj, staging, local, assets)
	if err != nil {
		return nil, err
	}
	findings, err := RunGitleaksScan(ctx, staging, GitleaksRunnerConfig{
		GitleaksBin: rt.gitleaksBin,
		ConfigPath:  rt.gitleaksConfig,
		CurrentOnly: true,
	})
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return nil, errExportScanTimeout
	}
	if err != nil {
		return nil, err
	}
	if len(findings) > 0 {
		return nil, errors.New("authored export contains secret findings")
	}
	capture.digest, err = exportFilesDigest(capture.files)
	if err != nil {
		return nil, err
	}
	again, err := readExportAssets(ctx, client, dir, slug, proj)
	if err != nil {
		return nil, err
	}
	_, localCheck, err := capturePinnedFiles(pinned, proj == "", "")
	if err != nil {
		return nil, err
	}
	assetCheck, err := ExportDigest(again)
	if err != nil || assetCheck != assetID || localCheck != localDigest {
		return nil, errors.New("authored workspace changed during capture")
	}
	current, err := os.Lstat(dir)
	if err != nil || !os.SameFile(current, rootStat) {
		return nil, errors.New("authored workspace directory identity changed")
	}
	if err := rt.assertExportSource(ctx, source); err != nil {
		return nil, err
	}
	captured = true
	return capture, nil
}

func writeExportSnapshot(w io.Writer, c *exportCapture) error {
	if _, err := io.WriteString(w, `{"files":`); err != nil {
		return err
	}
	if err := writeExportFiles(w, c.files); err != nil {
		return err
	}
	_, err := w.Write(exportSnapshotTail(c))
	return err
}

func exportSnapshotTail(c *exportCapture) []byte {
	tail, _ := json.Marshal(struct {
		Digest        string `json:"digest"`
		AssetIdentity string `json:"assetIdentity"`
	}{c.digest, c.assetIdentity})
	tail[0] = ','
	return tail
}

func exportSnapshotLength(c *exportCapture) int64 {
	n := int64(len(`{"files":[]`) + len(exportSnapshotTail(c)))
	for i, f := range c.files {
		if i > 0 {
			n++
		}
		n += int64(len(exportEntryPrefix)+base64.StdEncoding.EncodedLen(f.Size)) + int64(len(exportEntrySuffix(f)))
	}
	return n
}

var errExportUploadEnded = errors.New("authored export upload ended")

type pipedBody struct {
	write   func(io.Writer) error
	mu      sync.Mutex
	readers []*io.PipeReader
	writers sync.WaitGroup
}

func (b *pipedBody) open() (io.ReadCloser, error) {
	r, w := io.Pipe()
	b.mu.Lock()
	b.readers = append(b.readers, r)
	b.mu.Unlock()
	b.writers.Add(1)
	go func() {
		defer b.writers.Done()
		w.CloseWithError(b.write(w))
	}()
	return r, nil
}

func (b *pipedBody) finish() {
	b.mu.Lock()
	for _, r := range b.readers {
		r.CloseWithError(errExportUploadEnded)
	}
	b.mu.Unlock()
	b.writers.Wait()
}

func (rt *defaultAgentExportRuntime) putSnapshot(ctx context.Context, id string, c *exportCapture) error {
	body := &pipedBody{write: func(w io.Writer) error { return writeExportSnapshot(w, c) }}
	resp, err := rt.store.send(ctx, http.MethodPut, "/exports/snapshots/"+id, map[string]string{"content-type": "application/octet-stream"}, body.open, exportSnapshotLength(c))
	body.finish()
	_, err = brokerJSON(resp, err)
	return err
}

func (rt *defaultAgentExportRuntime) githubJSON(ctx context.Context, method, rawURL, token string, body any) (map[string]any, error) {
	if body == nil {
		return rt.githubSend(ctx, method, rawURL, token, nil, 0)
	}
	b, _ := json.Marshal(body)
	return rt.githubSend(ctx, method, rawURL, token, bytesBody(b), int64(len(b)))
}

const (
	exportBlobPrefix = `{"content":"`
	exportBlobSuffix = `","encoding":"base64"}`
)

func (rt *defaultAgentExportRuntime) postBlob(ctx context.Context, repoBase, token string, f exportFile) (map[string]any, error) {
	body := &pipedBody{write: func(w io.Writer) error { return writeExportBlob(w, f) }}
	size := int64(len(exportBlobPrefix) + base64.StdEncoding.EncodedLen(f.Size) + len(exportBlobSuffix))
	out, err := rt.githubSend(ctx, http.MethodPost, repoBase+"/git/blobs", token, body.open, size)
	body.finish()
	return out, err
}

func writeExportBlob(w io.Writer, f exportFile) error {
	if _, err := io.WriteString(w, exportBlobPrefix); err != nil {
		return err
	}
	in, err := os.Open(f.staged)
	if err != nil {
		return err
	}
	defer in.Close()
	enc := base64.NewEncoder(base64.StdEncoding, w)
	n, err := io.Copy(enc, io.LimitReader(in, int64(f.Size)+1))
	if err != nil {
		return err
	}
	if n != int64(f.Size) {
		return errExportSnapshotChanged
	}
	if err := enc.Close(); err != nil {
		return err
	}
	_, err = io.WriteString(w, exportBlobSuffix)
	return err
}

func (rt *defaultAgentExportRuntime) githubSend(ctx context.Context, method, rawURL, token string, body func() (io.ReadCloser, error), size int64) (map[string]any, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return nil, err
	}
	if body != nil {
		if req.Body, err = body(); err != nil {
			return nil, err
		}
		req.GetBody = body
		req.ContentLength = size
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "octogee-agent-export")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := rt.store.httpClient
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	noRedirect := *client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := noRedirect.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("GitHub API %d", resp.StatusCode)
	}
	var out map[string]any
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (rt *defaultAgentExportRuntime) Preview(ctx context.Context, agentID, owner, repo string) (any, error) {
	if !ghOwnerRe.MatchString(owner) || !ghRepoRe.MatchString(repo) || repo == "." || repo == ".." {
		return nil, errors.New("invalid export repository")
	}
	src, err := rt.authorizeExportSource(ctx, agentID)
	if err != nil {
		return nil, err
	}
	uid, _ := src["uid"].(string)
	if uid == "" {
		return nil, errors.New("authored export source authority invalid")
	}
	release, err := rt.limiter.acquire(ctx, uid)
	if err != nil {
		return nil, err
	}
	defer release()
	snap, err := rt.captureSnapshot(ctx, src)
	if err != nil {
		return nil, err
	}
	defer snap.Close()
	tok, err := rt.store.ReadGithubToken(ctx)
	if err != nil || tok == "" {
		return nil, &AgentImportError{Code: "github_not_connected", Message: "Connect GitHub in Connections, then choose your repository."}
	}
	repoBase := fmt.Sprintf("https://api.github.com/repos/%s/%s", url.PathEscape(owner), url.PathEscape(repo))
	repoMeta, err := rt.githubJSON(ctx, http.MethodGet, repoBase, tok, nil)
	if err != nil {
		return nil, err
	}
	perms, _ := toMap(repoMeta["permissions"])
	branch, _ := repoMeta["default_branch"].(string)
	if perms["push"] != true || repoMeta["archived"] == true || repoMeta["disabled"] == true || branch == "" {
		return nil, errors.New("Choose an existing writable GitHub repository")
	}
	refData, err := rt.githubJSON(ctx, http.MethodGet, repoBase+"/git/ref/heads/"+url.PathEscape(branch), tok, nil)
	if err != nil {
		if strings.Contains(err.Error(), "GitHub API 404") || strings.Contains(err.Error(), "GitHub API 409") {
			return nil, errors.New("Choose an existing repository with a commit on its default branch; empty repositories are not supported")
		}
		return nil, err
	}
	refObj, _ := toMap(refData["object"])
	head, _ := refObj["sha"].(string)
	if !gitSHARe.MatchString(head) {
		return nil, errors.New("GitHub returned invalid object identity")
	}
	commitData, err := rt.githubJSON(ctx, http.MethodGet, repoBase+"/git/commits/"+head, tok, nil)
	if err != nil {
		return nil, err
	}
	treeObj, _ := toMap(commitData["tree"])
	treeSHA, _ := treeObj["sha"].(string)
	if !gitSHARe.MatchString(treeSHA) {
		return nil, errors.New("GitHub returned invalid object identity")
	}
	treeList, err := rt.githubJSON(ctx, http.MethodGet, repoBase+"/git/trees/"+treeSHA+"?recursive=1", tok, nil)
	if err != nil {
		return nil, err
	}
	destFilesRaw, ok := treeList["tree"].([]any)
	if treeList["truncated"] == true || !ok {
		return nil, errors.New("repository is too large for a complete conflict preview")
	}
	if err := rt.assertExportSource(ctx, src); err != nil {
		return nil, err
	}
	changes := make([]map[string]any, 0, len(snap.files))
	for _, f := range snap.files {
		act := "add"
		for _, df := range destFilesRaw {
			dm, _ := toMap(df)
			path, _ := dm["path"].(string)
			if path == "" || strings.HasPrefix(path, f.Path+"/") || strings.HasPrefix(f.Path, path+"/") && dm["type"] != "tree" || path == f.Path && (dm["type"] != "blob" || dm["mode"] != "100644" && dm["mode"] != "100755") {
				return nil, errors.New("destination path conflict")
			}
			if path == f.Path {
				act = "overwrite"
			}
		}
		changes = append(changes, map[string]any{"path": f.Path, "action": act, "size": f.Size})
	}
	id := "export-" + newImportUUID()
	nowISO := time.Now().UTC().Format(time.RFC3339Nano)
	dest := map[string]any{"owner": owner, "repo": repo, "branch": branch, "head": head, "tree": treeSHA}
	approvalPayload := map[string]any{
		"kind":          "authored-agent-export",
		"id":            id,
		"uid":           src["uid"],
		"slug":          src["slug"],
		"gatewayId":     src["gatewayId"],
		"source":        src,
		"destination":   dest,
		"changes":       changes,
		"sourceDigest":  snap.digest,
		"assetIdentity": snap.assetIdentity,
		"createdAt":     nowISO,
	}
	approvalHash, err := ExportDigest(approvalPayload)
	if err != nil {
		return nil, err
	}
	record := map[string]any{
		"kind":          "authored-agent-export",
		"id":            id,
		"uid":           src["uid"],
		"slug":          src["slug"],
		"gatewayId":     src["gatewayId"],
		"source":        src,
		"destination":   dest,
		"status":        "previewed",
		"changes":       changes,
		"sourceDigest":  snap.digest,
		"assetIdentity": snap.assetIdentity,
		"createdAt":     nowISO,
		"updatedAt":     nowISO,
		"approvalHash":  approvalHash,
	}
	recBytes, _ := json.Marshal(record)
	if _, err := rt.store.ExportRequest(ctx, http.MethodPut, "/exports/records/"+id, map[string]string{"content-type": "application/json"}, recBytes); err != nil {
		return nil, err
	}
	if err := rt.putSnapshot(ctx, id, snap); err != nil {
		return nil, err
	}
	return record, nil
}

func (rt *defaultAgentExportRuntime) assertExportSource(ctx context.Context, source map[string]any) error {
	id, _ := source["agentId"].(string)
	current, err := rt.authorizeExportSource(ctx, id)
	if err != nil {
		return err
	}
	currentHash, err := ExportDigest(current)
	originalHash, origErr := ExportDigest(source)
	if err != nil || origErr != nil || currentHash != originalHash || source["gatewayId"] != rt.store.gatewayID {
		return errors.New("authored export source authority changed")
	}
	return nil
}

func (rt *defaultAgentExportRuntime) savedExport(ctx context.Context, id string, rec map[string]any) (*exportCapture, error) {
	resp, err := rt.store.request(ctx, http.MethodGet, "/exports/snapshots/"+id, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, errExportSnapshotChanged
	}
	staging, err := os.MkdirTemp("", "octogee-agent-export-")
	if err != nil {
		return nil, err
	}
	snap, err := readExportSnapshot(io.LimitReader(resp.Body, 180<<20), staging)
	if err == nil && (snap.digest != rec["sourceDigest"] || snap.assetIdentity != rec["assetIdentity"]) {
		err = errExportSnapshotChanged
	}
	if err != nil {
		_ = os.RemoveAll(staging)
		return nil, err
	}
	return snap, nil
}

func (rt *defaultAgentExportRuntime) prepareExport(ctx context.Context, repoBase, tok, id string, rec, dest map[string]any, snap *exportCapture) (string, error) {
	treeItems := make([]map[string]any, 0, len(snap.files))
	for _, f := range snap.files {
		blobResp, err := rt.postBlob(ctx, repoBase, tok, f)
		if err != nil {
			return "", err
		}
		if sha, _ := blobResp["sha"].(string); !gitSHARe.MatchString(sha) {
			return "", errors.New("invalid export blob identity")
		}
		treeItems = append(treeItems, map[string]any{
			"path": f.Path,
			"mode": f.Mode,
			"type": "blob",
			"sha":  blobResp["sha"],
		})
	}
	treeResp, err := rt.githubJSON(ctx, http.MethodPost, repoBase+"/git/trees", tok, map[string]any{
		"base_tree": dest["tree"],
		"tree":      treeItems,
	})
	if err != nil {
		return "", err
	}
	if sha, _ := treeResp["sha"].(string); !gitSHARe.MatchString(sha) {
		return "", errors.New("invalid export tree identity")
	}
	author := map[string]any{"name": "Octogee", "email": "exports@octogee.com", "date": rec["createdAt"]}
	commitResp, err := rt.githubJSON(ctx, http.MethodPost, repoBase+"/git/commits", tok, map[string]any{
		"message":   fmt.Sprintf("Export authored agent workspace (%s)", id),
		"tree":      treeResp["sha"],
		"parents":   []any{dest["head"]},
		"author":    author,
		"committer": author,
	})
	if err != nil {
		return "", err
	}
	commitSHA, _ := commitResp["sha"].(string)

	if !gitSHARe.MatchString(commitSHA) {
		return "", errors.New("invalid export commit identity")
	}
	return commitSHA, nil
}

func (rt *defaultAgentExportRuntime) readExportHead(ctx context.Context, repoBase, tok, branch string) (string, error) {
	meta, err := rt.githubJSON(ctx, http.MethodGet, repoBase, tok, nil)
	if err != nil {
		return "", err
	}
	perms, _ := toMap(meta["permissions"])
	if meta["default_branch"] != branch || meta["archived"] == true || meta["disabled"] == true || perms["push"] != true {
		return "", errors.New("export repository permission or default branch changed")
	}
	ref, err := rt.githubJSON(ctx, http.MethodGet, repoBase+"/git/ref/heads/"+url.PathEscape(branch), tok, nil)
	if err != nil {
		return "", err
	}
	obj, _ := toMap(ref["object"])
	sha, _ := obj["sha"].(string)
	if !gitSHARe.MatchString(sha) {
		return "", errors.New("GitHub returned invalid object identity")
	}
	return sha, nil
}

func (rt *defaultAgentExportRuntime) Apply(ctx context.Context, id, approvalHash string) (any, error) {
	invalid := errors.New("invalid authored export approval")
	if !exportIDRe.MatchString(id) || !exportApprovalHashRe.MatchString(approvalHash) {
		return nil, invalid
	}
	path := "/exports/records/" + id
	raw, err := rt.store.ExportRequest(ctx, http.MethodGet, path, nil, nil)
	if err != nil {
		return nil, err
	}
	rec, ok := toMap(raw)
	if !ok || rec["kind"] != "authored-agent-export" || rec["id"] != id || rec["approvalHash"] != approvalHash {
		return nil, invalid
	}
	payload := map[string]any{}
	for _, k := range []string{"kind", "id", "uid", "slug", "gatewayId", "source", "destination", "changes", "sourceDigest", "assetIdentity", "createdAt"} {
		payload[k] = rec[k]
	}
	if hash, err := ExportDigest(payload); err != nil || hash != approvalHash {
		return nil, invalid
	}
	if rec["status"] == "complete" {
		return rec, nil
	}
	uid, _ := rec["uid"].(string)
	if uid == "" {
		return nil, invalid
	}
	release, err := rt.limiter.acquire(ctx, uid)
	if err != nil {
		return nil, err
	}
	defer release()
	src, _ := toMap(rec["source"])
	dest, _ := toMap(rec["destination"])
	expected, _ := rec["expectedCommit"].(string)
	owner, _ := dest["owner"].(string)
	repo, _ := dest["repo"].(string)
	branch, _ := dest["branch"].(string)
	tree, _ := dest["tree"].(string)
	parent, _ := dest["head"].(string)
	if !ghOwnerRe.MatchString(owner) || !ghRepoRe.MatchString(repo) || repo == "." || repo == ".." || branch == "" || !gitSHARe.MatchString(tree) || !gitSHARe.MatchString(parent) {
		return nil, invalid
	}
	if !(rec["status"] == "previewed" && rec["expectedCommit"] == nil || rec["status"] == "publishing" && gitSHARe.MatchString(expected)) {
		return nil, invalid
	}
	repoBase := "https://api.github.com/repos/" + owner + "/" + repo
	tok, err := rt.store.ReadGithubToken(ctx)
	if err != nil {
		return nil, err
	}
	if tok == "" {
		return nil, &AgentImportError{Code: "github_not_connected", Message: "Connect GitHub in Connections, then choose your repository."}
	}
	complete := func() (any, error) {
		rec["status"], rec["updatedAt"] = "complete", time.Now().UTC().Format(time.RFC3339Nano)
		rec["commitUrl"] = "https://github.com/" + owner + "/" + repo + "/commit/" + expected
		if err := rt.store.jsonPut(ctx, path, rec); err != nil {
			return nil, err
		}
		return rec, nil
	}
	// A lost acknowledgement may outlive the preview or the original assignment.
	if expected != "" {
		head, err := rt.readExportHead(ctx, repoBase, tok, branch)
		if err != nil {
			return nil, err
		}
		if head == expected {
			return complete()
		}
	}
	created, _ := rec["createdAt"].(string)
	at, err := time.Parse(time.RFC3339Nano, created)
	if err != nil || !at.Add(24*time.Hour).After(time.Now()) {
		return nil, errors.New("authored export preview expired")
	}
	if err := rt.assertExportSource(ctx, src); err != nil {
		return nil, err
	}
	current, err := rt.captureSnapshot(ctx, src)
	if err != nil {
		return nil, err
	}
	if err := current.Close(); err != nil {
		return nil, err
	}
	if current.digest != rec["sourceDigest"] || current.assetIdentity != rec["assetIdentity"] {
		return nil, errors.New("authored export source content changed; preview again")
	}
	snap, err := rt.savedExport(ctx, id, rec)
	if err != nil {
		return nil, err
	}
	defer snap.Close()
	head, err := rt.readExportHead(ctx, repoBase, tok, branch)
	if err != nil {
		return nil, err
	}
	if head != parent {
		return nil, errors.New("destination changed; preview again")
	}
	if err := rt.assertExportSource(ctx, src); err != nil {
		return nil, err
	}
	if expected == "" {
		expected, err = rt.prepareExport(ctx, repoBase, tok, id, rec, dest, snap)
		if err != nil {
			return nil, err
		}
		rec["status"], rec["expectedCommit"], rec["updatedAt"] = "publishing", expected, time.Now().UTC().Format(time.RFC3339Nano)
		if err := rt.store.jsonPut(ctx, path, rec); err != nil {
			return nil, err
		}
	}
	tok, err = rt.store.ReadGithubToken(ctx)
	if err != nil {
		return nil, err
	}
	if tok == "" {
		return nil, &AgentImportError{Code: "github_not_connected", Message: "Reconnect GitHub before exporting"}
	}
	head, err = rt.readExportHead(ctx, repoBase, tok, branch)
	if err != nil {
		return nil, err
	}
	if head != parent {
		return nil, errors.New("destination changed before publication; preview again")
	}
	if err := rt.assertExportSource(ctx, src); err != nil {
		return nil, err
	}
	// The observed branch is authoritative even when the write response is lost.
	_, publishErr := rt.githubJSON(ctx, http.MethodPatch, repoBase+"/git/refs/heads/"+url.PathEscape(branch), tok, map[string]any{"sha": expected, "force": false})
	head, err = rt.readExportHead(ctx, repoBase, tok, branch)
	if err != nil || head != expected {
		if publishErr != nil {
			return nil, publishErr
		}
		return nil, &AgentImportError{Code: "export_unconfirmed", Message: "Export publication is not confirmed"}
	}
	return complete()
}

func writeExportError(w http.ResponseWriter, err error) {
	if errors.Is(err, context.DeadlineExceeded) {
		err = &AgentImportError{Code: "export_unconfirmed", Message: "Export deadline reached"}
	}
	msg := err.Error()
	if exportChangedPreviewErrors[msg] {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error":   "export_preview_changed",
			"message": "The source, destination, or approval changed. Choose the repository again for a fresh preview.",
		})
		return
	}
	if exportPreviewUnavailableErrors[msg] {
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
			"error":   "export_preview_unavailable",
			"message": msg,
		})
		return
	}
	var impErr *AgentImportError
	if errors.As(err, &impErr) {
		switch impErr.Code {
		case "github_not_connected":
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
				"error":   "github_not_connected",
				"message": "Connect GitHub in Connections, then choose your repository.",
			})
			return
		case "export_not_available", "forbidden":
			st := http.StatusConflict
			if impErr.Code == "forbidden" {
				st = http.StatusForbidden
			}
			writeJSON(w, st, map[string]string{
				"error":   "export_not_available",
				"message": "Export requires the active workspace owner and a serving, unchanged agent workspace.",
			})
			return
		case "export_busy":
			writeJSON(w, http.StatusTooManyRequests, map[string]string{
				"error":   "export_busy",
				"message": impErr.Message,
			})
			return
		case "export_scan_timeout":
			writeJSON(w, http.StatusUnprocessableEntity, map[string]string{
				"error":   "export_scan_timeout",
				"message": impErr.Message,
			})
			return
		case "export_unconfirmed":
			writeJSON(w, http.StatusGatewayTimeout, map[string]string{
				"error":   "export_unconfirmed",
				"message": "Export is not confirmed. Check or retry this export to read its publication receipt.",
			})
			return
		}
	}
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error":   "export_unavailable",
		"message": "Export could not be confirmed. Check or retry this export before starting another preview.",
	})
}

func NewAgentExportsHandler(cfg AgentExportsConfig) http.Handler {
	getenv := getenvOrDefault(cfg.Getenv)
	localGW := cfg.LocalGatewayID
	if localGW == nil {
		localGW = func() string { return strings.TrimSpace(getenv("GATEWAY_ID")) }
	}
	createRuntime := cfg.CreateRuntime
	if createRuntime == nil {
		limiter := newExportLimiter(2, 15*time.Second)
		createRuntime = func(gatewayID, authorization string) AgentExportRuntime {
			return newDefaultAgentExportRuntime(gatewayID, authorization, cfg, limiter)
		}
	}

	core := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gwID := GatewayIDFromContext(r)
		authHeader := r.Header.Get("Authorization")
		if !isValidGatewayID(gwID) || gwID != localGW() || !strings.HasPrefix(authHeader, "Bearer ") {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
		defer cancel()
		r = r.WithContext(ctx)
		rt := createRuntime(gwID, authHeader)
		p := r.URL.Path
		switch {
		case p == "/agents" && r.Method == http.MethodGet:
			res, err := rt.Agents(r.Context())
			if err != nil {
				writeExportError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, res)
		case p == "/repos" && r.Method == http.MethodGet:
			res, err := rt.Repos(r.Context())
			if err != nil {
				writeExportError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, res)
		case p == "/latest" && r.Method == http.MethodGet:
			res, err := rt.Latest(r.Context())
			if err != nil {
				writeExportError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, res)
		case p == "/preview" && r.Method == http.MethodPost:
			body, err := readJSONObject(r, 64*1024)
			if err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_export"})
				return
			}
			agentID, aok := body["agentId"].(string)
			owner, ook := body["owner"].(string)
			repo, rok := body["repo"].(string)
			if !aok || !ook || !rok || agentID == "" || len(agentID) > 200 || owner == "" || len(owner) > 200 || repo == "" || len(repo) > 200 {
				writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_export"})
				return
			}
			res, err := rt.Preview(r.Context(), agentID, owner, repo)
			if err != nil {
				writeExportError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, res)
		default:
			trimmed := strings.TrimPrefix(p, "/")
			if strings.HasSuffix(trimmed, "/apply") && r.Method == http.MethodPost {
				id := strings.TrimSuffix(trimmed, "/apply")
				body, err := readJSONObject(r, 64*1024)
				if err != nil {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_export_approval"})
					return
				}
				ah, _ := body["approvalHash"].(string)
				if !exportIDRe.MatchString(id) || !exportApprovalHashRe.MatchString(ah) {
					writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_export_approval"})
					return
				}
				res, err := rt.Apply(r.Context(), id, ah)
				if err != nil {
					writeExportError(w, err)
					return
				}
				writeJSON(w, http.StatusOK, res)
				return
			}
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not_found"})
		}
	})

	if cfg.AuthMW != nil {
		return cfg.AuthMW(core)
	}
	return core
}
