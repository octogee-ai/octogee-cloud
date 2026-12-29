package internalroutes

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type issueTarget struct {
	github       bool
	searchMerged func(context.Context, time.Time, time.Time, int) ([]any, error)
	request      func(context.Context, string, string, any) (any, int, error)
}

func resolveIssues(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps, p *platformstate.WorkspaceProject, actor string) *issueTarget {
	return resolveIssueProvider(w, r, d, p, actor, p.OwnerUID)
}

func resolveIssueProvider(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps, p *platformstate.WorkspaceProject, actor, githubUID string) *issueTarget {
	if p.RepoSource["provider"] == "github" {
		if d.ReadFreshToken == nil {
			server.WriteError(w, 503, "github_connector_unavailable")
			return nil
		}
		token, reason, err := d.ReadFreshToken(r.Context(), githubUID, "github")
		if err != nil {
			server.WriteError(w, 502, "connector_refresh_failed")
			return nil
		}
		if token == "" {
			server.WriteError(w, 409, reason)
			return nil
		}
		owner, repo := bodyString(p.RepoSource, "owner"), bodyString(p.RepoSource, "repo")
		gh := d.Github
		if gh == nil {
			gh = projects.NewGithubClient(nil)
		}
		return &issueTarget{github: true, searchMerged: func(ctx context.Context, since, until time.Time, page int) ([]any, error) {
			return gh.SearchMergedPulls(ctx, owner, repo, token, since, until, page)
		}, request: func(ctx context.Context, method, path string, b any) (any, int, error) {
			return gh.ProjectRequest(ctx, owner, repo, token, method, path, b)
		}}
	}
	if d.GitHost == nil {
		server.WriteError(w, 503, "project_repo_unavailable")
		return nil
	}
	login, err := resolveProjectActor(r.Context(), d, p, actor)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return nil
	}
	if login == "" {
		login = hosts.GiteaUsername(p.WorkspaceSlug)
	}
	repo := nativeProjectRepo(p)
	return &issueTarget{request: func(ctx context.Context, method, path string, b any) (any, int, error) {
		return d.GitHost.ProjectRequest(ctx, repo, login, method, path, b)
	}}
}

var errIssueMissing = errors.New("issue not found")
var errIssueForbidden = errors.New("repository permission denied")
var errIssueProvider = errors.New("invalid issue response")

func (t *issueTarget) call(ctx context.Context, method, path string, body any) (any, error) {
	result, status, err := t.request(ctx, method, path, body)
	if status == 404 {
		return nil, errIssueMissing
	}
	if err == nil && !t.github && status == 403 {
		return nil, errIssueForbidden
	}
	if err != nil || status/100 != 2 {
		return nil, errIssueProvider
	}
	return result, nil
}

func (t *issueTarget) list(ctx context.Context, path string) ([]any, error) {
	query := "?limit=100"
	if t.github {
		query = "?per_page=100"
	}
	if path == "/issues" {
		query = "?state=all&type=issues&limit=100"
		if t.github {
			query = "?state=all&per_page=100"
		}
	}
	raw, err := t.call(ctx, "GET", path+query, nil)
	rows, _ := raw.([]any)
	return rows, err
}

func issueNames(raw any) []string {
	rows, _ := raw.([]any)
	names := []string{}
	for _, row := range rows {
		if name := bodyString(agentObject(row), "name", "login"); name != "" {
			names = append(names, name)
		}
	}
	return names
}

func normalizeIssue(row map[string]any) map[string]any {
	state := "open"
	if row["state"] == "closed" {
		state = "closed"
	}
	return map[string]any{"number": agentNumber(row["number"]), "title": bodyString(row, "title"), "body": bodyString(row, "body"), "state": state, "labels": issueNames(row["labels"]), "assignees": issueNames(row["assignees"]), "author": bodyString(agentObject(row["user"]), "login"), "createdAt": bodyString(row, "created_at"), "closedAt": nonEmpty(row["closed_at"]), "updatedAt": bodyString(row, "updated_at"), "url": bodyString(row, "html_url")}
}

func normalizeComment(row map[string]any) map[string]any {
	return map[string]any{"id": agentNumber(row["id"]), "body": bodyString(row, "body"), "createdAt": bodyString(row, "created_at"), "author": bodyString(agentObject(row["user"]), "login")}
}

func (t *issueTarget) issue(ctx context.Context, path string) (map[string]any, error) {
	raw, err := t.call(ctx, "GET", path, nil)
	if err != nil {
		return nil, err
	}
	row := agentObject(raw)
	if row["pull_request"] != nil || agentNumber(row["number"]) < 1 {
		return nil, errIssueMissing
	}
	return normalizeIssue(row), nil
}

