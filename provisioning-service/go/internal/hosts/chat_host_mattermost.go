package hosts

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/placeholderemail"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
)

const (
	AvatarMaxBytes             = 5 * 1024 * 1024
	undeletableChannelError    = "api.channel.delete_channel.cannot.app_error"
	passwordCharacters         = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789!@#$%"
	defaultAgentBotDisplayName = "Octo"
	defaultAgentPATDescription = "Octogee coach agent (OpenClaw)"
	userPATDescription         = "Octogee workspace chat"
	controlUICommandTrigger    = "ui"
)

var defaultTeamChannelsToArchive = []string{"town-square", "off-topic", "general"}

type MattermostConfig struct {
	BaseURL           string
	AdminToken        string
	AdminUserID       string
	ControlCommandURL string
	Log               *logger.Logger
	HTTPClient        *http.Client
}

type MattermostChatHost struct {
	config MattermostConfig
	client *http.Client
}

func NewMattermostChatHost(cfg MattermostConfig) *MattermostChatHost {
	client := cfg.HTTPClient
	if client == nil {
		client = NewTunedHTTPClient(30 * time.Second)
	}
	return &MattermostChatHost{
		config: cfg,
		client: client,
	}
}

func GravatarURL(email string) string {
	sum := md5.Sum([]byte(strings.ToLower(strings.TrimSpace(email))))
	return fmt.Sprintf("https://gravatar.com/avatar/%s?d=identicon&s=200", hex.EncodeToString(sum[:]))
}

func generatePassword() (string, error) {
	var b strings.Builder
	b.Grow(24)
	max := big.NewInt(int64(len(passwordCharacters)))
	for i := 0; i < 24; i++ {
		n, err := rand.Int(rand.Reader, max)
		if err != nil {
			return "", err
		}
		b.WriteByte(passwordCharacters[n.Int64()])
	}
	return b.String(), nil
}

func accountEmail(input ChatUserInput) string {
	if input.Email != "" {
		return input.Email
	}
	return placeholderemail.PlaceholderEmail(input.UID)
}

func avatarSource(input ChatUserInput) string {
	if input.AvatarURL != nil && *input.AvatarURL != "" {
		return *input.AvatarURL
	}
	if input.Email != "" && !placeholderemail.IsPlaceholderEmail(input.Email) {
		return GravatarURL(input.Email)
	}
	return ""
}

func mmErrorID(jsonBody any) string {
	m, ok := jsonBody.(map[string]any)
	if !ok || m == nil {
		return ""
	}
	id, _ := m["id"].(string)
	return id
}

func mmFailure(operation string, resp HostResponse) *HostError {
	detail := ""
	if id := mmErrorID(resp.JSON); id != "" {
		detail = " (" + id + ")"
	}
	return NewHostError(HostErrorKindForStatus(resp.Status), fmt.Sprintf("%s: %d from chat host%s", operation, resp.Status, detail))
}

func isMMRecord(v any) (map[string]any, string, bool) {
	m, ok := v.(map[string]any)
	if !ok || m == nil {
		return nil, "", false
	}
	id, ok := m["id"].(string)
	if !ok || id == "" {
		return nil, "", false
	}
	return m, id, true
}

func isMMLive(m map[string]any) bool {
	v, ok := m["delete_at"]
	if !ok || v == nil {
		return true
	}
	num, ok := v.(float64)
	return !ok || num == 0
}

func (h *MattermostChatHost) send(ctx context.Context, operation, method, path string, body io.Reader, contentType string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, h.config.BaseURL+"/api/v4"+path, body)
	if err != nil {
		return nil, NewHostError(HostErrorTransient, fmt.Sprintf("%s: chat host unreachable", operation))
	}
	req.Header.Set("Authorization", "Bearer "+h.config.AdminToken)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := h.client.Do(req)
	if err != nil {
		return nil, NewHostError(HostErrorTransient, fmt.Sprintf("%s: chat host unreachable", operation))
	}
	return resp, nil
}

