package hosts

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/internal/jstext"
)

const (
	giteaBuildersTeam   = "builders"
	giteaPlatformAdmin  = "octogee-admin"
	giteaPageSize       = 50
	maxHTTPTokenPages   = 100
	defaultHTTPTokenTTL = 5 * time.Minute
	minHTTPTokenTTL     = 30 * time.Second
	maxHTTPTokenTTL     = 15 * time.Minute
)

var (
	safeGatewayIDRe          = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)
	managedHTTPTokenExpiryRe = regexp.MustCompile(`^octogee-http-[a-z0-9]+-exp-(\d+)-[a-f0-9]+$`)
	safeGiteaSudoRe          = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
)

type GitRepoRoleKind string

const (
	RepoRoleWorkspace      GitRepoRoleKind = "workspace"
	RepoRoleSystemConfig   GitRepoRoleKind = "system-config"
	RepoRoleProjectCoaches GitRepoRoleKind = "project-coaches"
	RepoRoleProject        GitRepoRoleKind = "project"
)

type GitRepoRole struct {
	Kind        GitRepoRoleKind
	ProjectSlug string
}

type GitRepoRef struct {
	Owner string
	Repo  string
}

type GiteaHTTPToken struct {
	Username            string   `json:"username"`
	Token               string   `json:"token"`
	AuthorizationHeader string   `json:"authorizationHeader"`
	RemoteBaseURL       string   `json:"remoteBaseUrl"`
	ExpiresAt           int64    `json:"expiresAt"`
	Scopes              []string `json:"scopes,omitempty"`
}

type IssueGiteaHTTPTokenOptions struct {
	GatewayID string
	TTL       time.Duration
	Scopes    []string
	Now       time.Time
}

type GiteaAdminBasicAuth struct {
	Username string
	Password string
}

type GitHostConfig struct {
	APIBaseURL     string
	Token          func() string
	AdminBasicAuth func() *GiteaAdminBasicAuth
	HTTPClient     *http.Client
	Log            func(string)
}

type GiteaGitHost struct {
	apiBaseURL     string
	origin         string
	pinnedHost     string
	token          func() string
	adminBasicAuth func() *GiteaAdminBasicAuth
	httpClient     *http.Client
	log            func(string)
}

func NewGiteaGitHost(cfg GitHostConfig) (*GiteaGitHost, error) {
	parsed, err := url.Parse(cfg.APIBaseURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("invalid Gitea apiBaseUrl %q", cfg.APIBaseURL)
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: 15 * time.Second,
			CheckRedirect: func(req *http.Request, _ []*http.Request) error {
				return fmt.Errorf("gitea client refused redirect to %s", req.URL.Redacted())
			},
		}
	}
	logFn := cfg.Log
	if logFn == nil {
		logFn = func(string) {}
	}
	return &GiteaGitHost{
		apiBaseURL:     strings.TrimRight(cfg.APIBaseURL, "/"),
		origin:         parsed.Scheme + "://" + parsed.Host,
		pinnedHost:     parsed.Host,
		token:          cfg.Token,
		adminBasicAuth: cfg.AdminBasicAuth,
		httpClient:     client,
		log:            logFn,
	}, nil
}

func RepoNameForRole(role GitRepoRole) string {
	switch role.Kind {
	case RepoRoleWorkspace:
		return WorkspaceRepoName()
	case RepoRoleSystemConfig:
		return SystemConfigRepoName()
	case RepoRoleProjectCoaches:
		return ProjectAgentRepo
	case RepoRoleProject:
		return ProjectRepoName(role.ProjectSlug)
	default:
		return ""
	}
}

type giteaResponse struct {
	status int
	raw    []byte
	json   any
}

