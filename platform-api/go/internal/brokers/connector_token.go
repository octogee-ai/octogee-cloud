package brokers

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	workspaceSlugRe    = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	projectIDRe        = regexp.MustCompile(`^[a-z0-9]{1,16}$`)
	vaultIDRe          = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	obsidianSyncHostRe = regexp.MustCompile(`^(?:[a-z0-9-]+\.)+obsidian\.md$`)
	encryptionKeyRe    = regexp.MustCompile(`^[A-Za-z0-9+/]{43}=$`)
	remoteVaultLineRe  = regexp.MustCompile(`^\s{2}([A-Za-z0-9_-]{1,128})\s+"(.+)"\s+\(([^()]*)\)$`)

	tokenBrokerableConnectors            = map[string]bool{"github": true}
	agentRuntimeMaterializableConnectors = map[string]bool{"github": true, "vercel": true, "netlify": true, "cloudflare": true, "npm": true, "gemini": true}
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
		if m == nil || jstext.Length(m[2]) > 200 {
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
	if raw == "" || jstext.Length(raw) > 32000 {
		return nil, errors.New("stored obsidian connection is invalid")
	}
	var cfg ObsidianConnectionConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, err
	}
	if cfg.SchemaVersion != 1 || !vaultIDRe.MatchString(cfg.VaultID) || cfg.VaultName == "" || jstext.Length(cfg.VaultName) > 200 || cfg.HeadlessConfig == nil {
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
		encSalt == "" || jstext.Length(encSalt) > 512 || conflict != "merge" {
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
	ListOperationsForUID(context.Context, string, string, []string) ([]platformstate.OperationRecord, error)
	ListProjectsByOwner(context.Context, string) ([]platformstate.WorkspaceProject, error)
	ListProjectMembers(context.Context, string, string, string) ([]platformstate.WorkspaceProjectMember, error)
	GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error)
	GetFleetRegistry(ctx context.Context, gatewayID string) (*platformstate.FleetRegistryRecord, error)
	GetAssignment(ctx context.Context, gatewayID, uid string) (*platformstate.GatewayAssignment, error)
	GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error)
	GetWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string) (*platformstate.WorkspaceProject, error)
}

type ConnectorTokenBrokerDeps struct {
	Store          ConnectorTokenBrokerStore
	ReadFreshToken func(ctx context.Context, uid, connectorID string) (string, string, error)

	ObsidianRunner ObsidianCommandRunner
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

		authorize := func() (cloneRepo, bool) {
			return connectorAuthorized(r.Context(), deps.Store, bound, uid, connectorID, accessKind, accessObj)
		}
		repo, authorized := authorize()
		if !authorized {
			server.WriteError(w, 403, "forbidden")
			return
		}
		tok, reason := readConnectorAccessToken(r.Context(), deps, uid, connectorID)
		if tok == "" {
			status := 404
			if reason == "reauth_required" {
				status = 409
			}
			if reason == "connector_refresh_failed" {
				status = 503
			}
			server.WriteError(w, status, reason)
			return
		}
		response := map[string]any{"accessToken": tok}
		if accessKind == "project-clone" {
			if current, valid := authorize(); !valid || current != repo {
				server.WriteError(w, 403, "forbidden")
				return
			}
			response["repository"] = repo
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, 200, response)
	}

	mux.HandleFunc("POST /access-token", handleRequest)
	mux.HandleFunc("POST /github-project-clone-access", handleRequest)
	return mux
}

func readConnectorAccessToken(ctx context.Context, deps ConnectorTokenBrokerDeps, uid, connectorID string) (string, string) {
	if deps.ReadFreshToken == nil {
		return "", "connector_refresh_failed"
	}
	value, reason, err := deps.ReadFreshToken(ctx, uid, connectorID)
	if err != nil {
		return "", "connector_refresh_failed"
	}
	if value == "" && reason == "" {
		reason = "not_connected"
	}
	return value, reason
}
