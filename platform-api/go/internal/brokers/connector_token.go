package brokers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	workspaceSlugRe    = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	projectIDRe        = regexp.MustCompile(`^[a-z0-9]{1,16}$`)
	vaultIDRe          = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	obsidianSyncHostRe = regexp.MustCompile(`^(?:[a-z0-9-]+\.)+obsidian\.md$`)
	encryptionKeyRe    = regexp.MustCompile(`^[A-Za-z0-9+/]{43}=$`)
	remoteVaultLineRe  = regexp.MustCompile(`^\s{2}([A-Za-z0-9_-]{1,128})\s+"(.+)"\s+\(([^()]*)\)$`)

	tokenBrokerableConnectors = map[string]bool{
		"github": true, "google": true, "vercel": true, "netlify": true,
		"cloudflare": true, "aws": true, "azure": true, "gcp": true,
		"gemini": true, "microsoft": true, "docker": true, "npm": true,
	}
	agentRuntimeMaterializableConnectors = map[string]bool{
		"github": true, "google": true, "vercel": true, "netlify": true,
		"cloudflare": true, "microsoft": true,
	}
)

type ObsidianRemoteVault struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Region string `json:"region"`
	Shared bool   `json:"shared"`
}

type ObsidianConnectionConfig struct {
	SchemaVersion  int            `json:"schemaVersion"`
	VaultID        string         `json:"vaultId"`
	VaultName      string         `json:"vaultName"`
	HeadlessConfig map[string]any `json:"headlessConfig"`
}

type ObsidianCommandResult struct {
	Stdout string
	Stderr string
}

type ObsidianCommandRunner func(ctx context.Context, args []string, authToken string, timeout time.Duration) (ObsidianCommandResult, error)

func RunObsidianHeadlessCLI(ctx context.Context, args []string, authToken string, timeout time.Duration) (ObsidianCommandResult, error) {
	if timeout <= 0 {
		timeout = 120 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	cliJS := strings.TrimSpace(os.Getenv("OBSIDIAN_HEADLESS_CLI_PATH"))
	if cliJS == "" {
		cliJS = filepath.Join("node_modules", "obsidian-headless", "cli.js")
	}
	nodeBin := strings.TrimSpace(os.Getenv("NODE_BINARY"))
	if nodeBin == "" {
		nodeBin = "node"
	}
	cmd := exec.CommandContext(ctx, nodeBin, append([]string{cliJS}, args...)...)
	env := []string{
		"HOME=/nonexistent",
		"XDG_CONFIG_HOME=/nonexistent",
		"OBSIDIAN_AUTH_TOKEN=" + authToken,
	}
	for _, k := range []string{"LANG", "LC_ALL", "NODE_EXTRA_CA_CERTS", "PATH", "TMPDIR", "TZ"} {
		if v, ok := os.LookupEnv(k); ok {
			env = append(env, k+"="+v)
		}
	}
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return ObsidianCommandResult{Stdout: stdout.String(), Stderr: stderr.String()}, err
	}
	return ObsidianCommandResult{Stdout: stdout.String(), Stderr: stderr.String()}, nil
}

func ListObsidianRemoteVaults(ctx context.Context, authToken string, runner ObsidianCommandRunner) ([]ObsidianRemoteVault, error) {
	authToken = strings.TrimSpace(authToken)
	if authToken == "" || len(authToken) > 4096 {
		return nil, errors.New("obsidian auth token is invalid")
	}
	if runner == nil {
		runner = RunObsidianHeadlessCLI
	}
	res, err := runner(ctx, []string{"sync-list-remote"}, authToken, 120*time.Second)
	if err != nil {
		return nil, err
	}
	var vaults []ObsidianRemoteVault
	shared := false
	for _, line := range strings.Split(strings.ReplaceAll(res.Stdout, "\r\n", "\n"), "\n") {
		if line == "Vaults:" {
			shared = false
			continue
		}
		if line == "Shared vaults:" {
			shared = true
			continue
		}
		if !strings.HasPrefix(line, "  ") {
			continue
		}
		m := remoteVaultLineRe.FindStringSubmatch(line)
		if m == nil || len(m[2]) > 200 {
			return nil, errors.New("obsidian returned an invalid vault list")
		}
		vaults = append(vaults, ObsidianRemoteVault{
			ID:     m[1],
			Name:   m[2],
			Region: m[3],
			Shared: shared,
		})
	}
	return vaults, nil
}

