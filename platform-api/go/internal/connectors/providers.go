package connectors

import (
	"bytes"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/jstext"
	"golang.org/x/sync/errgroup"
)

const (
	maxProviderResponseBytes = 1 << 20
	googleUserInfoScope      = "https://www.googleapis.com/auth/userinfo.email"
	googleDriveFullScope     = "https://www.googleapis.com/auth/drive.readonly"
	googleRevocationURL      = "https://oauth2.googleapis.com/revoke"
	gcpReadOnlyScope         = "https://www.googleapis.com/auth/cloud-platform.read-only"
	defaultGoogleTokenURL    = "https://oauth2.googleapis.com/token"
)

var (
	azureTenantGUIDRe  = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	azureTenantDomRe   = regexp.MustCompile(`(?i)^([a-z0-9-]+\.)+[a-z]{2,}$`)
	obsidianVaultIDRe  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	obsidianSyncHostRe = regexp.MustCompile(`^(?:[a-z0-9-]+\.)+obsidian\.md$`)
	obsidianEncKeyRe   = regexp.MustCompile(`^[A-Za-z0-9+/]{43}=$`)
	obsidianRemoteRe   = regexp.MustCompile(`^\s{2}([A-Za-z0-9_-]{1,128})\s+"(.+)"\s+\(([^()]*)\)$`)
)

type CaptureField struct {
	Key         string
	Label       string
	Placeholder string
	Secret      bool
	Multiline   bool
}

type OAuthWebConfig struct {
	AuthorizeURL     string
	TokenURL         string
	RevocationURL    string
	ClientIDEnv      string
	ClientSecretEnv  string
	RedirectURIEnv   string
	PKCE             bool
	AccountHintParam string
	ExtraAuthParams  map[string]string
}

type DeviceFlowConfig struct {
	CodeURL     string
	TokenURL    string
	ClientIDEnv string
}

type ConnectorMeta struct {
	ID                         string
	DisplayName                string
	Family                     string
	CaptureMethods             []string
	Consumption                string
	Scopes                     []string
	AgentRuntimeMaterializable bool
	CaptureFields              []CaptureField
	Implemented                bool
}

type ConnectorDef struct {
	Meta         ConnectorMeta
	OAuth        *OAuthWebConfig
	Device       *DeviceFlowConfig
	HasDeepProbe bool
	HasFields    bool
	HasStored    bool
	HasRevoke    bool
}

type Identity struct {
	AccountLabel string `json:"accountLabel"`
}

type ProbeResult struct {
	Probe  string `json:"probe"`
	Detail string `json:"detail"`
}

type ProviderRequest struct {
	Action string            `json:"action"`
	ID     string            `json:"id"`
	Token  string            `json:"token,omitempty"`
	Fields map[string]string `json:"fields,omitempty"`
	Scopes []string          `json:"scopes"`
}

type ProviderResponse struct {
	AccountLabel string       `json:"accountLabel"`
	Probe        *ProbeResult `json:"probe,omitempty"`
}

type ObsidianCommandResult struct {
	Stdout string
	Stderr string
}

type ObsidianCommandRunner func(ctx context.Context, args []string, authToken string, timeout time.Duration) (ObsidianCommandResult, error)

type ObsidianRemoteVault struct {
	ID     string
	Name   string
	Region string
	Shared bool
}

type obsidianConnectionConfig struct {
	SchemaVersion  int            `json:"schemaVersion"`
	VaultID        string         `json:"vaultId"`
	VaultName      string         `json:"vaultName"`
	HeadlessConfig map[string]any `json:"headlessConfig"`
}

type ProviderClient struct {
	HTTPClient     *http.Client
	ObsidianRunner ObsidianCommandRunner
	Now            func() time.Time
}

var googleCapabilityOrder = []string{"calendar", "gmail", "drive", "tasks", "contacts"}

var googleCapabilityScopes = map[string]string{
	"calendar": "https://www.googleapis.com/auth/calendar.events",
	"gmail":    "https://www.googleapis.com/auth/gmail.modify",
	"drive":    "https://www.googleapis.com/auth/drive.file",
	"tasks":    "https://www.googleapis.com/auth/tasks",
	"contacts": "https://www.googleapis.com/auth/contacts.readonly",
}