func (g *GiteaGitHost) send(ctx context.Context, method, path string, body any, extraHeaders map[string]string) (*giteaResponse, error) {
	fullURL := g.apiBaseURL + path
	parsed, err := url.Parse(fullURL)
	if err != nil || parsed.Host != g.pinnedHost {
		return nil, fmt.Errorf("refusing off-Gitea fetch: %s", fullURL)
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, reader)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "token "+g.token())
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}
	resp, err := g.httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxHostResponseBytes))
	if err != nil {
		return nil, err
	}
	var parsedJSON any
	if resp.StatusCode != http.StatusNoContent && resp.StatusCode != http.StatusNotModified && len(data) > 0 {
		_ = json.Unmarshal(data, &parsedJSON)
	}
	return &giteaResponse{status: resp.StatusCode, raw: data, json: parsedJSON}, nil
}

func (g *GiteaGitHost) VerifyPlatformAccess(ctx context.Context) error {
	identity, err := g.send(ctx, http.MethodGet, "/user", nil, nil)
	if err != nil {
		return err
	}
	if !isStatusOK(identity.status) {
		return fmt.Errorf("Gitea authentication returned HTTP %d", identity.status)
	}
	if user, _ := identity.json.(map[string]any); user["login"] != giteaPlatformAdmin {
		return fmt.Errorf("Gitea authentication did not resolve %s", giteaPlatformAdmin)
	}
	issues, err := g.send(ctx, http.MethodGet, "/repos/issues/search?limit=1", nil, nil)
	if err != nil {
		return err
	}
	if !isStatusOK(issues.status) {
		return fmt.Errorf("Gitea issue access returned HTTP %d", issues.status)
	}
	return nil
}

func isStatusOK(status int, also ...int) bool {
	if status >= 200 && status < 300 {
		return true
	}
	for _, a := range also {
		if status == a {
			return true
		}
	}
	return false
}

func giteaFail(op string, resp *giteaResponse) error {
	msg := ""
	if m, ok := resp.json.(map[string]any); ok {
		if s, ok := m["message"].(string); ok {
			msg = s
		}
	}
	return fmt.Errorf("gitea-admin %s failed: %d %s", op, resp.status, jstext.Truncate(msg, 200))
}

type giteaPublicKey struct {
	CreatedAt string `json:"created_at"`
	ID        int64  `json:"id"`
	Title     string `json:"title"`
	Key       string `json:"key"`
}

func publicKeysMatch(left, right string) bool {
	li, errL := PublicKeyIdentity(left)
	ri, errR := PublicKeyIdentity(right)
	if errL == nil && errR == nil {
		return li == ri
	}
	return strings.TrimSpace(left) == strings.TrimSpace(right)
}

func (g *GiteaGitHost) readUserKeys(ctx context.Context, username string) ([]giteaPublicKey, error) {
	var keys []giteaPublicKey
	for page := 1; ; page++ {
		resp, err := g.send(ctx, http.MethodGet, fmt.Sprintf("/users/%s/keys?limit=%d&page=%d", url.PathEscape(username), giteaPageSize, page), nil, nil)
		if err != nil {
			return nil, err
		}
		if page == 1 && resp.status == http.StatusNotFound {
			return nil, nil
		}
		if !isStatusOK(resp.status) {
			return nil, giteaFail("list-keys", resp)
		}
		var pageKeys []giteaPublicKey
		if err := json.Unmarshal(resp.raw, &pageKeys); err != nil {
			return nil, fmt.Errorf("gitea-admin list-keys failed: %d invalid response", resp.status)
		}
		keys = append(keys, pageKeys...)
		if len(pageKeys) < giteaPageSize {
			return keys, nil
		}
	}
}

func (g *GiteaGitHost) hasManagedKey(ctx context.Context, username, pubKey, title string) (bool, error) {
	keys, err := g.readUserKeys(ctx, username)
	if err != nil {
		return false, err
	}
	for _, k := range keys {
		if IsManagedGatewayKeyTitle(k.Title) && (title == "" || k.Title == title) && publicKeysMatch(k.Key, pubKey) {
			return true, nil
		}
	}
	return false, nil
}

func randomHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (g *GiteaGitHost) RegisterKey(ctx context.Context, workspaceSlug, pubKey, keyOwnerID string, takesHeldKey bool) error {
	username := GiteaUsername(workspaceSlug)
	email, err := PlaceholderEmail(workspaceSlug)
	if err != nil {
		return err
	}
	created, err := g.send(ctx, http.MethodPost, "/admin/users", map[string]any{
		"username":             username,
		"email":                email,
		"password":             randomHex(32),
		"must_change_password": false,
		"visibility":           "private",
	}, nil)
	if err != nil {
		return err
	}
	if !isStatusOK(created.status, http.StatusConflict, http.StatusUnprocessableEntity) {
		return giteaFail("create-user", created)
	}

	existing, err := g.readUserKeys(ctx, username)
	if err != nil {
		return err
	}
	titleIdentity := keyOwnerID
	if titleIdentity == "" {
		if idStr, err := PublicKeyIdentity(pubKey); err == nil {
			titleIdentity = idStr
		} else {
			titleIdentity = pubKey
		}
	}
	requestedTitle := BuildGatewayKeyTitle(titleIdentity)
	claimsHeldKey := keyOwnerID != "" && takesHeldKey

	var matches []giteaPublicKey
	for _, k := range existing {
		if IsManagedGatewayKeyTitle(k.Title) && publicKeysMatch(k.Key, pubKey) {
			matches = append(matches, k)
			if !claimsHeldKey || k.Title == requestedTitle {
				return nil
			}
		}
	}

	var toReplace []giteaPublicKey
	if keyOwnerID != "" {
		toReplace = append(toReplace, matches...)
		for _, k := range existing {
			if IsManagedGatewayKeyTitle(k.Title) && k.Title == requestedTitle && !publicKeysMatch(k.Key, pubKey) {
				toReplace = append(toReplace, k)
			}
		}
	}

	heldTitle := ""
	if claimsHeldKey {
		heldTitle = requestedTitle
	}
	var removed []giteaPublicKey
	err = func() error {
		for _, k := range toReplace {
			deleted, err := g.deleteUserKey(ctx, username, k)
			if err != nil {
				return err
			}
			if deleted {
				removed = append(removed, k)
			}
		}
		return g.registerUserKey(ctx, "register-key", username, pubKey, requestedTitle, heldTitle)
	}()
	if err == nil {
		return nil
	}
	if held, checkErr := g.hasManagedKey(ctx, username, pubKey, heldTitle); checkErr == nil && held {
		return nil
	}
	if len(removed) == 0 {
		return err
	}
	if restoreErr := g.restoreUserKeys(ctx, username, removed); restoreErr != nil {
		return fmt.Errorf("gitea-admin key ownership transfer failed and predecessor key restoration failed: %w", errors.Join(err, restoreErr))
	}
	return err
}

func (g *GiteaGitHost) deleteUserKey(ctx context.Context, username string, key giteaPublicKey) (bool, error) {
	deleted, err := g.send(ctx, http.MethodDelete, fmt.Sprintf("/admin/users/%s/keys/%d", url.PathEscape(username), key.ID), nil, nil)
	if err != nil {
		return false, err
	}
	if deleted.status == http.StatusNotFound {
		return false, nil
	}
	if !isStatusOK(deleted.status) {
		return false, giteaFail("delete-key", deleted)
	}
	return true, nil
}

func (g *GiteaGitHost) registerUserKey(ctx context.Context, op, username, pubKey, title, heldTitle string) error {
	registered, err := g.send(ctx, http.MethodPost, "/admin/users/"+url.PathEscape(username)+"/keys", map[string]any{
		"title": title,
		"key":   pubKey,
	}, nil)
	if err != nil {
		return err
	}
	if isStatusOK(registered.status) {
		return nil
	}
	if registered.status == http.StatusUnprocessableEntity {
		held, err := g.hasManagedKey(ctx, username, pubKey, heldTitle)
		if err != nil {
			return err
		}
		if held {
			return nil
		}
	}
	return giteaFail(op, registered)
}

