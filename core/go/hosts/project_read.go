package hosts

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

var ErrRepoNotFound = errors.New("repository item missing")

func (repo GitRepoRef) endpoint() (string, error) {
	for _, s := range []string{repo.Owner, repo.Repo} {
		if s == "" || s == "." || s == ".." || strings.ContainsAny(s, "/\\") {
			return "", errors.New("invalid repo")
		}
	}
	return "/repos/" + url.PathEscape(repo.Owner) + "/" + url.PathEscape(repo.Repo), nil
}

func (g *GiteaGitHost) ListCommits(ctx context.Context, repo GitRepoRef, sha string, limit int) ([]any, error) {
	root, err := repo.endpoint()
	if err != nil {
		return nil, err
	}
	path := fmt.Sprintf("%s/commits?limit=%d", root, limit)
	if sha != "" {
		path += "&sha=" + url.QueryEscape(sha)
	}
	resp, err := g.send(ctx, "GET", path, nil, nil)
	if err != nil {
		return nil, err
	}
	switch resp.status {
	case 404:
		return nil, ErrRepoNotFound
	case 409:
		return []any{}, nil
	}
	commits, ok := resp.json.([]any)
	if !isStatusOK(resp.status) || !ok {
		return nil, errors.New("invalid Gitea commit list")
	}
	return commits, nil
}

func (g *GiteaGitHost) OpenArchive(ctx context.Context, repo GitRepoRef, ref, format string) (*http.Response, error) {
	root, err := repo.endpoint()
	if err != nil {
		return nil, err
	}
	parts := strings.Split(ref, "/")
	for i, s := range parts {
		if s == "" || s == "." || s == ".." {
			return nil, errors.New("invalid git ref")
		}
		parts[i] = url.PathEscape(s)
	}
	req, err := http.NewRequestWithContext(ctx, "GET", g.apiBaseURL+root+"/archive/"+strings.Join(parts, "/")+"."+url.PathEscape(format), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "token "+g.token())
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != 200 {
		resp.Body.Close()
		if resp.StatusCode == 404 {
			return nil, ErrRepoNotFound
		}
		return nil, fmt.Errorf("gitea archive: %d", resp.StatusCode)
	}
	return resp, nil
}

func (g *GiteaGitHost) RepositoryID(ctx context.Context, repo GitRepoRef) (int64, error) {
	path, err := repo.endpoint()
	if err != nil {
		return 0, err
	}
	resp, err := g.send(ctx, "GET", path, nil, nil)
	if err != nil {
		return 0, err
	}
	if !isStatusOK(resp.status) {
		return 0, giteaFail("repo-id", resp)
	}
	row, _ := resp.json.(map[string]any)
	id, _ := row["id"].(float64)
	if id <= 0 || float64(int64(id)) != id {
		return 0, errors.New("invalid Gitea repository ID")
	}
	return int64(id), nil
}

func (g *GiteaGitHost) NativeAccountID(ctx context.Context, login string) (int64, error) {
	if err := ValidateGiteaSudo(login); err != nil {
		return 0, err
	}
	resp, err := g.send(ctx, "GET", "/user", nil, map[string]string{"Sudo": login})
	if err != nil {
		return 0, err
	}
	if resp.status == 403 || resp.status == 404 {
		return 0, nil
	}
	if !isStatusOK(resp.status) {
		return 0, fmt.Errorf("gitea account: %d", resp.status)
	}
	row, _ := resp.json.(map[string]any)
	id, _ := row["id"].(float64)
	if row["login"] != login || id <= 0 || id >= 1<<53 || float64(int64(id)) != id {
		return 0, nil
	}
	return int64(id), nil
}

func (g *GiteaGitHost) ProjectRequest(ctx context.Context, repo GitRepoRef, actor, method, suffix string, body any) (any, int, error) {
	root, err := repo.endpoint()
	if err != nil {
		return nil, 0, err
	}
	if suffix != "" && (!strings.HasPrefix(suffix, "/") || strings.Contains(suffix, "..")) {
		return nil, 0, errors.New("invalid repository path")
	}
	headers := map[string]string{}
	if actor != "" {
		if err := ValidateGiteaSudo(actor); err != nil {
			return nil, 0, err
		}
		headers["Sudo"] = actor
	}
	resp, err := g.send(ctx, method, root+suffix, body, headers)
	if err != nil {
		return nil, 0, err
	}
	return resp.json, resp.status, nil
}
