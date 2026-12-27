package hosts

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/internal/jstext"
)

const (
	undeletableDefaultChannel = "api.channel.delete_channel.cannot.app_error"
	idempotentChannelExists   = `"id":"store.sql_channel.save_channel.exists.app_error"`
	mmTeamPageSize            = 200
	maxHostResponseBytes      = 4 << 20
)

type ChannelTeamSpec struct {
	Name        string
	DisplayName string
	InviteOnly  bool
}

type ChannelUserSpec struct {
	Username  string
	Email     string
	FirstName string
	LastName  string
	Nickname  string
}

type ChannelBotSpec struct {
	Username    string
	DisplayName string
	Description string
}

type ChannelSpec struct {
	TeamID      string
	Name        string
	DisplayName string
	Purpose     string
	Private     bool
}

type ChannelCommandSpec struct {
	TeamID                  string
	Trigger                 string
	URL                     string
	DisplayName             string
	Description             string
	AutocompleteDescription string
}

type ChannelEraseSpec struct {
	TeamID      string
	OwnerUserID string
	ChannelIDs  []string
	UserIDs     []string
}

// ProjectAgentUsername names the chat account of a project's agent.
func ProjectAgentUsername(workspaceSlug, projectSlug string) string {
	return workspaceSlug + "-proj-" + projectSlug + "-coach"
}

const maxChatUsername = 64

// ProjectAgentDescription marks the bots that an agent setup creates. Setups
// before December 13, 2026 wrote a longer one, which starts with
// olderProjectAgentDescription and names the workspace and the project.
const (
	ProjectAgentDescription      = "Project agent"
	olderProjectAgentDescription = "Octogee project agent for "
)

type ChatHostConfig struct {
	BaseURL    string
	AdminToken string
	HTTPClient *http.Client
	Log        func(string)
}

type MattermostChatHost struct {
	baseURL    string
	adminToken string
	httpClient *http.Client
	log        func(string)
}

func NewMattermostChatHost(cfg ChatHostConfig) *MattermostChatHost {
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{
			Timeout: 15 * time.Second,
			CheckRedirect: func(req *http.Request, _ []*http.Request) error {
				return fmt.Errorf("mattermost client refused redirect to %s", req.URL.Redacted())
			},
		}
	}
	logFn := cfg.Log
	if logFn == nil {
		logFn = func(string) {}
	}
	return &MattermostChatHost{
		baseURL:    strings.TrimRight(cfg.BaseURL, "/"),
		adminToken: cfg.AdminToken,
		httpClient: client,
		log:        logFn,
	}
}

func IsIdempotentMattermostError(body string) bool {
	return strings.Contains(body, idempotentChannelExists)
}

type ChatHostError struct {
	Method string
	Path   string
	Status int
	Detail string
}

func (e *ChatHostError) Error() string {
	return fmt.Sprintf("mm %s %s failed: %d %s", e.Method, e.Path, e.Status, e.Detail)
}

func (e *ChatHostError) Is(target error) bool {
	return target == ErrChatNotFound && e.Status == http.StatusNotFound
}

func chatHostError(method, path string, status int, data []byte) *ChatHostError {
	return &ChatHostError{Method: method, Path: strings.Split(path, "?")[0], Status: status, Detail: jstext.Truncate(string(data), 200)}
}

func (c *MattermostChatHost) rawFetch(ctx context.Context, method, path string, body any) (*http.Response, []byte, error) {
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, nil, err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+"/api/v4"+path, reader)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.adminToken)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxHostResponseBytes))
	if err != nil {
		return resp, nil, err
	}
	return resp, data, nil
}

func (c *MattermostChatHost) callJSON(ctx context.Context, method, endpoint string, body any) (map[string]any, error) {
	resp, data, err := c.rawFetch(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		refused := chatHostError(method, endpoint, resp.StatusCode, data)
		if IsIdempotentMattermostError(string(data)) {
			c.log(fmt.Sprintf("[mattermost] API %d (idempotent): %s", resp.StatusCode, refused.Detail))
		} else {
			c.log(fmt.Sprintf("[mattermost] API %d: %s", resp.StatusCode, refused.Detail))
		}
		return nil, refused
	}
	if len(data) == 0 {
		return map[string]any{}, nil
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf("mm %s %s returned an invalid answer: %w", method, strings.Split(endpoint, "?")[0], err)
	}
	return out, nil
}