func (g *GiteaGitHost) restoreUserKeys(ctx context.Context, username string, keys []giteaPublicKey) error {
	var failures []error
	for _, key := range keys {
		if err := g.registerUserKey(ctx, "restore-key", username, key.Key, key.Title, key.Title); err != nil {
			failures = append(failures, err)
		}
	}
	if len(failures) > 0 {
		return fmt.Errorf("gitea-admin predecessor key restoration failed: %w", errors.Join(failures...))
	}
	return nil
}

func (g *GiteaGitHost) HoldsKey(ctx context.Context, workspaceSlug, pubKey, keyOwnerID string) (bool, error) {
	titleIdentity := keyOwnerID
	if titleIdentity == "" {
		if idStr, err := PublicKeyIdentity(pubKey); err == nil {
			titleIdentity = idStr
		} else {
			titleIdentity = pubKey
		}
	}
	return g.hasManagedKey(ctx, GiteaUsername(workspaceSlug), pubKey, BuildGatewayKeyTitle(titleIdentity))
}

func (g *GiteaGitHost) ListKeys(ctx context.Context, workspaceSlug string) ([]string, error) {
	keys, err := g.readUserKeys(ctx, GiteaUsername(workspaceSlug))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, k := range keys {
		if IsManagedGatewayKeyTitle(k.Title) {
			out = append(out, strings.TrimSpace(k.Key))
		}
	}
	return out, nil
}

func (g *GiteaGitHost) ReleaseKey(ctx context.Context, workspaceSlug, pubKey, keyOwnerID string) error {
	username := GiteaUsername(workspaceSlug)
	keys, err := g.readUserKeys(ctx, username)
	if err != nil {
		return err
	}
	ownerTitle := ""
	if keyOwnerID != "" {
		ownerTitle = BuildGatewayKeyTitle(keyOwnerID)
	}
	for _, k := range keys {
		if IsManagedGatewayKeyTitle(k.Title) && publicKeysMatch(k.Key, pubKey) && (ownerTitle == "" || k.Title == ownerTitle) {
			delResp, err := g.send(ctx, http.MethodDelete, fmt.Sprintf("/admin/users/%s/keys/%d", url.PathEscape(username), k.ID), nil, nil)
			if err != nil {
				return err
			}
			if delResp.status != http.StatusNotFound && !isStatusOK(delResp.status) {
				return giteaFail("delete-key", delResp)
			}
		}
	}
	return nil
}

func (g *GiteaGitHost) ensureBuildersTeam(ctx context.Context, slug string) (int64, error) {
	created, err := g.send(ctx, http.MethodPost, "/orgs/"+url.PathEscape(slug)+"/teams", map[string]any{
		"name":                      giteaBuildersTeam,
		"permission":                "write",
		"includes_all_repositories": true,
		"can_create_org_repo":       false,
		"units":                     []string{"repo.code", "repo.issues", "repo.pulls", "repo.releases", "repo.wiki"},
	}, nil)
	if err != nil {
		return 0, err
	}
	if isStatusOK(created.status) {
		if m, ok := created.json.(map[string]any); ok {
			if id, ok := m["id"].(float64); ok {
				return int64(id), nil
			}
		}
	}
	if created.status != http.StatusUnprocessableEntity {
		return 0, giteaFail("create-team", created)
	}
	listResp, err := g.send(ctx, http.MethodGet, "/orgs/"+url.PathEscape(slug)+"/teams", nil, nil)
	if err != nil {
		return 0, err
	}
	if !isStatusOK(listResp.status) {
		return 0, giteaFail("list-teams", listResp)
	}
	var teams []struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	if err := json.Unmarshal(listResp.raw, &teams); err == nil {
		for _, t := range teams {
			if t.Name == giteaBuildersTeam {
				return t.ID, nil
			}
		}
	}
	return 0, fmt.Errorf("gitea-admin: '%s' team missing after 422 for %s", giteaBuildersTeam, slug)
}

