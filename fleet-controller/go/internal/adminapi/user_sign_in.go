package adminapi

import (
	"crypto/rand"
	"encoding/base64"
	"net/http"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type SignInHosts struct {
	Chat *hosts.MattermostChatHost
	Git  *hosts.GiteaGitHost
}

func signInRefusal(user *platformstate.PlatformUserRecord) string {
	status := user.Provisioning.Status
	if status == "" {
		status = user.OpenClaw.Status
	}
	if status != "complete" || !isValidAddressableID(ptrStringValue(user.Slug)) {
		return "the user has not finished provisioning"
	}
	if !AccountAllowsInteractiveAccess(user) {
		return "the user's account is not active"
	}
	return ""
}

func handleUserSignIn(deps *ServerDeps) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		uid := r.PathValue("uid")
		ctx := r.Context()
		reject := func(code int, msg string) { writeJSON(w, code, map[string]any{"uid": uid, "error": msg}) }
		actor, ok := ActorFromRequest(r)
		if !ok || !actor.IsAdmin || actor.UID == "" {
			reject(403, "Admin access required")
			return
		}
		clients := deps.SignIn
		if clients.Chat == nil || clients.Git == nil {
			reject(501, "user sign-in management unavailable")
			return
		}
		user, err := deps.Store.Users.Get(ctx, uid)
		if err != nil {
			reject(500, "user lookup failed")
			return
		}
		if user == nil {
			reject(404, "user not found")
			return
		}
		slug := ptrStringValue(user.Slug)
		if reason := signInRefusal(user); reason != "" {
			reject(409, reason)
			return
		}
		input := MutationInput{Req: r, What: "issue one-time passwords", Why: "operator issued sign-in passwords",
			Target: map[string]any{"uid": uid, "slug": slug}, PreActionStatus: map[string]any{"provisioningStatus": "complete"},
			Mutation: map[string]any{"kind": "issue-one-time-passwords", "systems": []string{"chat", "git"}}}
		respondMutationOutcome(w, r, deps.Auditor, input, 200, nil, func(claim AuditClaim) (map[string]any, MutationClassification, error) {
			fail := func(status int, reason string) (map[string]any, MutationClassification, error) {
				return nil, MutationClassification{}, &HTTPRefusalError{Status: status, Body: map[string]any{"error": reason, "operationId": claim.AuditID}}
			}
			current, err := deps.Store.Users.Get(ctx, uid)
			if err != nil {
				return fail(500, "user lookup failed")
			}
			if current == nil || ptrStringValue(current.Slug) != slug {
				return fail(409, "user changed before sign-in update")
			}
			if reason := signInRefusal(current); reason != "" {
				return fail(409, reason)
			}
			var raw [36]byte
			if _, err := rand.Read(raw[:]); err != nil {
				return fail(500, "password generation unavailable")
			}
			chat, git := base64.RawURLEncoding.EncodeToString(raw[:18]), base64.RawURLEncoding.EncodeToString(raw[18:])
			// Upstream messages can contain request data. Only fixed error messages
			// and the systems affected are safe in the audit record.
			if err := clients.Chat.SetUserPassword(ctx, slug, chat); err != nil {
				return fail(502, "chat sign-in update failed")
			}
			gitUser, err := clients.Git.SetUserPassword(ctx, slug, git)
			if err != nil {
				return fail(502, "chat sign-in updated but Git update failed")
			}
			return map[string]any{"operationId": claim.AuditID, "chat": map[string]any{"username": slug, "password": chat},
				"git": map[string]any{"username": gitUser, "password": git}}, MutationClassification{}, nil
		})
	}
}
