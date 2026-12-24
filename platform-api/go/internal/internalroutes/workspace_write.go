package internalroutes

import (
	"context"
	"encoding/base64"
	"net/http"
	"path"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var textExtension = regexp.MustCompile("(?i)^\\.(md|mdx|txt|json|ts|tsx|js|jsx|html|css|yml|yaml|toml|env|sh|py|astro|xml|csv|sql|graphql|gql|svelte|vue)$")

func (t *workspaceTarget) putContent(ctx context.Context, name, encoded, msg string) (any, error) {
	filename := fileContents(name, t.checkpoint)
	prev, status, err := t.request(ctx, "GET", filename, nil)
	if err != nil || status != 404 && status != 200 {
		if err == nil && !t.github && status == 403 {
			return nil, errIssueForbidden
		}
		return nil, errIssueProvider
	}
	body := fileObject{"message": msg, "content": encoded}
	method := "POST"
	if status == 200 {
		row := agentObject(prev)
		if bodyString(row, "sha") == "" || row["type"] != nil && row["type"] != "file" {
			return nil, errIssueProvider
		}
		body["sha"] = row["sha"]
		method = "PUT"
	}
	if t.checkpoint != "" {
		body["branch"] = t.checkpoint
	}
	if t.actor.UID != "" {
		email := t.actor.Email
		if email == "" {
			email, err = hosts.PlaceholderEmail(t.actor.WorkspaceSlug)
			if err != nil {
				return nil, err
			}
		}
		body["author"] = fileObject{"name": nonEmpty(t.actor.Name, t.actor.WorkspaceSlug), "email": email}
	}
	raw, err := t.call(ctx, method, fileSuffix(name), body)
	if err != nil {
		return nil, err
	}
	return agentObject(agentObject(raw)["content"])["sha"], nil
}
func (t *workspaceTarget) save(ctx context.Context, w http.ResponseWriter, b fileObject) {
	name := bodyString(b, "path")
	content, ok := b["content"].(string)
	if !ok || !validViewPath(name) && name != canvasDocument {
		server.WriteError(w, 400, "Invalid path or content")
		return
	}
	if !textExtension.MatchString(path.Ext(name)) {
		server.WriteJSON(w, 400, fileObject{"error": "Only text files can be saved", "code": "NOT_TEXT"})
		return
	}
	if len(content) > 1<<20 {
		server.WriteJSON(w, 413, fileObject{"error": "Content too large", "code": "TOO_LARGE"})
		return
	}
	if !t.canRead(name, false) || t.github {
		server.WriteJSON(w, 403, fileObject{"error": "Access denied", "code": "PATH_NOT_WRITABLE"})
		return
	}
	kind := "canvas"
	if strings.HasPrefix(name, "notes/") {
		kind = "notes"
	}
	author := t.actor.Name
	if author == "" {
		author = t.actor.WorkspaceSlug
	}
	sha, err := t.putContent(ctx, name, base64.StdEncoding.EncodeToString([]byte(content)), kind+": edit "+name+" — "+author+" via Octogee Canvas")
	if fileFailure(w, err) {
		return
	}
	server.WriteJSON(w, 200, fileObject{"ok": true, "sha": sha, "provider": "gitea"})
}
func (t *workspaceTarget) upload(ctx context.Context, w http.ResponseWriter, b fileObject) {
	files, _ := b["files"].([]any)
	if len(files) == 0 {
		server.WriteError(w, 400, "Missing files")
		return
	}
	results := make([]fileObject, 0, len(files))
	for _, raw := range files {
		file := agentObject(raw)
		name := bodyString(file, "path", "name")
		content, ok := file["content"].(string)
		status := "blocked"
		if ok && validViewPath(name) && !t.member && !t.github {
			status = "error"
			if _, err := base64.StdEncoding.DecodeString(content); err == nil {
				if _, err := t.putContent(ctx, name, content, "upload: "+name); err == nil {
					status = "ok"
				}
			}
		}
		results = append(results, fileObject{"name": name, "status": status})
	}
	server.WriteJSON(w, 200, fileObject{"results": results})
}
