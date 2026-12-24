package internalroutes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

const (
	defaultCommitMessage = "agent: workspace commit"
	maxCommitMessageLen  = 5000
	proofTimestampHeader = "x-octogee-agent-proof-timestamp"
	proofSignatureHeader = "x-octogee-agent-proof-signature"
)

var deleteRefusals = map[workspace.GitErrorCode]string{
	workspace.ErrDeleteProtected:    "The platform manages this path, so it cannot be deleted here: ",
	workspace.ErrDeletePathNotFound: "This path is not in the last saved commit: ",
	workspace.ErrDeleteNotSaved:     "This path has content that is not saved yet, so a delete could not be undone. Commit without a delete first, then delete it: ",
	workspace.ErrDeleteUnsafePath:   "This path is a nested repository or runs through a symbolic link: ",
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

type WorkspaceCommitDeps struct {
	Getenv               func(string) string
	Logger               *logging.Logger
	Client               *http.Client
	Runner               workspace.GitRunner
	VerifyProof          func(ctx context.Context, target CommitProofTarget, turnToken string) (workspace.CheckoutRepository, bool, error)
	VerifyLegacyProof    func(ctx context.Context, target CommitProofTarget, ts, sig, rawBody string) (workspace.CheckoutRepository, bool, error)
	TurnSignerConfigured func() bool
	Divert               func(ctx context.Context, dir string, target workspace.BlobTarget, retainLocal bool, excludePaths []string) workspace.DivertResult
}

type CommitProofTarget struct {
	AgentID string  `json:"agentId"`
	Slug    string  `json:"slug"`
	Project *string `json:"project"`
}

func turnCapabilityEnforced(getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	v := strings.ToLower(strings.TrimSpace(getenv("TURN_CAPABILITY_ENFORCE")))
	return v == "true" || v == "1"
}

func extractTurnToken(r *http.Request, body map[string]any) (string, bool, bool) {
	hdrToken := strings.TrimSpace(r.Header.Get(turncap.HeaderName))
	present := hdrToken != ""
	bodyToken := ""
	if raw, exists := body["turnToken"]; exists && raw != nil {
		present = true
		s, ok := raw.(string)
		if !ok {
			return "", true, false
		}
		bodyToken = strings.TrimSpace(s)
	}
	if hdrToken != "" && bodyToken != "" && hdrToken != bodyToken {
		return "", true, false
	}
	tok := hdrToken
	if tok == "" {
		tok = bodyToken
	}
	if present && tok == "" {
		return "", true, false
	}
	return tok, present, true
}

func verifyCommitProofRequest(ctx context.Context, client *http.Client, getenv func(string) string, target CommitProofTarget, turnToken string, legacyProof map[string]string) (workspace.CheckoutRepository, bool, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	baseURL := strings.TrimRight(strings.TrimSpace(getenv("WORKSPACE_COMMIT_PROOF_BROKER_URL")), "/")
	gwID := strings.TrimSpace(getenv("GATEWAY_ID"))
	if baseURL == "" || gwID == "" {
		return workspace.CheckoutRepository{}, false, errors.New("WORKSPACE_COMMIT_PROOF_BROKER_URL and GATEWAY_ID are required")
	}
	sidecarHdrs, err := auth.SidecarBrokerHeaders("", getenv)
	if err != nil {
		return workspace.CheckoutRepository{}, false, err
	}
	reqBody := map[string]any{
		"gatewayId": gwID,
		"target":    target,
	}
	if legacyProof != nil {
		reqBody["proof"] = legacyProof
	}
	payload, _ := json.Marshal(reqBody)
	hdr := make(http.Header)
	hdr.Set("Content-Type", "application/json")
	if turnToken != "" {
		hdr.Set(turncap.HeaderName, turnToken)
	}
	for k, vals := range sidecarHdrs {
		for _, v := range vals {
			hdr.Add(k, v)
		}
	}
	resp, err := auth.InternalFetch(ctx, http.MethodPost, baseURL+"/internal/workspace-commit/verify-proof", hdr, payload, auth.InternalFetchOptions{
		Client:  client,
		Timeout: 10 * time.Second,
		Getenv:  getenv,
	})
	if err != nil {
		return workspace.CheckoutRepository{}, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		return workspace.CheckoutRepository{}, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return workspace.CheckoutRepository{}, false, fmt.Errorf("proof broker HTTP %d", resp.StatusCode)
	}
	var body struct {
		Repository map[string]any `json:"repository"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return workspace.CheckoutRepository{}, false, errors.New("proof broker returned invalid JSON")
	}
	repo, ok := workspace.ParseCheckoutRepository(body.Repository)
	if !ok || (repo.Kind == "workspace") != (target.Project == nil) {
		return workspace.CheckoutRepository{}, false, errors.New("proof broker returned no checkout repository")
	}
	return repo, true, nil
}

func DefaultVerifyCommitProof(client *http.Client, getenv func(string) string) func(context.Context, CommitProofTarget, string) (workspace.CheckoutRepository, bool, error) {
	return func(ctx context.Context, target CommitProofTarget, turnToken string) (workspace.CheckoutRepository, bool, error) {
		turnToken = strings.TrimSpace(turnToken)
		if turnToken == "" {
			return workspace.CheckoutRepository{}, false, nil
		}
		return verifyCommitProofRequest(ctx, client, getenv, target, turnToken, nil)
	}
}

func DefaultVerifyLegacyCommitProof(client *http.Client, getenv func(string) string) func(context.Context, CommitProofTarget, string, string, string) (workspace.CheckoutRepository, bool, error) {
	return func(ctx context.Context, target CommitProofTarget, ts, sig, rawBody string) (workspace.CheckoutRepository, bool, error) {
		ts = strings.TrimSpace(ts)
		sig = strings.TrimSpace(sig)
		if ts == "" || sig == "" {
			return workspace.CheckoutRepository{}, false, nil
		}
		return verifyCommitProofRequest(ctx, client, getenv, target, "", map[string]string{
			"timestamp": ts,
			"signature": sig,
			"body":      rawBody,
		})
	}
}

func NewWorkspaceCommitHandler(deps WorkspaceCommitDeps) http.Handler {
	getenv := deps.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	runner := deps.Runner
	if runner == nil {
		runner = workspace.DefaultGitRunner
	}
	verifyProof := deps.VerifyProof
	verifyLegacyProof := deps.VerifyLegacyProof
	if verifyProof == nil {
		verifyProof = DefaultVerifyCommitProof(deps.Client, getenv)
		if verifyLegacyProof == nil {
			verifyLegacyProof = DefaultVerifyLegacyCommitProof(deps.Client, getenv)
		}
	}
	divert := deps.Divert
	if divert == nil {
		svc := NewPersistenceService(ProjectPersistenceDeps{Getenv: getenv, Client: deps.Client, Runner: runner, Logger: deps.Logger})
		divert = svc.defaultDivert
	}
	usersRoot := func() string {
		if d := strings.TrimSpace(getenv("CUSTOMERS_DIR")); d != "" {
			return d
		}
		return "/home/node/.openclaw/customers"
	}
	limiter := auth.NewRateLimiter(1200, time.Minute)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/commit" {
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "Not found"})
			return
		}
		if !limiter.Allow(auth.ClientAddressKey(r, 0)) {
			writeJSON(w, http.StatusTooManyRequests, map[string]any{"error": "Too many requests, please try again later."})
			return
		}
		rawBytes, err := io.ReadAll(io.LimitReader(r.Body, 2<<20))
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid body"})
			return
		}
		var body map[string]any
		if len(strings.TrimSpace(string(rawBytes))) > 0 {
			if err := json.Unmarshal(rawBytes, &body); err != nil {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid JSON"})
				return
			}
		}
		slug, _ := body["slug"].(string)
		if !workspace.IsSafeSlug(slug) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid slug", "code": "BAD_SLUG"})
			return
		}
		agentID, _ := body["agentId"].(string)
		if agentID == "" {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid agent identity", "code": "BAD_AGENT"})
			return
		}
		var projPtr *string
		if rawProj, ok := body["project"].(string); ok {
			if !workspace.IsValidProjectID(rawProj) {
				writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Invalid project", "code": "BAD_PROJECT"})
				return
			}
			projPtr = &rawProj
		}
		complete, valid := body["completeOnboarding"].(bool)
		if _, present := body["completeOnboarding"]; present && (!valid || complete && (body["project"] != nil || agentID != "octogee-"+slug+"-coach")) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Only a workspace coach can complete onboarding.", "code": "BAD_ONBOARDING"})
			return
		}
		rawMsg, _ := body["message"].(string)
		msg := strings.TrimSpace(rawMsg)
		if jstext.Length(msg) > maxCommitMessageLen {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "Commit message too long", "code": "MESSAGE_TOO_LONG"})
			return
		}
		if msg == "" {
			msg = defaultCommitMessage
		}

		deletePaths, valid := workspace.ParseDeletePaths(body["deletePaths"])
		if !valid {
			writeJSON(w, http.StatusBadRequest, map[string]any{
				"error": fmt.Sprintf("A delete takes up to %d exact paths inside the checkout, without \"..\", \".git\" or a leading slash. Nothing was deleted or committed.", workspace.MaxDeletePaths),
				"code":  workspace.ErrBadDeletePaths,
			})
			return
		}

		turnToken, hasTurnToken, okToken := extractTurnToken(r, body)
		if !okToken {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "Agent identity proof rejected.", "code": "PROOF_REJECTED"})
			return
		}

		target := CommitProofTarget{AgentID: agentID, Slug: slug, Project: projPtr}
		legacyTS := strings.TrimSpace(r.Header.Get(proofTimestampHeader))
		legacySig := strings.TrimSpace(r.Header.Get(proofSignatureHeader))
		var (
			repo    workspace.CheckoutRepository
			allowed bool
		)
		if !hasTurnToken && !turnCapabilityEnforced(getenv) && legacyTS != "" && legacySig != "" && verifyLegacyProof != nil {
			repo, allowed, err = verifyLegacyProof(r.Context(), target, legacyTS, legacySig, string(rawBytes))
		} else {
			repo, allowed, err = verifyProof(r.Context(), target, turnToken)
		}
		if err != nil {
			if deps.Logger != nil {
				deps.Logger.Warn("internal/workspace/commit: identity proof lookup failed", map[string]any{"slug": slug, "error": err.Error()})
			}
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Agent identity verification temporarily unavailable.", "code": "PROOF_UNAVAILABLE"})
			return
		}
		if !allowed {
			writeJSON(w, http.StatusForbidden, map[string]any{"error": "Agent identity proof rejected.", "code": "PROOF_REJECTED"})
			return
		}

		customerDir, ok := workspace.ResolveUserDir(usersRoot(), slug)
		if !ok {
			writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Working tree temporarily unavailable; retry shortly.", "code": "CUSTOMER_DIR_MISSING"})
			return
		}
		dir := customerDir
		if projPtr != nil {
			pDir, ok := workspace.ResolveProjectDir(usersRoot(), slug, *projPtr)
			if !ok {
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Project working tree temporarily unavailable; retry shortly.", "code": "PROJECT_DIR_MISSING"})
				return
			}
			dir = pDir
		}

		ghProject := workspace.IsTrustedGithubUserCheckout(dir) || workspace.IsGithubProjectCheckpoint(dir)
		gcsPrefix := "customers/" + slug
		assetPrefix := ""
		if projPtr != nil {
			gcsPrefix = fmt.Sprintf("customers/%s/projects/%s", slug, *projPtr)
			if !ghProject {
				assetPrefix = gcsPrefix
			}
		}
		divertedBlobs := 0
		var deleted []workspace.DeletedPath
		res, gerr := workspace.CommitAndPushWorkspace(r.Context(), runner, dir, workspace.CommitAndPushOptions{
			Message:            msg,
			CompleteOnboarding: complete,
			Author:             workspace.CommitAuthor{Name: fmt.Sprintf("Octo (%s)", slug), Email: slug + "@octogee.com"},
			Repository:         repo,
			BeforeCommit: func() workspace.CommitPreparation {
				if len(deletePaths) > 0 {
					var derr *workspace.GitError
					if deleted, derr = workspace.DeleteSavedPaths(r.Context(), runner, dir, repo, assetPrefix, deletePaths); derr != nil {
						return workspace.CommitPreparation{Err: derr}
					}
				}
				if ghProject {
					return workspace.CommitPreparation{}
				}
				retain := projPtr != nil
				var exclude []string
				if complete {
					// A custom first-run file must remain untouched, even if binary.
					exclude = []string{"BOOTSTRAP.md"}
				}
				div := divert(r.Context(), dir, workspace.BlobTarget{Slug: slug, ProjectSlug: projPtr, GCSPrefix: gcsPrefix}, retain, exclude)
				if len(div.Failures) > 0 {
					return workspace.CommitPreparation{Err: &workspace.GitError{
						Code:  workspace.ErrBlobDiversion,
						Cwd:   dir,
						Paths: div.FailedPaths,
					}}
				}
				divertedBlobs = len(div.Diverted)
				var excludeOut []string
				if projPtr != nil {
					for _, b := range div.Diverted {
						excludeOut = append(excludeOut, b.Path)
					}
				}
				return workspace.CommitPreparation{ExcludePaths: excludeOut}
			},
		})
		if gerr != nil {
			retry := ""
			if len(deleted) > 0 {
				retry = " Files named for deletion may already be gone from the checkout; send the same request again to finish. It also deletes files added to those folders since, so check them first."
			}
			switch gerr.Code {
			case workspace.ErrDeleteProtected, workspace.ErrDeletePathNotFound, workspace.ErrDeleteNotSaved, workspace.ErrDeleteUnsafePath:
				writeJSON(w, http.StatusConflict, map[string]any{"error": deleteRefusals[gerr.Code] + strings.Join(gerr.Paths, ", ") + ". Nothing was deleted or committed.", "code": gerr.Code, "paths": gerr.Paths})
			case workspace.ErrOnboardingConflict:
				writeJSON(w, http.StatusConflict, map[string]any{"error": "Onboarding could not be verified. Preserve customized BOOTSTRAP.md files.", "code": gerr.Code})
			case workspace.ErrBlobDiversion:
				writeJSON(w, http.StatusServiceUnavailable, map[string]any{"error": "Binary files could not be stored; no commit was created." + retry, "code": gerr.Code, "paths": gerr.Paths})
			case workspace.ErrRepoMismatch:
				writeJSON(w, http.StatusConflict, map[string]any{"error": "The project checkout belongs to another repository; nothing was saved.", "code": gerr.Code})
			case workspace.ErrUnfinishedMerge:
				writeJSON(w, http.StatusConflict, map[string]any{"error": "The save stopped: " + gerr.Message + "." + retry, "code": gerr.Code, "paths": gerr.Paths})
			case workspace.ErrWorkspaceBusy:
				writeJSON(w, http.StatusConflict, map[string]any{"error": "Workspace is busy; retry shortly.", "code": gerr.Code})
			default:
				writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "git command failed" + retry, "code": gerr.Code})
			}
			return
		}
		if res.PushError != "" {
			failure := map[string]any{
				"error":           "The changes are not on the remote yet: " + res.PushError + ". Do not build or publish until a later commit succeeds.",
				"code":            "PUSH_FAILED",
				"committed":       res.Committed,
				"pushed":          false,
				"nothingToCommit": res.NothingToCommit,
			}
			if len(deleted) > 0 {
				failure["deleted"] = deleted
				failure["error"] = failure["error"].(string) + " The delete is part of the local commit; commit again without naming those paths."
			}
			writeJSON(w, http.StatusBadGateway, failure)
			return
		}
		response := map[string]any{
			"committed":       res.Committed,
			"pushed":          res.Pushed,
			"nothingToCommit": res.NothingToCommit,
			"commit":          res.Commit,
			"divertedBlobs":   divertedBlobs,
		}
		if len(deleted) > 0 {
			response["deleted"] = deleted
		}
		if complete {
			response["onboardingComplete"] = true
		}
		writeJSON(w, http.StatusOK, response)
	})
}
