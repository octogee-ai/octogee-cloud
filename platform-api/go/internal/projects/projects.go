package projects

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/connectors"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const (
	flagProjectRepoSource = publicroutes.FeatureFlagKey("release-project-repo-source")
	maxImportBlobBytes    = 10 * 1024 * 1024
)

var (
	skipImportPathPatterns = []*regexp.Regexp{
		regexp.MustCompile(`^\.git/`),
		regexp.MustCompile(`node_modules/`),
		regexp.MustCompile(`^\.DS_Store$`),
		regexp.MustCompile(`^__MACOSX/`),
	}
	validMMTokenRe = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)
	validMFACodeRe = regexp.MustCompile(`^\d{6}$`)
)

type ProjectsStore interface {
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error)
	GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error)
	GetWorkspaceProject(ctx context.Context, wsSlug, projSlug string) (*platformstate.WorkspaceProject, error)
	PutWorkspaceProject(ctx context.Context, project map[string]any) error
	PatchWorkspaceProject(ctx context.Context, wsSlug, projSlug string, patch map[string]any, revision string) error
	DeleteWorkspaceProject(ctx context.Context, wsSlug, projSlug string) error
	PutProjectMember(ctx context.Context, member map[string]any) error
	PutWorkspaceChannel(ctx context.Context, scope platformstate.WorkspaceChannelScope, fields map[string]any) error
	ReadConnectorAccessToken(ctx context.Context, uid, connectorID string) (string, error)
	CreatePrivateChannel(ctx context.Context, teamID, channelName, displayName string) (string, error)
	AddChannelMember(ctx context.Context, channelID, mmUserID string) error
	ArchiveChannel(ctx context.Context, channelID string) error
	EnsureProjectRepo(ctx context.Context, wsSlug, projSlug string, seed ProjectSeed) (int64, bool, error)
	DeleteProjectRepo(ctx context.Context, wsSlug, projSlug string) error
	WriteGiteaFile(ctx context.Context, org, repo, relPath, contentBase64, commitMsg string) error
}

type PlatformStateProjectsStore struct {
	Store       *platformstate.Store
	Encryptor   secretstore.Encryptor
	ChatHost    *hosts.MattermostChatHost
	GitHost     *hosts.GiteaGitHost
	GiteaURL    string
	GiteaToken  string
	HTTPClient  *http.Client
	TokenReader func(ctx context.Context, uid, connectorID string) (string, error)
}

func (p *PlatformStateProjectsStore) GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error) {
	return p.Store.Users.Get(ctx, uid)
}

func (p *PlatformStateProjectsStore) GetGatewayRoot(ctx context.Context, id string) (*platformstate.GatewayRoot, error) {
	return p.Store.Gateways.GetRoot(ctx, id)
}

func (p *PlatformStateProjectsStore) GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error) {
	return p.Store.Workspaces.Get(ctx, slug)
}

func (p *PlatformStateProjectsStore) GetWorkspaceProject(ctx context.Context, wsSlug, projSlug string) (*platformstate.WorkspaceProject, error) {
	return p.Store.Workspaces.GetProject(ctx, wsSlug, projSlug)
}

func (p *PlatformStateProjectsStore) PutWorkspaceProject(ctx context.Context, project map[string]any) error {
	return p.Store.Workspaces.ReserveProject(ctx, project)
}

func (p *PlatformStateProjectsStore) PatchWorkspaceProject(ctx context.Context, wsSlug, projSlug string, patch map[string]any, revision string) error {
	return p.Store.Workspaces.PatchProject(ctx, wsSlug, projSlug, patch, revision)
}

func (p *PlatformStateProjectsStore) DeleteWorkspaceProject(ctx context.Context, wsSlug, projSlug string) error {
	return p.Store.Workspaces.DeleteProject(ctx, wsSlug, projSlug)
}

func (p *PlatformStateProjectsStore) PutProjectMember(ctx context.Context, member map[string]any) error {
	return p.Store.Workspaces.PutProjectMember(ctx, member)
}

func (p *PlatformStateProjectsStore) PutWorkspaceChannel(ctx context.Context, scope platformstate.WorkspaceChannelScope, fields map[string]any) error {
	return p.Store.Workspaces.PutChannel(ctx, scope, fields)
}

func (p *PlatformStateProjectsStore) ReadConnectorAccessToken(ctx context.Context, uid, connectorID string) (string, error) {
	if p.TokenReader != nil {
		return p.TokenReader(ctx, uid, connectorID)
	}
	reader := connectors.Reader{Store: p.Store.Secrets, Encryptor: p.Encryptor}
	return reader.ReadAccessToken(ctx, uid, connectorID)
}

func (p *PlatformStateProjectsStore) CreatePrivateChannel(ctx context.Context, teamID, channelName, displayName string) (string, error) {
	if p.ChatHost == nil {
		return "", errors.New("Mattermost chat host unavailable")
	}
	return p.ChatHost.CreateFreshPrivateChannel(ctx, teamID, channelName, displayName)
}

func (p *PlatformStateProjectsStore) AddChannelMember(ctx context.Context, channelID, mmUserID string) error {
	if p.ChatHost == nil {
		return errors.New("Mattermost chat host unavailable")
	}
	return p.ChatHost.AddChannelMember(ctx, channelID, mmUserID)
}

