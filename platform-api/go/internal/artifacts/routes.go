package artifacts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const artifactIDLen = 64

type PublicDeps struct {
	Registry     *Registry
	Blobs        ArtifactBlobStore
	Access       AccessAuthorizer
	VerifyToken  middleware.TokenVerifier
	LoadMMUserID func(ctx context.Context, uid string) (string, error)
	PostLimiter  *middleware.RateLimiter
	GetLimiter   *middleware.RateLimiter
	PageLimiter  *middleware.RateLimiter
}

type WorkerDeps struct {
	Registry *Registry
	Blobs    ArtifactBlobStore
	Source   SourceReader
}

func RequireArtifactWorkerAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bound, ok := middleware.BoundTenantFromContext(r.Context())
		if !ok || bound.Kind != "platform" || bound.Actor != "artifact-worker" {
			server.WriteError(w, http.StatusUnauthorized, "artifact worker authentication required")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func publicJobView(job ArtifactJob) map[string]any {
	base := "/api/chat/artifacts/" + job.ArtifactID
	out := map[string]any{
		"schemaVersion": job.SchemaVersion,
		"artifactId":    job.ArtifactID,
		"request":       job.Request,
		"status":        job.Status,
		"attempt":       job.Attempt,
		"createdAt":     job.CreatedAt,
		"updatedAt":     job.UpdatedAt,
	}
	if job.Failure != nil {
		out["failure"] = job.Failure
	}
	if job.Result != nil {
		pages := make([]map[string]any, 0, len(job.Result.Pages))
		for _, p := range job.Result.Pages {
			pages = append(pages, map[string]any{
				"pageNumber": p.PageNumber,
				"byteLength": p.ByteLength,
				"sha256":     p.SHA256,
				"url":        base + "/pages/" + strconv.Itoa(p.PageNumber),
			})
		}
		out["result"] = map[string]any{
			"converter":   job.Result.Converter,
			"completedAt": job.Result.CompletedAt,
			"markdownUrl": base + "/markdown",
			"pages":       pages,
		}
	}
	return out
}

func handleArtifactError(w http.ResponseWriter, err error) {
	var denied *AccessDeniedError
	if errors.As(err, &denied) {
		server.WriteError(w, http.StatusForbidden, "Artifact access denied")
		return
	}
	var contract *ContractError
	if errors.As(err, &contract) {
		server.WriteError(w, http.StatusBadRequest, contract.Message)
		return
	}
	var conflict *ConflictError
	if errors.As(err, &conflict) {
		server.WriteError(w, http.StatusConflict, conflict.Message)
		return
	}
	server.WriteError(w, http.StatusInternalServerError, "internal_error")
}

func validArtifactIDParam(id string) bool {
	return len(id) == artifactIDLen && SHA256HexRe.MatchString(id)
}

func streamBlob(w http.ResponseWriter, blob BlobPayload) {
	w.Header().Set("Content-Type", blob.MediaType)
	w.Header().Set("Content-Length", strconv.Itoa(blob.ByteLength))
	w.Header().Set("Cache-Control", "private, max-age=300")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(blob.Bytes)
}

func NewPublicHandler(deps PublicDeps) http.Handler {
	mux := http.NewServeMux()

	resolveMMUser := func(r *http.Request) (string, string, bool) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			return "", "", false
		}
		if deps.LoadMMUserID == nil {
			return user.UID, "", false
		}
		mmID, err := deps.LoadMMUserID(r.Context(), user.UID)
		if err != nil || !MattermostIDRe.MatchString(mmID) {
			return user.UID, "", false
		}
		return user.UID, mmID, true
	}

	authorizedJob := func(w http.ResponseWriter, r *http.Request, id string) (*ArtifactJob, bool) {
		if !validArtifactIDParam(id) {
			server.WriteError(w, http.StatusBadRequest, "invalid artifact id")
			return nil, false
		}
		_, mmUserID, ok := resolveMMUser(r)
		if !ok {
			server.WriteError(w, http.StatusForbidden, "authenticated user has no Mattermost identity")
			return nil, false
		}
		job, err := deps.Registry.Get(r.Context(), id)
		if err != nil {
			handleArtifactError(w, err)
			return nil, false
		}
		if job == nil {
			return nil, true
		}
		if err := deps.Access.AssertChannelMember(r.Context(), mmUserID, job.Request.ChannelID); err != nil {
			handleArtifactError(w, err)
			return nil, false
		}
		return job, true
	}

	postHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid artifact request")
			return
		}
		parsed, err := ParseArtifactRequestMap(body)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		uid, mmUserID, ok := resolveMMUser(r)
		if !ok {
			server.WriteError(w, http.StatusForbidden, "authenticated user has no Mattermost identity")
			return
		}
		_ = parsed
		authReq, ownership, err := deps.Access.AuthorizeRequest(r.Context(), mmUserID, body)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		ownership.OwnerUID = uid
		job, err := deps.Registry.Enqueue(r.Context(), authReq, ownership)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		status := http.StatusOK
		if job.Status == "queued" || job.Status == "processing" {
			status = http.StatusAccepted
		}
		server.WriteJSON(w, status, publicJobView(job))
	})

	getHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		job, ok := authorizedJob(w, r, r.PathValue("artifactId"))
		if !ok {
			return
		}
		if job == nil {
			server.WriteError(w, http.StatusNotFound, "Artifact not found")
			return
		}
		server.WriteJSON(w, http.StatusOK, publicJobView(*job))
	})

	mdHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		job, ok := authorizedJob(w, r, r.PathValue("artifactId"))
		if !ok {
			return
		}
		if job == nil || job.Result == nil {
			status := http.StatusNotFound
			msg := "Artifact not found"
			if job != nil {
				status = http.StatusConflict
				msg = "Artifact is not ready"
			}
			server.WriteError(w, status, msg)
			return
		}
		blob, err := deps.Blobs.Open(r.Context(), job.Result.Markdown)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		streamBlob(w, blob)
	})

	pageHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		job, ok := authorizedJob(w, r, r.PathValue("artifactId"))
		if !ok {
			return
		}
		if job == nil || job.Result == nil {
			status := http.StatusNotFound
			msg := "Artifact not found"
			if job != nil {
				status = http.StatusConflict
				msg = "Artifact is not ready"
			}
			server.WriteError(w, status, msg)
			return
		}
		pageNumber, err := strconv.Atoi(r.PathValue("pageNumber"))
		if err != nil || pageNumber < 1 {
			server.WriteError(w, http.StatusNotFound, "Artifact page not found")
			return
		}
		for _, page := range job.Result.Pages {
			if page.PageNumber == pageNumber {
				blob, berr := deps.Blobs.Open(r.Context(), page)
				if berr != nil {
					handleArtifactError(w, berr)
					return
				}
				streamBlob(w, blob)
				return
			}
		}
		server.WriteError(w, http.StatusNotFound, "Artifact page not found")
	})

	wrap := func(lim *middleware.RateLimiter, h http.Handler) http.Handler {
		if lim != nil {
			h = lim.Middleware("user", h)
		}
		return middleware.LimitAuthenticationFailures(middleware.RequireAuthenticatedUser(deps.VerifyToken, h))
	}

	mux.Handle("POST /", wrap(deps.PostLimiter, postHandler))
	mux.Handle("GET /{artifactId}", wrap(deps.GetLimiter, getHandler))
	mux.Handle("GET /{artifactId}/markdown", wrap(deps.GetLimiter, mdHandler))
	mux.Handle("GET /{artifactId}/pages/{pageNumber}", wrap(deps.PageLimiter, pageHandler))
	return mux
}

