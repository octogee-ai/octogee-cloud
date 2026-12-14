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
	errExportBusy.Error():                                                                                     true,
}

var errExportBusy = errors.New("another export is in progress")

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
	// Hash file lists one item at a time. A full capture can carry 128 MiB
	// before base64 and must not round-trip the entire array through maps.
	if files, ok := val.([]AgentExportFile); ok && files != nil {
		h := sha256.New()
		h.Write([]byte("["))
		for i, f := range files {
			if i > 0 {
				h.Write([]byte(","))
			}
			b, err := json.Marshal(f)
			if err != nil {
				return "", err
			}
			h.Write(b)
		}
		h.Write([]byte("]"))
		return hex.EncodeToString(h.Sum(nil)), nil
	}
	b, err := CanonicalExportJSON(val)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

// Field order is canonical JSON order, checked by TestExportFileDigest.
type AgentExportFile struct {
	Content string `json:"content"`
	Mode    string `json:"mode"`
	Path    string `json:"path"`
	SHA256  string `json:"sha256"`
	Size    int    `json:"size"`
}

type AgentExportSnapshot struct {
	Files         []AgentExportFile `json:"files"`
	Digest        string            `json:"digest"`
	AssetIdentity string            `json:"assetIdentity"`
}

func CaptureLocalExportFiles(root string, defaultAgentWorkspace bool) ([]AgentExportFile, error) {
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	return capturePinnedFiles(dir, defaultAgentWorkspace)
}