var googleCapabilityProbes = map[string]struct{ name, url string }{
	"calendar": {name: "calendar.events", url: "https://www.googleapis.com/calendar/v3/calendars/primary/events?maxResults=1"},
	"gmail":    {name: "gmail.profile", url: "https://gmail.googleapis.com/gmail/v1/users/me/profile"},
	"drive":    {name: "drive.about", url: "https://www.googleapis.com/drive/v3/about?fields=user"},
	"tasks":    {name: "tasks.tasklists", url: "https://tasks.googleapis.com/tasks/v1/users/@me/lists?maxResults=1"},
	"contacts": {name: "people.connections", url: "https://people.googleapis.com/v1/people/me/connections?personFields=names&pageSize=1"},
}

var microsoftScopes = []string{
	"Files.Read.All",
	"Mail.Read",
	"Mail.Send",
	"Calendars.Read",
	"Calendars.ReadWrite",
	"User.Read",
	"offline_access",
}

var googleScopes = []string{
	googleCapabilityScopes["calendar"],
	googleCapabilityScopes["gmail"],
	googleCapabilityScopes["drive"],
	googleCapabilityScopes["tasks"],
	googleCapabilityScopes["contacts"],
	googleUserInfoScope,
}

var implementedOrder = []string{
	"github",
	"google",
	"microsoft",
	"vercel",
	"cloudflare",
	"gemini",
	"netlify",
	"npm",
	"docker",
	"aws",
	"gcp",
	"azure",
	"obsidian",
}

