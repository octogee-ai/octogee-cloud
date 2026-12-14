package publicroutes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type sessionObject = map[string]any
type WorkspaceSessions struct {
	DB                          *platformstate.Store
	Gateways                    UserGatewaysStore
	Chat                        *hosts.MattermostChatHost
	VerifyToken                 middleware.TokenVerifier
	MMInternalURL, MMAdminToken string
}

var channelNameRE = regexp.MustCompile("^[a-z0-9]{1,17}$")
var projectNameRE = regexp.MustCompile("^[a-z0-9]{1,16}$")
var sessionBindingError = errors.New("session channel binding changed")

func validSessionName(name string) bool {
	switch name {
	case "admin", "general", "coach", "proj", "community":
		return false
	}
	return channelNameRE.MatchString(name)
}

func (d WorkspaceSessions) Handler() http.Handler {
	mux := http.NewServeMux()
	projects := http.NewServeMux()
	writes := middleware.NewRateLimiter(30, time.Minute, nil, nil)
	for path, action := range map[string]string{
		"POST /api/channels": "create", "POST /api/channels/{$}": "create", "POST /api/channels/proj/{pid}": "create",
		"PATCH /api/channels/{name}": "rename", "PATCH /api/channels/proj/{pid}/{name}": "rename",
		"POST /api/channels/{name}/archive": "archive", "POST /api/channels/proj/{pid}/{name}/archive": "archive",
		"POST /api/channels/{name}/restore": "restore", "PATCH /display-name": "display",
	} {
		reg := mux
		if strings.Contains(path, "/proj/") {
			reg = projects
		}
		reg.Handle(path, writes.Middleware("user", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { d.session(w, r, action) })))
	}
	mux.HandleFunc("GET /api/channels/archived", func(w http.ResponseWriter, r *http.Request) { d.session(w, r, "list") })
	mux.HandleFunc("GET /api/project-home", d.home)
	mux.HandleFunc("GET /api/project-home/{$}", d.home)
	authenticated := middleware.RequireAuthenticatedUser(d.VerifyToken, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/channels/proj/") {
			projects.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	}))
	home := middleware.LimitAuthenticationFailures(authenticated)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.URL.Path == "/api/project-home" || r.URL.Path == "/api/project-home/") && (r.Method == http.MethodGet || r.Method == http.MethodHead) {
			if os.Getenv("PROJECT_HOME_ENABLED") != "true" {
				server.WriteError(w, http.StatusNotFound, "not-found")
				return
			}
			home.ServeHTTP(w, r)
			return
		}
		authenticated.ServeHTTP(w, r)
	})
}
func sessionValue(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
func channelText(data sessionObject, k string) string {
	s, _ := data[k].(string)
	return strings.TrimSpace(s)
}

func (d WorkspaceSessions) session(w http.ResponseWriter, r *http.Request, action string) {
	ctx := r.Context()
	actor, _ := middleware.AuthUserFromContext(ctx)
	user, err := d.DB.Users.Get(ctx, actor.UID)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	if user == nil || user.Slug == nil {
		server.WriteError(w, 422, "Workspace not provisioned")
		return
	}
	slug := *user.Slug
	ws, err := d.DB.Workspaces.Get(ctx, slug)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	if ws == nil {
		server.WriteError(w, 404, "Workspace not found")
		return
	}
	if ws.OwnerUID != actor.UID {
		server.WriteError(w, 403, "Workspace owner required")
		return
	}
	team := sessionValue(ws.MattermostTeamID)
	if team == "" || d.Chat == nil {
		server.WriteError(w, 502, "Workspace chat is not ready")
		return
	}
	var input sessionObject
	if action == "create" || action == "rename" || action == "display" {
		input, err = server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, 400, "Invalid request")
			return
		}
		if _, ok := input["purpose"]; action == "rename" && ok {
			server.WriteError(w, 400, "Task purpose cannot be changed after creation")
			return
		}
	}
	display, purpose := channelText(input, "displayName"), channelText(input, "purpose")
	if input != nil && (display == "" || len(utf16.Encode([]rune(display))) > 64 || len(utf16.Encode([]rune(purpose))) > 250) {
		server.WriteError(w, 400, "Invalid channel display name or purpose")
		return
	}
	if action == "display" {
		if err := d.Chat.RenameTeam(ctx, team, display); err != nil {
			server.WriteError(w, 502, "Workspace update failed")
			return
		}
		server.WriteJSON(w, 200, sessionObject{"ok": true, "displayName": display})
		return
	}
	scope := platformstate.WorkspaceChannelScope{WorkspaceSlug: slug}
	prefix := slug + "-"
	var project *platformstate.WorkspaceProject
	if pid := r.PathValue("pid"); pid != "" {
		if !projectNameRE.MatchString(pid) {
			server.WriteError(w, 400, "Invalid project")
			return
		}
		project, err = d.DB.Workspaces.GetProject(ctx, slug, pid)
		if err != nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		if project == nil || project.OwnerUID != actor.UID || sessionValue(project.Status) == "archived" || sessionValue(project.CommercialLifecycleStatus) == "archived" {
			server.WriteError(w, 404, "Project not found")
			return
		}
		scope.ProjectSlug = &pid
		prefix += "proj-" + pid + "-"
	}
	if action == "list" {
		d.archived(ctx, w, scope, actor.UID, team, prefix)
		return
	}
	name := r.PathValue("name")
	if action == "create" {
		name = channelText(input, "name")
	}
	if !validSessionName(name) {
		server.WriteError(w, 400, "Invalid or reserved channel name")
		return
	}
	found, err := d.DB.Workspaces.GetChannel(ctx, scope, name)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	full := prefix + name
	id := ""
	if found != nil {
		id = sessionValue(found.MattermostChannelID)
		if sessionValue(found.Kind) != "session" || id == "" {
			server.WriteError(w, 409, "Channel name already in use")
			return
		}
		if action == "create" && (found.ArchivedAt != nil || sessionValue(found.CreatedBy) != actor.UID) {
			server.WriteError(w, 409, "Channel name already in use")
			return
		}
		if action == "restore" && sessionValue(found.CreatedBy) != actor.UID {
			server.WriteError(w, 403, "Only the task's owner can restore it")
			return
		}
		if _, err = d.binding(ctx, id, team, full); err != nil {
			server.WriteError(w, 502, "Channel binding mismatch")
			return
		}
	} else if action != "create" {
		server.WriteError(w, 404, "Session channel not found")
		return
	}
	result := sessionObject{"success": true}
	switch action {
	case "create":
		id, err = d.createSession(ctx, user, project, scope, team, name, full, display, purpose, id)
		result["channelId"] = id
		result["name"] = name
	case "rename":
		err = d.patchSession(ctx, id, sessionObject{"display_name": display})
	case "archive", "restore":
		archive := action == "archive"
		if !archive {
			result["channelId"] = id
			result["name"] = name
		}
		if archive != (found.ArchivedAt != nil) {
			now := time.Now().UnixMilli()
			err = d.Chat.SetProjectChannelArchived(ctx, id, team, full, archive, false, now)
			if err == nil && !archive {
				err = d.enroll(ctx, slug, id)
			}
			if err == nil {
				patch := sessionObject{"archivedAt": platformstate.Clear}
				if archive {
					patch["archivedAt"] = now
				}
				err = d.DB.Workspaces.PatchChannel(ctx, scope, name, patch, found.Revision)
			}
		}
	}
	if err != nil {
		server.WriteError(w, 502, "Channel operation failed")
		return
	}
	server.WriteJSON(w, 200, result)
}