func (g *GiteaGitHost) EnsureOwner(ctx context.Context, workspaceSlug string) error {
	orgResp, err := g.send(ctx, http.MethodPost, "/orgs", map[string]any{"username": workspaceSlug, "visibility": "private"}, nil)
	if err != nil {
		return err
	}
	if !isStatusOK(orgResp.status, http.StatusUnprocessableEntity) {
		return giteaFail("create-org", orgResp)
	}
	teamID, err := g.ensureBuildersTeam(ctx, workspaceSlug)
	if err != nil {
		return err
	}
	memberResp, err := g.send(ctx, http.MethodPut, fmt.Sprintf("/teams/%d/members/%s", teamID, url.PathEscape(GiteaUsername(workspaceSlug))), nil, nil)
	if err != nil {
		return err
	}
	if !isStatusOK(memberResp.status, http.StatusNoContent) {
		return giteaFail("add-member", memberResp)
	}

	if _, err := g.createGatewayUserIfMissing(ctx, workspaceSlug); err != nil {
		return err
	}
	return g.addGatewayUserToTeam(ctx, teamID, GiteaGatewayUsername(workspaceSlug))
}

type gatewayUserEnsured struct {
	existing *giteaResponse
	conflict bool
}

func (g *GiteaGitHost) createGatewayUserIfMissing(ctx context.Context, workspaceSlug string) (gatewayUserEnsured, error) {
	gwUser := GiteaGatewayUsername(workspaceSlug)
	gwCheck, err := g.send(ctx, http.MethodGet, "/users/"+url.PathEscape(gwUser), nil, nil)
	if err != nil {
		return gatewayUserEnsured{}, err
	}
	if isStatusOK(gwCheck.status) {
		return gatewayUserEnsured{existing: gwCheck}, nil
	}
	if gwCheck.status != http.StatusNotFound {
		return gatewayUserEnsured{}, giteaFail("check-gateway-user", gwCheck)
	}
	email, err := PlaceholderEmail(gwUser)
	if err != nil {
		return gatewayUserEnsured{}, err
	}
	createGW, err := g.send(ctx, http.MethodPost, "/admin/users", map[string]any{
		"username":             gwUser,
		"email":                email,
		"password":             randomHex(32),
		"must_change_password": false,
		"visibility":           "private",
	}, nil)
	if err != nil {
		return gatewayUserEnsured{}, err
	}
	if !isStatusOK(createGW.status, http.StatusConflict, http.StatusUnprocessableEntity) {
		return gatewayUserEnsured{}, giteaFail("create-gateway-user", createGW)
	}
	return gatewayUserEnsured{conflict: !isStatusOK(createGW.status)}, nil
}

func (g *GiteaGitHost) addGatewayUserToTeam(ctx context.Context, teamID int64, gwUser string) error {
	gwMemberResp, err := g.send(ctx, http.MethodPut, fmt.Sprintf("/teams/%d/members/%s", teamID, url.PathEscape(gwUser)), nil, nil)
	if err != nil {
		return err
	}
	if !isStatusOK(gwMemberResp.status, http.StatusNoContent) {
		return giteaFail("add-gateway-member", gwMemberResp)
	}
	return nil
}

func (g *GiteaGitHost) findOrEnsureBuildersTeam(ctx context.Context, slug string) (int64, error) {
	listResp, err := g.send(ctx, http.MethodGet, "/orgs/"+url.PathEscape(slug)+"/teams", nil, nil)
	if err != nil {
		return 0, err
	}
	if !isStatusOK(listResp.status) {
		return 0, giteaFail("list-teams", listResp)
	}
	var teams []struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
	}
	if json.Unmarshal(listResp.raw, &teams) == nil {
		for _, t := range teams {
			if t.Name == giteaBuildersTeam {
				return t.ID, nil
			}
		}
	}
	return g.ensureBuildersTeam(ctx, slug)
}