var connectorDefs = map[string]ConnectorDef{
	"github": {
		Meta: ConnectorMeta{
			ID:                         "github",
			DisplayName:                "GitHub",
			Family:                     "code-hosting",
			CaptureMethods:             []string{"oauth-web", "device", "pat"},
			Consumption:                "platform-read",
			Scopes:                     []string{"repo"},
			AgentRuntimeMaterializable: true,
			Implemented:                true,
		},
		OAuth: &OAuthWebConfig{
			AuthorizeURL:    "https://github.com/login/oauth/authorize",
			TokenURL:        "https://github.com/login/oauth/access_token",
			ClientIDEnv:     "GITHUB_CLIENT_ID",
			ClientSecretEnv: "GITHUB_CLIENT_SECRET",
			RedirectURIEnv:  "GITHUB_OAUTH_REDIRECT_URI",
		},
		Device: &DeviceFlowConfig{
			CodeURL:     "https://github.com/login/device/code",
			TokenURL:    "https://github.com/login/oauth/access_token",
			ClientIDEnv: "GITHUB_CLIENT_ID",
		},
	},
	"google": {
		Meta: ConnectorMeta{
			ID:             "google",
			DisplayName:    "Google",
			Family:         "productivity",
			CaptureMethods: []string{"oauth-web"},
			Consumption:    "agent-runtime",
			Scopes:         slices.Clone(googleScopes),
			Implemented:    true,
		},
		OAuth: &OAuthWebConfig{
			AuthorizeURL:     "https://accounts.google.com/o/oauth2/v2/auth",
			TokenURL:         defaultGoogleTokenURL,
			RevocationURL:    googleRevocationURL,
			ClientIDEnv:      "GOOGLE_CLIENT_ID",
			ClientSecretEnv:  "GOOGLE_CLIENT_SECRET",
			RedirectURIEnv:   "GOOGLE_OAUTH_REDIRECT_URI",
			PKCE:             true,
			AccountHintParam: "login_hint",
			ExtraAuthParams: map[string]string{
				"access_type":            "offline",
				"prompt":                 "consent",
				"include_granted_scopes": "true",
			},
		},
		HasDeepProbe: true,
	},
	"microsoft": {
		Meta: ConnectorMeta{
			ID:             "microsoft",
			DisplayName:    "Microsoft",
			Family:         "productivity",
			CaptureMethods: []string{"oauth-web"},
			Consumption:    "agent-runtime",
			Scopes:         slices.Clone(microsoftScopes),
			Implemented:    true,
		},
		OAuth: &OAuthWebConfig{
			AuthorizeURL:    "https://login.microsoftonline.com/common/oauth2/v2.0/authorize",
			TokenURL:        "https://login.microsoftonline.com/common/oauth2/v2.0/token",
			ClientIDEnv:     "MICROSOFT_CLIENT_ID",
			ClientSecretEnv: "MICROSOFT_CLIENT_SECRET",
			RedirectURIEnv:  "MICROSOFT_OAUTH_REDIRECT_URI",
			ExtraAuthParams: map[string]string{"prompt": "consent"},
		},
	},
	"vercel": {
		Meta: ConnectorMeta{
			ID:             "vercel",
			DisplayName:    "Vercel",
			Family:         "deploy-hosting",
			CaptureMethods: []string{"pat"},
			Consumption:    "agent-runtime",
			Scopes:         []string{},
			Implemented:    true,
		},
	},
	"cloudflare": {
		Meta: ConnectorMeta{
			ID:             "cloudflare",
			DisplayName:    "Cloudflare",
			Family:         "deploy-hosting",
			CaptureMethods: []string{"pat"},
			Consumption:    "agent-runtime",
			Scopes:         []string{},
			Implemented:    true,
		},
	},
	"gemini": {
		Meta: ConnectorMeta{
			ID:             "gemini",
			DisplayName:    "Google Gemini",
			Family:         "ai",
			CaptureMethods: []string{"pat"},
			Consumption:    "agent-runtime",
			Scopes:         []string{},
			Implemented:    true,
		},
	},
	"netlify": {
		Meta: ConnectorMeta{
			ID:             "netlify",
			DisplayName:    "Netlify",
			Family:         "deploy-hosting",
			CaptureMethods: []string{"pat"},
			Consumption:    "agent-runtime",
			Scopes:         []string{},
			Implemented:    true,
		},
	},
	"npm": {
		Meta: ConnectorMeta{
			ID:             "npm",
			DisplayName:    "npm",
			Family:         "registry",
			CaptureMethods: []string{"pat"},
			Consumption:    "agent-runtime",
			Scopes:         []string{},
			Implemented:    true,
		},
	},
	"docker": {
		Meta: ConnectorMeta{
			ID:             "docker",
			DisplayName:    "Docker / GHCR",
			Family:         "registry",
			CaptureMethods: []string{"fields"},
			Consumption:    "agent-runtime",
			Scopes:         []string{},
			CaptureFields: []CaptureField{
				{Key: "username", Label: "Docker Hub username", Placeholder: "your-dockerhub-username"},
				{Key: "token", Label: "Access token", Placeholder: "dckr_pat_…", Secret: true},
			},
			Implemented: true,
		},
		HasFields: true,
	},
	"aws": {
		Meta: ConnectorMeta{
			ID:             "aws",
			DisplayName:    "AWS",
			Family:         "cloud",
			CaptureMethods: []string{"fields"},
			Consumption:    "agent-runtime",
			Scopes:         []string{},
			CaptureFields: []CaptureField{
				{Key: "accessKeyId", Label: "Access key ID", Placeholder: "AKIA…"},
				{Key: "secretAccessKey", Label: "Secret access key", Secret: true},
			},
			Implemented: true,
		},
		HasFields: true,
	},
	"gcp": {
		Meta: ConnectorMeta{
			ID:             "gcp",
			DisplayName:    "Google Cloud",
			Family:         "cloud",
			CaptureMethods: []string{"fields"},
			Consumption:    "agent-runtime",
			Scopes:         []string{},
			CaptureFields: []CaptureField{
				{Key: "serviceAccountJson", Label: "Service account key (JSON)", Placeholder: "Paste the downloaded key file contents", Secret: true, Multiline: true},
			},
			Implemented: true,
		},
		HasFields: true,
	},
	"azure": {
		Meta: ConnectorMeta{
			ID:             "azure",
			DisplayName:    "Azure",
			Family:         "cloud",
			CaptureMethods: []string{"fields"},
			Consumption:    "agent-runtime",
			Scopes:         []string{},
			CaptureFields: []CaptureField{
				{Key: "tenantId", Label: "Directory (tenant) ID"},
				{Key: "clientId", Label: "Application (client) ID"},
				{Key: "clientSecret", Label: "Client secret", Secret: true},
			},
			Implemented: true,
		},
		HasFields: true,
	},
	"obsidian": {
		Meta: ConnectorMeta{
			ID:             "obsidian",
			DisplayName:    "Obsidian",
			Family:         "productivity",
			CaptureMethods: []string{"local-pairing"},
			Consumption:    "agent-runtime",
			Scopes:         []string{},
			Implemented:    true,
		},
		HasStored: true,
		HasRevoke: true,
	},
}

