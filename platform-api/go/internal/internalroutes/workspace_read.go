package internalroutes

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const canvasDocument = ".octogee/canvas.json"

func validViewPath(name string) bool {
	if validateFilePath(name, true) != "" || strings.TrimSpace(name) != name {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		if strings.HasPrefix(part, ".") {
			return false
		}
		switch part {
		case "BUILDS.md", "HEARTBEAT.md", "IDENTITY.md", "preview", "node_modules", "crew-webhooks.json":
			return false
		}
	}
	return true
}
func (t *workspaceTarget) canRead(name string, dir bool) bool {
	if !t.member {
		return true
	}
	if dir {
		return name == "" || name == "notes"
	}
	return name == "README.md" || name == canvasDocument || path.Dir(name) == "notes" && strings.HasSuffix(name, ".md")
}
func fileContents(name, ref string) string {
	suffix := fileSuffix(name)
	if ref != "" {
		suffix += "?ref=" + url.QueryEscape(ref)
	}
	return suffix
}
func fileFailure(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errIssueMissing) {
		server.WriteError(w, 404, "File not found")
	} else if errors.Is(err, errIssueForbidden) {
		server.WriteError(w, 403, "Repository permission denied")
	} else {
		server.WriteError(w, 502, "Repository request failed")
	}
	return true
}
func (t *workspaceTarget) fileRequest(w http.ResponseWriter, r *http.Request, b fileObject) {
	ctx := r.Context()
	ref := r.URL.Query().Get("ref")
	if ref != "" && !validGitRef(ref) {
		server.WriteError(w, 400, "Invalid ref")
		return
	}
	switch r.URL.Path {
	case "/branches", "/tree":
		t.index(ctx, w, ref, r.URL.Path == "/tree")
		return
	case "/upload":
		t.upload(ctx, w, b)
		return
	case "/save":
		t.save(ctx, w, b)
		return
	}
	name := fileQuery(r, b, "path")
	single := r.URL.Path == "/file"
	if single && name == "" || name != "" && validateFilePath(name, true) != "" {
		server.WriteError(w, 400, "Invalid path")
		return
	}
	if name != "" && !validViewPath(name) && !(single && name == canvasDocument) || !t.canRead(name, !single) {
		server.WriteError(w, 403, "Access denied")
		return
	}
	if r.Method == "POST" {
		entries, ok := b["entries"].([]any)
		if !ok {
			server.WriteError(w, 400, "Invalid commit entries")
			return
		}
		requested := []fileObject{}
		for _, v := range entries {
			item := agentObject(v)
			filename := bodyString(item, "path")
			source, present := item["source"]
			if !validViewPath(filename) || parentOf(filename) != name || present && source != "blob" && source != "git" {
				server.WriteError(w, 400, "Invalid commit entries")
				return
			}
			if !t.canRead(filename, false) {
				server.WriteError(w, 403, "Access denied")
				return
			}
			requested = append(requested, item)
		}
		t.commits(ctx, w, ref, requested)
		return
	}
	assets, _, err := t.readAssets(ctx, ref)
	if fileFailure(w, err) {
		return
	}
	if single {
		t.singleFile(ctx, w, name, ref, assets[name])
		return
	}
	files, err := t.listFiles(ctx, name, ref, assets)
	if fileFailure(w, err) {
		return
	}
	if r.URL.Path == "/files/commits" {
		t.commits(ctx, w, ref, files)
		return
	}
	server.WriteJSON(w, 200, fileObject{"files": files, "readOnly": t.github})
}
func (t *workspaceTarget) index(ctx context.Context, w http.ResponseWriter, ref string, tree bool) {
	if ref == "" || !tree {
		info, err := t.call(ctx, "GET", "", nil)
		if fileFailure(w, err) {
			return
		}
		ref = bodyString(agentObject(info), "default_branch")
		if ref == "" {
			ref = "main"
		}
		if !validGitRef(ref) {
			server.WriteError(w, 502, "Invalid default branch")
			return
		}
	}
	if !tree {
		raw, err := t.call(ctx, "GET", "/branches", nil)
		if fileFailure(w, err) {
			return
		}
		list, _ := raw.([]any)
		branches := []fileObject{}
		for _, item := range list {
			if name := bodyString(agentObject(item), "name"); name != "" {
				branches = append(branches, fileObject{"name": name, "isDefault": name == ref})
			}
		}
		server.WriteJSON(w, 200, fileObject{"branches": branches, "default": ref})
		return
	}
	raw, err := t.call(ctx, "GET", "/git/trees/"+url.PathEscape(ref)+"?recursive=true", nil)
	if fileFailure(w, err) {
		return
	}
	assets, _, err := t.readAssets(ctx, ref)
	if fileFailure(w, err) {
		return
	}
	row := agentObject(raw)
	nodes, _ := row["tree"].([]any)
	sources := map[string]string{}
	for name := range assets {
		if validViewPath(name) && t.canRead(name, false) {
			sources[name] = "blob"
		}
	}
	for _, node := range nodes {
		entry := agentObject(node)
		name := bodyString(entry, "path")
		if entry["type"] == "blob" && validViewPath(name) && t.canRead(name, false) {
			sources[name] = "git"
		}
	}
	paths := make([]string, 0, len(sources))
	for name := range sources {
		paths = append(paths, name)
	}
	sort.Strings(paths)
	files := make([]fileObject, 0, len(paths))
	for _, name := range paths {
		files = append(files, fileObject{"path": name, "source": sources[name]})
	}
	server.WriteJSON(w, 200, fileObject{"files": files, "paths": paths, "truncated": row["truncated"] == true})
}

