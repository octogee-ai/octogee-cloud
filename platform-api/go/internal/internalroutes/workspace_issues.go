package internalroutes

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

func (t *workspaceTarget) issueRequest(w http.ResponseWriter, r *http.Request, b fileObject) {
	path := "/issues"
	if raw := r.PathValue("number"); raw != "" {
		num, err := strconv.Atoi(raw)
		if err != nil || num < 1 {
			server.WriteError(w, 400, "Invalid issue number")
			return
		}
		path += "/" + strconv.Itoa(num)
	}
	if strings.HasSuffix(r.URL.Path, "/attachments") || r.PathValue("assetId") != "" {
		t.attachment(w, r, path)
		return
	}
	var in issueInput
	var comment string
	if strings.HasSuffix(r.URL.Path, "/comments") {
		comment = strings.TrimSpace(bodyString(b, "body"))
		if comment == "" || utf8.RuneCountInString(comment) > 65536 {
			server.WriteError(w, 400, "Invalid comment")
			return
		}
	} else if r.Method != "GET" {
		if strings.HasSuffix(r.URL.Path, "/move") {
			b = fileObject{"status": b["status"]}
		} else if r.Method == "PATCH" {
			delete(b, "status")
		}
		var valid bool
		in, valid = parseIssueInput(b, r.Method == "POST")
		if !valid {
			server.WriteError(w, 400, "Invalid issue input")
			return
		}
	}
	result, err := t.execute(r.Context(), r.Method, path, in, comment)
	if errors.Is(err, errIssueMissing) {
		server.WriteError(w, 404, "Issue not found")
		return
	}
	if errors.Is(err, errIssueForbidden) {
		server.WriteError(w, 403, "issue_provider_forbidden")
		return
	}
	if err != nil {
		server.WriteError(w, 502, "issue_provider_failed")
		return
	}
	if r.Method == "GET" && path != "/issues" {
		assets, err := t.issueAssets(r.Context(), path)
		if err != nil {
			server.WriteError(w, 502, "attachment_listing_failed")
			return
		}
		result["attachments"] = assets
	}
	code := 200
	if r.Method == "POST" {
		code = 201
	}
	server.WriteJSON(w, code, result)
}