func (p *PlatformStateProjectsStore) ArchiveChannel(ctx context.Context, channelID string) error {
	if p.ChatHost == nil {
		return nil
	}
	_, err := p.ChatHost.ArchiveChannelByID(ctx, channelID)
	return err
}

func (p *PlatformStateProjectsStore) DeleteProjectRepo(ctx context.Context, wsSlug, projSlug string) error {
	if p.GitHost == nil {
		return nil
	}
	role := hosts.GitRepoRole{Kind: hosts.RepoRoleProject, ProjectSlug: projSlug}
	return p.GitHost.DeleteRepo(ctx, hosts.GitRepoRef{
		Owner: hosts.WorkspaceGiteaOrg(wsSlug),
		Repo:  hosts.RepoNameForRole(role),
	})
}

func (p *PlatformStateProjectsStore) WriteGiteaFile(ctx context.Context, org, repo, relPath, contentBase64, commitMsg string) error {
	base := strings.TrimRight(strings.TrimSpace(p.GiteaURL), "/")
	if base == "" {
		base = strings.TrimRight(strings.TrimSpace(os.Getenv("GITEA_URL")), "/")
	}
	if base == "" {
		return errors.New("GITEA_URL unavailable")
	}
	tok := strings.TrimSpace(p.GiteaToken)
	if tok == "" {
		tok = strings.TrimSpace(os.Getenv("GITEA_ADMIN_TOKEN"))
	}
	client := p.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	u := fmt.Sprintf("%s/api/v1/repos/%s/%s/contents/%s", base, url.PathEscape(org), url.PathEscape(repo), relPath)
	var sha string
	getReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if tok != "" {
		getReq.Header.Set("Authorization", "token "+tok)
	}
	if getResp, gerr := client.Do(getReq); gerr == nil {
		defer getResp.Body.Close()
		if getResp.StatusCode == http.StatusOK {
			var existing struct {
				SHA string `json:"sha"`
			}
			_ = json.NewDecoder(getResp.Body).Decode(&existing)
			sha = existing.SHA
		}
	}
	method := http.MethodPost
	payload := map[string]any{"message": commitMsg, "content": contentBase64}
	if sha != "" {
		method = http.MethodPut
		payload["sha"] = sha
	}
	raw, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	if tok != "" {
		req.Header.Set("Authorization", "token "+tok)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("Gitea write failed %d: %s", resp.StatusCode, string(msg))
	}
	return nil
}

type AdmissionRequest struct {
	UID           string
	WorkspaceSlug string
	ProjectSlug   string
	Source        string
}

type AdmissionDecision struct {
	Allowed bool
	Status  int
	Body    map[string]any
}

type AdmissionFunc func(ctx context.Context, req AdmissionRequest) (AdmissionDecision, error)

type ProjectsDeps struct {
	Seeds              *SeedCatalog
	WelcomeIssue       func(context.Context, string, string, string, int64) error
	ProjectPullRequest func(http.ResponseWriter, *http.Request, string)
	SeedCheckout       func(context.Context, hosts.GithubCheckpointExport, string, func() error) error
	ProvisionAgent     func(context.Context, string, string, string) error
	Store              ProjectsStore
	Github             *GithubClient
	SaveWorkspaceBlob  func(ctx context.Context, slug, name string, data []byte) error
	DeliveryIntents    DeliveryIntentsStore
	FeaturePolicy      *publicroutes.FeaturePolicy
	VerifyToken        middleware.TokenVerifier
	AdmitCreate        AdmissionFunc
	MaxProjectsFn      func(user *platformstate.PlatformUserRecord) int
	CreateLimiter      *middleware.RateLimiter
	Logger             *servicelogger.Logger
	Now                func() time.Time
}

func callerWorkspaceSlug(user middleware.AuthUser, rec *platformstate.PlatformUserRecord) string {
	if user.WorkspaceSlug != "" {
		return user.WorkspaceSlug
	}
	if rec != nil && rec.Slug != nil {
		return *rec.Slug
	}
	return ""
}

func isolatedGatewayAssigned(ctx context.Context, store ProjectsStore, rec *platformstate.PlatformUserRecord, uid, wsSlug string) bool {
	if rec == nil || rec.Gateway == nil || rec.Gateway.GatewayID == "" || strings.Contains(rec.Gateway.GatewayID, "/") {
		return false
	}
	gw, err := store.GetGatewayRoot(ctx, rec.Gateway.GatewayID)
	if err != nil || gw == nil {
		return false
	}
	return gw.GatewayClass == "isolated" &&
		gw.OwnerUID != nil && *gw.OwnerUID == uid &&
		gw.BuilderSlug != nil && *gw.BuilderSlug == wsSlug
}

const repoSourceNeedsGateway = "dedicated_gateway_required"

// refuseRepoSource answers 403 with the cause as a reason code, so a client
// can tell the caller what to change. The error text is unchanged.
func refuseRepoSource(w http.ResponseWriter, access string) {
	reason := "repo_source_not_enabled"
	if access == repoSourceNeedsGateway {
		reason = repoSourceNeedsGateway
	}
	server.WriteJSON(w, http.StatusForbidden, map[string]any{"error": "GitHub-backed projects are not enabled for this account", "reason": reason})
}

