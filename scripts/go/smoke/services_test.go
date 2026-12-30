package smoke

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/coder/websocket"
)

var projectID = regexp.MustCompile(`^[a-z0-9]{1,16}$`)

// services are chat, git, the platform API and the gateway router.
type services struct {
	posts   []object
	public  []string // members of the channel that the smoke creates
	sockets map[string]*websocket.Conn

	silent  bool                                             // no agent replies
	replies func(prompt object) []object                     // instead of the agent's reply
	before  func(session string) []object                    // Activity from before the prompt
	during  func(session, prompt, message string) []object   // Activity instead of one run that answers the prompt
	outage  bool                                             // chat cannot answer who may read the project channel
	hangUp  bool                                             // the Activity socket closes at the prompt
	ticket  func(object)                                     // changes an Activity ticket
	open    func(resource string, revoked bool) bool         // access that is not refused
	alter   func(resource, reader string, moved bool, v any) // changes what the reader gets
	write   func(attempt int) (refused int, pushed bool)     // refuses a file write, perhaps because of another push
	writes  int
	pushes  int
}

type request struct {
	*http.Request
	user string
	body object
}

func (r request) text(name string) string {
	value, _ := r.body[name].(string)
	return value
}

func event(name string, payload object) object {
	return object{"type": "event", "event": name, "payload": payload}
}

func lifecycle(session, run string, seq int, data object) object {
	return event("agent", object{"sessionKey": session, "runId": run, "stream": "lifecycle", "seq": seq, "data": data})
}

func said(session, message string) object {
	return event("session.message", object{"sessionKey": session, "message": object{"role": "user", "content": message}})
}