func (t *issueTarget) board(ctx context.Context) (map[string]any, error) {
	raw, err := t.list(ctx, "/issues")
	if err != nil {
		return nil, err
	}
	issues := []map[string]any{}
	for _, item := range raw {
		if row, ok := item.(map[string]any); ok && row["pull_request"] == nil {
			issues = append(issues, normalizeIssue(row))
		}
	}
	raw, err = t.list(ctx, "/labels")
	if err != nil {
		return nil, err
	}
	labels := []map[string]string{}
	for _, item := range raw {
		row := agentObject(item)
		if name := bodyString(row, "name"); name != "" {
			labels = append(labels, map[string]string{"name": name, "color": bodyString(row, "color")})
		}
	}
	return map[string]any{"issues": issues, "labels": labels}, nil
}

// One request reads one provider page. GitHub mixes pull requests into
// issues, so an empty Board page can still have a continuation.
func (t *issueTarget) boardSummaries(ctx context.Context, page int) (map[string]any, error) {
	const size = 25
	query := url.Values{"state": {"all"}, "page": {strconv.Itoa(page)}}
	if t.github {
		query.Set("per_page", strconv.Itoa(size))
	} else {
		query.Set("limit", strconv.Itoa(size))
		query.Set("type", "issues")
	}
	raw, err := t.call(ctx, "GET", "/issues?"+query.Encode(), nil)
	if err != nil {
		return nil, err
	}
	rows, ok := raw.([]any)
	if !ok || len(rows) > size {
		return nil, errIssueProvider
	}
	issues := make([]map[string]any, 0, len(rows))
	for _, item := range rows {
		row := agentObject(item)
		if row["pull_request"] != nil {
			continue
		}
		if agentNumber(row["number"]) < 1 {
			return nil, errIssueProvider
		}
		issue := normalizeIssue(row)
		issues = append(issues, map[string]any{
			"number": issue["number"], "state": issue["state"], "title": issue["title"],
			"labels": issue["labels"], "updatedAt": issue["updatedAt"],
		})
	}
	result := map[string]any{"issues": issues, "page": page}
	if len(rows) == size {
		result["nextPage"] = page + 1
	}
	return result, nil
}

type issueInput struct {
	title, body *string
	labels      []string
	status      string
}

func parseIssueInput(b map[string]any, create bool) (issueInput, bool) {
	var in issueInput
	if title, set := b["title"]; set || create {
		text, _ := title.(string)
		text = strings.TrimSpace(text)
		if text == "" || utf8.RuneCountInString(text) > 250 {
			return in, false
		}
		in.title = &text
	}
	if raw, set := b["body"]; set {
		text, ok := raw.(string)
		if !ok || utf8.RuneCountInString(text) > 65536 {
			return in, false
		}
		in.body = &text
	}
	if raw, set := b["labels"]; set {
		items, ok := raw.([]any)
		if !ok || len(items) > 20 {
			return in, false
		}
		in.labels = []string{}
		for _, item := range items {
			name, ok := item.(string)
			name = strings.TrimSpace(name)
			if !ok || utf8.RuneCountInString(name) > 50 || strings.Contains(name, ",") || strings.HasPrefix(name, "status:") {
				return in, false
			}
			if name != "" && !slices.Contains(in.labels, name) {
				in.labels = append(in.labels, name)
			}
		}
	}
	if raw, set := b["status"]; set {
		in.status, _ = raw.(string)
		if !slices.Contains([]string{"backlog", "todo", "doing", "review", "done"}, in.status) {
			return in, false
		}
	} else if create {
		in.status = "backlog"
	}
	return in, in.title != nil || in.body != nil || in.labels != nil || in.status != ""
}

var issueLabelColors = map[string]string{"status:todo": "c5def5", "status:doing": "fbca04", "status:review": "d4c5f9", "bug": "d73a4a", "enhancement": "a2eeef", "chore": "cfd3d7"}

func (t *issueTarget) labelIDs(ctx context.Context, names []string, seed bool) (map[string]int64, error) {
	raw, err := t.list(ctx, "/labels")
	if err != nil {
		return nil, err
	}
	ids := map[string]int64{}
	for _, item := range raw {
		row := agentObject(item)
		ids[strings.ToLower(bodyString(row, "name"))] = agentNumber(row["id"])
	}
	if seed {
		names = append([]string{"status:todo", "status:doing", "status:review"}, names...)
	}
	for _, name := range names {
		key := strings.ToLower(name)
		if _, set := ids[key]; set {
			continue
		}
		color := issueLabelColors[key]
		if color == "" {
			color = "ededed"
		}
		item, err := t.call(ctx, "POST", "/labels", map[string]string{"name": name, "color": color})
		if err != nil {
			return nil, err
		}
		id := agentNumber(agentObject(item)["id"])
		if !t.github && id <= 0 {
			return nil, errIssueProvider
		}
		ids[key] = id
	}
	return ids, nil
}