func workerLease(r *http.Request) (string, string, error) {
	workerID := strings.TrimSpace(r.Header.Get("X-Artifact-Worker-Id"))
	token := strings.TrimSpace(r.Header.Get("X-Artifact-Lease"))
	if workerID == "" || token == "" {
		return "", "", &ContractError{Message: "artifact worker lease headers are required"}
	}
	return workerID, token, nil
}

func readOutputBody(r *http.Request, maxBytes int64) ([]byte, string, error) {
	if r.Body == nil {
		return nil, "", &ContractError{Message: "artifact output body required"}
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		return nil, "", &ContractError{Message: "failed to read artifact output body"}
	}
	if int64(len(raw)) > maxBytes {
		return nil, "", &ContractError{Message: "artifact output is too large"}
	}
	if len(raw) == 0 {
		return nil, "", &ContractError{Message: "artifact output body required"}
	}
	claimed := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Content-Sha256")))
	sum := sha256.Sum256(raw)
	actual := hex.EncodeToString(sum[:])
	if !SHA256HexRe.MatchString(claimed) || actual != claimed {
		return nil, "", &ContractError{Message: "artifact output checksum mismatch"}
	}
	return raw, claimed, nil
}

func assertWebPBytes(body []byte) error {
	if len(body) < 12 || string(body[:4]) != "RIFF" || string(body[8:12]) != "WEBP" {
		return &ContractError{Message: "artifact page output must be WebP"}
	}
	return nil
}