func capturePinnedFiles(dir *os.Root, defaultAgentWorkspace bool) ([]AgentExportFile, error) {
	files := []AgentExportFile{}
	var totalBytes int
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
		file, err := dir.Open(rel)
		if err != nil {
			return err
		}
		defer file.Close()
		before, err := file.Stat()
		if err != nil || !before.Mode().IsRegular() || !os.SameFile(before, info) {
			return errors.New("authored file changed during capture")
		}
		b, err := io.ReadAll(io.LimitReader(file, maxAgentExportFileBytes+1))
		if err != nil {
			return err
		}
		if len(b) > maxAgentExportFileBytes {
			return errors.New("authored file exceeds export size limit")
		}
		after, err := file.Stat()
		if err != nil || !os.SameFile(after, before) || before.Mode() != after.Mode() || !before.ModTime().Equal(after.ModTime()) || int64(len(b)) != before.Size() || after.Size() != before.Size() {
			return errors.New("authored file changed during capture")
		}
		totalBytes += len(b)
		if totalBytes > maxAgentExportTotalBytes || len(files) >= maxAgentExportFiles {
			return errors.New("authored export exceeds capture limit")
		}
		mode := "100644"
		if info.Mode()&0o111 != 0 {
			mode = "100755"
		}
		sum := sha256.Sum256(b)
		files = append(files, AgentExportFile{
			Path:    rel,
			Content: base64.StdEncoding.EncodeToString(b),
			SHA256:  hex.EncodeToString(sum[:]),
			Size:    len(b),
			Mode:    mode,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

type defaultAgentExportRuntime struct {
	store          *httpAgentImportStore
	getenv         func(string) string
	gitleaksBin    string
	gitleaksConfig string
}

func newDefaultAgentExportRuntime(gatewayID, authorization string, cfg AgentExportsConfig) AgentExportRuntime {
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

func (rt *defaultAgentExportRuntime) captureSnapshot(ctx context.Context, source map[string]any) (*AgentExportSnapshot, error) {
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
	local, err := capturePinnedFiles(pinned, proj == "")
	if err != nil {
		return nil, err
	}
	localDigest, err := ExportDigest(local)
	if err != nil {
		return nil, err
	}
	files, err := mergeExportAssets(ctx, client, slug, proj, local, assets)
	if err != nil {
		return nil, err
	}
	staging, err := os.MkdirTemp("", "octogee-agent-export-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(staging)
	for _, f := range files {
		decoded, decErr := base64.StdEncoding.DecodeString(f.Content)
		if decErr != nil {
			return nil, decErr
		}
		dest := filepath.Join(staging, filepath.FromSlash(f.Path))
		if err := os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return nil, err
		}
		if err := os.WriteFile(dest, decoded, 0o600); err != nil {
			return nil, err
		}
	}
	findings, err := RunGitleaksScan(ctx, staging, GitleaksRunnerConfig{
		GitleaksBin: rt.gitleaksBin,
		ConfigPath:  rt.gitleaksConfig,
		CurrentOnly: true,
	})
	if err != nil {
		return nil, err
	}
	if len(findings) > 0 {
		return nil, errors.New("authored export contains secret findings")
	}
	digest, err := ExportDigest(files)
	if err != nil {
		return nil, err
	}
	again, err := readExportAssets(ctx, client, dir, slug, proj)
	if err != nil {
		return nil, err
	}
	fresh, err := capturePinnedFiles(pinned, proj == "")
	if err != nil {
		return nil, err
	}
	localCheck, err := ExportDigest(fresh)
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
	return &AgentExportSnapshot{
		Files:         files,
		Digest:        digest,
		AssetIdentity: assetID,
	}, nil
}

func (rt *defaultAgentExportRuntime) githubJSON(ctx context.Context, method, rawURL, token string, body any) (map[string]any, error) {
	var bodyReader io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		bodyReader = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, bodyReader)
	if err != nil {
		return nil, err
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
	snap, err := rt.captureSnapshot(ctx, src)
	if err != nil {
		return nil, err
	}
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
	changes := make([]map[string]any, 0, len(snap.Files))
	for _, f := range snap.Files {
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
		"sourceDigest":  snap.Digest,
		"assetIdentity": snap.AssetIdentity,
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
		"sourceDigest":  snap.Digest,
		"assetIdentity": snap.AssetIdentity,
		"createdAt":     nowISO,
		"updatedAt":     nowISO,
		"approvalHash":  approvalHash,
	}
	recBytes, _ := json.Marshal(record)
	if _, err := rt.store.ExportRequest(ctx, http.MethodPut, "/exports/records/"+id, map[string]string{"content-type": "application/json"}, recBytes); err != nil {
		return nil, err
	}
	snapBytes, _ := json.Marshal(snap)
	if _, err := rt.store.ExportRequest(ctx, http.MethodPut, "/exports/snapshots/"+id, map[string]string{"content-type": "application/octet-stream"}, snapBytes); err != nil {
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

func (rt *defaultAgentExportRuntime) savedExport(ctx context.Context, id string, rec map[string]any) (*AgentExportSnapshot, error) {
	resp, err := rt.store.request(ctx, http.MethodGet, "/exports/snapshots/"+id, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var snap AgentExportSnapshot
	dec := json.NewDecoder(io.LimitReader(resp.Body, 180<<20))
	if resp.StatusCode != 200 || dec.Decode(&snap) != nil || dec.Decode(new(any)) != io.EOF || len(snap.Files) > maxAgentExportFiles || snap.Digest != rec["sourceDigest"] || snap.AssetIdentity != rec["assetIdentity"] {
		return nil, errors.New("authored export snapshot changed")
	}
	digest, err := ExportDigest(snap.Files)
	if err != nil || digest != snap.Digest {
		return nil, errors.New("authored export snapshot changed")
	}
	return &snap, nil
}

func (rt *defaultAgentExportRuntime) prepareExport(ctx context.Context, repoBase, tok, id string, rec, dest map[string]any, curSnap *AgentExportSnapshot) (string, error) {
	treeItems := make([]map[string]any, 0, len(curSnap.Files))
	for _, f := range curSnap.Files {
		blobResp, err := rt.githubJSON(ctx, http.MethodPost, repoBase+"/git/blobs", tok, map[string]any{
			"content":  f.Content,
			"encoding": "base64",
		})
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
	if current.Digest != rec["sourceDigest"] || current.AssetIdentity != rec["assetIdentity"] {
		return nil, errors.New("authored export source content changed; preview again")
	}
	snap, err := rt.savedExport(ctx, id, rec)
	if err != nil {
		return nil, err
	}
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
		createRuntime = func(gatewayID, authorization string) AgentExportRuntime {
			return newDefaultAgentExportRuntime(gatewayID, authorization, cfg)
		}
	}

	slot := make(chan struct{}, 1)
	acquire := func() bool {
		select {
		case slot <- struct{}{}:
			return true
		default:
			return false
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
			if !acquire() {
				writeExportError(w, errExportBusy)
				return
			}
			defer func() { <-slot }()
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
				if !acquire() {
					writeExportError(w, errExportBusy)
					return
				}
				defer func() { <-slot }()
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
