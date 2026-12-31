package hosts

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/giteanaming"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/placeholderemail"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
)

const giteaKeyPageSize = 50

type GiteaConfig struct {
	APIBaseURL string
	AdminToken string
	Log        *logger.Logger
	HTTPClient *http.Client
}

type GiteaGitHost struct {
	config     GiteaConfig
	client     *http.Client
	pinnedHost string
}

func NewGiteaGitHost(cfg GiteaConfig) *GiteaGitHost {
	client := cfg.HTTPClient
	if client == nil {
		client = NewTunedHTTPClient(30 * time.Second)
	}
	pinned := ""
	if parsed, err := url.Parse(cfg.APIBaseURL); err == nil {
		pinned = parsed.Host
	}
	return &GiteaGitHost{
		config:     cfg,
		client:     client,
		pinnedHost: pinned,
	}
}

func randomHex32() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func isHTTPSuccess(status int) bool {
	return status >= 200 && status < 300
}

func gitFailure(operation string, status int) *HostError {
	return NewHostError(HostErrorKindForStatus(status), fmt.Sprintf("%s: %d from git host", operation, status))
}

func (h *GiteaGitHost) request(ctx context.Context, operation, method, path string, payload any, strictJSON bool) (HostResponse, error) {
	fullURL := h.config.APIBaseURL + path
	parsed, err := url.Parse(fullURL)
	if err != nil || h.pinnedHost == "" || parsed.Host != h.pinnedHost {
		return HostResponse{}, NewHostError(HostErrorTerminal, fmt.Sprintf("refusing off-Gitea fetch: %s", fullURL))
	}
	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return HostResponse{}, err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, body)
	if err != nil {
		return HostResponse{}, NewHostError(HostErrorTransient, fmt.Sprintf("%s: git host unreachable", operation))
	}
	req.Header.Set("Authorization", "token "+h.config.AdminToken)
	req.Header.Set("Accept", "application/json")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return HostResponse{}, NewHostError(HostErrorTransient, fmt.Sprintf("%s: git host unreachable", operation))
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return HostResponse{Status: resp.StatusCode, JSON: nil}, nil
	}
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return HostResponse{}, NewHostError(HostErrorTransient, fmt.Sprintf("%s: git host unreachable", operation))
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		if strictJSON {
			return HostResponse{}, NewHostError(HostErrorTransient, fmt.Sprintf("%s: Git host returned invalid JSON", operation))
		}
		return HostResponse{Status: resp.StatusCode, JSON: nil}, nil
	}
	return HostResponse{Status: resp.StatusCode, JSON: decoded}, nil
}

func (h *GiteaGitHost) exists(ctx context.Context, operation, path string) (HostResponse, bool, error) {
	resp, err := h.request(ctx, operation, "GET", path, nil, false)
	if err != nil {
		return HostResponse{}, false, err
	}
	if resp.Status == http.StatusNotFound {
		return HostResponse{}, false, nil
	}
	if resp.Status != http.StatusOK {
		return HostResponse{}, false, gitFailure(operation, resp.Status)
	}
	return resp, true, nil
}

func (h *GiteaGitHost) InitializeSharedSystemConfig(ctx context.Context, owner string, startedAt, gitCreatedAt int64) (*string, error) {
	return InitializeSharedSystemConfig(ctx, giteanaming.WorkspaceGiteaOrg(owner), startedAt, gitCreatedAt,
		func(ctx context.Context, method, path string, body any) (HostResponse, error) {
			return h.request(ctx, "initialize Shared system config", method, path, body, true)
		})
}

func (h *GiteaGitHost) ensureAccount(ctx context.Context, slug string) error {
	username := giteanaming.GiteaUsername(slug)
	path := "/users/" + url.PathEscape(username)
	if _, found, err := h.exists(ctx, "find git account", path); err != nil {
		return err
	} else if found {
		return nil
	}
	pw, err := randomHex32()
	if err != nil {
		return err
	}
	created, err := h.request(ctx, "create git account", "POST", "/admin/users", map[string]any{
		"username":             username,
		"email":                placeholderemail.PlaceholderEmail(slug),
		"password":             pw,
		"must_change_password": false,
		"visibility":           "private",
	}, false)
	if err != nil {
		return err
	}
	if isHTTPSuccess(created.Status) {
		if h.config.Log != nil {
			h.config.Log.Info("[provisioning] git account created", map[string]any{"owner": slug})
		}
		return nil
	}
	if _, found, err := h.exists(ctx, "find git account", path); err != nil {
		return err
	} else if found {
		return nil
	}
	return gitFailure("create git account", created.Status)
}

