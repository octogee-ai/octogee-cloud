package hosts

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
)

var errBindingChanged = errors.New("project host binding changed")

func (g *GiteaGitHost) RevokeManagedRead(ctx context.Context, ref GitRepoRef, id, login string) error {
	if ValidateGiteaSudo(login) != nil {
		return errBindingChanged
	}
	get := func(suffix string) (map[string]any, error) {
		raw, status, err := g.ProjectRequest(ctx, ref, "", "GET", suffix, nil)
		if err != nil {
			return nil, err
		}
		if status == 404 {
			return nil, nil
		}
		if status/100 != 2 {
			return nil, fmt.Errorf("collaborator check failed: %d", status)
		}
		row, _ := raw.(map[string]any)
		return row, nil
	}
	row, err := get("")
	if err != nil {
		return err
	}
	repoID, _ := row["id"].(float64)
	if repoID <= 0 || row["full_name"] != ref.Owner+"/"+ref.Repo || id != strconv.FormatFloat(repoID, 'f', -1, 64) {
		return nil
	}
	permission, err := get("/collaborators/" + url.PathEscape(login) + "/permission")
	if err != nil || permission == nil {
		return err
	}
	switch permission["permission"] {
	case "read":
		return g.RemoveGiteaCollaborator(ctx, ref.Owner, ref.Repo, login)
	case "admin", "write", "owner", "none":
		return nil
	}
	return errBindingChanged
}

func (c *MattermostChatHost) projectChannel(ctx context.Context, id, team, name string, retire, member bool) (bool, error) {
	var row struct {
		ID      string `json:"id"`
		Team    string `json:"team_id"`
		Name    string `json:"name"`
		Type    string `json:"type"`
		Deleted *int64 `json:"delete_at"`
	}
	if err := c.productRequest(ctx, "GET", "/channels/"+url.PathEscape(id), nil, &row); err != nil {
		return false, err
	}
	if team == "" || row.ID != id || row.Team != team || row.Deleted == nil || (row.Type != "O" || member) && row.Type != "P" {
		return false, errBindingChanged
	}
	if row.Name != name {
		i := strings.LastIndex(row.Name, "-x")
		if i < 0 || member && *row.Deleted <= 0 {
			return false, errBindingChanged
		}
		before, suffix := row.Name[:i], row.Name[i+2:]
		if !retire || len(suffix) > 14 || before != name[:min(len(name), 62-len(suffix))] {
			return false, errBindingChanged
		}
		if n, err := strconv.ParseUint(suffix, 36, 64); err != nil || strconv.FormatUint(n, 36) != suffix || n > (1<<53-1)/1000 {
			return false, errBindingChanged
		}
	}
	return *row.Deleted > 0, nil
}

func (c *MattermostChatHost) SetProjectChannelArchived(ctx context.Context, id, team, name string, archive, retire bool, now int64) error {
	archived, err := c.projectChannel(ctx, id, team, name, retire, false)
	if retire && errors.Is(err, ErrChatNotFound) {
		return nil
	}
	if err != nil || archived == archive {
		return err
	}
	path := "/channels/" + url.PathEscape(id)
	if retire {
		suffix := "-x" + strconv.FormatInt(now/1000, 36)
		newName := name[:min(len(name), 64-len(suffix))] + suffix
		if err := c.productRequest(ctx, "PUT", path+"/patch", map[string]any{"name": newName}, nil); err != nil {
			return err
		}
	}
	if archive {
		return c.productRequest(ctx, "DELETE", path, nil, nil)
	}
	return c.productRequest(ctx, "POST", path+"/restore", nil, nil)
}