func GetConnector(id string) (ConnectorDef, bool) {
	def, ok := connectorDefs[id]
	return def, ok
}

func ListConnectors() []ConnectorDef {
	out := make([]ConnectorDef, 0, len(implementedOrder))
	for _, id := range implementedOrder {
		out = append(out, connectorDefs[id])
	}
	return out
}

func IsConnectorTokenBrokerable(id string) bool {
	def, ok := GetConnector(id)
	return ok && def.Meta.Consumption == "platform-read" && def.Meta.Family == "code-hosting"
}

func IsConnectorAgentRuntimeTokenMaterializable(id string) bool {
	def, ok := GetConnector(id)
	if !ok || def.Meta.Family == "productivity" {
		return false
	}
	if def.Meta.Consumption != "agent-runtime" && !def.Meta.AgentRuntimeMaterializable {
		return false
	}
	for _, m := range def.Meta.CaptureMethods {
		if m == "pat" || m == "oauth-web" || m == "device" {
			return true
		}
	}
	return false
}

func ConnectorRedirectURI(def ConnectorDef, getenv func(string) string) (string, error) {
	if def.OAuth == nil {
		return "", fmt.Errorf("Connector %s has no oauth-web config", def.Meta.ID)
	}
	if getenv != nil {
		if override := getenv(def.OAuth.RedirectURIEnv); override != "" {
			return override, nil
		}
		if base := getenv("API_PUBLIC_URL"); base != "" {
			return strings.TrimRight(base, "/") + "/api/connect/" + def.Meta.ID + "/callback", nil
		}
	}
	return "https://api.octogee.com/api/connect/" + def.Meta.ID + "/callback", nil
}

func GoogleCapabilityRequestScopes(capabilities string) []string {
	parts := strings.Split(capabilities, ",")
	for _, p := range parts {
		if _, ok := googleCapabilityScopes[p]; !ok {
			if len(parts) == 1 && capabilities == "drive-full" {
				return []string{googleCapabilityScopes["drive"], googleDriveFullScope, googleUserInfoScope}
			}
			return nil
		}
	}
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	for _, p := range parts {
		add(googleCapabilityScopes[p])
		add(googleUserInfoScope)
	}
	return out
}

func GoogleCapabilitiesFromScopes(granted []string) []string {
	set := make(map[string]bool, len(granted))
	for _, s := range granted {
		set[s] = true
	}
	var out []string
	for _, capName := range googleCapabilityOrder {
		if set[googleCapabilityScopes[capName]] {
			out = append(out, capName)
		}
	}
	return out
}

