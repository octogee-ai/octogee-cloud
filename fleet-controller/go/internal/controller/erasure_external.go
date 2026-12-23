package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func (d *deploymentReconciler) openShellCleaner() (migration.OpenShellWorkspaceCleaner, error) {
	if d.openshellCleaner != nil {
		return d.openshellCleaner, nil
	}
	cleanupFlag := strings.ToLower(strings.TrimSpace(d.env["OCTOGEE_OPENSHELL_CLEANUP_ENABLED"]))
	if cleanupFlag == "false" || cleanupFlag == "0" {
		return nil, nil
	}
	explicitEndpoint := strings.TrimSpace(d.env["OCTOGEE_OPENSHELL_CLEANUP_ENDPOINT"])
	raw := strings.TrimSpace(d.env["OCTOGEE_SHARED_OPENSHELL_CANARY_JSON"])
	explicitEnabled := cleanupFlag == "true" || explicitEndpoint != ""
	if raw == "" && !explicitEnabled {
		return nil, nil
	}
	var cfg struct {
		Enabled         bool   `json:"enabled"`
		Gateway         string `json:"gateway"`
		GatewayEndpoint string `json:"gatewayEndpoint"`
	}
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
			return nil, fmt.Errorf("invalid OCTOGEE_SHARED_OPENSHELL_CANARY_JSON: %w", err)
		}
	}
	if !cfg.Enabled && !explicitEnabled {
		return nil, nil
	}
	endpoint := explicitEndpoint
	if endpoint == "" {
		endpoint = strings.TrimSpace(cfg.GatewayEndpoint)
	}
	if endpoint == "" {
		return nil, errors.New("OpenShell cleanup enabled but gatewayEndpoint is missing")
	}
	clientTLSDir := strings.TrimSpace(d.env["OCTOGEE_OPENSHELL_CLIENT_TLS_DIR"])
	if clientTLSDir != "" && (!strings.HasPrefix(clientTLSDir, "/") || strings.ContainsAny(clientTLSDir, " \t\r\n\v\f\x00")) {
		return nil, fmt.Errorf("invalid OCTOGEE_OPENSHELL_CLIENT_TLS_DIR %q", clientTLSDir)
	}
	cliBin := strings.TrimSpace(d.env["OCTOGEE_OPENSHELL_CLI_BIN"])
	if cliBin == "" {
		cliBin = "/usr/local/bin/openshell"
	}
	gw := strings.TrimSpace(cfg.Gateway)
	if gw == "" {
		gw = "openshell"
	}
	return &migration.CliOpenShellWorkspaceCleaner{
		Binary:          cliBin,
		Gateway:         gw,
		GatewayEndpoint: endpoint,
		ClientTLSDir:    clientTLSDir,
	}, nil
}

// This message is recorded in operator-visible attempt history. Keep customer
// identifiers out of it, even if the original error joins other causes.
var errOpenShellCleanupScope = errors.New("OpenShell erasure blocked by inconsistent captured user, projects or agent IDs")

// A captured agent list can corroborate the reserved slug and project scope,
// never expand it or omit a workspace from the erasure post-check.
func cleanupAgentIDs(c userCleanup) ([]string, error) {
	if c.Slug == "" && len(c.Projects) != 0 {
		return nil, errOpenShellCleanupScope
	}
	expected := migration.DeriveUserOpenShellAgentIDs(c.Slug, c.Projects)
	// Only legacy snapshots without an agent list may rely on derivation alone.
	if c.AgentIDs != nil {
		captured := slices.Clone(c.AgentIDs)
		slices.Sort(captured)
		if !slices.Equal(slices.Compact(captured), expected) {
			return nil, errOpenShellCleanupScope
		}
	}
	return expected, nil
}

func (d *deploymentReconciler) purgeOpenShellWorkspaces(ctx context.Context, c userCleanup) error {
	cleaner, err := d.openShellCleaner()
	if err != nil {
		return err
	}
	if cleaner == nil {
		return nil
	}
	agentIDs, err := cleanupAgentIDs(c)
	if err != nil {
		return err
	}
	var errs []error
	for _, agentID := range agentIDs {
		ws, err := migration.ExpectedSharedOpenShellWorkspace(agentID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := cleaner.PurgeWorkspace(ctx, ws); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (d *deploymentReconciler) verifyOpenShellWorkspacesAbsent(ctx context.Context, c userCleanup) error {
	cleaner, err := d.openShellCleaner()
	if err != nil {
		return err
	}
	if cleaner == nil {
		return nil
	}
	agentIDs, err := cleanupAgentIDs(c)
	if err != nil {
		return err
	}
	var errs []error
	for _, agentID := range agentIDs {
		ws, err := migration.ExpectedSharedOpenShellWorkspace(agentID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		absent, err := cleaner.VerifyWorkspaceAbsent(ctx, ws)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !absent {
			errs = append(errs, fmt.Errorf("OpenShell workspace %s remains after erasure", ws))
		}
	}
	return errors.Join(errs...)
}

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
		bots, _, e := d.projectBots(ctx, c)
		spec := hosts.ChannelEraseSpec{TeamID: c.Team, OwnerUserID: c.Owner, UserIDs: slices.Clone(c.Agents), Bots: bots}
		if c.Coach != "" {
			spec.UserIDs = append(spec.UserIDs, c.Coach)
		}
		if c.Admin != "" {
			spec.ChannelIDs = []string{c.Admin}
		}
		chatErr = errors.Join(e, chat.Erase(ctx, spec))
	}
	return errors.Join(gitErr, chatErr, d.purgeOpenShellWorkspaces(ctx, c), d.cleanupStorage(ctx, c, false), d.cleanupCredentials(ctx, c, false))
}

func (d *deploymentReconciler) verifyUserExternal(ctx context.Context, job platformstate.UserDeletionJob) error {
	c, err := d.externalCleanupScope(ctx, job)
	if err != nil {
		return err
	}
	if err := d.verifyOpenShellWorkspacesAbsent(ctx, c); err != nil {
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
	bots, doubt, err := d.projectBots(ctx, c)
	if err != nil {
		return err
	}
	for _, name := range bots {
		id, err := chat.BotID(ctx, name)
		if err != nil {
			return err
		}
		if id != "" {
			return errors.New("Mattermost project agent remains after erasure")
		}
	}
	for _, name := range doubt {
		id, err := chat.BotID(ctx, name)
		if err != nil {
			return err
		}
		if id != "" {
			slog.ErrorContext(ctx, "erasure left a chat account that could belong to another workspace", "deletionId", job.DeletionID, "username", name, "chatUserId", id)
			d.metrics.RecordErasureAgentInDoubt()
		}
	}
	return nil
}
