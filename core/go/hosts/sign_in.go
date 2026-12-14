package hosts

import (
	"context"
	"errors"
	"net/http"
	"net/url"
)

// SetUserPassword applies a temporary password to the workspace's human Git
// account. The gateway's automation account is deliberately excluded.
func (g *GiteaGitHost) SetUserPassword(ctx context.Context, slug, password string) (string, error) {
	username := GiteaUsername(slug)
	resp, err := g.send(ctx, http.MethodPatch, "/admin/users/"+url.PathEscape(username), map[string]any{
		"login_name": username, "source_id": 0, "password": password, "must_change_password": true,
	}, nil)
	if err != nil || !isStatusOK(resp.status) {
		return "", errors.New("Git sign-in update failed")
	}
	return username, nil
}