func (c *cluster) serve() {
	c.sockets = map[string]*websocket.Conn{}
	bearer := func(r *http.Request) string {
		return strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer token-")
	}
	basic := func(r *http.Request) string {
		login, password, _ := r.BasicAuth()
		if name, ours := strings.CutPrefix(login, "ws-"); ours && password == "git secret of "+name {
			return name
		}
		return ""
	}
	for service, routes := range map[string]struct {
		user   func(*http.Request) string
		answer map[string]func(request) (int, any)
	}{
		"glm-controller": {},
		"mattermost": {bearer, map[string]func(request) (int, any){
			"GET /api/v4/users/username/{name}": func(r request) (int, any) {
				return 200, object{"id": "bot-" + r.PathValue("name"), "username": r.PathValue("name")}
			},
			"GET /api/v4/users/me":                          func(r request) (int, any) { return 200, object{"id": "chat-" + r.user} },
			"GET /api/v4/users/me/teams":                    c.teams,
			"GET /api/v4/teams/{team}/channels/name/{name}": c.channel,
			"POST /api/v4/channels": func(r request) (int, any) {
				c.public = []string{r.user}
				return 201, object{"id": "public", "type": r.text("type")}
			},
			"POST /api/v4/channels/{channel}/members": func(r request) (int, any) {
				if !c.collaborates(r.user) || r.text("user_id") != "chat-"+r.user {
					return 403, nil
				}
				c.public = append(c.public, r.user)
				return 201, object{}
			},
			"GET /api/v4/channels/{channel}/posts": func(r request) (int, any) {
				return c.read(r.user, r.PathValue("channel"), func(post object) bool { return post["channel_id"] == r.PathValue("channel") })
			},
			"GET /api/v4/posts/{post}/thread": func(r request) (int, any) {
				return 200, c.thread(func(post object) bool {
					return post["id"] == r.PathValue("post") || post["root_id"] == r.PathValue("post")
				})
			},
			"GET /api/v4/posts/{post}": func(r request) (int, any) {
				for _, post := range c.posts {
					if post["id"] == r.PathValue("post") && c.reads(r.user, post["channel_id"].(string)) {
						return 200, c.altered("review", r.user, object{"id": post["id"], "message": post["message"]})
					}
				}
				return 404, nil
			},
			"POST /api/v4/posts": c.post,
		}},
		"octogee-api": {bearer, map[string]func(request) (int, any){
			"POST /api/openclaw/ticket":                               c.activityTicket,
			"GET /api/project-home":                                   c.home,
			"POST /api/projects":                                      c.addProject,
			"POST /api/projects/{owner}/{project}/members":            c.invite,
			"DELETE /api/projects/{owner}/{project}/members/{member}": c.remove,
		}},
		"octogee-gitea-http": {basic, map[string]func(request) (int, any){
			"GET /api/v1/user": func(r request) (int, any) { return 200, object{"login": "ws-" + r.user} },
			"GET /api/v1/repos/{owner}/{project}": func(r request) (int, any) {
				if !c.reads(r.user, "git-"+r.PathValue("project")) {
					return 404, nil
				}
				return 200, c.altered("repository", r.user, object{"private": true, "default_branch": "main", "permissions": object{"pull": true, "push": true, "admin": r.user == r.PathValue("owner")}})
			},
			"GET /api/v1/repos/{owner}/{project}/branches/main": func(r request) (int, any) {
				return 200, object{"commit": object{"id": fmt.Sprintf("%040d", c.pushes)}}
			},
			"POST /api/v1/repos/{owner}/{project}/contents/{file}": func(r request) (int, any) {
				c.writes++
				if c.write != nil {
					refused, pushed := c.write(c.writes)
					if pushed {
						c.pushes++
					}
					if refused != 0 {
						return refused, object{"message": fmt.Sprintf("write %d is rejected", c.writes)}
					}
				}
				c.project(r.PathValue("project")).file = r.text("content")
				return 201, object{"commit": object{"sha": commit}}
			},
			"GET /api/v1/repos/{owner}/{project}/contents/{file}": func(r request) (int, any) {
				if !c.reads(r.user, "git-"+r.PathValue("project")) || r.URL.Query().Get("ref") != commit {
					return 404, nil
				}
				return 200, c.altered("file", r.user, object{"content": c.project(r.PathValue("project")).file})
			},
		}},
	} {
		mux := http.NewServeMux()
		for pattern, answer := range routes.answer {
			mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
				c.mu.Lock()
				defer c.mu.Unlock()
				known := request{Request: r, user: routes.user(r)}
				_ = json.NewDecoder(r.Body).Decode(&known.body)
				status, value := 401, any(nil)
				if c.user(known.user).name != "" {
					status, value = answer(known)
				}
				w.WriteHeader(status)
				_ = json.NewEncoder(w).Encode(value)
			})
		}
		if service == "mattermost" {
			mux.HandleFunc("POST /api/v4/users/login", func(w http.ResponseWriter, r *http.Request) {
				var login struct {
					Name     string `json:"login_id"`
					Password string
				}
				if json.NewDecoder(r.Body).Decode(&login) != nil || login.Password != "chat secret of "+login.Name {
					w.WriteHeader(401)
					return
				}
				w.Header().Set("token", "token-"+login.Name)
			})
		}
		c.listen(service, mux)
	}
	router := http.NewServeMux()
	router.HandleFunc("GET /g/{gateway}/api/openclaw/ws/{ticket}", c.activity)
	c.listen("gateway-router", router)
}

func (c *cluster) listen(service string, handler http.Handler) {
	server := httptest.NewServer(handler)
	c.Cleanup(server.Close)
	origin, _ := url.Parse(server.URL)
	c.ports[service] = origin.Port()
}

const commit = "0123456789abcdef0123456789abcdef01234567"

func (c *cluster) altered(resource, reader string, value any) any {
	if c.alter != nil {
		c.alter(resource, reader, slices.ContainsFunc(c.gateways, func(g *gateway) bool { return g.isolated }), value)
	}
	return value
}

// collaborates reports whether the user is a member of someone else's project.
func (c *cluster) collaborates(name string) bool {
	return slices.ContainsFunc(c.projects, func(p *project) bool { return slices.Contains(p.members, name) })
}