func ParseObsidianConnectionConfig(raw string) (*ObsidianConnectionConfig, error) {
	if raw == "" || len(raw) > 32000 {
		return nil, errors.New("stored obsidian connection is invalid")
	}
	var cfg ObsidianConnectionConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, err
	}
	if cfg.SchemaVersion != 1 || !vaultIDRe.MatchString(cfg.VaultID) || cfg.VaultName == "" || len(cfg.VaultName) > 200 || cfg.HeadlessConfig == nil {
		return nil, errors.New("stored obsidian connection is invalid")
	}
	vID, _ := cfg.HeadlessConfig["vaultId"].(string)
	vName, _ := cfg.HeadlessConfig["vaultName"].(string)
	host, _ := cfg.HeadlessConfig["host"].(string)
	encVer, _ := cfg.HeadlessConfig["encryptionVersion"].(float64)
	encKey, _ := cfg.HeadlessConfig["encryptionKey"].(string)
	encSalt, _ := cfg.HeadlessConfig["encryptionSalt"].(string)
	conflict, _ := cfg.HeadlessConfig["conflictStrategy"].(string)
	if vID != cfg.VaultID || vName != cfg.VaultName || !obsidianSyncHostRe.MatchString(host) ||
		(encVer != 2 && encVer != 3) || !encryptionKeyRe.MatchString(encKey) ||
		encSalt == "" || len(encSalt) > 512 || conflict != "merge" {
		return nil, errors.New("stored obsidian headless config is invalid")
	}
	decodedKey, err := base64.StdEncoding.DecodeString(encKey)
	if err != nil || len(decodedKey) != 32 {
		return nil, errors.New("stored obsidian encryption key is invalid")
	}
	return &cfg, nil
}

func VerifyObsidianConnection(ctx context.Context, fields map[string]string, runner ObsidianCommandRunner) (*ObsidianConnectionConfig, error) {
	cfg, err := ParseObsidianConnectionConfig(fields["connection"])
	if err != nil {
		return nil, err
	}
	vaults, err := ListObsidianRemoteVaults(ctx, fields["authToken"], runner)
	if err != nil {
		return nil, err
	}
	for _, v := range vaults {
		if v.ID == cfg.VaultID {
			return cfg, nil
		}
	}
	return nil, errors.New("the connected vault is no longer available")
}

type ConnectorTokenBrokerStore interface {
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error)
	GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error)
	GetFleetRegistry(ctx context.Context, gatewayID string) (*platformstate.FleetRegistryRecord, error)
	GetAssignment(ctx context.Context, gatewayID, uid string) (*platformstate.GatewayAssignment, error)
	GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error)
	GetWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string) (*platformstate.WorkspaceProject, error)
	ListWorkspaceProjects(ctx context.Context, workspaceSlug string) ([]platformstate.WorkspaceProject, error)
}

type ConnectorTokenBrokerDeps struct {
	Store                ConnectorTokenBrokerStore
	Decrypt              func(ctx context.Context, ciphertext string) (string, error)
	ReadFreshToken       func(ctx context.Context, uid, connectorID string) (string, string, error)
	ReadPublicCanvasFile func(ctx context.Context, workspaceSlug, projectSlug string) (string, error)
	ObsidianRunner       ObsidianCommandRunner
	Encryptor            secretstore.Encryptor
}

func DefaultGoogleRefreshToken(ctx context.Context, client *http.Client, tokenURL, clientID, clientSecret, refreshToken string) (string, error) {
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	if tokenURL == "" {
		tokenURL = "https://oauth2.googleapis.com/token"
	}
	body := fmt.Sprintf("client_id=%s&client_secret=%s&refresh_token=%s&grant_type=refresh_token", clientID, clientSecret, refreshToken)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("google refresh status %d", resp.StatusCode)
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.AccessToken == "" {
		return "", errors.New("missing access_token in google refresh response")
	}
	return parsed.AccessToken, nil
}