func evaluateRepoSourceAccess(ctx context.Context, policy *publicroutes.FeaturePolicy, store ProjectsStore, rec *platformstate.PlatformUserRecord, user middleware.AuthUser, wsSlug, logCtx string) string {
	if wsSlug == "" || !isolatedGatewayAssigned(ctx, store, rec, user.UID, wsSlug) {
		return repoSourceNeedsGateway
	}
	subj := publicroutes.FeatureSubject{UID: user.UID, IsAdmin: user.IsAdmin, WorkspaceSlug: wsSlug}
	if publicroutes.FeatureFlagBypassedForAdmin(flagProjectRepoSource, subj) {
		return "enabled"
	}
	if policy == nil {
		return "disabled"
	}
	return policy.Evaluate(ctx, flagProjectRepoSource, subj, logCtx).State
}

func proveGithubRepoReachable(ctx context.Context, store ProjectsStore, gh *GithubClient, uid string, src GithubRepoSource) (int, string, string, error) {
	tok, err := store.ReadConnectorAccessToken(ctx, uid, "github")
	if err != nil {
		return http.StatusConflict, "Reconnect GitHub before connecting this repository", "github_reauth_required", nil
	}
	if tok == "" {
		return http.StatusUnprocessableEntity, "GitHub not connected", "github_not_connected", nil
	}
	_, status, gerr := gh.GetRepo(ctx, src.Owner, src.Repo, tok)
	if gerr == nil {
		return http.StatusOK, "", "", nil
	}
	if status == http.StatusNotFound || status == http.StatusForbidden {
		return http.StatusNotFound, "That repo does not exist or your GitHub account cannot see it", "repo_not_found_or_no_access", nil
	}
	return http.StatusBadGateway, "GitHub repository lookup failed", "github_error", gerr
}

func NewProjectsHandler(deps ProjectsDeps) http.Handler {
	mux := http.NewServeMux()
	mountMembers(mux, deps)
	gh := deps.Github
	if gh == nil {
		gh = NewGithubClient(nil)
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	mux.Handle("GET /slug-available", middleware.RequireAuthenticatedUser(deps.VerifyToken, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		slug := strings.TrimSpace(r.URL.Query().Get("slug"))
		if reason := ValidateProjectSlug(slug); reason != "" {
			server.WriteJSON(w, http.StatusOK, map[string]any{"available": false, "reason": reason})
			return
		}
		rec, _ := deps.Store.GetUser(r.Context(), user.UID)
		wsSlug := callerWorkspaceSlug(user, rec)
		if wsSlug == "" {
			server.WriteError(w, http.StatusUnprocessableEntity, "Workspace not provisioned")
			return
		}
		existing, err := deps.Store.GetWorkspaceProject(r.Context(), wsSlug, slug)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "Failed to check project slug")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"available": existing == nil})
	})))

	createHandler := newCreateProjectHandler(deps, false)
	repoSourceHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		wid := r.PathValue("wid")
		pid := r.PathValue("pid")
		proj, err := deps.Store.GetWorkspaceProject(r.Context(), wid, pid)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "Could not update the connected repo")
			return
		}
		if proj == nil {
			server.WriteError(w, http.StatusNotFound, "Project not found")
			return
		}
		if proj.OwnerUID != user.UID {
			server.WriteJSON(w, http.StatusForbidden, map[string]any{"error": "Only the project owner can change the connected repo", "reason": "project_owner_required"})
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "repoSource is required (null disconnects)")
			return
		}
		rsRaw, hasRS := body["repoSource"]
		if !hasRS {
			server.WriteError(w, http.StatusBadRequest, "repoSource is required (null disconnects)")
			return
		}

		var nextSource *GithubRepoSource
		if rsRaw != nil {
			switch v := rsRaw.(type) {
			case string:
				nextSource = ParseGithubRepoURL(v)
			case map[string]any:
				rawBytes, _ := json.Marshal(v)
				var parsed GithubRepoSource
				_ = json.Unmarshal(rawBytes, &parsed)
				nextSource = &parsed
			}
			if !IsValidGithubRepoSource(nextSource) {
				server.WriteError(w, http.StatusBadRequest, "Invalid repoSource (expected { provider: 'github', owner, repo }, a github.com repo URL, or null)")
				return
			}
			rec, _ := deps.Store.GetUser(r.Context(), user.UID)
			access := evaluateRepoSourceAccess(r.Context(), deps.FeaturePolicy, deps.Store, rec, user, wid, "projects-repo-source")
			if access == "unavailable" {
				server.WriteError(w, http.StatusServiceUnavailable, "feature_evaluation_unavailable")
				return
			}
			if access != "enabled" {
				refuseRepoSource(w, access)
				return
			}
			st, msg, reason, perr := proveGithubRepoReachable(r.Context(), deps.Store, gh, user.UID, *nextSource)
			if perr != nil {
				server.WriteError(w, http.StatusBadGateway, msg)
				return
			}
			if st != http.StatusOK {
				server.WriteJSON(w, st, map[string]any{"error": msg, "reason": reason})
				return
			}
		}

		patch := map[string]any{
			"repoSource": nextSource,
			"updatedAt":  nowFn().UnixMilli(),
		}
		if nextSource != nil {
			patch["checkoutEnabled"] = false
		}
		if err := deps.Store.PatchWorkspaceProject(r.Context(), wid, pid, patch, proj.Revision); err != nil {
			server.WriteError(w, http.StatusInternalServerError, "Could not update the connected repo")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"success":    true,
			"repoSource": nextSource,
		})
	})

	var pull http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, 401, "unauthorized")
			return
		}
		if deps.ProjectPullRequest == nil {
			server.WriteError(w, 503, "project_repo_unavailable")
			return
		}
		deps.ProjectPullRequest(w, r, user.UID)
	})
	if deps.CreateLimiter != nil {
		pull = deps.CreateLimiter.Middleware("user", pull)
	}
	mux.Handle("POST /{wid}/{pid}/github-pull-request", middleware.RequireAuthenticatedUser(deps.VerifyToken, pull))
	wrapCreate := http.Handler(createHandler)
	wrapRepoSrc := http.Handler(repoSourceHandler)
	if deps.CreateLimiter != nil {
		wrapCreate = deps.CreateLimiter.Middleware("user", wrapCreate)
		wrapRepoSrc = deps.CreateLimiter.Middleware("user", wrapRepoSrc)
	}
	mux.Handle("POST /{$}", middleware.RequireAuthenticatedUser(deps.VerifyToken, wrapCreate))
	mux.Handle("PATCH /{wid}/{pid}/repo-source", middleware.RequireAuthenticatedUser(deps.VerifyToken, wrapRepoSrc))
	mountSettings(mux, deps, nowFn)
	return mux
}

