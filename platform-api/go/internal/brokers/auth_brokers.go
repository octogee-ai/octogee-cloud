package brokers

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const (
	WorkspaceCommitProofPath  = "/internal/workspace/commit"
	OwnerAutomationsProofPath = "/internal/owner-automations"
	proofMaxAgeMs             = 30_000
)

var (
	timestampDigitsRe = regexp.MustCompile(`^\d{10,16}$`)
	sha256SignatureRe = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

func ComputeProofSignature(domain, secret, timestamp, path, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write([]byte(domain + "\n" + timestamp + "\n" + path + "\n" + body))
	return hex.EncodeToString(mac.Sum(nil))
}

func signaturesEqualHex(actual, expected string) bool {
	if !sha256SignatureRe.MatchString(actual) || !sha256SignatureRe.MatchString(expected) {
		return false
	}
	a, errA := hex.DecodeString(actual)
	b, errB := hex.DecodeString(expected)
	if errA != nil || errB != nil {
		return false
	}
	return hmac.Equal(a, b)
}

func freshProofTimestamp(ts string, nowMs int64) bool {
	if !timestampDigitsRe.MatchString(ts) {
		return false
	}
	n, err := strconv.ParseInt(ts, 10, 64)
	if err != nil {
		return false
	}
	return math.Abs(float64(nowMs-n)) <= proofMaxAgeMs
}

type AuthBrokersStore interface {
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	ListUsersByGateway(ctx context.Context, gatewayID string) ([]platformstate.PlatformUserRecord, error)
	GetUserSecret(ctx context.Context, uid, secretID string) (*platformstate.UserSecret, error)
	GetWorkspace(ctx context.Context, slug string) (*platformstate.WorkspaceRecord, error)
	GetWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string) (*platformstate.WorkspaceProject, error)
	GetWorkspaceChannel(ctx context.Context, scope platformstate.WorkspaceChannelScope, channelID string) (*platformstate.WorkspaceChannel, error)
}

type AuthBrokersDeps struct {
	Store              AuthBrokersStore
	TurnVerifier       *TurnVerifier
	ResolveFileTarget  workspaceFileResolver
	VerifyChannelReady func(ctx context.Context, uid, channelID, gatewayID string) (map[string]any, error)
	VerifyOwnerTurn    func(ctx context.Context, r *http.Request, gatewayID, agentID, ownerUID string, owner *platformstate.PlatformUserRecord, body map[string]any) (string, string, bool)
	AutomationLimiter  *middleware.RateLimiter
	Now                func() time.Time
}