func (h *GiteaGitHost) ensureBuildersTeam(ctx context.Context, slug string) (int64, error) {
	created, err := h.request(ctx, "ensure git owner", "POST", fmt.Sprintf("/orgs/%s/teams", slug), map[string]any{
		"name":                      "builders",
		"permission":                "write",
		"includes_all_repositories": true,
		"can_create_org_repo":       false,
		"units":                     []string{"repo.code", "repo.issues", "repo.pulls", "repo.releases", "repo.wiki"},
	}, false)
	if err != nil {
		return 0, err
	}
	if isHTTPSuccess(created.Status) {
		if idFloat, ok := asMap(created.JSON)["id"].(float64); ok {
			return int64(idFloat), nil
		}
		return 0, NewHostError(HostErrorTransient, "ensure git owner: invalid team id")
	}
	if created.Status != http.StatusConflict && created.Status != http.StatusUnprocessableEntity {
		return 0, gitFailure("ensure git owner", created.Status)
	}
	listResp, err := h.request(ctx, "ensure git owner", "GET", fmt.Sprintf("/orgs/%s/teams", slug), nil, false)
	if err != nil {
		return 0, err
	}
	if !isHTTPSuccess(listResp.Status) {
		return 0, gitFailure("ensure git owner", listResp.Status)
	}
	teams, ok := listResp.JSON.([]any)
	if !ok {
		return 0, NewHostError(HostErrorTransient, "ensure git owner: invalid team list")
	}
	for _, entry := range teams {
		m := asMap(entry)
		if m["name"] == "builders" {
			if idFloat, ok := m["id"].(float64); ok {
				return int64(idFloat), nil
			}
		}
	}
	return 0, NewHostError(HostErrorTransient, fmt.Sprintf("ensure git owner: builders team missing after %d for %s", created.Status, slug))
}

func (h *GiteaGitHost) createGatewayUserIfMissing(ctx context.Context, slug string) error {
	gwUser := giteanaming.GiteaGatewayUsername(slug)
	existing, err := h.request(ctx, "ensure git owner", "GET", "/users/"+gwUser, nil, false)
	if err != nil {
		return err
	}
	if isHTTPSuccess(existing.Status) {
		return nil
	}
	if existing.Status != http.StatusNotFound {
		return gitFailure("ensure git owner", existing.Status)
	}
	pw, err := randomHex32()
	if err != nil {
		return err
	}
	created, err := h.request(ctx, "ensure git owner", "POST", "/admin/users", map[string]any{
		"username":             gwUser,
		"email":                placeholderemail.PlaceholderEmail(gwUser),
		"password":             pw,
		"must_change_password": false,
		"visibility":           "private",
	}, false)
	if err != nil {
		return err
	}
	if !isHTTPSuccess(created.Status) && created.Status != http.StatusConflict && created.Status != http.StatusUnprocessableEntity {
		return gitFailure("ensure git owner", created.Status)
	}
	return nil
}

func (h *GiteaGitHost) ensureWorkspaceOwnerOnce(ctx context.Context, slug string) error {
	org, err := h.request(ctx, "ensure git owner", "POST", "/orgs", map[string]any{
		"username":   slug,
		"visibility": "private",
	}, false)
	if err != nil {
		return err
	}
	if !isHTTPSuccess(org.Status) && org.Status != http.StatusUnprocessableEntity {
		return gitFailure("ensure git owner", org.Status)
	}
	teamID, err := h.ensureBuildersTeam(ctx, slug)
	if err != nil {
		return err
	}
	member, err := h.request(ctx, "ensure git owner", "PUT", fmt.Sprintf("/teams/%d/members/%s", teamID, giteanaming.GiteaUsername(slug)), nil, false)
	if err != nil {
		return err
	}
	if !isHTTPSuccess(member.Status) && member.Status != http.StatusNoContent {
		return gitFailure("ensure git owner", member.Status)
	}
	if err := h.createGatewayUserIfMissing(ctx, slug); err != nil {
		return err
	}
	gwMember, err := h.request(ctx, "ensure git owner", "PUT", fmt.Sprintf("/teams/%d/members/%s", teamID, giteanaming.GiteaGatewayUsername(slug)), nil, false)
	if err != nil {
		return err
	}
	if !isHTTPSuccess(gwMember.Status) && gwMember.Status != http.StatusNoContent {
		return gitFailure("ensure git owner", gwMember.Status)
	}
	return nil
}