func (c *cluster) reads(name, resource string) bool {
	if c.open != nil && c.open(resource, slices.ContainsFunc(c.changes, func(change string) bool { return strings.HasPrefix(change, "removed uid-") })) {
		return true
	}
	kind, id, _ := strings.Cut(resource, "-")
	switch kind {
	case "coach":
		return id == name
	case "public":
		return slices.Contains(c.public, name)
	}
	p := c.project(id)
	return p.owner == name || slices.Contains(p.members, name)
}

func (c *cluster) teams(r request) (int, any) {
	teams := []object{{"id": "team-" + r.user, "name": r.user}}
	for _, project := range c.projects {
		if slices.Contains(project.members, r.user) || project.owner != r.user && c.open != nil && c.open("team", true) {
			teams = append(teams, object{"id": "team-" + project.owner, "name": project.owner})
		}
	}
	return 200, teams
}

func (c *cluster) channel(r request) (int, any) {
	owner, name := strings.TrimPrefix(r.PathValue("team"), "team-"), r.PathValue("name")
	if name == owner+"-coach" && owner == r.user {
		return 200, object{"id": "coach-" + owner, "type": "P"}
	}
	slug := strings.TrimSuffix(strings.TrimPrefix(name, owner+"-proj-"), "-general")
	if c.project(slug).owner == owner {
		return 200, c.altered("channel", r.user, object{"id": "general-" + slug, "type": "P"})
	}
	return 404, nil
}

func (c *cluster) thread(selected func(object) bool) object {
	posts := object{}
	for _, post := range c.posts {
		if selected(post) {
			posts[post["id"].(string)] = post
		}
	}
	return object{"posts": posts}
}

func (c *cluster) read(name, channel string, selected func(object) bool) (int, any) {
	if c.outage && strings.HasPrefix(channel, "general-") {
		return 500, nil
	}
	if !c.reads(name, channel) {
		return 403, nil
	}
	return 200, c.thread(selected)
}

// post records a message. One to a coach is a prompt, which its agent answers with one model call.
func (c *cluster) post(r request) (int, any) {
	channel, message := r.text("channel_id"), r.text("message")
	if !c.reads(r.user, channel) {
		return 403, nil
	}
	now := c.now().UnixMilli()
	prompt := object{"id": fmt.Sprintf("post-%d", len(c.posts)), "user_id": "chat-" + r.user, "channel_id": channel, "message": message, "create_at": now}
	c.posts = append(c.posts, prompt)
	if channel != "coach-"+r.user {
		return 201, prompt
	}
	provider, name, _ := strings.Cut(strings.TrimPrefix(c.pinned, `{"freeTierModelRef":"platform-`), "/")
	name, _, _ = strings.Cut(name, `"`)
	user := c.user(r.user)
	if user.inspected < 2 {
		c.Errorf("%s asked before %s mounted them", r.user, user.mounted)
	}
	c.did("%s asked on %s", r.user, user.mounted)
	call := object{"owner": user.id, "gatewayId": user.mounted, "createdAt": now + 1000, "provider": provider, "model": name, "upstreamStatus": 200, "totalTokens": 120, "costUsd": 0.000125}
	if c.model != nil {
		c.model(call)
	}
	c.ledger = append(c.ledger, call)
	replies := []object{{"root_id": prompt["id"], "message": "I can hear you."}}
	if c.replies != nil {
		replies = c.replies(prompt)
	}
	if c.silent {
		replies = nil
	}
	for i, reply := range replies {
		answer := object{"id": fmt.Sprintf("%s-reply-%d", prompt["id"], i), "user_id": "bot-" + r.user + "-coach", "channel_id": channel, "create_at": now + 2000}
		for key, value := range reply {
			answer[key] = value
		}
		c.posts = append(c.posts, answer)
	}
	session := "agent:octogee-" + r.user + "-coach:mattermost:channel:" + channel
	socket := c.sockets[session]
	if socket == nil {
		return 201, prompt
	}
	thread := session + ":thread:" + prompt["id"].(string)
	frames := []object{said(thread, message), lifecycle(thread, "run-1", 1, object{"phase": "start"}), lifecycle(thread, "run-1", 2, object{"phase": "end"})}
	if c.during != nil {
		frames = c.during(session, prompt["id"].(string), message)
	}
	c.send(socket, frames)
	if c.hangUp {
		_ = socket.Close(websocket.StatusGoingAway, "")
	}
	return 201, prompt
}

