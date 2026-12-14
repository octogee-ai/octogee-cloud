package hosts

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"time"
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
		snippet := string(data)
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		if IsIdempotentMattermostError(string(data)) {
			c.log(fmt.Sprintf("[mattermost] API %d (idempotent): %s", resp.StatusCode, snippet))
		} else {
			c.log(fmt.Sprintf("[mattermost] API %d: %s", resp.StatusCode, snippet))
		}
		return nil, nil
	}
	if len(data) == 0 {
		return map[string]any{}, nil
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, nil
	}
	return out, nil
}

func (c *MattermostChatHost) strictJSON(ctx context.Context, method, path string, body any) (any, error) {
	resp, data, err := c.rawFetch(ctx, method, path, body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := string(data)
		if len(snippet) > 200 {
			snippet = snippet[:200]
		}
		return nil, fmt.Errorf("mm %s %s failed: %d %s", method, strings.Split(path, "?")[0], resp.StatusCode, snippet)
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

func (c *MattermostChatHost) EnsureTeam(ctx context.Context, spec ChannelTeamSpec) (map[string]any, error) {
	teamType := "O"
	if spec.InviteOnly {
		teamType = "I"
	}
	team, err := c.callJSON(ctx, http.MethodPost, "/teams", map[string]any{
		"name":         spec.Name,
		"display_name": spec.DisplayName,
		"type":         teamType,
	})
	if err != nil {
		return nil, err
	}
	if team != nil {
		return team, nil
	}
	return c.callJSON(ctx, http.MethodGet, "/teams/name/"+url.PathEscape(spec.Name), nil)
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
	if err != nil {
		return nil, err
	}
	if user != nil {
		return user, nil
	}
	user, err = c.callJSON(ctx, http.MethodGet, "/users/username/"+url.PathEscape(spec.Username), nil)
	if err != nil || user != nil {
		return user, err
	}
	user, err = c.callJSON(ctx, http.MethodGet, "/users/email/"+url.PathEscape(spec.Email), nil)
	if err != nil || user == nil {
		return user, err
	}
	uid, _ := user["id"].(string)
	if delAt, ok := user["delete_at"].(float64); ok && delAt > 0 && uid != "" {
		_, _ = c.callJSON(ctx, http.MethodPut, "/users/"+url.PathEscape(uid)+"/active", map[string]any{"active": true})
	}
	if uid != "" {
		_, _ = c.callJSON(ctx, http.MethodPut, "/users/"+url.PathEscape(uid)+"/patch", map[string]any{
			"username":   spec.Username,
			"first_name": spec.FirstName,
			"last_name":  spec.LastName,
		})
	}
	return user, nil
}

func (c *MattermostChatHost) EnsureBot(ctx context.Context, spec ChannelBotSpec) (map[string]any, error) {
	created, err := c.callJSON(ctx, http.MethodPost, "/bots", map[string]any{
		"username":     spec.Username,
		"display_name": spec.DisplayName,
		"description":  spec.Description,
	})
	if err != nil {
		return nil, err
	}
	if created != nil {
		if userID, ok := created["user_id"].(string); ok && userID != "" {
			created["id"] = userID
			return created, nil
		}
	}
	return c.callJSON(ctx, http.MethodGet, "/users/username/"+url.PathEscape(spec.Username), nil)
}

func (c *MattermostChatHost) EnsureChannel(ctx context.Context, spec ChannelSpec) (map[string]any, error) {
	chType := "O"
	if spec.Private {
		chType = "P"
	}
	ch, err := c.callJSON(ctx, http.MethodPost, "/channels", map[string]any{
		"team_id":      spec.TeamID,
		"name":         spec.Name,
		"display_name": spec.DisplayName,
		"type":         chType,
		"purpose":      spec.Purpose,
	})
	if err != nil {
		return nil, err
	}
	if ch != nil {
		return ch, nil
	}
	ch, err = c.callJSON(ctx, http.MethodGet, "/teams/"+url.PathEscape(spec.TeamID)+"/channels/name/"+url.PathEscape(spec.Name), nil)
	if err != nil || ch != nil {
		return ch, err
	}
	archived, err := c.callJSON(ctx, http.MethodGet, "/teams/"+url.PathEscape(spec.TeamID)+"/channels/name/"+url.PathEscape(spec.Name)+"?include_deleted=true", nil)
	if err != nil || archived == nil {
		return nil, err
	}
	if name, _ := archived["name"].(string); name == spec.Name {
		if delAt, ok := archived["delete_at"].(float64); ok && delAt > 0 {
			if id, ok := archived["id"].(string); ok && id != "" {
				return c.callJSON(ctx, http.MethodPost, "/channels/"+url.PathEscape(id)+"/restore", nil)
			}
		}
	}
	return nil, nil
}

func (c *MattermostChatHost) FindUser(ctx context.Context, username string) (map[string]any, error) {
	return c.callJSON(ctx, http.MethodGet, "/users/username/"+url.PathEscape(username), nil)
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

func (c *MattermostChatHost) IssueToken(ctx context.Context, userID, description string) (string, error) {
	res, err := c.callJSON(ctx, http.MethodPost, "/users/"+url.PathEscape(userID)+"/tokens", map[string]any{"description": description})
	if err != nil || res == nil {
		return "", err
	}
	tok, _ := res["token"].(string)
	return tok, nil
}

func (c *MattermostChatHost) RevokeTokens(ctx context.Context, userID, description string) ([]string, error) {
	resp, data, err := c.rawFetch(ctx, http.MethodGet, "/users/"+url.PathEscape(userID)+"/tokens", nil)
	if err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, err
	}
	var tokens []struct {
		ID          string `json:"id"`
		Description string `json:"description"`
	}
	if err := json.Unmarshal(data, &tokens); err != nil {
		return nil, nil
	}
	var revoked []string
	for _, t := range tokens {
		if t.Description != description || t.ID == "" {
			continue
		}
		res, err := c.callJSON(ctx, http.MethodPost, "/users/tokens/revoke", map[string]any{"token_id": t.ID})
		if err == nil && res != nil {
			revoked = append(revoked, t.ID)
		}
	}
	return revoked, nil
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
	for _, uid := range spec.UserIDs {
		if err := c.tolerantDelete(ctx, "/users/"+url.PathEscape(uid)+"?permanent=true", "user "+uid); err != nil {
			return err
		}
	}
	if spec.TeamID != "" {
		if err := c.tolerantDelete(ctx, "/teams/"+url.PathEscape(spec.TeamID)+"?permanent=true", "team "+spec.TeamID); err != nil {
			return err
		}
	}
	return nil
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
