package internalroutes

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	webhookPath  = regexp.MustCompile(`^(/[A-Za-z0-9_-]+)+(\?[A-Za-z0-9_=&-]+)?$`)
	webhookEvent = regexp.MustCompile(`^[a-z][a-z_]{0,63}$`)
)

// webhookAddress puts a path on the one service that may receive repository
// webhooks, so a caller cannot send a repository's events anywhere else.
func webhookAddress(origin, path string) string {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || u.Scheme != "http" && u.Scheme != "https" || !webhookPath.MatchString(path) || len(path) > 512 {
		return ""
	}
	return u.Scheme + "://" + u.Host + path
}

func registerRepositoryWebhook(mux *http.ServeMux, d PlatformStateAPIDeps) {
	const pattern = " /gitea/{org}/{repo}/webhook"
	ready := func(w http.ResponseWriter) bool {
		if d.GitHost == nil || d.WebhookOrigin == "" {
			server.WriteError(w, 503, "repository_webhook_unavailable")
			return false
		}
		return true
	}
	failed := func(w http.ResponseWriter, err error) bool {
		switch {
		case err == nil:
			return false
		case errors.Is(err, hosts.ErrRepoNotFound):
			server.WriteError(w, 404, "repository_not_found")
		case errors.Is(err, hosts.ErrRepoChanged):
			server.WriteError(w, 409, "repository_changed")
		default:
			server.WriteError(w, 502, "repository_webhook_failed")
		}
		return true
	}
	mux.HandleFunc("PUT"+pattern, func(w http.ResponseWriter, r *http.Request) {
		if !ready(w) {
			return
		}
		var body struct {
			RepositoryID int64    `json:"repositoryId"`
			Path         string   `json:"path"`
			Secret       string   `json:"secret"`
			Events       []string `json:"events"`
		}
		err := server.DecodeJSON(r, &body)
		address := webhookAddress(d.WebhookOrigin, body.Path)
		valid := err == nil && address != "" && body.RepositoryID > 0 && len(body.Secret) >= 32 && len(body.Secret) <= 256 && len(body.Events) > 0 && len(body.Events) <= 32
		for _, event := range body.Events {
			valid = valid && webhookEvent.MatchString(event)
		}
		if !valid {
			server.WriteError(w, 400, "invalid_repository_webhook")
			return
		}
		org, repo := r.PathValue("org"), r.PathValue("repo")
		if failed(w, d.GitHost.PutRepositoryWebhook(r.Context(), org, repo, hosts.RepositoryWebhook{RepositoryID: body.RepositoryID, URL: address, Secret: body.Secret, Events: body.Events})) {
			return
		}
		server.WriteJSON(w, 200, map[string]any{"ok": true, "org": org, "repo": repo, "repositoryId": body.RepositoryID})
	})
	mux.HandleFunc("DELETE"+pattern, func(w http.ResponseWriter, r *http.Request) {
		if !ready(w) {
			return
		}
		id, err := strconv.ParseInt(r.URL.Query().Get("repositoryId"), 10, 64)
		address := webhookAddress(d.WebhookOrigin, r.URL.Query().Get("path"))
		if err != nil || id < 1 || address == "" {
			server.WriteError(w, 400, "invalid_repository_webhook")
			return
		}
		if failed(w, d.GitHost.DeleteRepositoryWebhook(r.Context(), r.PathValue("org"), r.PathValue("repo"), id, address)) {
			return
		}
		w.WriteHeader(204)
	})
}