func (h *MattermostChatHost) request(ctx context.Context, operation, method, path string, payload any) (HostResponse, error) {
	var body io.Reader
	var contentType string
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return HostResponse{}, err
		}
		body = bytes.NewReader(raw)
		contentType = "application/json"
	}
	resp, err := h.send(ctx, operation, method, path, body, contentType)
	if err != nil {
		return HostResponse{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return HostResponse{Status: resp.StatusCode, JSON: nil}, nil
	}
	raw, _ := io.ReadAll(resp.Body)
	var parsed any
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &parsed)
	}
	return HostResponse{Status: resp.StatusCode, JSON: parsed}, nil
}

func (h *MattermostChatHost) expect(ctx context.Context, operation, method, path string, payload any) (any, error) {
	resp, err := h.request(ctx, operation, method, path, payload)
	if err != nil {
		return nil, err
	}
	if resp.Status >= 200 && resp.Status < 300 {
		return resp.JSON, nil
	}
	return nil, mmFailure(operation, resp)
}

func (h *MattermostChatHost) find(ctx context.Context, operation, path string) (map[string]any, string, error) {
	resp, err := h.request(ctx, operation, "GET", path, nil)
	if err != nil {
		return nil, "", err
	}
	if resp.Status == http.StatusNotFound {
		return nil, "", nil
	}
	if resp.Status != http.StatusOK {
		return nil, "", mmFailure(operation, resp)
	}
	rec, id, ok := isMMRecord(resp.JSON)
	if !ok {
		return nil, "", NewHostError(HostErrorTransient, fmt.Sprintf("%s: chat host returned an invalid record", operation))
	}
	return rec, id, nil
}

func createOrAdopt(
	operation string,
	create func() (HostResponse, error),
	adopt func() (map[string]any, string, error),
	extractCreated func(any) (map[string]any, string, bool),
) (map[string]any, string, bool, error) {
	resp, err := create()
	if err != nil {
		return nil, "", false, err
	}
	if resp.Status >= 200 && resp.Status < 300 {
		rec, id, ok := extractCreated(resp.JSON)
		if !ok {
			return nil, "", false, NewHostError(HostErrorTransient, fmt.Sprintf("%s: chat host returned an invalid record", operation))
		}
		return rec, id, true, nil
	}
	existing, id, adoptErr := adopt()
	if adoptErr != nil {
		return nil, "", false, adoptErr
	}
	if existing != nil {
		return existing, id, false, nil
	}
	return nil, "", false, mmFailure(operation, resp)
}

func readCapped(resp *http.Response, limit int64) ([]byte, bool) {
	if cl := resp.Header.Get("Content-Length"); cl != "" {
		if n, err := strconv.ParseInt(cl, 10, 64); err == nil && n > limit {
			return nil, false
		}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, false
	}
	if int64(len(data)) > limit {
		return nil, false
	}
	return data, true
}

func (h *MattermostChatHost) fetchAndUploadAvatar(ctx context.Context, userID, source string) string {
	parsed, err := url.Parse(source)
	if err != nil || parsed.Scheme != "https" {
		return "avatar fetch: the image source is not an https url"
	}
	req, err := http.NewRequestWithContext(ctx, "GET", source, nil)
	if err != nil {
		return fmt.Sprintf("avatar upload: %s", err.Error())
	}
	imgResp, err := h.client.Do(req)
	if err != nil {
		return fmt.Sprintf("avatar upload: %s", err.Error())
	}
	defer imgResp.Body.Close()
	if imgResp.StatusCode < 200 || imgResp.StatusCode >= 300 {
		return fmt.Sprintf("avatar fetch: %d from image source", imgResp.StatusCode)
	}
	data, ok := readCapped(imgResp, AvatarMaxBytes)
	if !ok {
		return fmt.Sprintf("avatar fetch: the image is larger than %d bytes", AvatarMaxBytes)
	}
	contentType := imgResp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "image/png"
	}
	ext := ".png"
	if strings.Contains(contentType, "jpeg") || strings.Contains(contentType, "jpg") {
		ext = ".jpg"
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	partHeader := make(textproto.MIMEHeader)
	partHeader.Set("Content-Disposition", fmt.Sprintf(`form-data; name="image"; filename="avatar%s"`, ext))
	partHeader.Set("Content-Type", contentType)
	part, err := mw.CreatePart(partHeader)
	if err != nil {
		return fmt.Sprintf("avatar upload: %s", err.Error())
	}
	if _, err := part.Write(data); err != nil {
		return fmt.Sprintf("avatar upload: %s", err.Error())
	}
	if err := mw.Close(); err != nil {
		return fmt.Sprintf("avatar upload: %s", err.Error())
	}
	uploaded, err := h.send(ctx, "upload avatar", "POST", fmt.Sprintf("/users/%s/image", userID), &buf, mw.FormDataContentType())
	if err != nil {
		return fmt.Sprintf("avatar upload: %s", err.Error())
	}
	defer uploaded.Body.Close()
	if uploaded.StatusCode < 200 || uploaded.StatusCode >= 300 {
		return fmt.Sprintf("avatar upload: %d from chat host", uploaded.StatusCode)
	}
	return ""
}