func (c ProviderClient) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{
		Timeout: 12 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (c ProviderClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c ProviderClient) Execute(ctx context.Context, req ProviderRequest) (ProviderResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, ok := GetConnector(req.ID); !ok {
		return ProviderResponse{}, errors.New("unknown connector")
	}
	var out ProviderResponse
	switch req.Action {
	case "revoke":
		if err := c.RevokeStoredFields(ctx, req.ID, req.Fields); err != nil {
			return ProviderResponse{}, err
		}
		return out, nil
	case "fields":
		id, err := c.ValidateFields(ctx, req.ID, req.Fields)
		if err != nil {
			return ProviderResponse{}, err
		}
		out.AccountLabel = id.AccountLabel
	case "stored":
		id, err := c.ValidateStoredFields(ctx, req.ID, req.Fields)
		if err != nil {
			return ProviderResponse{}, err
		}
		out.AccountLabel = id.AccountLabel
	case "verify", "identity":
		id, err := c.FetchIdentity(ctx, req.ID, req.Token)
		if err != nil {
			return ProviderResponse{}, err
		}
		out.AccountLabel = id.AccountLabel
		if req.Action == "verify" {
			probe, err := c.DeepProbe(ctx, req.ID, req.Token, req.Scopes)
			if err != nil {
				return ProviderResponse{}, err
			}
			out.Probe = probe
		}
	default:
		return ProviderResponse{}, errors.New("unknown action")
	}
	if req.Action != "revoke" && out.AccountLabel == "" {
		return ProviderResponse{}, errors.New("empty account label")
	}
	return out, nil
}

func (c ProviderClient) FetchIdentity(ctx context.Context, id, token string) (Identity, error) {
	switch id {
	case "github":
		var user struct {
			Login string `json:"login"`
		}
		err := c.doJSON(ctx, http.MethodGet, "https://api.github.com/user", map[string]string{
			"Authorization": "Bearer " + token,
			"Accept":        "application/vnd.github.v3+json",
			"User-Agent":    "octogee-connect",
		}, nil, &user)
		if err != nil {
			return Identity{}, err
		}
		if user.Login == "" {
			return Identity{}, errors.New("github identity response has no login")
		}
		return Identity{AccountLabel: user.Login}, nil
	case "google":
		var user struct {
			Email string `json:"email"`
		}
		err := c.doJSON(ctx, http.MethodGet, "https://www.googleapis.com/oauth2/v2/userinfo", map[string]string{
			"Authorization": "Bearer " + token,
		}, nil, &user)
		if err != nil {
			return Identity{}, err
		}
		if user.Email == "" {
			return Identity{}, errors.New("google identity response has no email")
		}
		return Identity{AccountLabel: user.Email}, nil
	case "microsoft":
		var user struct {
			Mail              string `json:"mail"`
			UserPrincipalName string `json:"userPrincipalName"`
		}
		err := c.doJSON(ctx, http.MethodGet, "https://graph.microsoft.com/v1.0/me", map[string]string{
			"Authorization": "Bearer " + token,
		}, nil, &user)
		if err != nil {
			return Identity{}, err
		}
		label := user.Mail
		if label == "" {
			label = user.UserPrincipalName
		}
		if label == "" {
			return Identity{}, errors.New("microsoft identity response has no mail or userPrincipalName")
		}
		return Identity{AccountLabel: label}, nil
	case "vercel":
		var out struct {
			User struct {
				Username string `json:"username"`
				Email    string `json:"email"`
			} `json:"user"`
		}
		err := c.doJSON(ctx, http.MethodGet, "https://api.vercel.com/v2/user", map[string]string{
			"Authorization": "Bearer " + token,
		}, nil, &out)
		if err != nil {
			return Identity{}, err
		}
		label := out.User.Username
		if label == "" {
			label = out.User.Email
		}
		if label == "" {
			return Identity{}, errors.New("vercel identity response has no username or email")
		}
		return Identity{AccountLabel: label}, nil
	case "cloudflare":
		var out struct {
			Success bool `json:"success"`
			Result  struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"result"`
		}
		err := c.doJSON(ctx, http.MethodGet, "https://api.cloudflare.com/client/v4/user/tokens/verify", map[string]string{
			"Authorization": "Bearer " + token,
		}, nil, &out)
		if err != nil {
			return Identity{}, err
		}
		if !out.Success || out.Result.Status != "active" {
			return Identity{}, errors.New("cloudflare token is not active")
		}
		tail := out.Result.ID
		runes := []rune(tail)
		if len(runes) > 6 {
			tail = string(runes[len(runes)-6:])
		}
		return Identity{AccountLabel: "token …" + tail}, nil
	case "gemini":
		var out struct {
			Models []json.RawMessage `json:"models"`
		}
		err := c.doJSON(ctx, http.MethodGet, "https://generativelanguage.googleapis.com/v1beta/models", map[string]string{
			"x-goog-api-key": token,
		}, nil, &out)
		if err != nil {
			return Identity{}, err
		}
		if len(out.Models) == 0 {
			return Identity{}, errors.New("gemini key check returned no models")
		}
		return Identity{AccountLabel: "AI Studio key"}, nil
	case "netlify":
		var user struct {
			Email    string `json:"email"`
			FullName string `json:"full_name"`
		}
		err := c.doJSON(ctx, http.MethodGet, "https://api.netlify.com/api/v1/user", map[string]string{
			"Authorization": "Bearer " + token,
		}, nil, &user)
		if err != nil {
			return Identity{}, err
		}
		label := user.Email
		if label == "" {
			label = user.FullName
		}
		if label == "" {
			return Identity{}, errors.New("netlify identity response has no email or name")
		}
		return Identity{AccountLabel: label}, nil
	case "npm":
		var out struct {
			Username string `json:"username"`
		}
		err := c.doJSON(ctx, http.MethodGet, "https://registry.npmjs.org/-/whoami", map[string]string{
			"Authorization": "Bearer " + token,
		}, nil, &out)
		if err != nil {
			return Identity{}, err
		}
		if out.Username == "" {
			return Identity{}, errors.New("npm whoami returned no username")
		}
		return Identity{AccountLabel: out.Username}, nil
	case "obsidian":
		vaults, err := c.listObsidianVaults(ctx, token)
		if err != nil {
			return Identity{}, err
		}
		suffix := "s"
		if len(vaults) == 1 {
			suffix = ""
		}
		return Identity{AccountLabel: fmt.Sprintf("%d vault%s", len(vaults), suffix)}, nil
	case "docker", "aws", "gcp", "azure":
		return Identity{}, fmt.Errorf("%s uses fields, not a bare token", id)
	default:
		return Identity{}, errors.New("unknown connector")
	}
}

func (c ProviderClient) DeepProbe(ctx context.Context, id, token string, grantedScopes []string) (*ProbeResult, error) {
	if id != "google" {
		return nil, nil
	}
	capabilities := GoogleCapabilitiesFromScopes(grantedScopes)
	if len(capabilities) == 0 {
		return &ProbeResult{Probe: "identity", Detail: "no capability scopes granted"}, nil
	}
	g, gctx := errgroup.WithContext(ctx)
	probeNames := make([]string, len(capabilities))
	for i, capName := range capabilities {
		probe := googleCapabilityProbes[capName]
		probeNames[i] = probe.name
		g.Go(func() error {
			req, err := http.NewRequestWithContext(gctx, http.MethodGet, probe.url, nil)
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "Bearer "+token)
			resp, err := c.httpClient().Do(req)
			if err != nil {
				return err
			}
			defer resp.Body.Close()
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return fmt.Errorf("google %s probe failed: %d", probe.name, resp.StatusCode)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	return &ProbeResult{
		Probe:  strings.Join(probeNames, "+"),
		Detail: strings.Join(capabilities, ", "),
	}, nil
}

func (c ProviderClient) ValidateFields(ctx context.Context, id string, fields map[string]string) (Identity, error) {
	switch id {
	case "docker":
		payload, err := json.Marshal(map[string]string{
			"username": fields["username"],
			"password": fields["token"],
		})
		if err != nil {
			return Identity{}, err
		}
		var out struct {
			Token string `json:"token"`
		}
		err = c.doJSON(ctx, http.MethodPost, "https://hub.docker.com/v2/users/login", map[string]string{
			"Content-Type": "application/json",
		}, bytes.NewReader(payload), &out)
		if err != nil {
			return Identity{}, err
		}
		if out.Token == "" {
			return Identity{}, errors.New("docker hub login returned no session token")
		}
		return Identity{AccountLabel: fields["username"]}, nil
	case "aws":
		return c.validateAWSFields(ctx, fields)
	case "gcp":
		return c.validateGCPFields(ctx, fields)
	case "azure":
		return c.validateAzureFields(ctx, fields)
	default:
		return Identity{}, errors.New("fields capture not supported")
	}
}

func (c ProviderClient) ValidateStoredFields(ctx context.Context, id string, fields map[string]string) (Identity, error) {
	if id == "obsidian" {
		cfg, err := parseObsidianConfig(fields["connection"])
		if err != nil {
			return Identity{}, err
		}
		vaults, err := c.listObsidianVaults(ctx, fields["authToken"])
		if err != nil {
			return Identity{}, err
		}
		for _, v := range vaults {
			if v.ID == cfg.VaultID {
				return Identity{AccountLabel: cfg.VaultName}, nil
			}
		}
		return Identity{}, errors.New("the connected vault is no longer available")
	}
	return c.ValidateFields(ctx, id, fields)
}

func (c ProviderClient) RevokeStoredFields(ctx context.Context, id string, fields map[string]string) error {
	if id != "obsidian" {
		return nil
	}
	authToken := fields["authToken"]
	if authToken == "" || len(authToken) > 4096 {
		return errors.New("stored obsidian auth token is invalid")
	}
	if c.ObsidianRunner == nil {
		return errors.New("obsidian runner unavailable")
	}
	_, err := c.ObsidianRunner(ctx, []string{"logout"}, authToken, 30*time.Second)
	return err
}

func (c ProviderClient) doJSON(ctx context.Context, method, endpoint string, headers map[string]string, body io.Reader, out any) error {
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := c.httpClient().Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("provider returned %d", resp.StatusCode)
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, maxProviderResponseBytes)).Decode(out)
}

func (c ProviderClient) validateAWSFields(ctx context.Context, fields map[string]string) (Identity, error) {
	accessKeyID := fields["accessKeyId"]
	secretAccessKey := fields["secretAccessKey"]
	if accessKeyID == "" || secretAccessKey == "" {
		return Identity{}, errors.New("missing aws credentials")
	}
	const (
		stsEndpoint = "https://sts.us-east-1.amazonaws.com/"
		stsBody     = "Action=GetCallerIdentity&Version=2011-06-15"
		contentType = "application/x-www-form-urlencoded; charset=utf-8"
		region      = "us-east-1"
		service     = "sts"
	)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, stsEndpoint, strings.NewReader(stsBody))
	if err != nil {
		return Identity{}, err
	}
	now := c.now().UTC()
	timestamp := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("X-Amz-Date", timestamp)

	payloadSum := sha256.Sum256([]byte(stsBody))
	payloadHex := hex.EncodeToString(payloadSum[:])
	canonicalHeaders := fmt.Sprintf("content-type:%s\nhost:%s\nx-amz-date:%s\n", contentType, req.URL.Host, timestamp)
	signedHeaders := "content-type;host;x-amz-date"
	canonicalRequest := strings.Join([]string{
		http.MethodPost,
		"/",
		"",
		canonicalHeaders,
		signedHeaders,
		payloadHex,
	}, "\n")
	reqSum := sha256.Sum256([]byte(canonicalRequest))
	scope := dateStamp + "/" + region + "/" + service + "/aws4_request"
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		timestamp,
		scope,
		hex.EncodeToString(reqSum[:]),
	}, "\n")
	kDate := hmacSHA256Bytes([]byte("AWS4"+secretAccessKey), dateStamp)
	kRegion := hmacSHA256Bytes(kDate, region)
	kService := hmacSHA256Bytes(kRegion, service)
	kSigning := hmacSHA256Bytes(kService, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256Bytes(kSigning, stringToSign))
	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s", accessKeyID, scope, signedHeaders, signature))

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return Identity{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Identity{}, fmt.Errorf("aws sts returned %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxProviderResponseBytes))
	if err != nil {
		return Identity{}, err
	}
	var parsed struct {
		Result struct {
			Arn     string `xml:"Arn"`
			Account string `xml:"Account"`
		} `xml:"GetCallerIdentityResult"`
	}
	if err := xml.Unmarshal(raw, &parsed); err != nil {
		return Identity{}, err
	}
	if parsed.Result.Arn == "" || parsed.Result.Account == "" {
		return Identity{}, errors.New("aws get caller identity returned no identity")
	}
	principal := parsed.Result.Arn
	if idx := strings.LastIndex(principal, "/"); idx >= 0 {
		principal = principal[idx+1:]
	}
	return Identity{AccountLabel: parsed.Result.Account + " · " + principal}, nil
}

func hmacSHA256Bytes(key []byte, data string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(data))
	return mac.Sum(nil)
}

func (c ProviderClient) validateGCPFields(ctx context.Context, fields map[string]string) (Identity, error) {
	var parsed struct {
		Type        string `json:"type"`
		ClientEmail string `json:"client_email"`
		PrivateKey  string `json:"private_key"`
		TokenURI    string `json:"token_uri"`
	}
	if err := json.Unmarshal([]byte(fields["serviceAccountJson"]), &parsed); err != nil {
		return Identity{}, errors.New("service account key is not valid JSON")
	}
	if parsed.Type != "service_account" || parsed.ClientEmail == "" {
		return Identity{}, errors.New("not a service-account key file")
	}
	if parsed.PrivateKey == "" {
		return Identity{}, errors.New("missing service account private_key")
	}
	block, _ := pem.Decode([]byte(parsed.PrivateKey))
	if block == nil {
		return Identity{}, errors.New("service account private_key is not valid PEM")
	}
	var rsaKey *rsa.PrivateKey
	if k8, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		var ok bool
		rsaKey, ok = k8.(*rsa.PrivateKey)
		if !ok {
			return Identity{}, errors.New("service account private_key must be RSA")
		}
	} else if k1, err1 := x509.ParsePKCS1PrivateKey(block.Bytes); err1 == nil {
		rsaKey = k1
	} else {
		return Identity{}, errors.New("service account private_key could not be parsed")
	}
	tokenURI := parsed.TokenURI
	if tokenURI == "" {
		tokenURI = defaultGoogleTokenURL
	}
	now := c.now()
	headerBytes, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	claimsBytes, _ := json.Marshal(map[string]any{
		"iss":   parsed.ClientEmail,
		"scope": gcpReadOnlyScope,
		"aud":   tokenURI,
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
	})
	signingInput := base64.RawURLEncoding.EncodeToString(headerBytes) + "." + base64.RawURLEncoding.EncodeToString(claimsBytes)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, rsaKey, crypto.SHA256, digest[:])
	if err != nil {
		return Identity{}, err
	}
	assertion := signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
	form := url.Values{
		"grant_type": {"urn:ietf:params:oauth:grant-type:jwt-bearer"},
		"assertion":  {assertion},
	}
	var tokenResp struct {
		AccessToken string `json:"access_token"`
	}
	err = c.doJSON(ctx, http.MethodPost, tokenURI, map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	}, strings.NewReader(form.Encode()), &tokenResp)
	if err != nil {
		return Identity{}, err
	}
	if tokenResp.AccessToken == "" {
		return Identity{}, errors.New("service-account key could not mint an access token")
	}
	return Identity{AccountLabel: parsed.ClientEmail}, nil
}

func (c ProviderClient) validateAzureFields(ctx context.Context, fields map[string]string) (Identity, error) {
	tenantID := fields["tenantId"]
	if !azureTenantGUIDRe.MatchString(tenantID) && !azureTenantDomRe.MatchString(tenantID) {
		return Identity{}, errors.New("tenant id does not look like a tenant GUID or domain")
	}
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {fields["clientId"]},
		"client_secret": {fields["clientSecret"]},
		"scope":         {"https://management.azure.com/.default"},
	}
	endpoint := "https://login.microsoftonline.com/" + url.PathEscape(tenantID) + "/oauth2/v2.0/token"
	var out struct {
		AccessToken string `json:"access_token"`
	}
	err := c.doJSON(ctx, http.MethodPost, endpoint, map[string]string{
		"Content-Type": "application/x-www-form-urlencoded",
	}, strings.NewReader(form.Encode()), &out)
	if err != nil {
		return Identity{}, err
	}
	if out.AccessToken == "" {
		return Identity{}, errors.New("azure returned no access token")
	}
	prefix := fields["clientId"]
	runes := []rune(prefix)
	if len(runes) > 8 {
		prefix = string(runes[:8])
	}
	return Identity{AccountLabel: "app " + prefix + "…"}, nil
}

func (c ProviderClient) listObsidianVaults(ctx context.Context, rawToken string) ([]ObsidianRemoteVault, error) {
	token := strings.TrimSpace(rawToken)
	if token == "" || len(token) > 4096 {
		return nil, errors.New("obsidian auth token is invalid")
	}
	if c.ObsidianRunner == nil {
		return nil, errors.New("obsidian runner unavailable")
	}
	res, err := c.ObsidianRunner(ctx, []string{"sync-list-remote"}, token, 120*time.Second)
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
		m := obsidianRemoteRe.FindStringSubmatch(line)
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

func parseObsidianConfig(raw string) (*obsidianConnectionConfig, error) {
	if raw == "" || jstext.Length(raw) > 32000 {
		return nil, errors.New("stored obsidian connection is invalid")
	}
	var cfg obsidianConnectionConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		return nil, err
	}
	if cfg.SchemaVersion != 1 || !obsidianVaultIDRe.MatchString(cfg.VaultID) || cfg.VaultName == "" || jstext.Length(cfg.VaultName) > 200 || cfg.HeadlessConfig == nil {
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
		(encVer != 2 && encVer != 3) || !obsidianEncKeyRe.MatchString(encKey) ||
		encSalt == "" || jstext.Length(encSalt) > 512 || conflict != "merge" {
		return nil, errors.New("stored obsidian headless config is invalid")
	}
	decodedKey, err := base64.StdEncoding.DecodeString(encKey)
	if err != nil || len(decodedKey) != 32 {
		return nil, errors.New("stored obsidian encryption key is invalid")
	}
	return &cfg, nil
}