func (g *GiteaGitHost) ensureGatewayUserInBuildersTeam(ctx context.Context, workspaceSlug, gwUser string) error {
	teamID, err := g.findOrEnsureBuildersTeam(ctx, workspaceSlug)
	if err != nil {
		return err
	}
	return g.addGatewayUserToTeam(ctx, teamID, gwUser)
}

func signInProhibited(user *giteaResponse) bool {
	record, _ := user.json.(map[string]any)
	return record["prohibit_login"] == true
}

func refuseProhibitedHTTPTokenUser(username string) error {
	return fmt.Errorf("gitea-admin issue-http-token refused: user %s is prohibited from signing in", username)
}

func (g *GiteaGitHost) assertUserEligibleForHTTPToken(ctx context.Context, username string) error {
	userResp, err := g.send(ctx, http.MethodGet, "/users/"+url.PathEscape(username), nil, nil)
	if err != nil {
		return err
	}
	if !isStatusOK(userResp.status) {
		return giteaFail("check-http-token-user", userResp)
	}
	if signInProhibited(userResp) {
		return refuseProhibitedHTTPTokenUser(username)
	}
	return nil
}

func (g *GiteaGitHost) ensureGatewayUserEligibleForHTTPToken(ctx context.Context, workspaceSlug string) (string, error) {
	if err := g.assertUserEligibleForHTTPToken(ctx, GiteaUsername(workspaceSlug)); err != nil {
		return "", err
	}
	gwUser := GiteaGatewayUsername(workspaceSlug)
	ensured, err := g.createGatewayUserIfMissing(ctx, workspaceSlug)
	if err != nil {
		return "", err
	}
	if ensured.existing != nil {
		if signInProhibited(ensured.existing) {
			return "", refuseProhibitedHTTPTokenUser(gwUser)
		}
		memberCheck, err := g.send(ctx, http.MethodGet, "/orgs/"+url.PathEscape(workspaceSlug)+"/members/"+url.PathEscape(gwUser), nil, nil)
		if err != nil {
			return "", err
		}
		if memberCheck.status == http.StatusNotFound {
			return gwUser, g.ensureGatewayUserInBuildersTeam(ctx, workspaceSlug, gwUser)
		}
		if !isStatusOK(memberCheck.status, http.StatusNoContent) {
			return "", giteaFail("check-gateway-member", memberCheck)
		}
		return gwUser, nil
	}
	if ensured.conflict {
		if err := g.assertUserEligibleForHTTPToken(ctx, gwUser); err != nil {
			return "", err
		}
	}
	return gwUser, g.ensureGatewayUserInBuildersTeam(ctx, workspaceSlug, gwUser)
}

func (g *GiteaGitHost) EnsureRepo(ctx context.Context, workspaceSlug string, role GitRepoRole) error {
	name := RepoNameForRole(role)
	body := map[string]any{
		"name":      name,
		"private":   true,
		"auto_init": false,
	}
	switch role.Kind {
	case RepoRoleWorkspace:
		body["description"] = "Octogee workspace for " + workspaceSlug
	case RepoRoleSystemConfig:
		body["description"] = "Octogee gateway system config for " + workspaceSlug
	case RepoRoleProjectCoaches:
		body["default_branch"] = "main"
		body["description"] = "Octogee project agents for " + workspaceSlug
	case RepoRoleProject:
		body["description"] = "Octogee project: " + role.ProjectSlug + " for " + workspaceSlug
	}
	resp, err := g.send(ctx, http.MethodPost, "/orgs/"+url.PathEscape(WorkspaceGiteaOrg(workspaceSlug))+"/repos", body, nil)
	if err != nil {
		return err
	}
	if !isStatusOK(resp.status, http.StatusConflict) {
		return giteaFail("create-"+string(role.Kind)+"-repo", resp)
	}
	return nil
}