func (h *MattermostChatHost) uploadAvatar(ctx context.Context, userID string, input ChatUserInput) []string {
	source := avatarSource(input)
	if source == "" {
		return nil
	}
	warning := h.fetchAndUploadAvatar(ctx, userID, source)
	if warning == "" {
		return nil
	}
	if h.config.Log != nil {
		h.config.Log.Error("[provisioning] chat avatar upload failed", map[string]any{
			"uid":        input.UID,
			"chatUserId": userID,
			"warning":    warning,
		})
	}
	return []string{warning}
}

func (h *MattermostChatHost) findUserByName(ctx context.Context, username string) (map[string]any, string, error) {
	return h.find(ctx, "find chat user", "/users/username/"+url.PathEscape(username))
}

func (h *MattermostChatHost) adoptUserByEmail(ctx context.Context, input ChatUserInput) (map[string]any, string, error) {
	user, id, err := h.find(ctx, "find chat user by email", "/users/email/"+url.PathEscape(accountEmail(input)))
	if err != nil || user == nil {
		return nil, "", err
	}
	if !isMMLive(user) {
		if _, err := h.expect(ctx, "reactivate chat user", "PUT", fmt.Sprintf("/users/%s/active", id), map[string]any{"active": true}); err != nil {
			return nil, "", err
		}
	}
	if _, err := h.expect(ctx, "rename chat user", "PUT", fmt.Sprintf("/users/%s/patch", id), map[string]any{
		"username":   input.Slug,
		"first_name": input.DisplayName.First,
		"last_name":  input.DisplayName.Last,
	}); err != nil {
		return nil, "", err
	}
	if h.config.Log != nil {
		h.config.Log.Info("[provisioning] chat user adopted by email", map[string]any{
			"uid":        input.UID,
			"chatUserId": id,
		})
	}
	return user, id, nil
}

func (h *MattermostChatHost) EnsureUser(ctx context.Context, input ChatUserInput) (string, []string, error) {
	if input.KnownUserID != "" {
		if known, knownID, err := h.find(ctx, "find chat user", "/users/"+input.KnownUserID); err != nil {
			return "", nil, err
		} else if known != nil {
			return knownID, nil, nil
		}
	}
	if found, foundID, err := h.findUserByName(ctx, input.Slug); err != nil {
		return "", nil, err
	} else if found != nil {
		return foundID, nil, nil
	}

	pw, err := generatePassword()
	if err != nil {
		return "", nil, err
	}
	nickname := input.DisplayName.First
	if nickname == "" {
		nickname = input.Slug
	}
	_, userID, created, err := createOrAdopt(
		"create chat user",
		func() (HostResponse, error) {
			return h.request(ctx, "create chat user", "POST", "/users", map[string]any{
				"email":      accountEmail(input),
				"username":   input.Slug,
				"password":   pw,
				"first_name": input.DisplayName.First,
				"last_name":  input.DisplayName.Last,
				"nickname":   nickname,
				"roles":      "system_user",
			})
		},
		func() (map[string]any, string, error) {
			rec, id, err := h.findUserByName(ctx, input.Slug)
			if err != nil || rec != nil {
				return rec, id, err
			}
			return h.adoptUserByEmail(ctx, input)
		},
		isMMRecord,
	)
	if err != nil {
		return "", nil, err
	}
	if !created {
		return userID, nil, nil
	}
	warnings := h.uploadAvatar(ctx, userID, input)
	return userID, warnings, nil
}