func (h *GiteaGitHost) ensureOrganization(ctx context.Context, owner string) error {
	err := h.ensureWorkspaceOwnerOnce(ctx, owner)
	if err == nil {
		return nil
	}
	_, found, checkErr := h.exists(ctx, "find git owner", "/orgs/"+url.PathEscape(owner))
	if checkErr != nil || !found {
		return err
	}
	return h.ensureWorkspaceOwnerOnce(ctx, owner)
}

func (h *GiteaGitHost) EnsureOwner(ctx context.Context, slug, _ string) (string, error) {
	owner := giteanaming.WorkspaceGiteaOrg(slug)
	if err := h.ensureAccount(ctx, slug); err != nil {
		return "", err
	}
	if err := h.ensureOrganization(ctx, owner); err != nil {
		return "", err
	}
	return owner, nil
}

func repoNameForKind(kind string) string {
	switch kind {
	case "workspace":
		return giteanaming.WorkspaceRepo
	case "system-config":
		return giteanaming.SystemConfigRepo
	case "project-coaches":
		return giteanaming.ProjectAgentRepo
	default:
		return kind
	}
}

func repoCreationBody(owner, kind string) map[string]any {
	name := repoNameForKind(kind)
	switch kind {
	case "workspace":
		return map[string]any{
			"name":        name,
			"private":     true,
			"description": fmt.Sprintf("Octogee workspace for %s", owner),
			"auto_init":   false,
		}
	case "system-config":
		return map[string]any{
			"name":        name,
			"private":     true,
			"description": fmt.Sprintf("Octogee gateway system config for %s", owner),
			"auto_init":   false,
		}
	case "project-coaches":
		return map[string]any{
			"name":           name,
			"private":        true,
			"default_branch": "main",
			"description":    fmt.Sprintf("Octogee project agents for %s", owner),
			"auto_init":      false,
		}
	default:
		return map[string]any{
			"name":        name,
			"private":     true,
			"description": fmt.Sprintf("Octogee repository %s for %s", kind, owner),
			"auto_init":   false,
		}
	}
}

func (h *GiteaGitHost) readRepository(ctx context.Context, owner, repo string) (*types.GitRepositoryOutput, error) {
	found, ok, err := h.exists(ctx, "find git repository", fmt.Sprintf("/repos/%s/%s", url.PathEscape(owner), url.PathEscape(repo)))
	if err != nil || !ok {
		return nil, err
	}
	m := asMap(found.JSON)
	cloneURL, ok1 := m["clone_url"].(string)
	sshURL, ok2 := m["ssh_url"].(string)
	if !ok1 || !ok2 {
		return nil, NewHostError(HostErrorTransient, fmt.Sprintf("find git repository: git host returned no clone urls for %s/%s", owner, repo))
	}
	return &types.GitRepositoryOutput{CloneURL: cloneURL, SSHURL: sshURL}, nil
}

func (h *GiteaGitHost) EnsureRepository(ctx context.Context, owner, kind string) (types.GitRepositoryOutput, error) {
	repo := repoNameForKind(kind)
	if existing, err := h.readRepository(ctx, owner, repo); err != nil {
		return types.GitRepositoryOutput{}, err
	} else if existing != nil {
		return *existing, nil
	}

	var createErr error
	resp, err := h.request(ctx, "create git repository", "POST", fmt.Sprintf("/orgs/%s/repos", owner), repoCreationBody(owner, kind), false)
	if err != nil {
		createErr = err
	} else if !isHTTPSuccess(resp.Status) && resp.Status != http.StatusConflict {
		createErr = gitFailure("create git repository", resp.Status)
	}

	created, readErr := h.readRepository(ctx, owner, repo)
	if readErr == nil && created != nil {
		return *created, nil
	}
	if createErr != nil {
		return types.GitRepositoryOutput{}, createErr
	}
	if readErr != nil {
		return types.GitRepositoryOutput{}, readErr
	}
	return types.GitRepositoryOutput{}, NewHostError(HostErrorTransient, fmt.Sprintf("create git repository: %s/%s is missing after create", owner, repo))
}

type giteaKey struct {
	id    int64
	hasID bool
	key   string
	title string
}