func isImportableTreeEntry(entry GithubTreeEntry) bool {
	if entry.Type != "blob" {
		return false
	}
	for _, pat := range skipImportPathPatterns {
		if pat.MatchString(entry.Path) {
			return false
		}
	}
	if entry.Size > maxImportBlobBytes {
		return false
	}
	return gitHexShaRe.MatchString(entry.SHA)
}

func validateWorkspaceRelPath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.Contains(p, "\\") || strings.Contains(p, "\x00") {
		return false
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || seg == ".git" {
			return false
		}
	}
	return true
}

func isTextExtension(p string) bool {
	ext := strings.ToLower(path.Ext(p))
	switch ext {
	case ".txt", ".md", ".json", ".js", ".ts", ".tsx", ".jsx", ".css", ".html", ".yml", ".yaml", ".go", ".py", ".sh", ".svg", ".toml", ".env":
		return true
	default:
		return false
	}
}

func NewGithubWorkspaceRoutesHandler(deps ProjectsDeps) http.Handler {
	mux := http.NewServeMux()
	gh := deps.Github
	if gh == nil {
		gh = NewGithubClient(nil)
	}

	mux.Handle("GET /github/repos", middleware.RequireAuthenticatedUser(deps.VerifyToken, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || !user.IsAdmin {
			server.WriteError(w, http.StatusForbidden, "Admin access required")
			return
		}
		tok, err := deps.Store.ReadConnectorAccessToken(r.Context(), user.UID, "github")
		if err != nil || tok == "" {
			server.WriteJSON(w, http.StatusUnprocessableEntity, map[string]any{
				"error":  "GitHub not connected",
				"reason": "github_not_connected",
			})
			return
		}
		repos, truncated, err := gh.ListRepos(r.Context(), tok)
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "GitHub API unavailable")
			return
		}
		if repos == nil {
			repos = []map[string]any{}
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"repos": repos, "truncated": truncated})
	})))

	mux.Handle("POST /import-repo", middleware.RequireAuthenticatedUser(deps.VerifyToken, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "Missing repoUrl")
			return
		}
		repoURL, _ := body["repoUrl"].(string)
		if repoURL == "" {
			server.WriteError(w, http.StatusBadRequest, "Missing repoUrl")
			return
		}
		ref := ParseGithubRepoURL(repoURL)
		if ref == nil {
			server.WriteError(w, http.StatusBadRequest, "Invalid repo URL. Use https://github.com/owner/repo format.")
			return
		}
		targetDir, _ := body["targetDir"].(string)
		if targetDir == "" {
			targetDir = "builds/" + ref.Repo + "/src"
		}
		if !validateWorkspaceRelPath(targetDir) {
			server.WriteError(w, http.StatusBadRequest, "Invalid targetDir")
			return
		}
		rec, _ := deps.Store.GetUser(r.Context(), user.UID)
		wsSlug := callerWorkspaceSlug(user, rec)
		if wsSlug == "" {
			server.WriteError(w, http.StatusUnprocessableEntity, "Workspace not provisioned")
			return
		}

		ghTok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN"))
		tree, status, err := gh.FetchTree(r.Context(), ref.Owner, ref.Repo, ghTok)
		if err != nil {
			if status == http.StatusNotFound {
				server.WriteError(w, http.StatusNotFound, "Repository not found or not accessible.")
				return
			}
			server.WriteError(w, http.StatusBadGateway, "Failed to inspect source repository")
			return
		}
		org := hosts.WorkspaceGiteaOrg(wsSlug)
		wsRepo := hosts.RepoNameForRole(hosts.GitRepoRole{Kind: hosts.RepoRoleWorkspace})
		fileCount := 0
		skipped := []map[string]string{}
		skip := func(p, reason string) {
			skipped = append(skipped, map[string]string{"path": p, "reason": reason})
		}
		for _, entry := range tree {
			if !isImportableTreeEntry(entry) {
				continue
			}
			targetPath := targetDir + "/" + entry.Path
			if !validateWorkspaceRelPath(targetPath) {
				skip(entry.Path, "invalid_path")
				continue
			}
			b64, berr := gh.FetchBlobBase64(r.Context(), ref.Owner, ref.Repo, entry.SHA, ghTok)
			if berr != nil {
				skip(entry.Path, "fetch_failed")
				continue
			}
			if isTextExtension(entry.Path) {
				if werr := deps.Store.WriteGiteaFile(r.Context(), org, wsRepo, targetPath, b64, fmt.Sprintf("import: %s from %s/%s", entry.Path, ref.Owner, ref.Repo)); werr != nil {
					skip(entry.Path, "save_failed")
					continue
				}
			} else {
				rawBytes, derr := base64.StdEncoding.DecodeString(b64)
				if derr != nil {
					skip(entry.Path, "fetch_failed")
					continue
				}
				if deps.SaveWorkspaceBlob == nil {
					skip(entry.Path, "save_failed")
					continue
				}
				if serr := deps.SaveWorkspaceBlob(r.Context(), wsSlug, targetPath, rawBytes); serr != nil {
					skip(entry.Path, "save_failed")
					continue
				}
			}
			fileCount++
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"success":   true,
			"targetDir": targetDir,
			"fileCount": fileCount,
			"skipped":   skipped,
		})
	})))

	return mux
}

