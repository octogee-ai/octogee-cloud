package hosts

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strconv"
)

func (g *GiteaGitHost) BoundProjectRepoID(ctx context.Context, ref GitRepoRef) (string, error) {
	raw, status, err := g.ProjectRequest(ctx, ref, "", "GET", "", nil)
	if err != nil || status == 404 {
		return "", err
	}
	if status/100 != 2 {
		return "", fmt.Errorf("repository lookup failed: %d", status)
	}
	row, _ := raw.(map[string]any)
	id, _ := row["id"].(float64)
	if row["full_name"] != ref.Owner+"/"+ref.Repo || id <= 0 || id >= 1<<53 || math.Trunc(id) != id {
		return "", nil
	}
	return strconv.FormatFloat(id, 'f', -1, 64), nil
}

func (g *GiteaGitHost) HasProjectCollaborator(ctx context.Context, ref GitRepoRef, login string) (bool, error) {
	if err := ValidateGiteaSudo(login); err != nil {
		return false, err
	}
	_, status, err := g.ProjectRequest(ctx, ref, "", "GET", "/collaborators/"+url.PathEscape(login), nil)
	if err != nil || status == 404 {
		return false, err
	}
	if status/100 != 2 {
		return false, fmt.Errorf("collaborator lookup failed: %d", status)
	}
	return true, nil
}

func (c *MattermostChatHost) ActiveProjectUser(ctx context.Context, user string, restore bool) (bool, error) {
	raw, err := c.Lookup(ctx, "user", []string{user})
	if errors.Is(err, ErrChatNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	row, _ := raw.(map[string]any)
	deleted, ok := row["delete_at"].(float64)
	if !ok || row["id"] != user || row["is_bot"] == true {
		return false, nil
	}
	if deleted > 0 && restore {
		return true, c.productRequest(ctx, "PUT", "/users/"+url.PathEscape(user)+"/active", map[string]bool{"active": true}, nil)
	}
	return deleted == 0, nil
}

func (c *MattermostChatHost) BoundProjectChannel(ctx context.Context, id, team, name string, private bool) (bool, error) {
	archived, err := c.projectChannel(ctx, id, team, name, false, private)
	if errors.Is(err, ErrChatNotFound) || errors.Is(err, errBindingChanged) {
		return false, nil
	}
	return !archived, err
}

func (c *MattermostChatHost) HasProjectTeamMember(ctx context.Context, team, user string) (bool, error) {
	var m struct {
		Team    string  `json:"team_id"`
		User    string  `json:"user_id"`
		Roles   *string `json:"roles"`
		Deleted *int64  `json:"delete_at"`
	}
	err := c.productRequest(ctx, "GET", "/teams/"+url.PathEscape(team)+"/members/"+url.PathEscape(user), nil, &m)
	if errors.Is(err, ErrChatNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if m.Team != team || m.User != user || m.Deleted == nil || m.Roles == nil {
		return false, errBindingChanged
	}
	return *m.Deleted == 0, nil
}

func (c *MattermostChatHost) HasProjectChannelMember(ctx context.Context, id, user string) (bool, error) {
	err := c.productRequest(ctx, "GET", "/channels/"+url.PathEscape(id)+"/members/"+url.PathEscape(user), nil, nil)
	if errors.Is(err, ErrChatNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (c *MattermostChatHost) addProjectMembership(ctx context.Context, path string, body map[string]string) error {
	resp, data, err := c.rawFetch(ctx, "POST", path, body)
	if err != nil {
		return err
	}
	if resp.StatusCode/100 == 2 || resp.StatusCode == 409 || bytes.Contains(data, []byte("user_already_in_channel")) {
		return nil
	}
	return fmt.Errorf("project chat membership failed: %d", resp.StatusCode)
}

func (c *MattermostChatHost) EnsureProjectMembership(ctx context.Context, team, id, user string, manageTeam, manageChat bool) error {
	member, err := c.HasProjectTeamMember(ctx, team, user)
	if err != nil {
		return err
	}
	if !member {
		if !manageTeam {
			return errBindingChanged
		}
		if err := c.addProjectMembership(ctx, "/teams/"+url.PathEscape(team)+"/members", map[string]string{"team_id": team, "user_id": user}); err != nil {
			return err
		}
	}
	member, err = c.HasProjectChannelMember(ctx, id, user)
	if err != nil || member {
		return err
	}
	if !manageChat {
		return errBindingChanged
	}
	return c.addProjectMembership(ctx, "/channels/"+url.PathEscape(id)+"/members", map[string]string{"user_id": user})
}

func (c *MattermostChatHost) RemoveUntrackedProjectMember(ctx context.Context, id, team, name, user string) error {
	if _, err := c.projectChannel(ctx, id, team, name, false, false); err != nil {
		return err
	}
	err := c.productRequest(ctx, "DELETE", "/channels/"+url.PathEscape(id)+"/members/"+url.PathEscape(user), nil, nil)
	if errors.Is(err, ErrChatNotFound) {
		return nil
	}
	return err
}