func (h *MattermostChatHost) findTeam(ctx context.Context, input ChatTeamInput) (map[string]any, string, error) {
	if input.KnownTeamID != "" {
		if known, id, err := h.find(ctx, "find chat team", "/teams/"+input.KnownTeamID); err != nil {
			return nil, "", err
		} else if known != nil {
			return known, id, nil
		}
	}
	return h.find(ctx, "find chat team", "/teams/name/"+url.PathEscape(input.Slug))
}

func (h *MattermostChatHost) archiveDefaultChannel(ctx context.Context, teamID, name string) error {
	ch, chID, err := h.find(ctx, "find default channel", fmt.Sprintf("/teams/%s/channels/name/%s", teamID, name))
	if err != nil || ch == nil || !isMMLive(ch) {
		return err
	}
	resp, err := h.request(ctx, "archive default channel", "DELETE", "/channels/"+chID, nil)
	if err != nil {
		return err
	}
	if resp.Status >= 200 && resp.Status < 300 {
		if h.config.Log != nil {
			h.config.Log.Info("[provisioning] default chat channel archived", map[string]any{
				"teamId":  teamID,
				"channel": name,
			})
		}
		return nil
	}
	if resp.Status == http.StatusBadRequest && mmErrorID(resp.JSON) == undeletableChannelError {
		return nil
	}
	return mmFailure("archive default channel", resp)
}

func (h *MattermostChatHost) ensureControlCommand(ctx context.Context, teamID string) error {
	desired := map[string]any{
		"team_id":            teamID,
		"trigger":            controlUICommandTrigger,
		"method":             "P",
		"url":                h.config.ControlCommandURL,
		"display_name":       "Control UI",
		"description":        "Open the OpenClaw Control UI of your isolated gateway",
		"auto_complete":      true,
		"auto_complete_desc": "Get a one-time link to your OpenClaw Control UI (isolated gateways only)",
		"auto_complete_hint": "",
	}
	listedRaw, err := h.expect(ctx, "list chat commands", "GET", fmt.Sprintf("/commands?team_id=%s&custom_only=true", url.QueryEscape(teamID)), nil)
	if err != nil {
		return err
	}
	listed, ok := listedRaw.([]any)
	if !ok {
		return NewHostError(HostErrorTransient, "list chat commands: chat host returned an invalid list")
	}
	requiredFields := []string{"id", "team_id", "trigger", "url", "method", "token"}
	var existing map[string]any
	for _, entry := range listed {
		m, ok := entry.(map[string]any)
		if !ok || m == nil {
			continue
		}
		valid := true
		for _, f := range requiredFields {
			if _, ok := m[f].(string); !ok {
				valid = false
				break
			}
		}
		if valid && m["trigger"] == controlUICommandTrigger {
			existing = m
			break
		}
	}
	if existing == nil {
		_, err := h.expect(ctx, "create chat command", "POST", "/commands", desired)
		return err
	}
	if existing["url"] == h.config.ControlCommandURL && existing["method"] == "P" {
		return nil
	}
	merged := make(map[string]any, len(existing)+len(desired))
	for k, v := range existing {
		merged[k] = v
	}
	for k, v := range desired {
		merged[k] = v
	}
	_, err = h.expect(ctx, "update chat command", "PUT", fmt.Sprintf("/commands/%s", existing["id"].(string)), merged)
	return err
}

func (h *MattermostChatHost) EnsureTeam(ctx context.Context, input ChatTeamInput) (string, error) {
	team, teamID, err := h.findTeam(ctx, input)
	if err != nil {
		return "", err
	}
	if team == nil {
		_, teamID, _, err = createOrAdopt(
			"create chat team",
			func() (HostResponse, error) {
				return h.request(ctx, "create chat team", "POST", "/teams", map[string]any{
					"name":         input.Slug,
					"display_name": input.DisplayName,
					"type":         "I",
				})
			},
			func() (map[string]any, string, error) {
				noKnown := input
				noKnown.KnownTeamID = ""
				return h.findTeam(ctx, noKnown)
			},
			isMMRecord,
		)
		if err != nil {
			return "", err
		}
	}
	if _, err := h.expect(ctx, "add user to chat team", "POST", fmt.Sprintf("/teams/%s/members", teamID), map[string]any{
		"team_id": teamID,
		"user_id": input.UserID,
		"roles":   "team_user",
	}); err != nil {
		return "", err
	}
	for _, name := range defaultTeamChannelsToArchive {
		if err := h.archiveDefaultChannel(ctx, teamID, name); err != nil {
			return "", err
		}
	}
	if err := h.ensureControlCommand(ctx, teamID); err != nil {
		return "", err
	}
	return teamID, nil
}