func (c *MattermostChatHost) find(ctx context.Context, path string) (map[string]any, error) {
	found, err := c.callJSON(ctx, http.MethodGet, path, nil)
	if errors.Is(err, ErrChatNotFound) {
		return nil, nil
	}
	return found, err
}

func (c *MattermostChatHost) existing(ctx context.Context, refused error, path string) (map[string]any, error) {
	var answer *ChatHostError
	if !errors.As(refused, &answer) {
		return nil, refused
	}
	found, err := c.find(ctx, path)
	if err == nil && found == nil {
		return nil, refused
	}
	return found, err
}

func identified(kind string, entity map[string]any, err error) (map[string]any, error) {
	if err != nil {
		return nil, err
	}
	if id, _ := entity["id"].(string); id == "" {
		return nil, fmt.Errorf("mm %s answer has no id", kind)
	}
	return entity, nil
}

func (c *MattermostChatHost) strictJSON(ctx context.Context, method, path string, body any) (any, error) {
	resp, data, err := c.rawFetch(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, chatHostError(method, path, resp.StatusCode, data)
	}
	if resp.StatusCode == http.StatusNoContent || len(data) == 0 {
		return nil, nil
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func generateRandomPassword() string {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789!@#$%"
	var b strings.Builder
	b.Grow(24)
	max := big.NewInt(int64(len(chars)))
	for range 24 {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			b.WriteByte(chars[0])
			continue
		}
		b.WriteByte(chars[n.Int64()])
	}
	return b.String()
}

func (c *MattermostChatHost) FindTeamByName(ctx context.Context, name string) (map[string]any, error) {
	return c.find(ctx, "/teams/name/"+url.PathEscape(name))
}

func (c *MattermostChatHost) CreateTeam(ctx context.Context, spec ChannelTeamSpec) (map[string]any, error) {
	teamType := "O"
	if spec.InviteOnly {
		teamType = "I"
	}
	return c.callJSON(ctx, http.MethodPost, "/teams", map[string]any{
		"name":         spec.Name,
		"display_name": spec.DisplayName,
		"type":         teamType,
	})
}

func (c *MattermostChatHost) EnsureTeam(ctx context.Context, spec ChannelTeamSpec) (map[string]any, error) {
	team, err := c.CreateTeam(ctx, spec)
	if err != nil {
		team, err = c.existing(ctx, err, "/teams/name/"+url.PathEscape(spec.Name))
	}
	return identified("team", team, err)
}

func (c *MattermostChatHost) EnsureUser(ctx context.Context, spec ChannelUserSpec) (map[string]any, error) {
	user, err := c.callJSON(ctx, http.MethodPost, "/users", map[string]any{
		"email":      spec.Email,
		"username":   spec.Username,
		"password":   generateRandomPassword(),
		"first_name": spec.FirstName,
		"last_name":  spec.LastName,
		"nickname":   spec.Nickname,
		"roles":      "system_user",
	})
	if err == nil {
		return identified("user", user, nil)
	}
	refused := err
	if user, err = c.existing(ctx, refused, "/users/username/"+url.PathEscape(spec.Username)); err != refused {
		return identified("user", user, err)
	}
	user, err = c.existing(ctx, refused, "/users/email/"+url.PathEscape(spec.Email))
	if user, err = identified("user", user, err); err != nil {
		return nil, err
	}
	uid := user["id"].(string)
	if delAt, ok := user["delete_at"].(float64); ok && delAt > 0 {
		if _, err := c.callJSON(ctx, http.MethodPut, "/users/"+url.PathEscape(uid)+"/active", map[string]any{"active": true}); err != nil {
			return nil, err
		}
	}
	if _, err := c.callJSON(ctx, http.MethodPut, "/users/"+url.PathEscape(uid)+"/patch", map[string]any{
		"username":   spec.Username,
		"first_name": spec.FirstName,
		"last_name":  spec.LastName,
	}); err != nil {
		return nil, err
	}
	return user, nil
}

func (c *MattermostChatHost) EnsureBot(ctx context.Context, spec ChannelBotSpec) (map[string]any, error) {
	created, createErr := c.callJSON(ctx, http.MethodPost, "/bots", map[string]any{
		"username":     spec.Username,
		"display_name": spec.DisplayName,
		"description":  spec.Description,
	})
	if userID, _ := created["user_id"].(string); createErr == nil && userID != "" {
		created["id"] = userID
		return created, nil
	}
	existing, err := c.callJSON(ctx, http.MethodGet, "/users/username/"+url.PathEscape(spec.Username), nil)
	if err != nil {
		return nil, err
	}
	id, _ := existing["id"].(string)
	if id == "" {
		if createErr == nil {
			createErr = errors.New("no user_id returned")
		}
		return nil, fmt.Errorf("mm cannot create or adopt bot %s: %w", spec.Username, createErr)
	}
	if existing["is_bot"] != true {
		return nil, fmt.Errorf("mm username %s is taken by a user that is not a bot - refusing to adopt", spec.Username)
	}
	if deleteAt, _ := existing["delete_at"].(float64); deleteAt > 0 {
		if _, err := c.callJSON(ctx, http.MethodPut, "/users/"+url.PathEscape(id)+"/active", map[string]any{"active": true}); err != nil {
			return nil, err
		}
	}
	return existing, nil
}

var ErrChatChannelNameInUse = errors.New("mattermost channel name is in use")

func retiredChannelName(name string, nowMs int64) string {
	suffix := "-x" + strconv.FormatInt(nowMs/1000, 36)
	return name[:min(len(name), 64-len(suffix))] + suffix
}

func (c *MattermostChatHost) createPrivateChannel(ctx context.Context, teamID, name, displayName string) (string, error) {
	ch, err := c.callJSON(ctx, http.MethodPost, "/channels", map[string]any{
		"team_id":      teamID,
		"name":         name,
		"display_name": displayName,
		"type":         "P",
	})
	if err != nil {
		return "", err
	}
	id, _ := ch["id"].(string)
	if id == "" {
		return "", errors.New("mm returned no channel id")
	}
	return id, nil
}

func isChannelNameTaken(err error) bool {
	var refused *ChatHostError
	return errors.As(err, &refused) && refused.Status == http.StatusBadRequest && strings.Contains(refused.Detail, "save_channel.exists")
}

func (c *MattermostChatHost) releaseArchivedChannelName(ctx context.Context, teamID, name string, nowMs int64) (string, error) {
	existing, err := c.find(ctx, "/teams/"+url.PathEscape(teamID)+"/channels/name/"+url.PathEscape(name)+"?include_deleted=true")
	if err != nil {
		return "", err
	}
	if existing == nil {
		return "absent", nil
	}
	if deleteAt, _ := existing["delete_at"].(float64); deleteAt <= 0 {
		return "live", nil
	}
	id, _ := existing["id"].(string)
	path := "/channels/" + url.PathEscape(id)
	if _, err := c.callJSON(ctx, http.MethodPost, path+"/restore", nil); err != nil {
		return "", err
	}
	if _, err := c.callJSON(ctx, http.MethodPut, path+"/patch", map[string]any{"name": retiredChannelName(name, nowMs)}); err != nil {
		_, _ = c.callJSON(ctx, http.MethodDelete, path, nil)
		return "", err
	}
	if _, err := c.callJSON(ctx, http.MethodDelete, path, nil); err != nil {
		return "", err
	}
	return "released", nil
}

func (c *MattermostChatHost) CreateFreshPrivateChannel(ctx context.Context, teamID, name, displayName string) (string, error) {
	id, err := c.createPrivateChannel(ctx, teamID, name, displayName)
	if err == nil || !isChannelNameTaken(err) {
		return id, err
	}
	release, releaseErr := c.releaseArchivedChannelName(ctx, teamID, name, time.Now().UnixMilli())
	switch {
	case releaseErr != nil:
		return "", releaseErr
	case release == "live":
		return "", fmt.Errorf("%w: mattermost channel %s is already in use on team %s", ErrChatChannelNameInUse, name, teamID)
	case release == "absent":
		return "", err
	}
	return c.createPrivateChannel(ctx, teamID, name, displayName)
}

func (c *MattermostChatHost) FindChannelByName(ctx context.Context, teamID, name string) (map[string]any, error) {
	return c.find(ctx, "/teams/"+url.PathEscape(teamID)+"/channels/name/"+url.PathEscape(name))
}

func (c *MattermostChatHost) CreateChannel(ctx context.Context, spec ChannelSpec) (map[string]any, error) {
	chType := "O"
	if spec.Private {
		chType = "P"
	}
	return c.callJSON(ctx, http.MethodPost, "/channels", map[string]any{
		"team_id":      spec.TeamID,
		"name":         spec.Name,
		"display_name": spec.DisplayName,
		"type":         chType,
		"purpose":      spec.Purpose,
	})
}

func (c *MattermostChatHost) EnsureChannel(ctx context.Context, spec ChannelSpec) (map[string]any, error) {
	ch, err := c.CreateChannel(ctx, spec)
	if err == nil {
		return identified("channel", ch, nil)
	}
	refused := err
	path := "/teams/" + url.PathEscape(spec.TeamID) + "/channels/name/" + url.PathEscape(spec.Name)
	if ch, err = c.existing(ctx, refused, path); err != refused {
		return identified("channel", ch, err)
	}
	archived, err := c.existing(ctx, refused, path+"?include_deleted=true")
	if err != nil {
		return nil, err
	}
	name, _ := archived["name"].(string)
	id, _ := archived["id"].(string)
	delAt, _ := archived["delete_at"].(float64)
	if name != spec.Name || id == "" || delAt <= 0 {
		return nil, refused
	}
	ch, err = c.callJSON(ctx, http.MethodPost, "/channels/"+url.PathEscape(id)+"/restore", nil)
	return identified("channel", ch, err)
}

func (c *MattermostChatHost) FindUser(ctx context.Context, username string) (map[string]any, error) {
	return c.find(ctx, "/users/username/"+url.PathEscape(username))
}

func (c *MattermostChatHost) SetUserPassword(ctx context.Context, username, password string) error {
	user, err := c.FindUser(ctx, username)
	if err != nil {
		return err
	}
	if user == nil {
		return fmt.Errorf("mm user %s was not found", username)
	}
	uid, _ := user["id"].(string)
	_, err = c.strictJSON(ctx, http.MethodPut, "/users/"+url.PathEscape(uid)+"/password", map[string]any{"new_password": password})
	return err
}

func (c *MattermostChatHost) BlockSignIn(ctx context.Context, userID string) error {
	resp, data, err := c.rawFetch(ctx, http.MethodPut, "/users/"+url.PathEscape(userID)+"/active", map[string]any{"active": false})
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotFound {
		return nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("mm deactivate user %s failed: %d %s", userID, resp.StatusCode, string(data))
	}
	_, err = c.strictJSON(ctx, http.MethodPost, "/users/"+url.PathEscape(userID)+"/sessions/revoke/all", nil)
	return err
}

func (c *MattermostChatHost) AddTeamMember(ctx context.Context, teamID, userID, roles string) error {
	body := map[string]any{"team_id": teamID, "user_id": userID}
	if roles != "" {
		body["roles"] = roles
	}
	_, err := c.callJSON(ctx, http.MethodPost, "/teams/"+url.PathEscape(teamID)+"/members", body)
	return err
}

func (c *MattermostChatHost) AddChannelMember(ctx context.Context, channelID, userID string) error {
	_, err := c.callJSON(ctx, http.MethodPost, "/channels/"+url.PathEscape(channelID)+"/members", map[string]any{"user_id": userID})
	return err
}

func (c *MattermostChatHost) RemoveTeamMember(ctx context.Context, teamID, userID string) error {
	_, err := c.callJSON(ctx, http.MethodDelete, "/teams/"+url.PathEscape(teamID)+"/members/"+url.PathEscape(userID), nil)
	return err
}

func (c *MattermostChatHost) RemoveChannelMember(ctx context.Context, channelID, userID string) error {
	_, err := c.callJSON(ctx, http.MethodDelete, "/channels/"+url.PathEscape(channelID)+"/members/"+url.PathEscape(userID), nil)
	return err
}

func (c *MattermostChatHost) ArchiveChannelByID(ctx context.Context, channelID string) (string, error) {
	_, err := c.callJSON(ctx, http.MethodDelete, "/channels/"+url.PathEscape(channelID), nil)
	return channelID, err
}

// ChatToken is an issued access token. ID names it for RevokeToken.
type ChatToken struct{ ID, Token string }

func (c *MattermostChatHost) IssueToken(ctx context.Context, userID, description string) (ChatToken, error) {
	res, err := c.callJSON(ctx, http.MethodPost, "/users/"+url.PathEscape(userID)+"/tokens", map[string]any{"description": description})
	if err != nil {
		return ChatToken{}, err
	}
	var issued ChatToken
	issued.ID, _ = res["id"].(string)
	issued.Token, _ = res["token"].(string)
	if issued.ID == "" || issued.Token == "" {
		return ChatToken{}, fmt.Errorf("mm token answer has no id or no token")
	}
	return issued, nil
}

// TokenWorks reports whether the chat host still accepts this user's token.
func (c *MattermostChatHost) TokenWorks(ctx context.Context, userID, token string) (bool, error) {
	client := *c
	client.adminToken = token
	resp, data, err := client.rawFetch(ctx, http.MethodGet, "/users/me", nil)
	if err != nil || resp.StatusCode == http.StatusUnauthorized {
		return false, err
	}
	var user struct {
		ID string `json:"id"`
	}
	if resp.StatusCode != http.StatusOK || json.Unmarshal(data, &user) != nil {
		return false, fmt.Errorf("mm token check failed: %d", resp.StatusCode)
	}
	return user.ID == userID, nil
}

func (c *MattermostChatHost) RevokeToken(ctx context.Context, tokenID string) error {
	_, err := c.callJSON(ctx, http.MethodPost, "/users/tokens/revoke", map[string]any{"token_id": tokenID})
	return err
}

// TokenIDs lists the live tokens of a user that have one of the descriptions.
func (c *MattermostChatHost) TokenIDs(ctx context.Context, userID string, descriptions ...string) ([]string, error) {
	listed, err := c.strictJSON(ctx, http.MethodGet, "/users/"+url.PathEscape(userID)+"/tokens", nil)
	if err != nil {
		return nil, err
	}
	tokens, ok := listed.([]any)
	if !ok {
		return nil, fmt.Errorf("mm list tokens returned an invalid token list")
	}
	var ids []string
	for _, item := range tokens {
		t, _ := item.(map[string]any)
		description, _ := t["description"].(string)
		if id, _ := t["id"].(string); id != "" && slices.Contains(descriptions, description) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (c *MattermostChatHost) UserExists(ctx context.Context, userID string) (bool, error) {
	resp, data, err := c.rawFetch(ctx, http.MethodGet, "/users/"+url.PathEscape(userID), nil)
	if err != nil {
		return false, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("mm user lookup %s failed: %d %s", userID, resp.StatusCode, string(data))
	}
	return true, nil
}

// BotID returns the id of the bot with this username, or "" if there is none.
func (c *MattermostChatHost) BotID(ctx context.Context, username string) (string, error) {
	// Mattermost answers 400, not 404, for a name longer than it allows.
	if len(username) > maxChatUsername {
		return "", nil
	}
	resp, data, err := c.rawFetch(ctx, http.MethodGet, "/users/username/"+url.PathEscape(username), nil)
	if err != nil {
		return "", err
	}
	if resp.StatusCode == http.StatusNotFound {
		return "", nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("mm bot lookup %s failed: %d %s", username, resp.StatusCode, string(data))
	}
	var user struct {
		ID    string `json:"id"`
		IsBot bool   `json:"is_bot"`
	}
	if err := json.Unmarshal(data, &user); err != nil || user.ID == "" {
		return "", fmt.Errorf("mm bot lookup %s returned an invalid user", username)
	}
	if !user.IsBot {
		return "", nil
	}
	return user.ID, nil
}

// ProjectAgent returns the username of a bot, and whether an agent setup of
// this platform created it for the workspace. A bot can have an agent's username
// by chance, and two workspaces can have agents with the same one. Only the
// older description tells them apart.
func (c *MattermostChatHost) ProjectAgent(ctx context.Context, botID, workspaceSlug string) (username string, ours bool, err error) {
	bot, err := c.find(ctx, "/bots/"+url.PathEscape(botID)+"?include_deleted=true")
	if err != nil || bot == nil {
		return "", false, err
	}
	username, _ = bot["username"].(string)
	if description, _ := bot["description"].(string); description != ProjectAgentDescription {
		project, older := strings.CutPrefix(description, olderProjectAgentDescription+workspaceSlug+"/")
		if !older || username != ProjectAgentUsername(workspaceSlug, project) {
			return username, false, nil
		}
	}
	admin, err := c.callJSON(ctx, http.MethodGet, "/users/me", nil)
	if admin, err = identified("admin", admin, err); err != nil {
		return username, false, err
	}
	return username, bot["owner_id"] == admin["id"], nil
}

func (c *MattermostChatHost) tolerantDelete(ctx context.Context, path, label string) error {
	resp, data, err := c.rawFetch(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	return fmt.Errorf("mm %s failed: %d %s", label, resp.StatusCode, string(data))
}

func (c *MattermostChatHost) destroyChannel(ctx context.Context, channelID string) error {
	resp, data, err := c.rawFetch(ctx, http.MethodDelete, "/channels/"+url.PathEscape(channelID), nil)
	if err != nil {
		return err
	}
	if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
		return nil
	}
	if resp.StatusCode == http.StatusBadRequest && strings.Contains(string(data), undeletableDefaultChannel) {
		return nil
	}
	return fmt.Errorf("mm channel %s failed: %d %s", channelID, resp.StatusCode, string(data))
}

func (c *MattermostChatHost) Erase(ctx context.Context, spec ChannelEraseSpec) error {
	if spec.OwnerUserID != "" && spec.TeamID != "" {
		resp, data, err := c.rawFetch(ctx, http.MethodGet, "/users/"+url.PathEscape(spec.OwnerUserID)+"/teams/"+url.PathEscape(spec.TeamID)+"/channels", nil)
		if err != nil {
			return err
		}
		if resp.StatusCode != http.StatusNotFound {
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return fmt.Errorf("mm getUserChannels failed: %d %s", resp.StatusCode, string(data))
			}
			var channels []struct {
				ID     string `json:"id"`
				Type   string `json:"type"`
				TeamID string `json:"team_id"`
			}
			if err := json.Unmarshal(data, &channels); err != nil {
				return fmt.Errorf("mm getUserChannels returned an invalid channel list: %w", err)
			}
			for _, ch := range channels {
				if ch.Type == "D" || ch.Type == "G" {
					continue
				}
				if err := c.destroyChannel(ctx, ch.ID); err != nil {
					return err
				}
			}
		}
	}
	if spec.OwnerUserID != "" {
		if err := c.tolerantDelete(ctx, "/users/"+url.PathEscape(spec.OwnerUserID)+"?permanent=true", "user "+spec.OwnerUserID); err != nil {
			return err
		}
	}
	for _, chID := range spec.ChannelIDs {
		if err := c.destroyChannel(ctx, chID); err != nil {
			return err
		}
	}
	var failures []error
	for _, uid := range spec.UserIDs {
		failures = append(failures, c.tolerantDelete(ctx, "/users/"+url.PathEscape(uid)+"?permanent=true", "user "+uid))
	}
	if spec.TeamID != "" {
		failures = append(failures, c.tolerantDelete(ctx, "/teams/"+url.PathEscape(spec.TeamID)+"?permanent=true", "team "+spec.TeamID))
	}
	return errors.Join(failures...)
}

func (c *MattermostChatHost) ListTeamIDs(ctx context.Context) ([]string, error) {
	var ids []string
	for page := 0; ; page++ {
		raw, err := c.strictJSON(ctx, http.MethodGet, fmt.Sprintf("/teams?page=%d&per_page=%d", page, mmTeamPageSize), nil)
		if err != nil {
			return nil, err
		}
		list, ok := raw.([]any)
		if !ok {
			return nil, fmt.Errorf("mm list teams returned an invalid team list")
		}
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("mm list teams returned an invalid team")
			}
			id, ok := m["id"].(string)
			if !ok {
				return nil, fmt.Errorf("mm list teams returned an invalid team")
			}
			ids = append(ids, id)
		}
		if len(list) < mmTeamPageSize {
			return ids, nil
		}
	}
}