func (t *issueTarget) labelPayload(names []string, ids map[string]int64) any {
	if t.github {
		return names
	}
	out := make([]int64, 0, len(names))
	for _, name := range names {
		out = append(out, ids[strings.ToLower(name)])
	}
	return out
}

func statusLabel(status string) string {
	switch status {
	case "todo", "doing", "review":
		return "status:" + status
	}
	return ""
}

func (t *issueTarget) create(ctx context.Context, in issueInput) (map[string]any, error) {
	payload := map[string]any{"title": *in.title, "body": ""}
	if in.body != nil {
		payload["body"] = *in.body
	}
	labels := in.labels
	status := statusLabel(in.status)
	if status != "" {
		labels = append([]string{status}, labels...)
	}
	if len(labels) > 0 {
		ids, err := t.labelIDs(ctx, labels, status != "")
		if err != nil {
			return nil, err
		}
		payload["labels"] = t.labelPayload(labels, ids)
	}
	raw, err := t.call(ctx, "POST", "/issues", payload)
	if err != nil {
		return nil, err
	}
	issue := normalizeIssue(agentObject(raw))
	n := agentNumber(issue["number"])
	if n <= 0 {
		return nil, errIssueProvider
	}
	if in.status == "done" {
		path := "/issues/" + strconv.FormatInt(n, 10)
		if _, err := t.call(ctx, "PATCH", path, map[string]string{"state": "closed"}); err != nil {
			return nil, err
		}
		return t.issue(ctx, path)
	}
	return issue, nil
}

func (t *issueTarget) editLabels(ctx context.Context, path string, current []string, in issueInput) error {
	status := statusLabel(in.status)
	existing := []string{}
	for _, name := range current {
		if strings.HasPrefix(name, "status:") {
			existing = append(existing, name)
		}
	}
	wanted := []string{}
	if in.status == "" {
		wanted = append(wanted, existing...)
	} else if status != "" {
		wanted = append(wanted, status)
	}
	wanted = append(wanted, in.labels...)
	ids, err := t.labelIDs(ctx, wanted, in.status != "")
	if err != nil {
		return err
	}
	if in.labels != nil {
		_, err = t.call(ctx, "PUT", path+"/labels", map[string]any{"labels": t.labelPayload(wanted, ids)})
		return err
	}
	for _, name := range existing {
		if name == status {
			continue
		}
		id := url.PathEscape(name)
		if !t.github {
			n := ids[strings.ToLower(name)]
			if n <= 0 {
				return errIssueProvider
			}
			id = strconv.FormatInt(n, 10)
		}
		if _, err = t.call(ctx, "DELETE", path+"/labels/"+id, nil); err != nil {
			return err
		}
	}
	if status != "" && !slices.Contains(existing, status) {
		_, err = t.call(ctx, "POST", path+"/labels", map[string]any{"labels": t.labelPayload([]string{status}, ids)})
	}
	return err
}

func (t *issueTarget) patch(ctx context.Context, path string, issue map[string]any, in issueInput) (map[string]any, error) {
	payload := map[string]string{}
	if in.title != nil && issue["title"] != *in.title {
		payload["title"] = *in.title
	}
	if in.body != nil && issue["body"] != *in.body {
		payload["body"] = *in.body
	}
	if in.labels != nil || in.status != "" {
		names, _ := issue["labels"].([]string)
		if err := t.editLabels(ctx, path, names, in); err != nil {
			return nil, err
		}
	}
	if in.status != "" {
		state := "open"
		if in.status == "done" {
			state = "closed"
		}
		if issue["state"] != state {
			payload["state"] = state
		}
	}
	if len(payload) > 0 {
		if _, err := t.call(ctx, "PATCH", path, payload); err != nil {
			return nil, err
		}
	}
	return t.issue(ctx, path)
}

func (t *issueTarget) execute(ctx context.Context, method, path string, in issueInput, comment string) (map[string]any, error) {
	if path == "/issues" {
		if method == "GET" {
			return t.board(ctx)
		}
		issue, err := t.create(ctx, in)
		return map[string]any{"issue": issue}, err
	}
	issue, err := t.issue(ctx, path)
	if err != nil {
		return nil, err
	}
	if method == "GET" {
		raw, err := t.list(ctx, path+"/comments")
		if err != nil {
			return nil, err
		}
		comments := []map[string]any{}
		for _, item := range raw {
			row := agentObject(item)
			if agentNumber(row["id"]) > 0 {
				comments = append(comments, normalizeComment(row))
			}
		}
		return map[string]any{"issue": issue, "comments": comments}, nil
	}
	if method == "POST" {
		raw, err := t.call(ctx, "POST", path+"/comments", map[string]string{"body": comment})
		return map[string]any{"comment": normalizeComment(agentObject(raw))}, err
	}
	updated, err := t.patch(ctx, path, issue, in)
	return map[string]any{"issue": updated}, err
}