func (g *GiteaGitHost) RepoExists(ctx context.Context, ref GitRepoRef) (bool, error) {
	resp, err := g.send(ctx, http.MethodGet, "/repos/"+url.PathEscape(ref.Owner)+"/"+url.PathEscape(ref.Repo), nil, nil)
	if err != nil {
		return false, err
	}
	if resp.status == http.StatusNotFound {
		return false, nil
	}
	if !isStatusOK(resp.status) {
		return false, giteaFail("repo-exists", resp)
	}
	return true, nil
}

func (g *GiteaGitHost) ArchiveRepo(ctx context.Context, ref GitRepoRef) error {
	resp, err := g.send(ctx, http.MethodPatch, "/repos/"+url.PathEscape(ref.Owner)+"/"+url.PathEscape(ref.Repo), map[string]any{"archived": true}, nil)
	if err != nil {
		return err
	}
	if !isStatusOK(resp.status, http.StatusNotFound) {
		return giteaFail("archive-repo", resp)
	}
	return nil
}

func (g *GiteaGitHost) RestoreRepo(ctx context.Context, ref GitRepoRef) error {
	resp, err := g.send(ctx, http.MethodPatch, "/repos/"+url.PathEscape(ref.Owner)+"/"+url.PathEscape(ref.Repo), map[string]any{"archived": false}, nil)
	if err != nil {
		return err
	}
	if !isStatusOK(resp.status, http.StatusNotFound) {
		return giteaFail("restore-repo", resp)
	}
	return nil
}

func (g *GiteaGitHost) DeleteRepo(ctx context.Context, ref GitRepoRef) error {
	resp, err := g.send(ctx, http.MethodDelete, "/repos/"+url.PathEscape(ref.Owner)+"/"+url.PathEscape(ref.Repo), nil, nil)
	if err != nil {
		return err
	}
	if resp.status == http.StatusNotFound || isStatusOK(resp.status) {
		return nil
	}
	return giteaFail("deleteRepo", resp)
}

func (g *GiteaGitHost) EraseOwner(ctx context.Context, workspaceSlug string, repos []string) error {
	owner := WorkspaceGiteaOrg(workspaceSlug)
	for _, repo := range repos {
		if err := g.DeleteRepo(ctx, GitRepoRef{Owner: owner, Repo: repo}); err != nil {
			return err
		}
	}
	orgDel, err := g.send(ctx, http.MethodDelete, "/orgs/"+url.PathEscape(owner), nil, nil)
	if err != nil {
		return err
	}
	if orgDel.status != http.StatusNotFound && !isStatusOK(orgDel.status) {
		return giteaFail("deleteOrg", orgDel)
	}
	for _, username := range []string{GiteaUsername(workspaceSlug), GiteaGatewayUsername(workspaceSlug)} {
		uDel, err := g.send(ctx, http.MethodDelete, "/admin/users/"+url.PathEscape(username), nil, nil)
		if err != nil {
			return err
		}
		if uDel.status != http.StatusNotFound && !isStatusOK(uDel.status) {
			return giteaFail("deleteGiteaUser", uDel)
		}
	}
	return nil
}

func (g *GiteaGitHost) BlockSignIn(ctx context.Context, workspaceSlug string) error {
	for _, username := range []string{GiteaUsername(workspaceSlug), GiteaGatewayUsername(workspaceSlug)} {
		resp, err := g.send(ctx, http.MethodPatch, "/admin/users/"+url.PathEscape(username), map[string]any{
			"login_name":     username,
			"source_id":      0,
			"prohibit_login": true,
		}, nil)
		if err != nil {
			return err
		}
		if resp.status != http.StatusNotFound && !isStatusOK(resp.status) {
			return giteaFail("block-sign-in", resp)
		}
	}
	return nil
}