type ProjectHomeUIDeps struct {
	AssetsDir     string
	MMInternalURL string
	HTTPClient    *http.Client
	Limiter       *middleware.RateLimiter
}

func isLoopbackHost(host string) bool {
	h := host
	if parsedHost, _, err := net.SplitHostPort(host); err == nil {
		h = parsedHost
	}
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func verifyProjectHomeBrowserRequest(r *http.Request) (int, string) {
	if r.Header.Get("Sec-Fetch-Site") != "same-origin" || r.Header.Get("X-Project-Home") != "1" {
		return http.StatusForbidden, "Open Project home to sign in."
	}
	secure := r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https")
	if !secure && !isLoopbackHost(r.Host) {
		return http.StatusForbidden, "Use a secure connection to sign in."
	}
	return 0, ""
}

func NewProjectHomeUIHandler(deps ProjectHomeUIDeps) http.Handler {
	const csp = "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'"
	mux := http.NewServeMux()
	client := deps.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return errors.New("redirects prohibited")
			},
		}
	}

	mmEndpoint := func(p string) (string, error) {
		rawOrigin := strings.TrimSpace(deps.MMInternalURL)
		if rawOrigin == "" {
			rawOrigin = strings.TrimSpace(os.Getenv("MM_INTERNAL_URL"))
		}
		if rawOrigin == "" {
			rawOrigin = strings.TrimSpace(os.Getenv("MM_URL"))
		}
		u, err := url.Parse(rawOrigin)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
			return "", errors.New("Mattermost must have a configured HTTP origin")
		}
		return strings.TrimRight(rawOrigin, "/") + "/api/v4/users/" + p, nil
	}

	loginHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if st, msg := verifyProjectHomeBrowserRequest(r); st != 0 {
			server.WriteError(w, st, msg)
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "Enter your Mattermost login and password.")
			return
		}
		login, _ := body["login"].(string)
		password, _ := body["password"].(string)
		mfaCode, _ := body["mfaCode"].(string)
		if login == "" || jstext.Length(login) > 320 || password == "" || jstext.Length(password) > 1024 {
			server.WriteError(w, http.StatusBadRequest, "Enter your Mattermost login and password.")
			return
		}
		if _, hasMFA := body["mfaCode"]; hasMFA && !validMFACodeRe.MatchString(mfaCode) {
			server.WriteError(w, http.StatusBadRequest, "Enter your Mattermost login and password.")
			return
		}
		endpoint, err := mmEndpoint("login")
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "Mattermost sign-in is temporarily unavailable.")
			return
		}
		creds := map[string]any{"login_id": login, "password": password}
		if mfaCode != "" {
			creds["token"] = mfaCode
		}
		payload, _ := json.Marshal(creds)
		upReq, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, endpoint, bytes.NewReader(payload))
		upReq.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(upReq)
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "Mattermost sign-in is temporarily unavailable.")
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			tok := resp.Header.Get("Token")
			if len(tok) == 0 || len(tok) > 4096 || !validMMTokenRe.MatchString(tok) {
				server.WriteError(w, http.StatusBadGateway, "Mattermost did not return a sign-in session.")
				return
			}
			server.WriteJSON(w, http.StatusOK, map[string]any{"token": tok})
			return
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			server.WriteError(w, http.StatusTooManyRequests, "Too many sign-in attempts. Try again shortly.")
			return
		}
		if resp.StatusCode >= 500 {
			server.WriteError(w, http.StatusBadGateway, "Mattermost sign-in is temporarily unavailable.")
			return
		}
		var errBody struct {
			ID string `json:"id"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&errBody)
		mfaReq := errBody.ID == "mfa.validate_token.authenticate.app_error" || errBody.ID == "api.user.check_user_mfa.bad_code.app_error"
		msg := "Mattermost could not sign you in. Check your login and password."
		if mfaReq {
			msg = "Enter a current code from your authenticator."
		}
		server.WriteJSON(w, http.StatusUnauthorized, map[string]any{"error": msg, "mfaRequired": mfaReq})
	})

	logoutHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if st, msg := verifyProjectHomeBrowserRequest(r); st != 0 {
			server.WriteError(w, st, msg)
			return
		}
		auth := r.Header.Get("Authorization")
		tok := ""
		if len(auth) > 7 && strings.EqualFold(auth[:7], "bearer ") {
			tok = strings.TrimSpace(auth[7:])
		}
		if len(tok) == 0 || len(tok) > 4096 || !validMMTokenRe.MatchString(tok) {
			server.WriteError(w, http.StatusUnauthorized, "A Mattermost session is required.")
			return
		}
		endpoint, err := mmEndpoint("logout")
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "Mattermost could not revoke the session.")
			return
		}
		upReq, _ := http.NewRequestWithContext(r.Context(), http.MethodPost, endpoint, nil)
		upReq.Header.Set("Authorization", auth)
		resp, err := client.Do(upReq)
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "Mattermost could not revoke the session.")
			return
		}
		defer resp.Body.Close()
		if (resp.StatusCode < 200 || resp.StatusCode >= 300) && resp.StatusCode != http.StatusUnauthorized {
			server.WriteError(w, http.StatusBadGateway, "Mattermost could not revoke the session.")
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})

	if deps.Limiter != nil {
		mux.Handle("POST /session", deps.Limiter.Middleware("ip", loginHandler))
		mux.Handle("DELETE /session", deps.Limiter.Middleware("ip", logoutHandler))
	} else {
		mux.Handle("POST /session", loginHandler)
		mux.Handle("DELETE /session", logoutHandler)
	}

	assetsDir := deps.AssetsDir
	if assetsDir == "" {
		for _, cand := range []string{
			"/workspace/platform-api/project-home",
			"project-home",
			"../project-home",
			"../../project-home",
		} {
			if info, err := os.Stat(cand); err == nil && info.IsDir() {
				assetsDir = cand
				break
			}
		}
	}
	if assetsDir != "" {
		fs := http.FileServer(http.Dir(assetsDir))
		mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
			clean := filepath.Clean(r.URL.Path)
			for _, seg := range strings.Split(clean, string(filepath.Separator)) {
				if strings.HasPrefix(seg, ".") && seg != "." {
					server.WriteError(w, http.StatusForbidden, "forbidden")
					return
				}
			}
			fs.ServeHTTP(w, r)
		})
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Security-Policy", csp)
		w.Header().Set("Referrer-Policy", "no-referrer")
		mux.ServeHTTP(w, r)
	})
}

func NewProductProjectHandler(deps ProjectsDeps) http.Handler {
	return newCreateProjectHandler(deps, true)
}

func newCreateProjectHandler(deps ProjectsDeps, internal bool) http.Handler {
	gh := deps.Github
	if gh == nil {
		gh = NewGithubClient(nil)
	}
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !internal && (!ok || user.UID == "") {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		source := "ui"
		var supplied []ProjectStarterFile
		if internal {
			user = middleware.AuthUser{WorkspaceSlug: r.PathValue("slug")}
			user.UID, _ = body["actorUid"].(string)
			if user.UID == "" || len(user.UID) > 128 || strings.Contains(user.UID, "/") || user.WorkspaceSlug == "" {
				server.WriteError(w, 400, "invalid_provision_input")
				return
			}
			if body["source"] == "agent" {
				source = "agent"
			}
			if body["slug"] == nil || body["slug"] == "" {
				body["slug"] = body["projectSlug"]
			}
			if body["tagline"] == nil || body["tagline"] == "" {
				body["tagline"] = body["description"]
			}
			if raw, exists := body["starterFiles"]; exists {
				data, _ := json.Marshal(raw)
				if json.Unmarshal(data, &supplied) != nil || supplied == nil || ValidateProjectStarterFiles(supplied) != nil {
					server.WriteError(w, 400, "invalid_starter_files")
					return
				}
			}
		}
		name, _ := body["name"].(string)
		name = strings.TrimSpace(name)
		slug, _ := body["slug"].(string)
		tagline, _ := body["tagline"].(string)
		tagline = strings.TrimSpace(tagline)
		category, _ := body["category"].(string)
		if category == "" {
			category = "other"
		}
		projectType, _ := body["projectType"].(string)
		visibility, _ := body["visibility"].(string)
		if visibility == "" {
			visibility = "private"
		}
		if name == "" {
			server.WriteError(w, http.StatusBadRequest, "Project name is required")
			return
		}
		if slug == "" {
			server.WriteError(w, http.StatusBadRequest, "Project slug is required")
			return
		}
		if reason := ValidateProjectSlug(slug); reason != "" {
			server.WriteError(w, http.StatusBadRequest, reason)
			return
		}
		if agentNameRaw, hasAgent := body["agentName"]; hasAgent && agentNameRaw != nil {
			s, ok := agentNameRaw.(string)
			if !ok || jstext.Length(strings.TrimSpace(s)) > 80 {
				server.WriteError(w, http.StatusBadRequest, "Agent name must be text with 80 characters or fewer")
				return
			}
		}

		recipe, _ := body["recipe"].(string)
		if recipe == "" {
			recipe = DefaultProjectRecipe(projectType)
		} else if !IsValidProjectRecipe(recipe) {
			server.WriteError(w, http.StatusBadRequest, "Invalid recipe")
			return
		}
		if starterRaw, hasStarter := body["starter"]; hasStarter && starterRaw != nil {
			s, ok := starterRaw.(string)
			if !ok || !IsValidProjectStarter(s) {
				server.WriteError(w, http.StatusBadRequest, "Invalid starter")
				return
			}
		}

		rec, userErr := deps.Store.GetUser(r.Context(), user.UID)
		if userErr != nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		if internal {
			if rec == nil {
				server.WriteError(w, 404, "actor_not_found")
				return
			}
			if rec.Slug == nil || *rec.Slug != user.WorkspaceSlug {
				server.WriteError(w, 403, "workspace_mismatch")
				return
			}
		}
		wsSlug := callerWorkspaceSlug(user, rec)
		if wsSlug == "" {
			server.WriteError(w, http.StatusUnprocessableEntity, "Workspace not provisioned")
			return
		}

		var ghRepo *GithubRepoSource
		if rsRaw, hasRS := body["repoSource"]; hasRS && rsRaw != nil {
			if internal && body["repoSourceAccess"] != "enabled" {
				server.WriteError(w, 403, "repo_source_disabled")
				return
			}
			access := evaluateRepoSourceAccess(r.Context(), deps.FeaturePolicy, deps.Store, rec, user, wsSlug, "projects-create")
			if access == "unavailable" {
				server.WriteError(w, http.StatusServiceUnavailable, "feature_evaluation_unavailable")
				return
			}
			if access != "enabled" {
				refuseRepoSource(w, access)
				return
			}
			rawBytes, _ := json.Marshal(rsRaw)
			var parsed GithubRepoSource
			_ = json.Unmarshal(rawBytes, &parsed)
			if !IsValidGithubRepoSource(&parsed) {
				server.WriteError(w, http.StatusBadRequest, "Invalid repoSource (expected { provider: 'github', owner, repo })")
				return
			}
			ghRepo = &parsed
		}

		if deps.AdmitCreate != nil {
			dec, derr := deps.AdmitCreate(r.Context(), AdmissionRequest{
				UID: user.UID, WorkspaceSlug: wsSlug, ProjectSlug: slug, Source: source,
			})
			if derr != nil {
				server.WriteError(w, http.StatusInternalServerError, "Project creation could not be admitted")
				return
			}
			if !dec.Allowed {
				status := dec.Status
				if status == 0 {
					status = http.StatusForbidden
				}
				server.WriteJSON(w, status, dec.Body)
				return
			}
		}

		existing, err := deps.Store.GetWorkspaceProject(r.Context(), wsSlug, slug)
		if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "Failed to verify project slug")
			return
		}
		if existing != nil {
			server.WriteError(w, http.StatusConflict, "A project with this slug already exists in your workspace")
			return
		}

		ws, err := deps.Store.GetWorkspace(r.Context(), wsSlug)
		if err != nil || ws == nil || ws.MattermostTeamID == nil || *ws.MattermostTeamID == "" {
			server.WriteError(w, http.StatusServiceUnavailable, "workspace_chat_not_ready")
			return
		}

		if ws.OwnerUID != user.UID {
			server.WriteError(w, 403, "workspace_mismatch")
			return
		}
		if ghRepo != nil {
			st, msg, reason, perr := proveGithubRepoReachable(r.Context(), deps.Store, gh, user.UID, *ghRepo)
			if perr != nil {
				server.WriteError(w, http.StatusBadGateway, msg)
				return
			}
			if st != http.StatusOK {
				server.WriteJSON(w, st, map[string]any{"error": msg, "reason": reason})
				return
			}
		}

		docs, starter := deps.Seeds.render(wsSlug, slug, name, tagline, projectType, recipe, nowFn().UTC().Format("2006-01-02"))
		if supplied != nil {
			for _, f := range supplied {
				for _, d := range docs {
					if f.Path == d.Path {
						server.WriteError(w, 400, "starter files must not include "+f.Path)
						return
					}
				}
			}
			starter = supplied
		}
		seed := ProjectSeed{Docs: docs, Starter: starter, Description: tagline, Visibility: visibility}
		if seed.Description == "" {
			seed.Description = "Octogee project: " + name
		}
		nowMs := nowFn().UnixMilli()
		agent := map[string]any{"status": "provisioning", "updatedAt": nowMs}
		if name, _ := body["agentName"].(string); strings.TrimSpace(name) != "" {
			agent["requestedName"] = strings.TrimSpace(name)
		}
		if source == "ui" {
			agent["kickoff"] = map[string]any{"status": "pending"}
		}
		projDoc := map[string]any{
			"workspaceSlug": wsSlug,
			"projectSlug":   slug,
			"name":          name,
			"tagline":       tagline,
			"ownerUid":      user.UID,
			"ownerActive":   true,
			"giteaRepoName": hosts.ProjectRepoName(slug), "agent": agent,
			"provisioningState": "provisioning",
			"pendingVisibility": visibility,
			"visibility":        "private",
			"recipe":            recipe,
			"status":            "building",
			"updatedAt":         nowMs,
		}
		if ghRepo != nil {
			projDoc["repoSource"] = map[string]any{"provider": ghRepo.Provider, "owner": ghRepo.Owner, "repo": ghRepo.Repo}
			projDoc["checkoutEnabled"] = false
		}
		if err := deps.Store.PutWorkspaceProject(r.Context(), projDoc); ownerRefused(w, err, "Try creating this project again in a few minutes.") {
			return
		} else if err != nil {
			server.WriteError(w, http.StatusInternalServerError, "Failed to reserve project")
			return
		}
		if err := deps.Store.PutProjectMember(r.Context(), map[string]any{
			"workspaceSlug": wsSlug,
			"projectSlug":   slug,
			"uid":           user.UID,
			"role":          "owner",
			"joinedAt":      nowMs,
		}); err != nil {
			_ = deps.Store.DeleteWorkspaceProject(r.Context(), wsSlug, slug)
			server.WriteError(w, 503, "project_membership_failed")
			return
		}
		channelName := wsSlug + "-proj-" + slug + "-general"
		mmChannelID, chErr := deps.Store.CreatePrivateChannel(r.Context(), *ws.MattermostTeamID, channelName, name)
		if chErr != nil {
			_ = deps.Store.DeleteWorkspaceProject(r.Context(), wsSlug, slug)
			message := "Project provisioning failed - could not create chat channel"
			if errors.Is(chErr, hosts.ErrChatChannelNameInUse) {
				message = "Project provisioning failed - chat channel name is in use"
			}
			server.WriteJSON(w, http.StatusBadGateway, map[string]any{
				"error":       message,
				"workspaceId": wsSlug,
				"slug":        slug,
			})
			return
		}
		if rec != nil && rec.MattermostUserID != nil && *rec.MattermostUserID != "" {
			if merr := deps.Store.AddChannelMember(r.Context(), mmChannelID, *rec.MattermostUserID); merr != nil {
				_ = deps.Store.ArchiveChannel(r.Context(), mmChannelID)
				_ = deps.Store.DeleteWorkspaceProject(r.Context(), wsSlug, slug)
				server.WriteJSON(w, http.StatusBadGateway, map[string]any{
					"error":       "Project provisioning failed - could not add channel members",
					"workspaceId": wsSlug,
					"slug":        slug,
				})
				return
			}
		}
		if err := deps.Store.PutWorkspaceChannel(r.Context(), platformstate.WorkspaceChannelScope{
			WorkspaceSlug: wsSlug,
			ProjectSlug:   &slug,
		}, map[string]any{
			"channelId":           "general",
			"kind":                "general",
			"mattermostChannelId": mmChannelID,
			"createdAt":           nowMs,
		}); err != nil {
			_ = deps.Store.ArchiveChannel(r.Context(), mmChannelID)
			_ = deps.Store.DeleteWorkspaceProject(r.Context(), wsSlug, slug)
			server.WriteError(w, 503, "project_channel_failed")
			return
		}
		repoID, repoCreated, repoErr := deps.Store.EnsureProjectRepo(r.Context(), wsSlug, slug, seed)
		if repoErr != nil {
			_ = deps.Store.ArchiveChannel(r.Context(), mmChannelID)
			if repoCreated {
				_ = deps.Store.DeleteProjectRepo(r.Context(), wsSlug, slug)
			}
			_ = deps.Store.DeleteWorkspaceProject(r.Context(), wsSlug, slug)
			server.WriteJSON(w, http.StatusBadGateway, map[string]any{
				"error":       "Project provisioning failed - could not create code repo",
				"workspaceId": wsSlug,
				"slug":        slug,
			})
			return
		}

		if err := deps.Store.PatchWorkspaceProject(r.Context(), wsSlug, slug, map[string]any{
			"giteaRepoId":       repoID,
			"provisioningState": "active",
			"provisioningError": nil,
			"visibility":        visibility,
			"pendingVisibility": nil,
			"updatedAt":         nowFn().UnixMilli(),
		}, ""); err != nil {
			server.WriteError(w, 503, "project_activation_failed")
			return
		}
		if deps.DeliveryIntents != nil && source == "ui" {
			if _, err := deps.DeliveryIntents.OpenIntent(r.Context(), wsSlug, slug, "kickoff", nowFn().UnixMilli()); err != nil {
				server.WriteError(w, 503, "project_kickoff_failed")
				return
			}
		}
		if repoCreated && ghRepo == nil {
			deps.welcome(r.Context(), wsSlug, slug, name, repoID)
		}
		if deps.ProvisionAgent != nil {
			if err := deps.ProvisionAgent(r.Context(), user.UID, wsSlug, slug); agentPending(w, err, "Your project was created, but its agent was not.") {
				return
			} else if err != nil {
				server.WriteError(w, 502, "project_agent_failed")
				return
			}
		}

		server.WriteJSON(w, http.StatusOK, map[string]any{
			"success": true, "ok": true,
			"workspaceId": wsSlug,
			"slug":        slug,
			"channelId":   mmChannelID,
		})
	})

}

// Welcome is best-effort and only called once for a newly created native repo.
func (d ProjectsDeps) welcome(ctx context.Context, wid, pid, name string, id int64) {
	if d.WelcomeIssue == nil {
		return
	}
	if err := d.WelcomeIssue(ctx, wid, pid, name, id); err != nil && d.Logger != nil {
		d.Logger.Warn("Could not add project welcome issue", servicelogger.Fields{"workspaceSlug": wid, "projectSlug": pid})
	}
}
