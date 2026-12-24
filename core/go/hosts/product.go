package hosts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

var ErrChatNotFound = errors.New("mattermost item missing")

func (c *MattermostChatHost) productRequest(ctx context.Context, method, path string, body any, out any) error {
	resp, data, err := c.rawFetch(ctx, method, path, body)
	if err != nil {
		return err
	}
	if resp.StatusCode == 404 {
		return ErrChatNotFound
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("mattermost operation failed: %d", resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

func (c *MattermostChatHost) Lookup(ctx context.Context, kind string, values []string) (any, error) {
	var path string
	switch kind {
	case "channel":
		path = "/channels/" + url.PathEscape(values[0])
	case "channel-by-name":
		path = "/teams/" + url.PathEscape(values[0]) + "/channels/name/" + url.PathEscape(values[1])
	case "user":
		path = "/users/" + url.PathEscape(values[0])
	case "user-by-username":
		path = "/users/username/" + url.PathEscape(values[0])
	case "users-by-ids", "users-by-usernames":
		path = "/users/ids"
		if kind == "users-by-usernames" {
			path = "/users/usernames"
		}
		out := []map[string]any{}
		if len(values) == 0 {
			return out, nil
		}
		err := c.productRequest(ctx, "POST", path, values, &out)
		return out, err
	default:
		return nil, errors.New("unknown Mattermost lookup")
	}
	var out map[string]any
	err := c.productRequest(ctx, "GET", path, nil, &out)
	return out, err
}

func (c *MattermostChatHost) ListChannelMembers(ctx context.Context, id string, page, perPage int) ([]map[string]any, error) {
	var out []map[string]any
	err := c.productRequest(ctx, "GET", fmt.Sprintf("/channels/%s/members?page=%d&per_page=%d", url.PathEscape(id), page, perPage), nil, &out)
	return out, err
}

func (c *MattermostChatHost) ChannelPosts(ctx context.Context, id, before string, perPage int) (map[string]any, error) {
	var out map[string]any
	path := fmt.Sprintf("/channels/%s/posts?per_page=%d", url.PathEscape(id), perPage)
	if before != "" {
		path += "&before=" + url.QueryEscape(before)
	}
	err := c.productRequest(ctx, "GET", path, nil, &out)
	return out, err
}

func (c *MattermostChatHost) PostMessage(ctx context.Context, post map[string]any, token string) (map[string]any, error) {
	client := *c
	if token != "" {
		client.adminToken = token
	}
	var out map[string]any
	err := client.productRequest(ctx, "POST", "/posts", post, &out)
	return out, err
}

func (c *MattermostChatHost) RenameTeam(ctx context.Context, id, displayName string) error {
	return c.productRequest(ctx, "PUT", "/teams/"+url.PathEscape(id)+"/patch", map[string]string{"display_name": displayName}, nil)
}

func (c *MattermostChatHost) Join(ctx context.Context, team bool, id, user string) (map[string]any, bool, error) {
	body := map[string]string{"user_id": user}
	collection := "channels"
	if team {
		collection = "teams"
		body["team_id"] = id
	}
	resp, data, err := c.rawFetch(ctx, "POST", "/"+collection+"/"+url.PathEscape(id)+"/members", body)
	if err != nil {
		return nil, false, err
	}
	switch {
	case resp.StatusCode == 404:
		return nil, false, ErrChatNotFound
	case resp.StatusCode == 409 || strings.Contains(string(data), "user_already_in_channel"):
		return nil, true, nil
	case resp.StatusCode < 200 || resp.StatusCode >= 300:
		return nil, false, fmt.Errorf("mattermost membership failed: %d", resp.StatusCode)
	}
	var member map[string]any
	if len(data) > 0 {
		err = json.Unmarshal(data, &member)
	}
	return member, false, err
}

func (c *MattermostChatHost) LeaveChannel(ctx context.Context, id, user string) error {
	err := c.productRequest(ctx, "DELETE", "/channels/"+url.PathEscape(id)+"/members/"+url.PathEscape(user), nil, nil)
	if errors.Is(err, ErrChatNotFound) {
		return nil
	}
	return err
}

func (c *MattermostChatHost) UploadAvatar(ctx context.Context, id string, image []byte) error {
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	field, err := form.CreateFormFile("image", "avatar.png")
	if err != nil {
		return err
	}
	if _, err = field.Write(image); err != nil {
		return err
	}
	if err = form.Close(); err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.baseURL+"/api/v4/users/"+url.PathEscape(id)+"/image", &body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Authorization", "Bearer "+c.adminToken)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxHostResponseBytes))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("mattermost avatar failed: %d", resp.StatusCode)
	}
	return nil
}

func (g *GiteaGitHost) AddGiteaCollaborator(ctx context.Context, org, repo, username, permission string) error {
	return g.collaborator(ctx, "PUT", org, repo, username, map[string]string{"permission": permission})
}
func (g *GiteaGitHost) RemoveGiteaCollaborator(ctx context.Context, org, repo, username string) error {
	return g.collaborator(ctx, "DELETE", org, repo, username, nil)
}

// RemoveRepositoryCollaborator removes an account only while the repository has
// the expected id. A repository that is gone has no collaborators.
func (g *GiteaGitHost) RemoveRepositoryCollaborator(ctx context.Context, org, repo, username string, repositoryID int64) error {
	if !safeGiteaSegments(org, repo, username) {
		return errors.New("invalid Gitea identifier")
	}
	if err := g.expectRepository(ctx, org, repo, repositoryID); errors.Is(err, ErrRepoNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	return g.RemoveGiteaCollaborator(ctx, org, repo, username)
}

func safeGiteaSegments(segments ...string) bool {
	return !slices.ContainsFunc(segments, func(s string) bool {
		return s == "" || s == "." || s == ".." || strings.ContainsAny(s, "/\\")
	})
}
func (g *GiteaGitHost) collaborator(ctx context.Context, method, org, repo, username string, body any) error {
	if !safeGiteaSegments(org, repo, username) {
		return errors.New("invalid Gitea identifier")
	}
	path := "/repos/" + url.PathEscape(org) + "/" + url.PathEscape(repo) + "/collaborators/" + url.PathEscape(username)
	resp, err := g.send(ctx, method, path, body, nil)
	if err != nil {
		return err
	}
	if isStatusOK(resp.status) || method == "DELETE" && resp.status == 404 {
		return nil
	}
	return giteaFail("collaborator", resp)
}

func (c *MattermostChatHost) RenameBot(ctx context.Context, id, name string) error {
	return c.productRequest(ctx, "PUT", "/bots/"+url.PathEscape(id), map[string]string{"display_name": name}, nil)
}

func (c *MattermostChatHost) VerifyConversation(ctx context.Context, token, caller, channel string) (string, int, error) {
	if token == "" || caller == "" || channel == "" {
		return "", 403, nil
	}
	client := *c
	client.adminToken = token
	var channelType string
	for i, path := range []string{"/users/me", "/channels/" + url.PathEscape(channel) + "/members/" + url.PathEscape(caller), "/channels/" + url.PathEscape(channel)} {
		resp, content, err := client.rawFetch(ctx, "GET", path, nil)
		if err != nil {
			return "", 0, err
		}
		if resp.StatusCode == 401 || resp.StatusCode == 403 || i == 1 && resp.StatusCode == 404 {
			return "", 403, nil
		}
		if resp.StatusCode == 404 {
			return "", 404, nil
		}
		if resp.StatusCode/100 != 2 {
			return "", 0, errors.New("conversation lookup failed")
		}
		var doc map[string]any
		if err = json.Unmarshal(content, &doc); err != nil {
			return "", 0, err
		}
		if i == 0 && doc["id"] != caller {
			return "", 403, nil
		}
		if i == 2 {
			channelType, _ = doc["type"].(string)
			if doc["id"] != channel || channelType == "" || doc["delete_at"] != float64(0) {
				return "", 410, nil
			}
		}
	}
	return channelType, 200, nil
}
