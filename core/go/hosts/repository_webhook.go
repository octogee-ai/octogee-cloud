package hosts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
)

var ErrRepoChanged = errors.New("the repository at this name is not the expected one")

const giteaWebhookPages = 100

// RepositoryWebhook is the webhook one receiver wants on a repository. Two
// webhooks belong to the same receiver when their address matches up to the
// query, so a caller can put a revision there to have a changed secret stored.
type RepositoryWebhook struct {
	RepositoryID int64
	URL          string
	Secret       string
	Events       []string
}

type giteaWebhook struct {
	ID     int64    `json:"id"`
	Type   string   `json:"type"`
	Active bool     `json:"active"`
	Events []string `json:"events"`
	Config struct {
		URL         string `json:"url"`
		ContentType string `json:"content_type"`
	} `json:"config"`
}

func (h giteaWebhook) current(want RepositoryWebhook) bool {
	return h.Active && h.Config.URL == want.URL && h.Config.ContentType == "json" &&
		!slices.ContainsFunc(want.Events, func(event string) bool { return !slices.Contains(h.Events, event) })
}

// PutRepositoryWebhook leaves exactly one current webhook for the receiver. It
// changes nothing when that is already so. An outdated webhook is replaced, not
// edited, because Gitea keeps the old secret when a webhook is edited. The new
// one is added first, so no event is missed.
func (g *GiteaGitHost) PutRepositoryWebhook(ctx context.Context, org, repo string, want RepositoryWebhook) error {
	path, found, err := g.receiverWebhooks(ctx, org, repo, want.RepositoryID, want.URL)
	if err != nil {
		return err
	}
	keep := slices.IndexFunc(found, func(h giteaWebhook) bool { return h.current(want) })
	if keep < 0 {
		resp, err := g.send(ctx, http.MethodPost, path, map[string]any{
			"type": "gitea", "active": true, "events": want.Events,
			"config": map[string]string{"url": want.URL, "content_type": "json", "secret": want.Secret},
		}, nil)
		if err != nil {
			return err
		}
		if !isStatusOK(resp.status) {
			return giteaFail("repository webhook", resp)
		}
	}
	for i, hook := range found {
		if i != keep {
			if err := g.deleteWebhook(ctx, path, hook.ID); err != nil {
				return err
			}
		}
	}
	return nil
}

// DeleteRepositoryWebhook removes every webhook of the receiver. A repository
// that is gone has none.
func (g *GiteaGitHost) DeleteRepositoryWebhook(ctx context.Context, org, repo string, repositoryID int64, address string) error {
	path, found, err := g.receiverWebhooks(ctx, org, repo, repositoryID, address)
	if errors.Is(err, ErrRepoNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, hook := range found {
		if err := g.deleteWebhook(ctx, path, hook.ID); err != nil {
			return err
		}
	}
	return nil
}

func (g *GiteaGitHost) deleteWebhook(ctx context.Context, path string, id int64) error {
	resp, err := g.send(ctx, http.MethodDelete, fmt.Sprintf("%s/%d", path, id), nil, nil)
	if err != nil {
		return err
	}
	if !isStatusOK(resp.status, http.StatusNotFound) {
		return giteaFail("repository webhook", resp)
	}
	return nil
}

// expectRepository refuses when another repository has taken over the name.
func (g *GiteaGitHost) expectRepository(ctx context.Context, org, repo string, repositoryID int64) error {
	resp, err := g.send(ctx, http.MethodGet, "/repos/"+url.PathEscape(org)+"/"+url.PathEscape(repo), nil, nil)
	if err != nil {
		return err
	}
	if resp.status == http.StatusNotFound {
		return ErrRepoNotFound
	}
	var repository struct {
		ID int64 `json:"id"`
	}
	if !isStatusOK(resp.status) || json.Unmarshal(resp.raw, &repository) != nil {
		return giteaFail("repository", resp)
	}
	if repositoryID < 1 || repository.ID != repositoryID {
		return ErrRepoChanged
	}
	return nil
}

func (g *GiteaGitHost) receiverWebhooks(ctx context.Context, org, repo string, repositoryID int64, address string) (string, []giteaWebhook, error) {
	receiver, err := url.Parse(address)
	if err != nil || receiver.Host == "" || !safeGiteaSegments(org, repo) {
		return "", nil, errors.New("invalid repository webhook")
	}
	if err := g.expectRepository(ctx, org, repo, repositoryID); err != nil {
		return "", nil, err
	}
	path := "/repos/" + url.PathEscape(org) + "/" + url.PathEscape(repo) + "/hooks"
	var found []giteaWebhook
	for page := 1; page <= giteaWebhookPages; page++ {
		resp, err := g.send(ctx, http.MethodGet, fmt.Sprintf("%s?limit=%d&page=%d", path, giteaPageSize, page), nil, nil)
		if err != nil {
			return "", nil, err
		}
		var list []giteaWebhook
		if !isStatusOK(resp.status) || json.Unmarshal(resp.raw, &list) != nil {
			return "", nil, giteaFail("repository webhook", resp)
		}
		for _, hook := range list {
			u, err := url.Parse(hook.Config.URL)
			if err == nil && hook.Type == "gitea" && u.Scheme == receiver.Scheme && u.Host == receiver.Host && u.Path == receiver.Path {
				found = append(found, hook)
			}
		}
		if len(list) < giteaPageSize {
			return path, found, nil
		}
	}
	return "", nil, errors.New("the repository has too many webhooks to read")
}