func projectIssue(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps) {
	path := "/issues"
	if raw := r.PathValue("number"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			server.WriteError(w, 400, "invalid_issue_ref")
			return
		}
		path += "/" + strconv.Itoa(n)
	}
	actor := r.URL.Query().Get("actorUid")
	var summaryPage int
	if values, ok := r.URL.Query()["summaryPage"]; ok && path == "/issues" && r.Method == "GET" {
		n, err := strconv.ParseUint(values[0], 10, 31)
		if len(values) != 1 || err != nil || n == 0 {
			server.WriteError(w, 400, "invalid_issue_page")
			return
		}
		summaryPage = int(n)
	}
	var in issueInput
	var comment string
	if r.Method != "GET" {
		b, err := server.ReadJSONMap(r)
		actor = bodyString(b, "actorUid")
		if !isSafeUID(actor) {
			actor = ""
		}
		if r.Method == "POST" && path != "/issues" {
			raw := bodyString(b, "body")
			comment = strings.TrimSpace(raw)
			if err != nil || comment == "" || utf8.RuneCountInString(raw) > 65536 {
				server.WriteError(w, 400, "invalid_comment_body")
				return
			}
		} else {
			var valid bool
			create := r.Method == "POST"
			in, valid = parseIssueInput(b, create)
			if err != nil || !valid {
				reason := "invalid_issue_patch"
				if create {
					reason = "invalid_issue_input"
				}
				server.WriteError(w, 400, reason)
				return
			}
		}
	}
	p := repositoryProject(w, r, d)
	if p == nil {
		return
	}
	target := resolveIssues(w, r, d, p, actor)
	if target == nil {
		return
	}
	var result map[string]any
	var err error
	if summaryPage > 0 {
		result, err = target.boardSummaries(r.Context(), summaryPage)
	} else {
		result, err = target.execute(r.Context(), r.Method, path, in, comment)
	}
	if errors.Is(err, errIssueMissing) {
		server.WriteError(w, 404, "not_found")
		return
	}
	if errors.Is(err, errIssueForbidden) {
		server.WriteError(w, 403, "forbidden")
		return
	}
	if err != nil {
		server.WriteError(w, 502, "issue_provider_failed")
		return
	}
	code := 200
	if r.Method == "POST" {
		code = 201
	}
	server.WriteJSON(w, code, result)
}

func registerProjectIssues(mux *http.ServeMux, d PlatformStateAPIDeps) {
	for _, pattern := range []string{"GET /workspaces/{slug}/projects/{pid}/issues", "GET /workspaces/{slug}/projects/{pid}/issues/{number}", "POST /workspaces/{slug}/projects/{pid}/issues", "PATCH /workspaces/{slug}/projects/{pid}/issues/{number}", "POST /workspaces/{slug}/projects/{pid}/issues/{number}/comments"} {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) { projectIssue(w, r, d) })
	}
}

// ProjectWelcomeIssue is only for a newly created native repository. A linked
// GitHub repository is never an issue target during project provisioning.
func (d PlatformStateAPIDeps) ProjectWelcomeIssue(ctx context.Context, wid, pid, name string, id int64) error {
	if d.GitHost == nil || id <= 0 {
		return errIssueProvider
	}
	repo := hosts.GitRepoRef{Owner: hosts.WorkspaceGiteaOrg(wid), Repo: hosts.ProjectRepoName(pid)}
	current, err := d.GitHost.BoundProjectRepoID(ctx, repo)
	if err != nil || current != strconv.FormatInt(id, 10) {
		return errIssueProvider
	}
	target := issueTarget{request: func(ctx context.Context, method, path string, b any) (any, int, error) {
		return d.GitHost.ProjectRequest(ctx, repo, hosts.GiteaUsername(wid), method, path, b)
	}}
	title := "👋 Welcome to your Board"
	body := `This card is the first item of work in ` + name + ` — and the Board is where work lives.

**How it works**

- Every card is a real issue in your project's repo. Your Agent sees and manages them too.
- Drag cards between columns as work moves: **Backlog → To do → Doing → Review → Done**.
- Moving a card to **Done** closes it; Pulse counts it as shipped that week.
- Tap a card to open it — edit the description, add labels, comments, and screenshots.
- Label something **bug** and Pulse tracks it in your bug backlog until it's fixed.

**Let your Agent drive**

Ask in chat: "add a card for …", "move the login card to Done", "what's on the board?" — your Agent keeps the Board honest while you build.

When you've had a look around, drag this card to **Done**. That's your first ship. 🚀
`
	_, err = target.create(ctx, issueInput{title: &title, body: &body, status: "todo"})
	return err
}
