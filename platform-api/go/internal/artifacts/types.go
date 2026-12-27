package artifacts

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/jstext"
)

const MaxPDFBytes = 64 * 1024 * 1024

var (
	MattermostIDRe = regexp.MustCompile(`^[a-z0-9]{26}$`)
	SHA256HexRe    = regexp.MustCompile(`^[a-f0-9]{64}$`)
)

type ArtifactRequest struct {
	MattermostFileID string `json:"mattermostFileId"`
	ChannelID        string `json:"channelId"`
	SourcePostID     string `json:"sourcePostId"`
	RunRootPostID    string `json:"runRootPostId"`
	RunID            string `json:"runId,omitempty"`
	Filename         string `json:"filename"`
	MediaType        string `json:"mediaType"`
	ByteLength       int    `json:"byteLength"`
}

type ArtifactOutputObject struct {
	Kind       string `json:"kind"`
	PageNumber int    `json:"pageNumber,omitempty"`
	ObjectPath string `json:"objectPath"`
	MediaType  string `json:"mediaType"`
	ByteLength int    `json:"byteLength"`
	SHA256     string `json:"sha256"`
}

type ArtifactLease struct {
	WorkerID  string `json:"workerId"`
	TokenHash string `json:"tokenHash"`
	ExpiresAt string `json:"expiresAt"`
}

type ArtifactStaged struct {
	Markdown *ArtifactOutputObject  `json:"markdown,omitempty"`
	Pages    []ArtifactOutputObject `json:"pages"`
}

type ArtifactSource struct {
	SHA256     string `json:"sha256"`
	ByteLength int    `json:"byteLength"`
	VerifiedAt string `json:"verifiedAt"`
}

type ArtifactConverter struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type ArtifactResult struct {
	Markdown    ArtifactOutputObject   `json:"markdown"`
	Pages       []ArtifactOutputObject `json:"pages"`
	Converter   ArtifactConverter      `json:"converter"`
	CompletedAt string                 `json:"completedAt"`
}

type ArtifactFailure struct {
	Code        string `json:"code"`
	Message     string `json:"message"`
	CompletedAt string `json:"completedAt"`
}

type ArtifactJob struct {
	SchemaVersion     int              `json:"schemaVersion"`
	ArtifactID        string           `json:"artifactId"`
	OwnerUID          string           `json:"ownerUid"`
	WorkspaceSlug     string           `json:"workspaceSlug"`
	WorkspaceOwnerUID string           `json:"workspaceOwnerUid"`
	Request           ArtifactRequest  `json:"request"`
	Status            string           `json:"status"`
	Attempt           int              `json:"attempt"`
	CreatedAt         string           `json:"createdAt"`
	UpdatedAt         string           `json:"updatedAt"`
	Lease             *ArtifactLease   `json:"lease,omitempty"`
	Staged            *ArtifactStaged  `json:"staged,omitempty"`
	Source            *ArtifactSource  `json:"source,omitempty"`
	Result            *ArtifactResult  `json:"result,omitempty"`
	Failure           *ArtifactFailure `json:"failure,omitempty"`
}

type ArtifactCompletion struct {
	Outcome     string             `json:"outcome"`
	PageCount   int                `json:"pageCount,omitempty"`
	Converter   *ArtifactConverter `json:"converter,omitempty"`
	Code        string             `json:"code,omitempty"`
	Message     string             `json:"message,omitempty"`
	CompletedAt string             `json:"completedAt"`
}

type ContractError struct {
	Message string
}

func (e *ContractError) Error() string {
	return e.Message
}

type AccessDeniedError struct {
	Message string
}

func (e *AccessDeniedError) Error() string {
	return e.Message
}

type ConflictError struct {
	Message string
}

func (e *ConflictError) Error() string {
	return e.Message
}

