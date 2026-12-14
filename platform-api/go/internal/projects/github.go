package projects

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	defaultGitHubAPIBase = "https://api.github.com"
	maxGithubListRepos   = 1000
	maxGithubCacheSize   = 500
	maxGithubRespBytes   = 10 << 20
)

var (
	ghOwnerRe   = regexp.MustCompile(`^[A-Za-z0-9-]{1,39}$`)
	ghRepoRe    = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
	ghURLRe     = regexp.MustCompile(`github\.com/([^/]+)/([^/.?#]+)`)
	linkNextRe  = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)
	gitHexShaRe = regexp.MustCompile(`^[0-9a-f]{40}$`)
)

type GithubRepoSource struct {
	Provider string `json:"provider"`
	Owner    string `json:"owner"`
	Repo     string `json:"repo"`
}

func ParseGithubRepoURL(raw string) *GithubRepoSource {
	m := ghURLRe.FindStringSubmatch(strings.TrimSpace(raw))
	if len(m) != 3 {
		return nil
	}
	owner, repo := m[1], strings.TrimSuffix(m[2], ".git")
	if !ghOwnerRe.MatchString(owner) || !ghRepoRe.MatchString(repo) || repo == "." || repo == ".." {
		return nil
	}
	return &GithubRepoSource{Provider: "github", Owner: owner, Repo: repo}
}

func IsValidGithubRepoSource(src *GithubRepoSource) bool {
	if src == nil || src.Provider != "github" {
		return false
	}
	if !ghOwnerRe.MatchString(src.Owner) || !ghRepoRe.MatchString(src.Repo) {
		return false
	}
	return src.Repo != "." && src.Repo != ".."
}

type githubCacheEntry struct {
	etag      string
	repos     []map[string]any
	truncated bool
}

type GithubClient struct {
	BaseURL    string
	HTTPClient *http.Client
	mu         sync.Mutex
	cache      map[string]githubCacheEntry
	cacheOrder []string
}

func NewGithubClient(httpClient *http.Client) *GithubClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	return &GithubClient{
		BaseURL:    defaultGitHubAPIBase,
		HTTPClient: httpClient,
		cache:      make(map[string]githubCacheEntry),
	}
}

func (c *GithubClient) base() string {
	if c != nil && strings.TrimSpace(c.BaseURL) != "" {
		return strings.TrimRight(c.BaseURL, "/")
	}
	return defaultGitHubAPIBase
}

func (c *GithubClient) client() *http.Client {
	if c != nil && c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{Timeout: 15 * time.Second}
}

func (c *GithubClient) doJSON(ctx context.Context, targetURL, token, etag string) (int, http.Header, []byte, error) {
	return c.requestJSON(ctx, http.MethodGet, targetURL, token, etag, nil)
}

func (c *GithubClient) ProjectRequest(ctx context.Context, owner, repo, token, method, suffix string, body any) (any, int, error) {
	if !ghOwnerRe.MatchString(owner) || !ghRepoRe.MatchString(repo) || repo == "." || repo == ".." || suffix != "" && !strings.HasPrefix(suffix, "/") {
		return nil, 0, errors.New("invalid project request")
	}
	target := c.base() + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + suffix
	status, _, raw, err := c.requestJSON(ctx, method, target, token, "", body)
	if err != nil || status/100 != 2 || len(raw) == 0 {
		return nil, status, err
	}
	var result any
	err = json.Unmarshal(raw, &result)
	return result, status, err
}

func (c *GithubClient) requestJSON(ctx context.Context, method, targetURL, token, etag string, body any) (int, http.Header, []byte, error) {
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return 0, nil, nil, err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, targetURL, reader)
	if err != nil {
		return 0, nil, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "octogee-api")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return 0, nil, nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxGithubCacheSize*1024+maxGithubRespBytes))
	if err != nil {
		return resp.StatusCode, resp.Header, nil, err
	}
	return resp.StatusCode, resp.Header, raw, nil
}

func (c *GithubClient) GetRepo(ctx context.Context, owner, repo, token string) (map[string]any, int, error) {
	if !ghOwnerRe.MatchString(owner) || !ghRepoRe.MatchString(repo) {
		return nil, http.StatusBadRequest, errors.New("invalid GitHub owner or repo")
	}
	u := fmt.Sprintf("%s/repos/%s/%s", c.base(), url.PathEscape(owner), url.PathEscape(repo))
	status, _, raw, err := c.doJSON(ctx, u, token, "")
	if err != nil {
		return nil, 0, err
	}
	if status < 200 || status >= 300 {
		return nil, status, fmt.Errorf("GitHub API %d", status)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, status, err
	}
	return body, status, nil
}