func requireActiveAccount(store AuthBrokersStore, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "Unauthenticated")
			return
		}
		record, err := store.GetUser(r.Context(), user.UID)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "Authentication lookup unavailable")
			return
		}
		if record == nil || !userAllowsInteractive(record) {
			server.WriteError(w, http.StatusForbidden, "Account is not active")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func NewWorkspaceCommitProofBrokerHandler(deps AuthBrokersDeps) http.Handler {
	mux := http.NewServeMux()
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	mux.HandleFunc("POST /verify-proof", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_proof")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok {
			return
		}
		targetMap, _ := body["target"].(map[string]any)
		if targetMap == nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_proof")
			return
		}
		reqAgent := stringValue(targetMap["agentId"])
		reqSlug := stringValue(targetMap["slug"])
		reqProj, projIsStr := targetMap["project"].(string)
		if reqAgent == "" || reqSlug == "" || (targetMap["project"] != nil && (!projIsStr || !projectIDRe.MatchString(reqProj))) {
			server.WriteError(w, http.StatusBadRequest, "invalid_proof")
			return
		}
		parsedSlug, parsedProj, validAgent := slugFromAgentID(reqAgent)
		if !validAgent || parsedSlug != reqSlug || (parsedProj != "" && parsedProj != reqProj) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		if deps.TurnVerifier.AllowLegacyFallback(r, body) && body["proof"] != nil {
			proofMap, _ := body["proof"].(map[string]any)
			if proofMap == nil {
				server.WriteError(w, http.StatusBadRequest, "invalid_proof")
				return
			}
			ts := strings.TrimSpace(stringValue(proofMap["timestamp"]))
			sig := strings.TrimSpace(stringValue(proofMap["signature"]))
			proofBody := stringValue(proofMap["body"])
			if ts == "" || sig == "" || proofBody == "" {
				server.WriteError(w, http.StatusBadRequest, "invalid_proof")
				return
			}
			var signedBody map[string]any
			if err := json.Unmarshal([]byte(proofBody), &signedBody); err != nil {
				server.WriteError(w, http.StatusBadRequest, "invalid_proof")
				return
			}
			sAgent := stringValue(signedBody["agentId"])
			sSlug := stringValue(signedBody["slug"])
			sProj, signedProject := signedBody["project"].(string)
			if sAgent != reqAgent || sSlug != reqSlug || sProj != reqProj || signedProject != projIsStr {
				server.WriteError(w, http.StatusBadRequest, "invalid_proof")
				return
			}
			if !freshProofTimestamp(ts, nowFn().UnixMilli()) {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			ws, err := deps.Store.GetWorkspace(r.Context(), reqSlug)
			if err != nil {
				server.WriteError(w, 503, "proof_unavailable")
				return
			}
			if ws == nil || ws.OwnerUID == "" || (bound.OwnerUID != "" && bound.OwnerUID != ws.OwnerUID) {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			secID := "coachMattermost"
			if parsedProj != "" {
				secID = "projectAgentMattermost-" + parsedProj
			}
			sec, err := deps.Store.GetUserSecret(r.Context(), ws.OwnerUID, secID)
			if err != nil {
				server.WriteError(w, 503, "proof_unavailable")
				return
			}
			if sec == nil || sec.Kind == "connector" || sec.PersonalToken == "" {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			expected := ComputeProofSignature("octogee-workspace-commit-v1", sec.PersonalToken, ts, WorkspaceCommitProofPath, proofBody)
			if !signaturesEqualHex(sig, expected) {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
		} else {
			claims, err := deps.TurnVerifier.VerifyRequest(r, body, bound.GatewayID)
			if err != nil {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			if claims.WorkspaceID != reqSlug || claims.AgentID == "" || claims.AgentID != reqAgent || claims.TaintClass == turncap.TaintUntrustedExternal {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			ws, err := deps.Store.GetWorkspace(r.Context(), reqSlug)
			if err != nil {
				server.WriteError(w, 503, "proof_unavailable")
				return
			}
			if ws == nil || ws.OwnerUID == "" {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			if bound.OwnerUID != "" && bound.OwnerUID != ws.OwnerUID {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			if claims.IsOwner {
				if claims.ActorUID != ws.OwnerUID {
					server.WriteError(w, http.StatusForbidden, "forbidden")
					return
				}
			} else {
				if bound.OwnerUID == "" || reqProj == "" || parsedProj != reqProj {
					server.WriteError(w, http.StatusForbidden, "forbidden")
					return
				}
				channelFinder, hasFinder := deps.Store.(interface {
					FindChannelByMattermostID(context.Context, string) (*platformstate.WorkspaceChannel, error)
				})
				if !hasFinder {
					server.WriteError(w, http.StatusForbidden, "forbidden")
					return
				}
				originCh, cerr := channelFinder.FindChannelByMattermostID(r.Context(), claims.ChannelID)
				if cerr != nil {
					server.WriteError(w, 503, "proof_unavailable")
					return
				}
				if originCh == nil || originCh.ArchivedAt != nil ||
					originCh.Scope.WorkspaceSlug != reqSlug ||
					originCh.Scope.ProjectSlug == nil || *originCh.Scope.ProjectSlug != reqProj {
					server.WriteError(w, http.StatusForbidden, "forbidden")
					return
				}
				actor, aerr := deps.Store.GetUser(r.Context(), claims.ActorUID)
				if aerr != nil {
					server.WriteError(w, 503, "proof_unavailable")
					return
				}
				if !userAllowsInteractive(actor) {
					server.WriteError(w, http.StatusForbidden, "forbidden")
					return
				}
				memberReader, hasReader := deps.Store.(interface {
					ListProjectMembers(context.Context, string, string, string) ([]platformstate.WorkspaceProjectMember, error)
				})
				if !hasReader {
					server.WriteError(w, http.StatusForbidden, "forbidden")
					return
				}
				members, merr := memberReader.ListProjectMembers(r.Context(), reqSlug, reqProj, claims.ActorUID)
				if merr != nil {
					server.WriteError(w, 503, "proof_unavailable")
					return
				}
				if len(members) == 0 {
					server.WriteError(w, http.StatusForbidden, "forbidden")
					return
				}
			}
		}
		var project *platformstate.WorkspaceProject
		if reqProj != "" {
			project, err = deps.Store.GetWorkspaceProject(r.Context(), reqSlug, reqProj)
			if err != nil {
				server.WriteError(w, 503, "proof_unavailable")
				return
			}
			if parsedProj != "" && (project == nil || project.Agent == nil) {
				server.WriteError(w, 403, "forbidden")
				return
			}
			if project == nil {
				server.WriteError(w, 404, "not_found")
				return
			}
		}
		repoOut := checkoutRepository(project)
		if repoOut == nil {
			server.WriteError(w, 503, "proof_unavailable")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, http.StatusOK, map[string]any{"repository": repoOut})
	})
	return mux
}

func NewWorkspaceGitAuthorizationBrokerHandler(deps AuthBrokersDeps) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /authorize", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid workspace git authorization request")
			return
		}
		gwID := strings.TrimSpace(stringValue(body["gatewayId"]))
		slug := strings.TrimSpace(stringValue(body["slug"]))
		access := strings.TrimSpace(stringValue(body["access"]))
		resolveGH, hasResolveGH := body["resolveGithubToken"].(bool)
		projSlug, _ := body["projectSlug"].(string)
		if _, present := body["projectSlug"]; !present || !bareGatewayIDRe.MatchString(gwID) || !platformstate.ValidUsername(slug) ||
			(body["projectSlug"] != nil && !projectIDRe.MatchString(projSlug)) ||
			(access != "read" && access != "write") || !hasResolveGH {
			server.WriteError(w, http.StatusBadRequest, "invalid workspace git authorization request")
			return
		}
		bound, ok := middleware.BoundTenantFromContext(r.Context())
		if !ok || bound.Kind != "gateway" || bound.GatewayID != gwID {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		user, hasUser := middleware.AuthUserFromContext(r.Context())
		if !hasUser || user.UID == "" || len(user.UID) > 256 || strings.Contains(user.UID, "/") {
			server.WriteError(w, http.StatusUnauthorized, "Unauthenticated")
			return
		}
		assigned, err := deps.Store.ListUsersByGateway(r.Context(), gwID)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "store_unavailable")
			return
		}
		found := false
		for _, u := range assigned {
			if u.Slug != nil && *u.Slug == slug {
				found = true
				break
			}
		}
		if !found {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		if deps.ResolveFileTarget == nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		repo, status, message, reason := deps.ResolveFileTarget(r.Context(), slug, projSlug, user.UID, user.WorkspaceSlug, access)
		if status != http.StatusOK {
			result := map[string]any{"error": message}
			if reason != "" {
				result["reason"] = reason
			}
			server.WriteJSON(w, status, result)
			return
		}
		if resolveGH && repo["kind"] == "github-checkout" {
			server.WriteJSON(w, http.StatusConflict, map[string]any{
				"error":  "GitHub project changes must be published through a pull request",
				"reason": "github_pull_request_required",
			})
			return
		}
		var projOut any
		if projSlug != "" {
			projOut = projSlug
		}
		authorName := user.Name
		if authorName == "" {
			authorName = slug
		}
		authorEmail := user.Email
		if authorEmail == "" {
			if ph, perr := hosts.PlaceholderEmail(slug); perr == nil && ph != "" {
				authorEmail = ph
			} else {
				authorEmail = slug + "@octogee.invalid"
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"gatewayId":    gwID,
			"uid":          user.UID,
			"slug":         slug,
			"projectSlug":  projOut,
			"githubToken":  nil,
			"commitAuthor": map[string]any{"name": authorName, "email": authorEmail},
			"repository":   repo,
		})
	})
	return middleware.NewRateLimiter(360, time.Minute, nil, nil).Middleware("user", requireActiveAccount(deps.Store, mux))
}

func NewAutomationAuthorizationBrokerHandler(deps AuthBrokersDeps) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /authorize", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok || len(body) != 1 || stringValue(body["gatewayId"]) != bound.GatewayID {
			if ok {
				server.WriteError(w, http.StatusForbidden, "forbidden")
			}
			return
		}
		authUser, hasUser := middleware.AuthUserFromContext(r.Context())
		if !hasUser || authUser.UID == "" || strings.Contains(authUser.UID, "/") {
			server.WriteError(w, http.StatusUnauthorized, "Unauthenticated")
			return
		}
		if bound.OwnerUID != "" && bound.OwnerUID != authUser.UID {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		u, err := deps.Store.GetUser(r.Context(), authUser.UID)
		if err != nil || !userAllowsInteractive(u) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		if u.Slug == nil || u.Gateway == nil || u.Gateway.GatewayID != bound.GatewayID {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		slug := *u.Slug
		ws, err := deps.Store.GetWorkspace(r.Context(), slug)
		if err != nil || ws == nil || ws.OwnerUID != authUser.UID {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		ch, err := deps.Store.GetWorkspaceChannel(r.Context(), platformstate.WorkspaceChannelScope{WorkspaceSlug: slug}, "coach-dm")
		if err != nil || ch == nil || ch.MattermostChannelID == nil || !mmPostIDRe.MatchString(*ch.MattermostChannelID) {
			server.WriteError(w, http.StatusConflict, "coach_channel_not_ready")
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"slug":           slug,
			"gatewayId":      bound.GatewayID,
			"coachChannelId": *ch.MattermostChannelID,
		})
	})
	return middleware.NewRateLimiter(240, time.Minute, nil, nil).Middleware("user", mux)
}