func (h *GiteaGitHost) readKeys(ctx context.Context, operation, owner string) ([]giteaKey, error) {
	username := url.PathEscape(giteanaming.GiteaUsername(owner))
	var keys []giteaKey
	for page := 1; ; page++ {
		resp, err := h.request(ctx, operation, "GET", fmt.Sprintf("/users/%s/keys?limit=%d&page=%d", username, giteaKeyPageSize, page), nil, false)
		if err != nil {
			return nil, err
		}
		if page == 1 && resp.Status == http.StatusNotFound {
			return nil, nil
		}
		if resp.Status != http.StatusOK {
			return nil, gitFailure(operation, resp.Status)
		}
		arr, ok := resp.JSON.([]any)
		if !ok {
			return nil, NewHostError(HostErrorTransient, fmt.Sprintf("%s: git host returned an invalid list", operation))
		}
		for _, item := range arr {
			m := asMap(item)
			keyStr, ok1 := m["key"].(string)
			titleStr, ok2 := m["title"].(string)
			if !ok1 || !ok2 {
				continue
			}
			var idVal int64
			var hasID bool
			if idFloat, ok := m["id"].(float64); ok {
				idVal = int64(idFloat)
				hasID = true
			}
			keys = append(keys, giteaKey{id: idVal, hasID: hasID, key: keyStr, title: titleStr})
		}
		if len(arr) < giteaKeyPageSize {
			return keys, nil
		}
	}
}

func (h *GiteaGitHost) ListKeys(ctx context.Context, owner string, holders []string) ([]AuthorizedGitKey, error) {
	byTitle := make(map[string]string, len(holders))
	for _, holder := range holders {
		byTitle[giteanaming.GatewayKeyTitle(holder)] = holder
	}
	keys, err := h.readKeys(ctx, "list git keys", owner)
	if err != nil {
		return nil, err
	}
	out := make([]AuthorizedGitKey, 0)
	for _, k := range keys {
		if !giteanaming.IsManagedGatewayKeyTitle(k.title) {
			continue
		}
		var holderPtr *string
		if holder, ok := byTitle[k.title]; ok {
			cp := holder
			holderPtr = &cp
		}
		out = append(out, AuthorizedGitKey{
			PublicKey: strings.TrimSpace(k.key),
			Holder:    holderPtr,
		})
	}
	return out, nil
}

func (h *GiteaGitHost) hasManagedKey(ctx context.Context, owner, pubKey, title string) (bool, error) {
	keys, err := h.readKeys(ctx, "register git key", owner)
	if err != nil {
		return false, err
	}
	wanted := giteanaming.PublicKeyIdentity(pubKey)
	for _, k := range keys {
		if !giteanaming.IsManagedGatewayKeyTitle(k.title) {
			continue
		}
		if title != "" && k.title != title {
			continue
		}
		if giteanaming.PublicKeyIdentity(k.key) == wanted {
			return true, nil
		}
	}
	return false, nil
}

func (h *GiteaGitHost) deleteUserKey(ctx context.Context, username string, k giteaKey) (bool, error) {
	if !k.hasID {
		return false, NewHostError(HostErrorTransient, "register git key: registered key is missing its id")
	}
	resp, err := h.request(ctx, "register git key", "DELETE", fmt.Sprintf("/admin/users/%s/keys/%d", username, k.id), nil, false)
	if err != nil {
		return false, err
	}
	if resp.Status == http.StatusNotFound {
		return false, nil
	}
	if !isHTTPSuccess(resp.Status) {
		return false, gitFailure("register git key", resp.Status)
	}
	return true, nil
}

func (h *GiteaGitHost) restoreUserKeys(ctx context.Context, owner, username string, keys []giteaKey) error {
	var errs []error
	for _, k := range keys {
		resp, err := h.request(ctx, "register git key", "POST", fmt.Sprintf("/admin/users/%s/keys", username), map[string]any{
			"title": k.title,
			"key":   k.key,
		}, false)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if isHTTPSuccess(resp.Status) {
			continue
		}
		if resp.Status == http.StatusUnprocessableEntity {
			has, checkErr := h.hasManagedKey(ctx, owner, k.key, k.title)
			if checkErr == nil && has {
				continue
			}
		}
		errs = append(errs, gitFailure("register git key", resp.Status))
	}
	return errors.Join(errs...)
}

