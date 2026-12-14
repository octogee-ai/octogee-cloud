package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func (d *deploymentReconciler) cleanupChat() (*hosts.MattermostChatHost, error) {
	if d.env["MM_URL"] == "" || d.env["MM_ADMIN_TOKEN"] == "" {
		return nil, errors.New("Mattermost cleanup configuration unavailable")
	}
	return hosts.NewMattermostChatHost(hosts.ChatHostConfig{BaseURL: d.env["MM_URL"], AdminToken: d.env["MM_ADMIN_TOKEN"]}), nil
}

func (d *deploymentReconciler) cleanupGit() (*hosts.GiteaGitHost, error) {
	token := d.env["GIT_API_TOKEN"]
	if token == "" {
		return nil, errors.New("Gitea cleanup configuration unavailable")
	}
	return hosts.NewGiteaGitHost(hosts.GitHostConfig{APIBaseURL: d.env["GIT_API_URL"], Token: func() string { return token }})
}

func (d *deploymentReconciler) blockUserSignIn(ctx context.Context, job platformstate.UserDeletionJob) error {
	c, err := d.externalCleanupScope(ctx, job)
	if err != nil {
		return err
	}
	var chatErr, gitErr error
	if c.Owner != "" {
		chat, e := d.cleanupChat()
		chatErr = e
		if e == nil {
			chatErr = chat.BlockSignIn(ctx, c.Owner)
		}
	}
	if c.Slug != "" {
		git, e := d.cleanupGit()
		gitErr = e
		if e == nil {
			gitErr = git.BlockSignIn(ctx, c.Slug)
		}
	}
	return errors.Join(chatErr, gitErr)
}

// A provisioning writer can race teardown. The service refuses stale source
// revisions, so re-read the user after the teardown marker was persisted.
func (d *deploymentReconciler) stopUserProvisioning(ctx context.Context, c userCleanup) error {
	base := strings.TrimSpace(d.env["PROVISIONING_SERVICE_URL"])
	if base == "" {
		return nil
	}
	endpoint, err := url.Parse(base)
	if err != nil || endpoint.Host == "" || endpoint.User != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") {
		return errors.New("invalid provisioning endpoint")
	}
	u, err := d.store.Users.Get(ctx, c.UID)
	if err != nil {
		return err
	}
	revision := "0"
	if u != nil {
		if u.AccountLifecycle == nil || u.AccountLifecycle.Status != "erasing" {
			return errors.New("provisioning teardown is not marked")
		}
		revision = u.Revision
	}
	body, err := json.Marshal(map[string]string{"sourceRevision": revision})
	if err != nil {
		return err
	}
	target := &url.URL{Scheme: endpoint.Scheme, Host: endpoint.Host, Path: "/v1/users/" + c.UID + "/provisioning"}
	client := cleanupClient()
	for attempt := 0; attempt < 2; attempt++ {
		raw, e := os.ReadFile(d.env["PROVISIONING_SERVICE_TOKEN_PATH"])
		if e != nil || strings.TrimSpace(string(raw)) == "" {
			return errors.New("provisioning service account token unavailable")
		}
		req, e := http.NewRequestWithContext(ctx, http.MethodDelete, target.String(), bytes.NewReader(body))
		if e != nil {
			return e
		}
		req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		resp, e := client.Do(req)
		if e != nil {
			return e
		}
		var problem struct {
			Code string `json:"code"`
		}
		if resp.StatusCode == 400 {
			_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&problem)
		}
		resp.Body.Close()
		if resp.StatusCode == 401 && attempt == 0 {
			continue
		}
		if resp.StatusCode == 404 || resp.StatusCode >= 200 && resp.StatusCode < 300 || resp.StatusCode == 400 && problem.Code == "invalid-request" {
			return nil
		}
		return fmt.Errorf("provisioning cleanup returned HTTP %d", resp.StatusCode)
	}
	return errors.New("provisioning authorization failed")
}

func (d *deploymentReconciler) eraseUserExternal(ctx context.Context, job platformstate.UserDeletionJob) error {
	c, err := d.externalCleanupScope(ctx, job)
	if err != nil {
		return err
	}
	if err := d.stopUserProvisioning(ctx, c); err != nil {
		return err
	}
	var gitErr error
	if c.Slug != "" {
		git, e := d.cleanupGit()
		gitErr = e
		if e == nil {
			gitErr = git.EraseOwner(ctx, c.Slug, append(slices.Clone(c.Repos), hosts.ProjectAgentRepo))
		}
	}
	chat, chatErr := d.cleanupChat()
	if chatErr == nil {
		spec := hosts.ChannelEraseSpec{TeamID: c.Team, OwnerUserID: c.Owner, UserIDs: slices.Clone(c.Agents)}
		if c.Coach != "" {
			spec.UserIDs = append(spec.UserIDs, c.Coach)
		}
		if c.Admin != "" {
			spec.ChannelIDs = []string{c.Admin}
		}
		chatErr = chat.Erase(ctx, spec)
	}
	return errors.Join(gitErr, chatErr, d.cleanupStorage(ctx, c, false), d.cleanupCredentials(ctx, c, false))
}

func (d *deploymentReconciler) verifyUserExternal(ctx context.Context, job platformstate.UserDeletionJob) error {
	c, err := d.externalCleanupScope(ctx, job)
	if err != nil {
		return err
	}
	if err := d.cleanupStorage(ctx, c, true); err != nil {
		return err
	}
	if err := d.cleanupCredentials(ctx, c, true); err != nil {
		return err
	}
	chat, err := d.cleanupChat()
	if err != nil {
		return err
	}
	for _, id := range append(slices.Clone(c.Agents), c.Owner, c.Coach) {
		if id == "" {
			continue
		}
		exists, err := chat.UserExists(ctx, id)
		if err != nil {
			return err
		}
		if exists {
			return errors.New("Mattermost account remains after erasure")
		}
	}
	return nil
}