func (c *GithubClient) ListRepos(ctx context.Context, token string) ([]map[string]any, bool, error) {
	firstURL := c.base() + "/user/repos?per_page=100&page=1&sort=full_name&affiliation=owner,collaborator,organization_member"
	c.mu.Lock()
	cached, hasCached := c.cache[token]
	c.mu.Unlock()

	var cachedETag string
	if hasCached {
		cachedETag = cached.etag
	}

	nextURL := firstURL
	var all []map[string]any
	firstETag := ""
	truncated := false
	for page := 0; nextURL != "" && page < 20; page++ {
		etag := ""
		if page == 0 {
			etag = cachedETag
		}
		status, hdr, raw, err := c.doJSON(ctx, nextURL, token, etag)
		if err != nil {
			return nil, false, err
		}
		if page == 0 && status == http.StatusNotModified && hasCached {
			return cached.repos, cached.truncated, nil
		}
		if status < 200 || status >= 300 {
			return nil, false, fmt.Errorf("GitHub API %d", status)
		}
		if page == 0 {
			firstETag = hdr.Get("ETag")
		}
		var items []map[string]any
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, false, err
		}
		for _, item := range items {
			all = append(all, item)
			if len(all) >= maxGithubListRepos {
				truncated = true
				break
			}
		}
		if truncated {
			break
		}
		m := linkNextRe.FindStringSubmatch(hdr.Get("Link"))
		if len(m) == 2 {
			nextURL = m[1]
		} else {
			nextURL = ""
		}
	}
	if firstETag != "" {
		c.mu.Lock()
		if _, exists := c.cache[token]; !exists {
			if len(c.cacheOrder) >= maxGithubCacheSize {
				evict := c.cacheOrder[0]
				c.cacheOrder = c.cacheOrder[1:]
				delete(c.cache, evict)
			}
			c.cacheOrder = append(c.cacheOrder, token)
		}
		c.cache[token] = githubCacheEntry{etag: firstETag, repos: all, truncated: truncated}
		c.mu.Unlock()
	}
	return all, truncated, nil
}

type GithubTreeEntry struct {
	Path string `json:"path"`
	Type string `json:"type"`
	SHA  string `json:"sha"`
	Size int64  `json:"size"`
}

func (c *GithubClient) FetchTree(ctx context.Context, owner, repo, token string) ([]GithubTreeEntry, int, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/git/trees/HEAD?recursive=1", c.base(), url.PathEscape(owner), url.PathEscape(repo))
	status, _, raw, err := c.doJSON(ctx, u, token, "")
	if err != nil {
		return nil, 0, err
	}
	if status < 200 || status >= 300 {
		return nil, status, fmt.Errorf("Source repo API %d", status)
	}
	var out struct {
		Tree []GithubTreeEntry `json:"tree"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, status, err
	}
	return out.Tree, status, nil
}

func (c *GithubClient) FetchBlobBase64(ctx context.Context, owner, repo, sha, token string) (string, error) {
	u := fmt.Sprintf("%s/repos/%s/%s/git/blobs/%s", c.base(), url.PathEscape(owner), url.PathEscape(repo), url.PathEscape(sha))
	status, _, raw, err := c.doJSON(ctx, u, token, "")
	if err != nil {
		return "", err
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("blob API %d", status)
	}
	var out struct {
		Content string `json:"content"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", err
	}
	return strings.ReplaceAll(out.Content, "\n", ""), nil
}

// SearchMergedPulls uses the same caller-bound access as ProjectRequest.
// GitHub's repository issues endpoint includes PRs without merge evidence.
func (c *GithubClient) SearchMergedPulls(ctx context.Context, owner, repo, token string, since, until time.Time, page int) ([]any, error) {
	if !ghOwnerRe.MatchString(owner) || !ghRepoRe.MatchString(repo) || repo == "." || repo == ".." || page < 1 || page > 10 || !since.Before(until) {
		return nil, errors.New("invalid merged pull request search")
	}
	q := fmt.Sprintf("repo:%s/%s is:pr is:merged merged:%s..%s", owner, repo, since.UTC().Format(time.DateOnly), until.UTC().Format(time.DateOnly))
	target := c.base() + "/search/issues?q=" + url.QueryEscape(q) + fmt.Sprintf("&per_page=100&page=%d", page)
	status, _, raw, err := c.requestJSON(ctx, "GET", target, token, "", nil)
	var response struct {
		Items []any `json:"items"`
	}
	if err != nil || status/100 != 2 || json.Unmarshal(raw, &response) != nil || response.Items == nil {
		return nil, errors.New("GitHub merged pull request search failed")
	}
	return response.Items, nil
}