func (d WorkspaceSessions) binding(ctx context.Context, id, team, name string) (sessionObject, error) {
	v, err := d.Chat.Lookup(ctx, "channel", []string{id})
	if err != nil {
		return nil, err
	}
	row, _ := v.(sessionObject)
	if row["id"] != id || row["team_id"] != team || row["type"] != "P" || row["name"] != name {
		return nil, sessionBindingError
	}
	return row, nil
}

func (d WorkspaceSessions) archived(ctx context.Context, w http.ResponseWriter, scope platformstate.WorkspaceChannelScope, uid, team, prefix string) {
	channels, err := d.DB.Workspaces.ListChannels(ctx, scope)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	out := []sessionObject{}
	for _, c := range channels {
		if sessionValue(c.Kind) != "session" || sessionValue(c.CreatedBy) != uid || c.ArchivedAt == nil || !validSessionName(c.ChannelID) || c.MattermostChannelID == nil {
			continue
		}
		row, err := d.binding(ctx, *c.MattermostChannelID, team, prefix+c.ChannelID)
		if errors.Is(err, sessionBindingError) {
			continue
		}
		if err != nil || channelText(row, "display_name") == "" {
			server.WriteError(w, 502, "Archived task lookup failed")
			return
		}
		out = append(out, sessionObject{"name": c.ChannelID, "displayName": row["display_name"], "archivedAt": *c.ArchivedAt})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i]["archivedAt"].(int64) > out[j]["archivedAt"].(int64) })
	server.WriteJSON(w, 200, sessionObject{"channels": out})
}
func (d WorkspaceSessions) enroll(ctx context.Context, slug, id string) error {
	members, err := d.DB.Workspaces.ListMembers(ctx, slug)
	if err != nil {
		return err
	}
	for _, member := range members {
		if !IsCanonicalWorkspaceMembership(&member) {
			continue
		}
		if _, err := d.Chat.EnsureChannelMember(ctx, id, *member.MattermostUserID); err != nil {
			return err
		}
	}
	return nil
}