func (h *GiteaGitHost) RegisterKey(ctx context.Context, owner, publicKey, holder string) error {
	username := giteanaming.GiteaUsername(owner)
	pw, err := randomHex32()
	if err != nil {
		return err
	}
	created, err := h.request(ctx, "register git key", "POST", "/admin/users", map[string]any{
		"username":             username,
		"email":                placeholderemail.PlaceholderEmail(owner),
		"password":             pw,
		"must_change_password": false,
		"visibility":           "private",
	}, false)
	if err != nil {
		return err
	}
	if !isHTTPSuccess(created.Status) && created.Status != http.StatusConflict && created.Status != http.StatusUnprocessableEntity {
		return gitFailure("register git key", created.Status)
	}

	existing, err := h.readKeys(ctx, "register git key", owner)
	if err != nil {
		return err
	}
	requestedTitle := giteanaming.GatewayKeyTitle(holder)
	wantedIdentity := giteanaming.PublicKeyIdentity(publicKey)
	var requestedKeyMatches []giteaKey
	matchSet := make(map[int]struct{})
	for i, k := range existing {
		if giteanaming.IsManagedGatewayKeyTitle(k.title) && giteanaming.PublicKeyIdentity(k.key) == wantedIdentity {
			requestedKeyMatches = append(requestedKeyMatches, k)
			matchSet[i] = struct{}{}
			if k.title == requestedTitle {
				return nil
			}
		}
	}

	keysToReplace := make([]giteaKey, 0, len(requestedKeyMatches))
	keysToReplace = append(keysToReplace, requestedKeyMatches...)
	for i, k := range existing {
		if _, inMatches := matchSet[i]; inMatches {
			continue
		}
		if giteanaming.IsManagedGatewayKeyTitle(k.title) && k.title == requestedTitle {
			keysToReplace = append(keysToReplace, k)
		}
	}

	var removed []giteaKey
	handleFailure := func(opErr error) error {
		has, checkErr := h.hasManagedKey(ctx, owner, publicKey, requestedTitle)
		if checkErr == nil && has {
			return nil
		}
		if len(removed) > 0 {
			if restoreErr := h.restoreUserKeys(ctx, owner, username, removed); restoreErr != nil {
				return NewHostError(HostErrorTransient, fmt.Sprintf("register git key: ownership transfer failed and predecessor restoration failed: %v; %v", opErr, restoreErr))
			}
		}
		return opErr
	}

	for _, k := range keysToReplace {
		deleted, delErr := h.deleteUserKey(ctx, username, k)
		if delErr != nil {
			return handleFailure(delErr)
		}
		if deleted {
			removed = append(removed, k)
		}
	}

	regResp, regErr := h.request(ctx, "register git key", "POST", fmt.Sprintf("/admin/users/%s/keys", username), map[string]any{
		"title": requestedTitle,
		"key":   publicKey,
	}, false)
	if regErr != nil {
		return handleFailure(regErr)
	}
	if isHTTPSuccess(regResp.Status) {
		return nil
	}
	if regResp.Status == http.StatusUnprocessableEntity {
		has, checkErr := h.hasManagedKey(ctx, owner, publicKey, requestedTitle)
		if checkErr == nil && has {
			return nil
		}
		msg, _ := asMap(regResp.JSON)["message"].(string)
		if strings.Contains(msg, "Key content has been used") {
			return handleFailure(NewHostErrorWithCode(HostErrorTerminal, HostErrorKeyHeldElsewhere,
				fmt.Sprintf("register git key: %d from git host: the key is held on another account or under a title this service does not manage", regResp.Status), nil))
		}
	}
	return handleFailure(gitFailure("register git key", regResp.Status))
}

func (h *GiteaGitHost) ReleaseKey(ctx context.Context, owner, publicKey, holder string) error {
	title := giteanaming.GatewayKeyTitle(holder)
	identity := giteanaming.PublicKeyIdentity(publicKey)
	username := url.PathEscape(giteanaming.GiteaUsername(owner))
	keys, err := h.readKeys(ctx, "release git key", owner)
	if err != nil {
		return err
	}
	for _, k := range keys {
		if k.title != title || giteanaming.PublicKeyIdentity(k.key) != identity {
			continue
		}
		if !k.hasID {
			return NewHostError(HostErrorTransient, "release git key: git host listed the key without its id")
		}
		deleted, err := h.request(ctx, "release git key", "DELETE", fmt.Sprintf("/admin/users/%s/keys/%d", username, k.id), nil, false)
		if err != nil {
			return err
		}
		if deleted.Status != http.StatusNotFound && !isHTTPSuccess(deleted.Status) {
			return gitFailure("release git key", deleted.Status)
		}
	}
	return nil
}