type mmCommand struct {
	ID      string `json:"id"`
	TeamID  string `json:"team_id"`
	Trigger string `json:"trigger"`
	URL     string `json:"url"`
	Method  string `json:"method"`
	Token   string `json:"token"`
}

func (c *MattermostChatHost) listTeamCommands(ctx context.Context, teamID string) ([]mmCommand, error) {
	resp, data, err := c.rawFetch(ctx, http.MethodGet, "/commands?team_id="+url.QueryEscape(teamID)+"&custom_only=true", nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("mm GET /commands failed: %d %s", resp.StatusCode, string(data))
	}
	var cmds []mmCommand
	if err := json.Unmarshal(data, &cmds); err != nil {
		return nil, fmt.Errorf("mm list commands returned an invalid command list: %w", err)
	}
	return cmds, nil
}

func (c *MattermostChatHost) EnsureCommand(ctx context.Context, spec ChannelCommandSpec) (string, error) {
	desired := map[string]any{
		"team_id":            spec.TeamID,
		"trigger":            spec.Trigger,
		"method":             "P",
		"url":                spec.URL,
		"display_name":       spec.DisplayName,
		"description":        spec.Description,
		"auto_complete":      true,
		"auto_complete_desc": spec.AutocompleteDescription,
		"auto_complete_hint": "",
	}
	cmds, err := c.listTeamCommands(ctx, spec.TeamID)
	if err != nil {
		return "", err
	}
	for _, cmd := range cmds {
		if cmd.Trigger == spec.Trigger {
			if cmd.URL == spec.URL && cmd.Method == "P" {
				return "present", nil
			}
			if _, err := c.strictJSON(ctx, http.MethodPut, "/commands/"+url.PathEscape(cmd.ID), desired); err != nil {
				return "", err
			}
			return "updated", nil
		}
	}
	if _, err := c.strictJSON(ctx, http.MethodPost, "/commands", desired); err != nil {
		return "", err
	}
	return "created", nil
}

func (c *MattermostChatHost) CommandTokenMatches(ctx context.Context, teamID, trigger, presentedToken string) (bool, error) {
	cmds, err := c.listTeamCommands(ctx, teamID)
	if err != nil {
		return false, err
	}
	presented := []byte(presentedToken)
	for _, cmd := range cmds {
		if cmd.Trigger == trigger && cmd.TeamID == teamID {
			expected := []byte(cmd.Token)
			if len(expected) == len(presented) && subtle.ConstantTimeCompare(expected, presented) == 1 {
				return true, nil
			}
		}
	}
	return false, nil
}

func (c *MattermostChatHost) EnsureChannelMember(ctx context.Context, channelID, userID string) (bool, error) {
	resp, _, err := c.rawFetch(ctx, http.MethodGet, "/channels/"+url.PathEscape(channelID)+"/members/"+url.PathEscape(userID), nil)
	if err != nil {
		return false, err
	}
	if resp.StatusCode == http.StatusNotFound {
		return false, c.AddChannelMember(ctx, channelID, userID)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("mattermost channel membership read failed: %d", resp.StatusCode)
	}
	return true, nil
}