func parentOf(name string) string {
	i := strings.LastIndexByte(name, '/')
	if i < 0 {
		return ""
	}
	return name[:i]
}
func (t *workspaceTarget) listFiles(ctx context.Context, name, ref string, assets workspaceManifest) ([]fileObject, error) {
	raw, err := t.call(ctx, "GET", fileContents(name, ref), nil)
	if err != nil && !errors.Is(err, errIssueMissing) {
		return nil, err
	}
	entries, _ := raw.([]any)
	byPath := map[string]fileObject{}
	for _, entry := range entries {
		row := agentObject(entry)
		key := bodyString(row, "path")
		dir := row["type"] == "dir"
		if !validViewPath(key) || parentOf(key) != name || !t.canRead(key, dir) {
			continue
		}
		kind := "file"
		if dir {
			kind = "dir"
		}
		byPath[key] = fileObject{"path": key, "name": path.Base(key), "size": agentNumber(row["size"]), "type": kind, "source": "git"}
	}
	prefix := name
	if prefix != "" {
		prefix += "/"
	}
	for key, row := range assets {
		if !validViewPath(key) || !strings.HasPrefix(key, prefix) || !t.canRead(key, false) {
			continue
		}
		base, _, dir := strings.Cut(strings.TrimPrefix(key, prefix), "/")
		p := prefix + base
		if byPath[p] != nil || !t.canRead(p, dir) {
			continue
		}
		item := fileObject{"path": p, "name": base, "size": row["size"], "type": "file", "source": "blob"}
		if dir {
			item["type"] = "dir"
			item["size"] = 0
		} else if row["hasThumbnail"] == true {
			if signed, err := t.urlFor(ctx, t.prefix+"/.thumbs/"+key+".png"); err == nil {
				item["thumbnailUrl"] = signed
			}
		}
		byPath[p] = item
	}
	files := make([]fileObject, 0, len(byPath))
	for _, entry := range byPath {
		files = append(files, entry)
	}
	sort.Slice(files, func(i, j int) bool {
		if files[i]["type"] != files[j]["type"] {
			return files[i]["type"] == "dir"
		}
		return bodyString(files[i], "name") < bodyString(files[j], "name")
	})
	return files, nil
}
func (t *workspaceTarget) singleFile(ctx context.Context, w http.ResponseWriter, name, ref string, asset fileObject) {
	if asset != nil {
		href, err := t.urlFor(ctx, bodyString(asset, "gcsPath"))
		if fileFailure(w, err) {
			return
		}
		server.WriteJSON(w, 200, fileObject{"content": nil, "downloadUrl": href, "mimeType": asset["mimeType"], "size": asset["size"], "path": name, "source": "blob"})
		return
	}
	raw, err := t.call(ctx, "GET", fileContents(name, ref), nil)
	if fileFailure(w, err) {
		return
	}
	row := agentObject(raw)
	if row["encoding"] == "none" {
		server.WriteJSON(w, 413, fileObject{"error": "File too large to display inline", "code": "FILE_TOO_LARGE", "size": row["size"], "path": name})
		return
	}
	if row == nil || row["type"] != nil && row["type"] != "file" || row["path"] != nil && row["path"] != name {
		server.WriteError(w, 404, "File not found")
		return
	}
	content, err := base64.StdEncoding.DecodeString(bodyString(row, "content"))
	if fileFailure(w, err) {
		return
	}
	server.WriteJSON(w, 200, fileObject{"content": string(content), "path": name, "sha": row["sha"], "source": "git", "writable": !t.github && t.canRead(name, false)})
}
func (t *workspaceTarget) commits(ctx context.Context, w http.ResponseWriter, ref string, files []fileObject) {
	commits := fileObject{}
	out := fileObject{"commits": commits}
	names := []string{}
	for _, file := range files {
		if file["source"] == "blob" {
			continue
		}
		if len(names) >= 40 {
			out["truncated"] = true
			break
		}
		if name := bodyString(file, "path"); !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	var group sync.WaitGroup
	var lock sync.Mutex
	limit := make(chan struct{}, 6)
	for _, name := range names {
		limit <- struct{}{}
		group.Add(1)
		go func() {
			defer group.Done()
			defer func() { <-limit }()
			args := url.Values{"path": {name}}
			if t.github {
				args.Set("per_page", "1")
			} else {
				args.Set("limit", "1")
				args.Set("stat", "false")
			}
			if ref != "" {
				args.Set("sha", ref)
			}
			raw, err := t.call(ctx, "GET", "/commits?"+args.Encode(), nil)
			list, _ := raw.([]any)
			if err != nil || len(list) == 0 {
				return
			}
			row := agentObject(list[0])
			entry := agentObject(row["commit"])
			author := agentObject(entry["author"])
			msg, _, _ := strings.Cut(bodyString(entry, "message"), "\n")
			lock.Lock()
			commits[name] = fileObject{"message": strings.TrimSuffix(msg, "\r"), "date": nonEmpty(author["date"], agentObject(entry["committer"])["date"]), "authorName": nonEmpty(author["name"], agentObject(row["author"])["login"]), "sha": bodyString(row, "sha")}
			lock.Unlock()
		}()
	}
	group.Wait()
	server.WriteJSON(w, 200, out)
}
