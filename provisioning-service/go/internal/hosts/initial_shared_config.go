package hosts

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/giteanaming"
)

type HostResponse struct {
	Status int
	JSON   any
}

type InitialConfigRequestFunc func(ctx context.Context, method, path string, body any) (HostResponse, error)

var commitHexRe = regexp.MustCompile(`^[a-f0-9]{40}$`)

type initialConfigFile struct {
	Operation string `json:"operation"`
	Path      string `json:"path"`
	Content   string `json:"content"`
}

var initialConfigFiles = func() []initialConfigFile {
	octogeeJSON, _ := json.MarshalIndent(map[string]any{
		"schemaVersion": 5,
		"lastMigration": "initial",
	}, "", "  ")
	raw := []struct {
		path    string
		content string
	}{
		{path: "openclaw.json", content: "{}\n"},
		{path: ".octogee.json", content: string(octogeeJSON) + "\n"},
		{path: ".gitignore", content: "*.bak\n*.tmp\n"},
	}
	out := make([]initialConfigFile, len(raw))
	for i, f := range raw {
		out[i] = initialConfigFile{
			Operation: "create",
			Path:      f.path,
			Content:   base64.StdEncoding.EncodeToString([]byte(f.content)),
		}
	}
	return out
}()

func asMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok && m != nil {
		return m
	}
	return map[string]any{}
}

func mainRefCommit(value any) string {
	arr, ok := value.([]any)
	if !ok || len(arr) != 1 {
		return ""
	}
	entry := asMap(arr[0])
	if entry["ref"] != "refs/heads/main" {
		return ""
	}
	id, ok := asMap(entry["object"])["sha"].(string)
	if !ok || !commitHexRe.MatchString(id) {
		return ""
	}
	return id
}

func repositoryIdentity(value any, owner string, startedAt, gitCreatedAt int64) (int64, bool) {
	repo := asMap(value)
	idFloat, ok := repo["id"].(float64)
	if !ok || float64(int64(idFloat)) != idFloat {
		return 0, false
	}
	createdStr, ok := repo["created_at"].(string)
	if !ok {
		return 0, false
	}
	bornTime, err := time.Parse(time.RFC3339Nano, createdStr)
	if err != nil {
		return 0, false
	}
	born := bornTime.UnixMilli()
	minStart := (startedAt / 1000) * 1000
	if repo["full_name"] != owner+"/"+giteanaming.SystemConfigRepo ||
		repo["private"] != true ||
		repo["archived"] != false ||
		repo["mirror"] != false ||
		repo["default_branch"] != "main" ||
		born < minStart ||
		born > gitCreatedAt {
		return 0, false
	}
	return int64(idFloat), true
}

func hasNoBranchesOrTags(branches, tags HostResponse) bool {
	if branches.Status != 200 || tags.Status != 200 {
		return false
	}
	branchesEmpty := branches.JSON == nil
	if arr, ok := branches.JSON.([]any); ok && len(arr) == 0 {
		branchesEmpty = true
	}
	tagsArr, ok := tags.JSON.([]any)
	return branchesEmpty && ok && len(tagsArr) == 0
}

func createdRootCommit(resp HostResponse) (string, error) {
	root := asMap(asMap(resp.JSON)["commit"])
	commit, ok := root["sha"].(string)
	parents, hasParents := root["parents"].([]any)
	if resp.Status != 201 || !ok || !commitHexRe.MatchString(commit) || !hasParents || len(parents) != 0 {
		return "", NewHostError(HostErrorTerminal, "Initial Shared config could not create an unborn branch")
	}
	return commit, nil
}

func randomUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func InitializeSharedSystemConfig(ctx context.Context, owner string, startedAt, gitCreatedAt int64, request InitialConfigRequestFunc) (*string, error) {
	basePath := fmt.Sprintf("/repos/%s/%s", url.PathEscape(owner), giteanaming.SystemConfigRepo)
	getRepo := func() (HostResponse, error) { return request(ctx, "GET", basePath, nil) }
	getMain := func() (HostResponse, error) { return request(ctx, "GET", basePath+"/git/refs/heads/main", nil) }

	repo, err := getRepo()
	if err != nil {
		return nil, err
	}
	id, ok := repositoryIdentity(repo.JSON, owner, startedAt, gitCreatedAt)
	if repo.Status != 200 || !ok {
		return nil, NewHostError(HostErrorTerminal, "Initial Shared config repository identity is unavailable")
	}
	mainRef, err := getMain()
	if err != nil {
		return nil, err
	}
	if mainRef.Status == 200 {
		if existing := mainRefCommit(mainRef.JSON); existing != "" {
			return nil, nil
		}
	}
	if mainRef.Status != 404 || asMap(repo.JSON)["empty"] != true {
		return nil, NewHostError(HostErrorTerminal, "Initial Shared config repository is not proven unborn")
	}

	var (
		branches, tags HostResponse
		bErr, tErr     error
		wg             sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		branches, bErr = request(ctx, "GET", basePath+"/branches?limit=1", nil)
	}()
	go func() {
		defer wg.Done()
		tags, tErr = request(ctx, "GET", basePath+"/tags?limit=1", nil)
	}()
	wg.Wait()
	if bErr != nil {
		return nil, bErr
	}
	if tErr != nil {
		return nil, tErr
	}
	if !hasNoBranchesOrTags(branches, tags) {
		return nil, NewHostError(HostErrorTerminal, "Initial Shared config repository has existing refs or could not be verified")
	}

	current, err := getRepo()
	if err != nil {
		return nil, err
	}
	curID, curOK := repositoryIdentity(current.JSON, owner, startedAt, gitCreatedAt)
	if current.Status != 200 || !curOK || curID != id || asMap(current.JSON)["empty"] != true {
		return nil, NewHostError(HostErrorTerminal, "Initial Shared config repository changed before creation")
	}

	created, err := request(ctx, "POST", basePath+"/contents", map[string]any{
		"branch":     "octogee-unborn-" + randomUUIDv4(),
		"new_branch": "main",
		"force_push": false,
		"message":    "Initialize Shared owner preferences",
		"files":      initialConfigFiles,
	})
	if err != nil {
		return nil, err
	}
	commit, err := createdRootCommit(created)
	if err != nil {
		return nil, err
	}

	var (
		readback, finalRepo HostResponse
		rbErr, frErr        error
		filesOK             = make([]bool, len(initialConfigFiles))
		filesErr            = make([]error, len(initialConfigFiles))
	)
	wg.Add(2 + len(initialConfigFiles))
	go func() {
		defer wg.Done()
		readback, rbErr = getMain()
	}()
	go func() {
		defer wg.Done()
		finalRepo, frErr = getRepo()
	}()
	for i, f := range initialConfigFiles {
		go func(idx int, file initialConfigFile) {
			defer wg.Done()
			resp, err := request(ctx, "GET", fmt.Sprintf("%s/contents/%s?ref=%s", basePath, file.Path, commit), nil)
			if err != nil {
				filesErr[idx] = err
				return
			}
			m := asMap(resp.JSON)
			filesOK[idx] = resp.Status == 200 && m["encoding"] == "base64" && m["content"] == file.Content
		}(i, f)
	}
	wg.Wait()
	if rbErr != nil {
		return nil, rbErr
	}
	if frErr != nil {
		return nil, frErr
	}
	for _, err := range filesErr {
		if err != nil {
			return nil, err
		}
	}
	finalID, finalOK := repositoryIdentity(finalRepo.JSON, owner, startedAt, gitCreatedAt)
	if readback.Status != 200 || mainRefCommit(readback.JSON) != commit || finalRepo.Status != 200 || !finalOK || finalID != id {
		return nil, NewHostError(HostErrorTerminal, "Initial Shared config canonical readback failed")
	}
	for _, ok := range filesOK {
		if !ok {
			return nil, NewHostError(HostErrorTerminal, "Initial Shared config canonical readback failed")
		}
	}
	return &commit, nil
}