func (c *MattermostChatHost) RevokeProjectMember(ctx context.Context, id, team, name, user string, manageChat, removeTeam bool) error {
	if manageChat {
		_, err := c.projectChannel(ctx, id, team, name, true, true)
		if err != nil && !errors.Is(err, ErrChatNotFound) {
			return err
		}
		if err == nil {
			if err := c.productRequest(ctx, "DELETE", "/channels/"+url.PathEscape(id)+"/members/"+url.PathEscape(user), nil, nil); err != nil && !errors.Is(err, ErrChatNotFound) {
				return err
			}
		}
	}
	if !removeTeam {
		return nil
	}
	path := "/teams/" + url.PathEscape(team) + "/members/" + url.PathEscape(user)
	var member struct {
		Roles   string `json:"roles"`
		Deleted *int64 `json:"delete_at"`
		User    string `json:"user_id"`
		Team    string `json:"team_id"`
	}
	err := c.productRequest(ctx, "GET", path, nil, &member)
	if errors.Is(err, ErrChatNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if member.Deleted == nil || member.User != user || member.Team != team || strings.TrimSpace(member.Roles) == "" {
		return errBindingChanged
	}
	if *member.Deleted > 0 {
		return nil
	}
	for _, role := range strings.Fields(member.Roles) {
		if role != "team_user" && role != "team_guest" {
			return nil
		}
	}
	var channels []map[string]any
	if err := c.productRequest(ctx, "GET", "/users/"+url.PathEscape(user)+"/teams/"+url.PathEscape(team)+"/channels?include_deleted=true", nil, &channels); err != nil {
		return err
	}
	for _, row := range channels {
		_, teamOK := row["team_id"].(string)
		_, typeOK := row["type"].(string)
		_, idOK := row["id"].(string)
		_, deletedOK := row["delete_at"].(float64)
		if !teamOK || !typeOK || !idOK || !deletedOK {
			return errBindingChanged
		}
		if row["team_id"] == team && row["type"] == "P" {
			if manageChat && row["id"] == id {
				return errBindingChanged
			}
			if creator, _ := row["creator_id"].(string); creator == "" {
				return errBindingChanged
			} else if creator != user {
				return nil
			}
		}
	}
	if err := c.productRequest(ctx, "DELETE", path, nil, nil); err != nil && !errors.Is(err, ErrChatNotFound) {
		return err
	}
	if err := c.productRequest(ctx, "GET", path, nil, &member); !errors.Is(err, ErrChatNotFound) {
		return errBindingChanged
	}
	return nil
}

func (c *MattermostChatHost) RetireProjectAgent(ctx context.Context, id string) error {
	path := "/users/" + url.PathEscape(id)
	var tokens []struct {
		ID string `json:"id"`
	}
	err := c.productRequest(ctx, "GET", path+"/tokens", nil, &tokens)
	if errors.Is(err, ErrChatNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, token := range tokens {
		if token.ID == "" {
			return errBindingChanged
		}
		if err := c.productRequest(ctx, "POST", "/users/tokens/revoke", map[string]string{"token_id": token.ID}, nil); err != nil && !errors.Is(err, ErrChatNotFound) {
			return err
		}
	}
	err = c.productRequest(ctx, "DELETE", path, nil, nil)
	if errors.Is(err, ErrChatNotFound) {
		return nil
	}
	return err
}

func (g *GiteaGitHost) DeleteVerifiedRepo(ctx context.Context, ref GitRepoRef) error {
	raw, status, err := g.ProjectRequest(ctx, ref, "", "GET", "", nil)
	if err != nil || status == 404 {
		return err
	}
	row, _ := raw.(map[string]any)
	owner, _ := row["owner"].(map[string]any)
	login := owner["login"]
	if login == nil {
		login = owner["username"]
	}
	if status != 200 || row["name"] != ref.Repo || login != ref.Owner {
		return errBindingChanged
	}
	if err := g.DeleteRepo(ctx, ref); err != nil {
		return err
	}
	_, status, err = g.ProjectRequest(ctx, ref, "", "GET", "", nil)
	if err != nil {
		return err
	}
	if status != 404 {
		return errors.New("project repository still exists")
	}
	return nil
}