func (h *MattermostChatHost) findChannel(ctx context.Context, teamID, name, knownID string) (map[string]any, string, error) {
	if knownID != "" {
		known, id, err := h.find(ctx, "find chat channel", "/channels/"+knownID)
		if err != nil {
			return nil, "", err
		}
		if known != nil && isMMLive(known) && known["team_id"] == teamID {
			return known, id, nil
		}
	}
	byName, id, err := h.find(ctx, "find chat channel", fmt.Sprintf("/teams/%s/channels/name/%s?include_deleted=true", teamID, name))
	if err != nil || byName == nil {
		return nil, "", err
	}
	if isMMLive(byName) {
		return byName, id, nil
	}
	restoredRaw, err := h.expect(ctx, "restore chat channel", "POST", fmt.Sprintf("/channels/%s/restore", id), nil)
	if err != nil {
		return nil, "", err
	}
	restored, restoredID, ok := isMMRecord(restoredRaw)
	if !ok {
		return nil, "", NewHostError(HostErrorTransient, "restore chat channel: chat host returned an invalid record")
	}
	if h.config.Log != nil {
		h.config.Log.Info("[provisioning] archived chat channel restored", map[string]any{
			"teamId":  teamID,
			"channel": name,
		})
	}
	return restored, restoredID, nil
}

func (h *MattermostChatHost) ensureChannel(ctx context.Context, input ChatChannelsInput, kind string) (string, error) {
	ownerLabel := input.OwnerFirstName
	if ownerLabel == "" {
		ownerLabel = input.Slug
	}
	var name, displayName, purpose, knownID string
	if kind == "coach" {
		name = input.Slug + "-coach"
		displayName = "Coach"
		purpose = ownerLabel + "'s private channel with their agent"
		knownID = input.KnownAgent
	} else {
		name = input.Slug + "-general"
		displayName = "General"
		purpose = ownerLabel + "'s workspace — general discussion"
		knownID = input.KnownGeneral
	}

	ch, chID, err := h.findChannel(ctx, input.TeamID, name, knownID)
	if err != nil {
		return "", err
	}
	if ch == nil {
		ch, chID, _, err = createOrAdopt(
			"create chat channel",
			func() (HostResponse, error) {
				return h.request(ctx, "create chat channel", "POST", "/channels", map[string]any{
					"team_id":      input.TeamID,
					"name":         name,
					"display_name": displayName,
					"type":         "P",
					"purpose":      purpose,
				})
			},
			func() (map[string]any, string, error) {
				return h.findChannel(ctx, input.TeamID, name, "")
			},
			isMMRecord,
		)
		if err != nil {
			return "", err
		}
	}
	if ch["type"] != "P" {
		if _, err := h.expect(ctx, "make chat channel private", "PUT", fmt.Sprintf("/channels/%s/privacy", chID), map[string]any{"privacy": "P"}); err != nil {
			return "", err
		}
	}
	if input.UserID != "" {
		if _, err := h.expect(ctx, "add member to chat channel", "POST", fmt.Sprintf("/channels/%s/members", chID), map[string]any{
			"user_id": input.UserID,
		}); err != nil {
			return "", err
		}
	}
	return chID, nil
}

func (h *MattermostChatHost) EnsureChannels(ctx context.Context, input ChatChannelsInput) (types.ChatChannelsOutput, error) {
	var agentID string
	if input.AgentChannel {
		id, err := h.ensureChannel(ctx, input, "coach")
		if err != nil {
			return types.ChatChannelsOutput{}, err
		}
		agentID = id
	}
	generalID, err := h.ensureChannel(ctx, input, "general")
	if err != nil {
		return types.ChatChannelsOutput{}, err
	}
	return types.ChatChannelsOutput{
		General: generalID,
		Agent:   agentID,
	}, nil
}