func parseCompletion(raw map[string]any) (ArtifactCompletion, error) {
	outcome, _ := raw["outcome"].(string)
	if outcome == "ready" {
		pageCount, okPages := intFromAny(raw["pageCount"])
		convMap, _ := raw["converter"].(map[string]any)
		convName, _ := convMap["name"].(string)
		convVer, _ := convMap["version"].(string)
		if !okPages || convName == "" || convVer == "" {
			return ArtifactCompletion{}, &ContractError{Message: "invalid ready artifact completion"}
		}
		return ArtifactCompletion{
			Outcome:   "ready",
			PageCount: pageCount,
			Converter: &ArtifactConverter{Name: convName, Version: convVer},
		}, nil
	}
	if outcome == "unsupported" || outcome == "failed" {
		code, okCode := raw["code"].(string)
		msg, okMsg := raw["message"].(string)
		if !okCode || !okMsg || code == "" {
			return ArtifactCompletion{}, &ContractError{Message: "invalid artifact completion"}
		}
		return ArtifactCompletion{
			Outcome: outcome,
			Code:    code,
			Message: msg,
		}, nil
	}
	return ArtifactCompletion{}, &ContractError{Message: "invalid artifact completion"}
}

func NewWorkerHandler(deps WorkerDeps) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("POST /claim", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid artifact worker claim")
			return
		}
		workerID, _ := body["workerId"].(string)
		claim, err := deps.Registry.ClaimNext(r.Context(), workerID)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		if claim == nil {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		server.WriteJSON(w, http.StatusOK, claim)
	})

	mux.HandleFunc("POST /{artifactId}/lease", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("artifactId")
		if !validArtifactIDParam(id) {
			server.WriteError(w, http.StatusBadRequest, "invalid artifact id")
			return
		}
		workerID, token, err := workerLease(r)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		job, err := deps.Registry.RenewLease(r.Context(), id, workerID, token)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		var expiresAt string
		if job.Lease != nil {
			expiresAt = job.Lease.ExpiresAt
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"artifactId": id,
			"expiresAt":  expiresAt,
		})
	})

	mux.HandleFunc("GET /{artifactId}/source", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("artifactId")
		if !validArtifactIDParam(id) {
			server.WriteError(w, http.StatusBadRequest, "invalid artifact id")
			return
		}
		workerID, token, err := workerLease(r)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		job, err := deps.Registry.AssertLease(r.Context(), id, workerID, token)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		src, err := deps.Source.Open(r.Context(), job.Request.MattermostFileID)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		defer src.Body.Close()
		w.Header().Set("Content-Type", src.MediaType)
		if src.ByteLength > 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(src.ByteLength, 10))
		}
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, src.Body)
	})

	mux.HandleFunc("POST /{artifactId}/source/verify", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("artifactId")
		if !validArtifactIDParam(id) {
			server.WriteError(w, http.StatusBadRequest, "invalid artifact id")
			return
		}
		workerID, token, err := workerLease(r)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid artifact source verification")
			return
		}
		digest, _ := body["sha256"].(string)
		byteLen, okLen := intFromAny(body["byteLength"])
		if !SHA256HexRe.MatchString(digest) || !okLen {
			server.WriteError(w, http.StatusBadRequest, "invalid artifact source verification")
			return
		}
		job, err := deps.Registry.VerifySource(r.Context(), id, workerID, token, VerifiedArtifactSource{
			SHA256:     digest,
			ByteLength: byteLen,
		})
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"artifactId": id,
			"source":     job.Source,
		})
	})

	stageAndRespond := func(w http.ResponseWriter, r *http.Request, id, workerID, token string, obj ArtifactOutputObject) {
		if _, err := deps.Registry.StageOutput(r.Context(), id, workerID, token, obj); err != nil {
			_ = deps.Blobs.Delete(r.Context(), obj)
			handleArtifactError(w, err)
			return
		}
		server.WriteJSON(w, http.StatusCreated, obj)
	}

	mux.HandleFunc("PUT /{artifactId}/outputs/markdown", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("artifactId")
		if !validArtifactIDParam(id) {
			server.WriteError(w, http.StatusBadRequest, "invalid artifact id")
			return
		}
		workerID, token, err := workerLease(r)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		job, err := deps.Registry.AssertLease(r.Context(), id, workerID, token)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		raw, digest, err := readOutputBody(r, 8*1024*1024)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		if !utf8.Valid(raw) {
			server.WriteError(w, http.StatusBadRequest, "artifact Markdown output must be UTF-8")
			return
		}
		obj, err := deps.Blobs.Put(r.Context(), id, job.Attempt, "markdown", 0, raw, digest)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		stageAndRespond(w, r, id, workerID, token, obj)
	})

	mux.HandleFunc("PUT /{artifactId}/outputs/pages/{pageNumber}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("artifactId")
		if !validArtifactIDParam(id) {
			server.WriteError(w, http.StatusBadRequest, "invalid artifact id")
			return
		}
		workerID, token, err := workerLease(r)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		job, err := deps.Registry.AssertLease(r.Context(), id, workerID, token)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		pageNumber, err := strconv.Atoi(r.PathValue("pageNumber"))
		if err != nil || pageNumber < 1 || pageNumber > 500 {
			server.WriteError(w, http.StatusBadRequest, "invalid artifact page number")
			return
		}
		raw, digest, err := readOutputBody(r, 4*1024*1024)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		if err := assertWebPBytes(raw); err != nil {
			handleArtifactError(w, err)
			return
		}
		obj, err := deps.Blobs.Put(r.Context(), id, job.Attempt, "page", pageNumber, raw, digest)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		stageAndRespond(w, r, id, workerID, token, obj)
	})

	completeHandler := func(w http.ResponseWriter, r *http.Request, defaultOutcome string) {
		id := r.PathValue("artifactId")
		if !validArtifactIDParam(id) {
			server.WriteError(w, http.StatusBadRequest, "invalid artifact id")
			return
		}
		workerID, token, err := workerLease(r)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid artifact completion")
			return
		}
		if _, hasOutcome := body["outcome"]; !hasOutcome && defaultOutcome != "" {
			body["outcome"] = defaultOutcome
		}
		comp, err := parseCompletion(body)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		job, err := deps.Registry.Complete(r.Context(), id, workerID, token, comp)
		if err != nil {
			handleArtifactError(w, err)
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"artifactId": job.ArtifactID,
			"status":     job.Status,
			"updatedAt":  job.UpdatedAt,
		})
	}

	mux.HandleFunc("POST /{artifactId}/complete", func(w http.ResponseWriter, r *http.Request) {
		completeHandler(w, r, "")
	})
	mux.HandleFunc("POST /{artifactId}/fail", func(w http.ResponseWriter, r *http.Request) {
		completeHandler(w, r, "failed")
	})

	return RequireArtifactWorkerAuth(mux)
}