func (c *cluster) send(socket *websocket.Conn, frames []object) {
	for _, frame := range frames {
		text, err := json.Marshal(frame)
		if err == nil {
			err = socket.Write(c.Context(), websocket.MessageText, text)
		}
		if err != nil {
			c.Errorf("Activity: %v", err)
		}
	}
}

func (c *cluster) activityTicket(r request) (int, any) {
	ticket := object{"gatewayId": c.user(r.user).mounted, "sessionKey": "agent:octogee-" + r.user + "-coach:mattermost:channel:" + r.text("channelId"), "wsTicket": "00000000-0000-4000-8000-" + fmt.Sprintf("%012x", r.user)[:12]}
	if c.ticket != nil {
		c.ticket(ticket)
	}
	return 200, ticket
}

func (c *cluster) activity(w http.ResponseWriter, r *http.Request) {
	socket, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: []string{"localhost:4322"}})
	if err != nil {
		c.Errorf("Activity: %v", err)
		return
	}
	defer func() { _ = socket.CloseNow() }()
	c.mu.Lock()
	session := ""
	for _, user := range c.users {
		if strings.HasSuffix(r.PathValue("ticket"), fmt.Sprintf("%012x", user.name)[:12]) && user.mounted == r.PathValue("gateway") {
			session = "agent:octogee-" + user.name + "-coach:mattermost:channel:coach-" + user.name
		}
	}
	c.sockets[session] = socket
	if c.before != nil {
		c.send(socket, c.before(session))
	}
	c.send(socket, []object{event("activity.ready", object{"sessionKey": session})})
	c.mu.Unlock()
	_, _, _ = socket.Read(r.Context())
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.sockets[session] == socket {
		delete(c.sockets, session)
	}
}

func (c *cluster) home(r request) (int, any) {
	projects := []object{}
	for _, p := range c.projects {
		role := "owner"
		if p.owner != r.user {
			role = "member"
			if !c.reads(r.user, "home-"+p.slug) {
				continue
			}
		}
		readiness := "provisioning"
		if p.ready {
			readiness = "ready"
		}
		p.ready = true
		entry := object{
			"workspaceSlug": p.owner, "projectSlug": p.slug, "role": role, "readiness": readiness, "canAddMember": role == "owner", "gateway": nil,
			"chatUrl": "http://localhost:8065/" + p.owner + "/channels/" + p.owner + "-proj-" + p.slug + "-general", "gitUrl": "http://localhost:3000/" + p.owner + "/" + p.slug,
		}
		if role == "owner" {
			entry["gateway"] = object{"id": c.user(p.owner).mounted}
		}
		projects = append(projects, c.altered("home", r.user, entry).(object))
	}
	return 200, object{"projects": projects}
}

func (c *cluster) addProject(r request) (int, any) {
	slug := r.text("slug")
	if !projectID.MatchString(slug) {
		return 400, object{"error": "invalid slug " + slug}
	}
	if c.project(slug).slug != "" {
		return 409, object{"error": slug + " exists"}
	}
	c.projects = append(c.projects, &project{owner: r.user, slug: slug, storeAfter: 1})
	return 201, object{}
}

func (c *cluster) invite(r request) (int, any) {
	p := c.project(r.PathValue("project"))
	if p.owner != r.user {
		if c.open != nil && c.open("invite", false) {
			return 200, object{"success": true}
		}
		return 403, nil
	}
	p.members = append(p.members, r.text("slug"))
	return 200, object{"success": true}
}

func (c *cluster) remove(r request) (int, any) {
	p, member := c.project(r.PathValue("project")), c.user(r.PathValue("member")).name
	if p.owner != r.user {
		return 403, nil
	}
	p.members = slices.DeleteFunc(p.members, func(name string) bool { return name == member })
	c.public = slices.DeleteFunc(c.public, func(name string) bool { return name == member })
	c.did("removed uid-%s", member)
	return 200, object{"success": true}
}