func (d WorkspaceSessions) createSession(ctx context.Context, u *platformstate.PlatformUserRecord, project *platformstate.WorkspaceProject, scope platformstate.WorkspaceChannelScope, team, name, full, display, purpose, id string) (string, error) {
	members := []string{sessionValue(u.MattermostUserID)}
	if members[0] == "" {
		return "", sessionBindingError
	}
	if project == nil || project.Agent != nil {
		secret := platformstate.DefaultAgentMattermostSecretID
		if project != nil {
			secret = platformstate.ProjectAgentSecretPrefix + project.ProjectSlug
		}
		sec, err := d.DB.Secrets.Get(ctx, u.UID, secret)
		if err != nil {
			return "", err
		}
		if sec == nil || sessionValue(sec.MattermostUserID) == "" {
			return "", sessionBindingError
		}
		members = append(members, *sec.MattermostUserID)
	}
	create := id == ""
	if create {
		var err error
		id, err = d.createOrAdopt(ctx, team, full, display, purpose, members)
		if err != nil {
			return "", err
		}
	}
	for _, member := range members {
		if _, err := d.Chat.EnsureChannelMember(ctx, id, member); err != nil {
			return "", err
		}
	}
	if create {
		err := d.DB.Workspaces.PutChannel(ctx, scope, sessionObject{"channelId": name, "kind": "session", "mattermostChannelId": id, "purpose": purpose, "createdAt": time.Now().UnixMilli(), "createdBy": u.UID})
		if err != nil {
			return "", err
		}
	}
	if project == nil {
		return id, d.enroll(ctx, scope.WorkspaceSlug, id)
	}
	return id, nil
}

func (d WorkspaceSessions) createOrAdopt(ctx context.Context, team, name, display, purpose string, allowed []string) (string, error) {
	row, status, err := d.sessionRequest(ctx, "POST", "channels", sessionObject{"team_id": team, "name": name, "display_name": display, "purpose": purpose, "type": "P"})
	if err != nil {
		return "", err
	}
	if status == 201 || status == 200 {
		if row["team_id"] != team || row["name"] != name || row["type"] != "P" || !ticketMMID.MatchString(channelText(row, "id")) {
			return "", sessionBindingError
		}
		return channelText(row, "id"), nil
	}
	if status != 400 || !strings.Contains(channelText(row, "id"), "save_channel.exists") {
		return "", sessionBindingError
	}
	row, status, err = d.sessionRequest(ctx, "GET", "teams/"+url.PathEscape(team)+"/channels/name/"+url.PathEscape(name), nil)
	id := channelText(row, "id")
	if err != nil || status != 200 || !ticketMMID.MatchString(id) || row["team_id"] != team || row["name"] != name || row["type"] != "P" || row["delete_at"] != float64(0) {
		return "", sessionBindingError
	}
	for pass := 0; pass < 2; pass++ {
		var extra []string
		for page := 0; ; page++ {
			if page >= 100 {
				return "", sessionBindingError
			}
			members, err := d.Chat.ListChannelMembers(ctx, id, page, 200)
			if err != nil {
				return "", err
			}
			for _, m := range members {
				member := channelText(m, "user_id")
				if !slices.Contains(allowed, member) {
					if pass > 0 || !ticketMMID.MatchString(member) {
						return "", sessionBindingError
					}
					extra = append(extra, member)
				}
			}
			if len(members) < 200 {
				break
			}
		}
		for _, member := range extra {
			if err := d.Chat.RemoveChannelMember(ctx, id, member); err != nil {
				return "", err
			}
		}
	}
	return id, d.patchSession(ctx, id, sessionObject{"display_name": display, "purpose": purpose})
}

func (d WorkspaceSessions) patchSession(ctx context.Context, id string, patch sessionObject) error {
	if !ticketMMID.MatchString(id) {
		return sessionBindingError
	}
	_, status, err := d.sessionRequest(ctx, "PUT", "channels/"+id+"/patch", patch)
	if err != nil {
		return err
	}
	if status/100 != 2 {
		return sessionBindingError
	}
	return nil
}

func (d WorkspaceSessions) sessionRequest(ctx context.Context, method, path string, body sessionObject) (sessionObject, int, error) {
	if d.MMAdminToken == "" {
		return nil, 0, sessionBindingError
	}
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		payload = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(d.MMInternalURL, "/")+"/api/v4/"+path, payload)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+d.MMAdminToken)
	client := http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	var row sessionObject
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&row)
	return row, resp.StatusCode, err
}