func NewOwnerAutomationAuthorizationBrokerHandler(deps AuthBrokersDeps) http.Handler {
	mux := http.NewServeMux()
	nowFn := deps.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	mux.HandleFunc("POST /authorize", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		bound, ok := boundGatewayForBroker(w, r, body)
		if !ok || stringValue(body["gatewayId"]) != bound.GatewayID {
			if ok {
				server.WriteError(w, http.StatusForbidden, "forbidden")
			}
			return
		}
		useLegacyProof := deps.TurnVerifier.AllowLegacyFallback(r, body) && body["proof"] != nil
		var agentID, action string
		var legacySigned map[string]any
		var legacyTS, legacySig, legacyBody string
		if useLegacyProof {
			proofMap, _ := body["proof"].(map[string]any)
			if proofMap == nil {
				server.WriteError(w, http.StatusBadRequest, "invalid_proof")
				return
			}
			legacyTS = strings.TrimSpace(stringValue(proofMap["timestamp"]))
			legacySig = strings.TrimSpace(stringValue(proofMap["signature"]))
			legacyBody = stringValue(proofMap["body"])
			if legacyTS == "" || legacySig == "" || legacyBody == "" || len(legacyBody) > 16384 {
				server.WriteError(w, http.StatusBadRequest, "invalid_proof")
				return
			}
			if !freshProofTimestamp(legacyTS, nowFn().UnixMilli()) {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			if err := json.Unmarshal([]byte(legacyBody), &legacySigned); err != nil {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			agentID = stringValue(legacySigned["agentId"])
			action = stringValue(legacySigned["action"])
		} else {
			agentID = stringValue(body["agentId"])
			action = stringValue(body["action"])
		}
		slug, pid, valid := slugFromAgentID(agentID)
		if !valid || pid != "" {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		users, err := deps.Store.ListUsersByGateway(r.Context(), bound.GatewayID)
		if err != nil {
			server.WriteError(w, http.StatusServiceUnavailable, "authorization_unavailable")
			return
		}
		var assigned *platformstate.PlatformUserRecord
		for i := range users {
			if users[i].Slug != nil && *users[i].Slug == slug {
				assigned = &users[i]
				break
			}
		}
		if assigned == nil || !userAllowsInteractive(assigned) || (bound.OwnerUID != "" && bound.OwnerUID != assigned.UID) {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		var ownerMM string
		var coachChID string
		if useLegacyProof {
			sec, err := deps.Store.GetUserSecret(r.Context(), assigned.UID, "coachMattermost")
			if err != nil || sec == nil || sec.PersonalToken == "" {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			expected := ComputeProofSignature("octogee-owner-automation-v1", sec.PersonalToken, legacyTS, OwnerAutomationsProofPath, legacyBody)
			if !signaturesEqualHex(legacySig, expected) {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			if deps.VerifyOwnerTurn != nil {
				var okTurn bool
				ownerMM, coachChID, okTurn = deps.VerifyOwnerTurn(r.Context(), r, bound.GatewayID, agentID, assigned.UID, assigned, legacySigned)
				if !okTurn {
					server.WriteError(w, http.StatusForbidden, "forbidden")
					return
				}
			} else {
				if assigned.MattermostUserID != nil {
					ownerMM = *assigned.MattermostUserID
				}
				if ch, _ := deps.Store.GetWorkspaceChannel(r.Context(), platformstate.WorkspaceChannelScope{WorkspaceSlug: slug}, "coach-dm"); ch != nil && ch.MattermostChannelID != nil {
					coachChID = *ch.MattermostChannelID
				}
			}
		} else if deps.VerifyOwnerTurn != nil {
			if !HasTurnToken(r, body) {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			var okTurn bool
			ownerMM, coachChID, okTurn = deps.VerifyOwnerTurn(r.Context(), r, bound.GatewayID, agentID, assigned.UID, assigned, body)
			if !okTurn {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
		} else {
			claims, verr := deps.TurnVerifier.VerifyRequest(r, body, bound.GatewayID)
			if verr != nil {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			if claims.WorkspaceID != slug || claims.AgentID == "" || claims.AgentID != agentID || !claims.IsOwner || claims.ActorUID != assigned.UID || claims.TaintClass != turncap.TaintTrustedOwner {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			if assigned.MattermostUserID == nil || !mmPostIDRe.MatchString(*assigned.MattermostUserID) {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			ownerMM = *assigned.MattermostUserID
			if claims.ActorMattermostUserID != "" && claims.ActorMattermostUserID != ownerMM {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			ch, cerr := deps.Store.GetWorkspaceChannel(r.Context(), platformstate.WorkspaceChannelScope{WorkspaceSlug: slug}, "coach-dm")
			if cerr != nil || ch == nil || ch.ArchivedAt != nil || ch.MattermostChannelID == nil || *ch.MattermostChannelID != claims.ChannelID {
				server.WriteError(w, http.StatusForbidden, "forbidden")
				return
			}
			coachChID = *ch.MattermostChannelID
		}
		if deps.AutomationLimiter != nil {
			mode := "write"
			if action == "list" {
				mode = "read"
			}
			allowed, _, retryAfter, _ := deps.AutomationLimiter.Allow(bound.GatewayID + ":" + agentID + ":" + mode)
			if !allowed {
				server.WriteJSON(w, http.StatusTooManyRequests, map[string]any{
					"error":             "rate_limited",
					"retryAfterSeconds": retryAfter,
				})
				return
			}
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"gatewayId":             bound.GatewayID,
			"slug":                  slug,
			"agentId":               agentID,
			"ownerMattermostUserId": ownerMM,
			"coachChannelId":        coachChID,
		})
	})
	return mux
}

func NewChannelReadinessAuthorizationBrokerHandler(deps AuthBrokersDeps) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /authorize", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid channel readiness request")
			return
		}
		gwID := strings.TrimSpace(stringValue(body["gatewayId"]))
		chID := strings.TrimSpace(stringValue(body["channelId"]))
		if !bareGatewayIDRe.MatchString(gwID) || !mmPostIDRe.MatchString(chID) {
			server.WriteError(w, http.StatusBadRequest, "invalid channel readiness request")
			return
		}
		bound, ok := middleware.BoundTenantFromContext(r.Context())
		if !ok || bound.Kind != "gateway" || bound.GatewayID != gwID {
			server.WriteError(w, http.StatusForbidden, "forbidden")
			return
		}
		authUser, hasUser := middleware.AuthUserFromContext(r.Context())
		if !hasUser || authUser.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "Unauthenticated")
			return
		}
		if deps.VerifyChannelReady == nil {
			server.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "channel_readiness_unavailable", "retryable": true})
			return
		}
		meta, err := deps.VerifyChannelReady(r.Context(), authUser.UID, chID, gwID)
		if err != nil {
			server.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "channel_readiness_unavailable", "retryable": true})
			return
		}
		if meta == nil {
			server.WriteError(w, http.StatusNotFound, "not_found")
			return
		}
		server.WriteJSON(w, http.StatusOK, meta)
	})
	return middleware.NewRateLimiter(360, time.Minute, nil, nil).Middleware("user", requireActiveAccount(deps.Store, mux))
}