func (h *MattermostChatHost) EnsureAgentBot(ctx context.Context, input ChatAgentInput) (string, error) {
	username := input.Slug + "-coach"
	var bot map[string]any
	var botID string
	var err error
	if input.ExistingBotUserID != nil {
		bot, botID, err = h.find(ctx, "find recorded agent bot", "/users/"+url.PathEscape(*input.ExistingBotUserID))
		if err != nil {
			return "", err
		}
		isBot, _ := bot["is_bot"].(bool)
		if bot == nil || botID != *input.ExistingBotUserID || !isBot || !isMMLive(bot) {
			return "", NewHostError(HostErrorTerminal, "recorded agent bot is missing or inactive, or the account is not a bot")
		}
	} else {
		if input.KnownBotUserID != "" {
			bot, botID, err = h.find(ctx, "find agent bot", "/users/"+input.KnownBotUserID)
			if err != nil {
				return "", err
			}
		}
		if bot == nil {
			bot, botID, err = h.findUserByName(ctx, username)
			if err != nil {
				return "", err
			}
		}
	}

	if bot == nil {
		ownerLabel := input.OwnerFirstName
		if ownerLabel == "" {
			ownerLabel = input.Slug
		}
		_, botID, _, err = createOrAdopt(
			"create agent bot",
			func() (HostResponse, error) {
				return h.request(ctx, "create agent bot", "POST", "/bots", map[string]any{
					"username":     username,
					"display_name": defaultAgentBotDisplayName,
					"description":  "Coach for " + ownerLabel,
				})
			},
			func() (map[string]any, string, error) {
				return h.findUserByName(ctx, username)
			},
			func(v any) (map[string]any, string, bool) {
				m, ok := v.(map[string]any)
				if !ok || m == nil {
					return nil, "", false
				}
				uid, ok := m["user_id"].(string)
				if !ok || uid == "" {
					return nil, "", false
				}
				return map[string]any{"id": uid}, uid, true
			},
		)
		if err != nil {
			return "", err
		}
	}

	if _, err := h.expect(ctx, "add agent bot to chat team", "POST", fmt.Sprintf("/teams/%s/members", input.TeamID), map[string]any{
		"team_id": input.TeamID,
		"user_id": botID,
	}); err != nil {
		return "", err
	}

	generalChannelID := input.GeneralChannelID
	if generalChannelID == "" {
		_, foundID, err := h.find(ctx, "find chat channel", fmt.Sprintf("/teams/%s/channels/name/%s-general", input.TeamID, input.Slug))
		if err != nil {
			return "", err
		}
		generalChannelID = foundID
	}
	for _, chID := range []string{input.AgentChannelID, generalChannelID} {
		if chID == "" {
			continue
		}
		if _, err := h.expect(ctx, "add agent bot to chat channel", "POST", fmt.Sprintf("/channels/%s/members", chID), map[string]any{
			"user_id": botID,
		}); err != nil {
			return "", err
		}
	}
	return botID, nil
}

func (h *MattermostChatHost) issueToken(ctx context.Context, operation, userID, description string) (string, error) {
	raw, err := h.expect(ctx, operation, "POST", fmt.Sprintf("/users/%s/tokens", userID), map[string]any{
		"description": description,
	})
	if err != nil {
		return "", err
	}
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return "", NewHostError(HostErrorTransient, fmt.Sprintf("%s: chat host returned no token", operation))
	}
	tok, ok := m["token"].(string)
	if !ok || tok == "" {
		return "", NewHostError(HostErrorTransient, fmt.Sprintf("%s: chat host returned no token", operation))
	}
	return tok, nil
}

func (h *MattermostChatHost) IssueAgentToken(ctx context.Context, botUserID string) (string, error) {
	return h.issueToken(ctx, "issue agent chat token", botUserID, defaultAgentPATDescription)
}

func (h *MattermostChatHost) IssueUserToken(ctx context.Context, userID string) (string, error) {
	return h.issueToken(ctx, "issue user chat token", userID, userPATDescription)
}