func ParseArtifactRequestMap(raw map[string]any) (ArtifactRequest, error) {
	if raw == nil {
		return ArtifactRequest{}, &ContractError{Message: "artifact request must be an object"}
	}
	mediaType, ok := raw["mediaType"].(string)
	if !ok || len(mediaType) == 0 || len(mediaType) > 128 {
		return ArtifactRequest{}, &ContractError{Message: "invalid artifact mediaType"}
	}
	if mediaType != "application/pdf" {
		return ArtifactRequest{}, &ContractError{Message: "only PDF artifacts are supported"}
	}
	byteLen, ok := intFromAny(raw["byteLength"])
	if !ok || byteLen < 1 || byteLen > MaxPDFBytes {
		return ArtifactRequest{}, &ContractError{Message: "invalid artifact byteLength"}
	}
	fileID, err := mmIDFromMap(raw, "mattermostFileId")
	if err != nil {
		return ArtifactRequest{}, err
	}
	channelID, err := mmIDFromMap(raw, "channelId")
	if err != nil {
		return ArtifactRequest{}, err
	}
	sourcePostID, err := mmIDFromMap(raw, "sourcePostId")
	if err != nil {
		return ArtifactRequest{}, err
	}
	runRootPostID, err := mmIDFromMap(raw, "runRootPostId")
	if err != nil {
		return ArtifactRequest{}, err
	}
	filename, ok := raw["filename"].(string)
	if !ok || len(filename) == 0 || jstext.Length(filename) > 512 {
		return ArtifactRequest{}, &ContractError{Message: "invalid artifact filename"}
	}
	var runID string
	if val, exists := raw["runId"]; exists && val != nil {
		s, ok := val.(string)
		if !ok || len(s) == 0 || len(s) > 256 {
			return ArtifactRequest{}, &ContractError{Message: "invalid artifact runId"}
		}
		runID = s
	}
	return ArtifactRequest{
		MattermostFileID: fileID,
		ChannelID:        channelID,
		SourcePostID:     sourcePostID,
		RunRootPostID:    runRootPostID,
		RunID:            runID,
		Filename:         filename,
		MediaType:        mediaType,
		ByteLength:       byteLen,
	}, nil
}

func mmIDFromMap(raw map[string]any, field string) (string, error) {
	s, ok := raw[field].(string)
	if !ok || len(s) == 0 || len(s) > 26 || !MattermostIDRe.MatchString(s) {
		return "", &ContractError{Message: fmt.Sprintf("invalid artifact %s", field)}
	}
	return s, nil
}

func ArtifactJobID(req ArtifactRequest) string {
	key := strings.Join([]string{
		"octogee-chat-artifact-v1",
		req.MattermostFileID,
		req.ChannelID,
		req.SourcePostID,
		req.RunRootPostID,
		req.RunID,
	}, "\n")
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])
}

func CompleteArtifactJob(job ArtifactJob, completion ArtifactCompletion) (ArtifactJob, error) {
	if job.Status != "processing" || job.Lease == nil {
		return ArtifactJob{}, &ConflictError{Message: "artifact job is not processing"}
	}
	if completion.Outcome == "ready" {
		if job.Source == nil {
			return ArtifactJob{}, &ConflictError{Message: "artifact source verification is required"}
		}
		if job.Staged == nil || job.Staged.Markdown == nil {
			return ArtifactJob{}, &ConflictError{Message: "artifact Markdown output is required"}
		}
		if completion.PageCount < 1 {
			return ArtifactJob{}, &ContractError{Message: "artifact page count must be positive"}
		}
		pages := make([]ArtifactOutputObject, len(job.Staged.Pages))
		copy(pages, job.Staged.Pages)
		sort.Slice(pages, func(i, j int) bool {
			return pages[i].PageNumber < pages[j].PageNumber
		})
		if len(pages) != completion.PageCount {
			return ArtifactJob{}, &ContractError{Message: "artifact pages must be a contiguous complete set"}
		}
		for i, page := range pages {
			if page.PageNumber != i+1 {
				return ArtifactJob{}, &ContractError{Message: "artifact pages must be a contiguous complete set"}
			}
		}
		if completion.Converter == nil || completion.Converter.Name == "" || completion.Converter.Version == "" {
			return ArtifactJob{}, &ContractError{Message: "invalid ready artifact completion"}
		}
		md := *job.Staged.Markdown
		out := job
		out.Status = "ready"
		out.UpdatedAt = completion.CompletedAt
		out.Lease = nil
		out.Staged = nil
		out.Failure = nil
		out.Result = &ArtifactResult{
			Markdown:    md,
			Pages:       pages,
			Converter:   *completion.Converter,
			CompletedAt: completion.CompletedAt,
		}
		return out, nil
	}
	if completion.Outcome == "unsupported" || completion.Outcome == "failed" {
		if completion.Code == "" || len(completion.Code) > 128 || completion.Message == "" || len(completion.Message) > 1024 {
			return ArtifactJob{}, &ContractError{Message: "invalid artifact completion"}
		}
		out := job
		out.Status = completion.Outcome
		out.UpdatedAt = completion.CompletedAt
		out.Lease = nil
		out.Staged = nil
		out.Result = nil
		out.Failure = &ArtifactFailure{
			Code:        completion.Code,
			Message:     completion.Message,
			CompletedAt: completion.CompletedAt,
		}
		return out, nil
	}
	return ArtifactJob{}, &ContractError{Message: "invalid artifact completion"}
}

func intFromAny(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case float64:
		if n != float64(int(n)) {
			return 0, false
		}
		return int(n), true
	case interface{ Int64() (int64, error) }:
		parsed, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return int(parsed), true
	default:
		return 0, false
	}
}

var _ = errors.New