func NewConnectorTokenBrokerHandler(deps ConnectorTokenBrokerDeps) http.Handler {
	mux := http.NewServeMux()
	handleRequest := func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		connectorID := strings.TrimSpace(stringValue(body["connectorId"]))
		if connectorID == "" {
			server.WriteError(w, http.StatusBadRequest, "connectorId required")
			return
		}
		accessMap, hasAccess := body["access"]
		var accessKind string
		var accessObj map[string]any
		if hasAccess {
			m, ok := accessMap.(map[string]any)
			if !ok {
				server.WriteError(w, http.StatusBadRequest, "invalid_access")
				return
			}
			accessObj = m
			accessKind, _ = m["kind"].(string)
			switch accessKind {
			case "owner-runtime":
				bs, _ := m["builderSlug"].(string)
				if !workspaceSlugRe.MatchString(bs) {
					server.WriteError(w, http.StatusBadRequest, "invalid_access")
					return
				}
			case "project-clone":
				bs, _ := m["builderSlug"].(string)
				ps, _ := m["projectSlug"].(string)
				if !workspaceSlugRe.MatchString(bs) || !projectIDRe.MatchString(ps) {
					server.WriteError(w, http.StatusBadRequest, "invalid_access")
					return
				}
			case "public-canvas":
				ws, _ := m["workspaceSlug"].(string)
				ps, _ := m["projectSlug"].(string)
				cp, _ := m["canvasPath"].(string)
				if !workspaceSlugRe.MatchString(ws) || !projectIDRe.MatchString(ps) || cp == "" || strings.Contains(cp, "..") {
					server.WriteError(w, http.StatusBadRequest, "invalid_access")
					return
				}
			case "project":
				ru, _ := m["requestingUid"].(string)
				ws, _ := m["workspaceSlug"].(string)
				ps, _ := m["projectSlug"].(string)
				if ru == "" || strings.Contains(ru, "/") || !workspaceSlugRe.MatchString(ws) || !projectIDRe.MatchString(ps) {
					server.WriteError(w, http.StatusBadRequest, "invalid_access")
					return
				}
			default:
				server.WriteError(w, http.StatusBadRequest, "invalid_access")
				return
			}
		}

		isProjectCloneReq := strings.HasSuffix(r.URL.Path, "/github-project-clone-access")
		if isProjectCloneReq != (accessKind == "project-clone") {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}

		uid := strings.TrimSpace(stringValue(body["uid"]))
		if accessKind == "owner-runtime" || accessKind == "project-clone" {
			uid = bound.OwnerUID
		}
		if uid == "" {
			server.WriteError(w, http.StatusBadRequest, "uid required")
			return
		}

		allowedConnector := tokenBrokerableConnectors[connectorID]
		if accessKind == "owner-runtime" {
			allowedConnector = agentRuntimeMaterializableConnectors[connectorID]
		} else if accessKind == "project-clone" {
			allowedConnector = connectorID == "github"
		}
		if !allowedConnector {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}

		root, err := deps.Store.GetGatewayRoot(r.Context(), bound.GatewayID)
		if err != nil || root == nil || root.OwnerUID == nil || *root.OwnerUID != bound.OwnerUID || root.DesiredStatus != "running" {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}

		if accessKind == "project-clone" {
			bs, _ := accessObj["builderSlug"].(string)
			ps, _ := accessObj["projectSlug"].(string)
			if uid != bound.OwnerUID || root.GatewayClass != "isolated" || root.BuilderSlug == nil || *root.BuilderSlug != bs {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			proj, err := deps.Store.GetWorkspaceProject(r.Context(), bs, ps)
			if err != nil || proj == nil || proj.OwnerUID != bound.OwnerUID || proj.RepoSource == nil || proj.CheckoutEnabled != nil && !*proj.CheckoutEnabled {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			owner, _ := proj.RepoSource["owner"].(string)
			repo, _ := proj.RepoSource["repo"].(string)
			prov, _ := proj.RepoSource["provider"].(string)
			if prov != "github" || owner == "" || repo == "" || proj.RepoSource["workingCopy"] != nil {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			tok, reason := readConnectorAccessToken(r.Context(), deps, uid, connectorID)
			if tok == "" {
				status := http.StatusNotFound
				if reason == "reauth_required" {
					status = http.StatusConflict
				}
				server.WriteError(w, status, reason)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			server.WriteJSON(w, http.StatusOK, map[string]any{
				"accessToken": tok,
				"repository":  map[string]any{"owner": owner, "repo": repo},
			})
			return
		}

		if uid != bound.OwnerUID {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		if accessKind == "owner-runtime" {
			bs, _ := accessObj["builderSlug"].(string)
			if root.GatewayClass != "isolated" || root.BuilderSlug == nil || *root.BuilderSlug != bs {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			ws, err := deps.Store.GetWorkspace(r.Context(), bs)
			if err != nil || ws == nil || ws.OwnerUID != bound.OwnerUID {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
		} else if accessKind == "public-canvas" && deps.ReadPublicCanvasFile != nil {
			ws, _ := accessObj["workspaceSlug"].(string)
			ps, _ := accessObj["projectSlug"].(string)
			cp, _ := accessObj["canvasPath"].(string)
			expectedPath, err := deps.ReadPublicCanvasFile(r.Context(), ws, ps)
			if err != nil || expectedPath != cp {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
		}

		if connectorID == "github" {
			if user, err := deps.Store.GetUser(r.Context(), uid); err == nil && user != nil && user.Slug != nil {
				projs, _ := deps.Store.ListWorkspaceProjects(r.Context(), *user.Slug)
				for _, p := range projs {
					if p.RepoSource != nil && p.RepoSource["workingCopy"] != nil {
						server.WriteError(w, http.StatusForbidden, "forbidden")
						return
					}
				}
			}
		}

		if accessKind == "owner-runtime" {
			tok, reason := readConnectorAccessToken(r.Context(), deps, uid, connectorID)
			if tok == "" {
				status := http.StatusNotFound
				if reason == "reauth_required" {
					status = http.StatusConflict
				}
				server.WriteError(w, status, reason)
				return
			}
			server.WriteJSON(w, http.StatusOK, map[string]any{"accessToken": tok})
			return
		}

		sec, err := deps.Store.GetUserSecret(r.Context(), uid, connectorID)
		if err != nil || sec == nil || sec.Kind != "connector" || sec.EncryptedAccessToken == nil || *sec.EncryptedAccessToken == "" {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		tok := *sec.EncryptedAccessToken
		if deps.Decrypt != nil {
			tok, err = deps.Decrypt(r.Context(), tok)
			if err != nil {
				server.WriteError(w, http.StatusServiceUnavailable, "decrypt_failed")
				return
			}
		} else if deps.Encryptor != nil {
			aad, err := secretstore.SecretEncryptionContext("user_secrets", uid, connectorID)
			if err == nil {
				if plain, derr := deps.Encryptor.Decrypt(r.Context(), tok, aad); derr == nil {
					tok = plain
				}
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, http.StatusOK, map[string]any{"accessToken": tok})
	}

	mux.HandleFunc("POST /access-token", handleRequest)
	mux.HandleFunc("POST /github-project-clone-access", handleRequest)
	return mux
}

func readConnectorAccessToken(ctx context.Context, deps ConnectorTokenBrokerDeps, uid, connectorID string) (string, string) {
	if deps.ReadFreshToken != nil {
		tok, reason, err := deps.ReadFreshToken(ctx, uid, connectorID)
		if err != nil || tok == "" {
			if reason == "" {
				reason = "not_connected"
			}
			return "", reason
		}
		return tok, ""
	}
	sec, err := deps.Store.GetUserSecret(ctx, uid, connectorID)
	if err != nil || sec == nil || sec.Kind != "connector" || sec.EncryptedAccessToken == nil || *sec.EncryptedAccessToken == "" {
		return "", "not_connected"
	}
	tok := *sec.EncryptedAccessToken
	if deps.Decrypt != nil {
		plain, err := deps.Decrypt(ctx, tok)
		if err != nil {
			return "", "reauth_required"
		}
		return plain, ""
	}
	return tok, ""
}