func (g *GiteaGitHost) IssueHTTPToken(ctx context.Context, workspaceSlug string, opts IssueGiteaHTTPTokenOptions) (*GiteaHTTPToken, error) {
	if !safeGatewayIDRe.MatchString(opts.GatewayID) || opts.GatewayID == "." || opts.GatewayID == ".." {
		return nil, fmt.Errorf("invalid gatewayId for Gitea HTTP token issuance: %s", opts.GatewayID)
	}
	if g.adminBasicAuth == nil {
		return nil, errors.New("gitea-admin issue-http-token refused: adminBasicAuth is not configured")
	}
	creds := g.adminBasicAuth()
	if creds == nil || creds.Username == "" || creds.Password == "" {
		return nil, errors.New("gitea-admin issue-http-token refused: adminBasicAuth is not configured")
	}
	basicHeader := map[string]string{
		"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(creds.Username+":"+creds.Password)),
	}

	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	nowMs := now.UnixMilli()
	ttl := opts.TTL
	if ttl <= 0 {
		ttl = defaultHTTPTokenTTL
	}
	if ttl < minHTTPTokenTTL {
		ttl = minHTTPTokenTTL
	}
	if ttl > maxHTTPTokenTTL {
		ttl = maxHTTPTokenTTL
	}
	expiresAt := nowMs + ttl.Milliseconds()

	sum := sha256.Sum256([]byte(opts.GatewayID))
	gwHash := hex.EncodeToString(sum[:])[:12]
	tokenName := fmt.Sprintf("octogee-http-%s-exp-%d-%s", gwHash, expiresAt, randomHex(4))
	scopes := opts.Scopes
	if len(scopes) == 0 {
		scopes = []string{"write:repository"}
	}

	username, err := g.ensureGatewayUserEligibleForHTTPToken(ctx, workspaceSlug)
	if err != nil {
		return nil, err
	}
	for page := 1; page <= maxHTTPTokenPages; page++ {
		listed, err := g.send(ctx, http.MethodGet, fmt.Sprintf("/users/%s/tokens?limit=%d&page=%d", url.PathEscape(username), giteaPageSize, page), nil, basicHeader)
		if err != nil {
			return nil, err
		}
		if listed.status == http.StatusUnauthorized {
			return nil, giteaFail("issue-http-token", listed)
		}
		if !isStatusOK(listed.status) {
			break
		}
		var records []struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		}
		if err := json.Unmarshal(listed.raw, &records); err != nil {
			break
		}
		for _, rec := range records {
			if m := managedHTTPTokenExpiryRe.FindStringSubmatch(rec.Name); len(m) == 2 {
				if exp, err := strconv.ParseInt(m[1], 10, 64); err == nil && exp <= nowMs {
					_, _ = g.send(ctx, http.MethodDelete, fmt.Sprintf("/users/%s/tokens/%d", url.PathEscape(username), rec.ID), nil, basicHeader)
				}
			}
		}
		if len(records) < giteaPageSize {
			break
		}
	}

	created, err := g.send(ctx, http.MethodPost, "/users/"+url.PathEscape(username)+"/tokens", map[string]any{
		"name":   tokenName,
		"scopes": scopes,
	}, basicHeader)
	if err != nil {
		return nil, err
	}
	if !isStatusOK(created.status) {
		return nil, giteaFail("issue-http-token", created)
	}
	var tokResp struct {
		SHA1 string `json:"sha1"`
	}
	if err := json.Unmarshal(created.raw, &tokResp); err != nil || tokResp.SHA1 == "" {
		return nil, errors.New("gitea-admin issue-http-token failed: response missing sha1")
	}
	return &GiteaHTTPToken{
		Username:            username,
		Token:               tokResp.SHA1,
		AuthorizationHeader: "Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+tokResp.SHA1)),
		RemoteBaseURL:       g.origin,
		ExpiresAt:           expiresAt,
		Scopes:              scopes,
	}, nil
}

func ValidateGiteaSudo(sudo string) error {
	if !safeGiteaSudoRe.MatchString(sudo) {
		return fmt.Errorf("refusing Gitea Sudo with unsafe identity: %q", sudo)
	}
	return nil
}
