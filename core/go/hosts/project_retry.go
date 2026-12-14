package hosts

import (
	"context"
	"errors"
	"net/url"
)

func (c *MattermostChatHost) RecoverProjectChannel(ctx context.Context, stored, team, name, displayName string) (string, error) {
	if team == "" || name == "" {
		return "", errBindingChanged
	}
	var channel struct {
		ID      string `json:"id"`
		Team    string `json:"team_id"`
		Name    string `json:"name"`
		Type    string `json:"type"`
		Deleted int64  `json:"delete_at"`
	}
	if stored != "" {
		archived, err := c.projectChannel(ctx, stored, team, name, false, true)
		if err == nil {
			if archived {
				return stored, c.productRequest(ctx, "POST", "/channels/"+url.PathEscape(stored)+"/restore", nil, nil)
			}
			return stored, nil
		}
		if !errors.Is(err, ErrChatNotFound) {
			return "", err
		}
	}
	err := c.productRequest(ctx, "GET", "/teams/"+url.PathEscape(team)+"/channels/name/"+url.PathEscape(name), nil, &channel)
	if errors.Is(err, ErrChatNotFound) {
		err = c.productRequest(ctx, "POST", "/channels", map[string]any{"team_id": team, "name": name, "display_name": displayName, "type": "P"}, &channel)
	}
	if err != nil {
		return "", err
	}
	if channel.ID == "" || channel.Team != team || channel.Name != name || channel.Deleted > 0 {
		return "", errBindingChanged
	}
	switch channel.Type {
	case "P":
		return channel.ID, nil
	case "O":
		return channel.ID, c.productRequest(ctx, "PUT", "/channels/"+url.PathEscape(channel.ID)+"/privacy", map[string]string{"privacy": "P"}, nil)
	default:
		return "", errBindingChanged
	}
}

// CreateProjectRepo returns an ID only for a new repository. A conflict must
// never give the losing request authority to delete or seed the winner.
func (g *GiteaGitHost) CreateProjectRepo(ctx context.Context, wid, pid, description string, private bool) (int64, error) {
	repo := GitRepoRef{Owner: WorkspaceGiteaOrg(wid), Repo: ProjectRepoName(pid)}
	if _, err := repo.endpoint(); err != nil {
		return 0, err
	}
	body := map[string]any{"name": repo.Repo, "private": private, "auto_init": true, "default_branch": "main", "description": description}
	resp, err := g.send(ctx, "POST", "/orgs/"+url.PathEscape(repo.Owner)+"/repos", body, nil)
	if err != nil {
		return 0, err
	}
	if resp.status != 201 {
		return 0, giteaFail("create-project-repo", resp)
	}
	raw, _ := resp.json.(map[string]any)
	id, _ := raw["id"].(float64)
	if raw["full_name"] != repo.Owner+"/"+repo.Repo || id <= 0 || id >= 1<<53 || float64(int64(id)) != id {
		return 0, errBindingChanged
	}
	return int64(id), nil
}
