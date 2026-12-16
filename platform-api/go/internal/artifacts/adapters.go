package artifacts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/jstext"
)

var (
	mmInternalHostRe = regexp.MustCompile(`^mattermost\.[a-z0-9-]+\.svc\.cluster\.local$`)
	validObjectPath  = regexp.MustCompile(`^chat-artifacts/[a-f0-9]{64}/attempts/[1-9]\d*/(markdown\.md|pages/[1-9]\d*\.webp)$`)
)

type AccessAuthorizer interface {
	AuthorizeRequest(ctx context.Context, mmUserID string, raw map[string]any) (ArtifactRequest, ArtifactOwnership, error)
	AssertChannelMember(ctx context.Context, mmUserID, channelID string) error
}

type BlobPayload struct {
	Bytes      []byte
	ByteLength int
	MediaType  string
}

type ArtifactBlobStore interface {
	Put(ctx context.Context, artifactID string, attempt int, kind string, pageNumber int, body []byte, digest string) (ArtifactOutputObject, error)
	Open(ctx context.Context, output ArtifactOutputObject) (BlobPayload, error)
	Delete(ctx context.Context, output ArtifactOutputObject) error
}

type ArtifactSourceStream struct {
	Body       io.ReadCloser
	ByteLength int64
	MediaType  string
}

type SourceReader interface {
	Open(ctx context.Context, mmFileID string) (ArtifactSourceStream, error)
}

type WorkspaceResolver interface {
	FindWorkspaceByMattermostTeamID(ctx context.Context, teamID string) (*platformstate.WorkspaceRecord, error)
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
}

func ResolveActiveArtifactWorkspaceSlug(ctx context.Context, store WorkspaceResolver, mmTeamID string) (string, string, bool, error) {
	ws, err := store.FindWorkspaceByMattermostTeamID(ctx, mmTeamID)
	if err != nil || ws == nil {
		return "", "", false, err
	}
	owner, err := store.GetUser(ctx, ws.OwnerUID)
	if err != nil || owner == nil {
		return "", "", false, err
	}
	if owner.AccountLifecycle != nil && owner.AccountLifecycle.Status != "" && owner.AccountLifecycle.Status != "active" {
		return "", "", false, nil
	}
	return ws.Slug, ws.OwnerUID, true, nil
}

func ValidateInternalMattermostBaseURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return "", errors.New("invalid Mattermost artifact base URL")
	}
	if u.Scheme != "http" || !mmInternalHostRe.MatchString(u.Hostname()) || u.Port() != "8065" ||
		(u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", errors.New("invalid Mattermost artifact base URL")
	}
	return u.Scheme + "://" + u.Host, nil
}

type MattermostAccess struct {
	baseURL    string
	adminToken string
	client     *http.Client
	resolver   WorkspaceResolver
}

func NewMattermostAccess(mmBaseURL, adminToken string, resolver WorkspaceResolver, client *http.Client) (*MattermostAccess, error) {
	base, err := ValidateInternalMattermostBaseURL(mmBaseURL)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(adminToken) == "" {
		return nil, errors.New("mattermost admin token is required")
	}
	if client == nil {
		client = &http.Client{
			Timeout: 15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &MattermostAccess{
		baseURL:    base,
		adminToken: adminToken,
		client:     client,
		resolver:   resolver,
	}, nil
}

func (m *MattermostAccess) getJSON(ctx context.Context, path string) (map[string]any, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.baseURL+"/api/v4/"+path, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+m.adminToken)
	resp, err := m.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, resp.StatusCode, fmt.Errorf("mattermost HTTP %d", resp.StatusCode)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, resp.StatusCode, err
	}
	return out, resp.StatusCode, nil
}

func (m *MattermostAccess) AssertChannelMember(ctx context.Context, mmUserID, channelID string) error {
	if !MattermostIDRe.MatchString(channelID) || !MattermostIDRe.MatchString(mmUserID) {
		return &ContractError{Message: "invalid Mattermost identity"}
	}
	member, status, err := m.getJSON(ctx, "channels/"+channelID+"/members/"+mmUserID)
	if err != nil {
		if status == http.StatusNotFound {
			return &AccessDeniedError{Message: "Mattermost channel membership required"}
		}
		return err
	}
	chID, _ := member["channel_id"].(string)
	uID, _ := member["user_id"].(string)
	if chID != channelID || uID != mmUserID {
		return &AccessDeniedError{Message: "Mattermost artifact channel membership mismatch"}
	}
	return nil
}

func (m *MattermostAccess) AuthorizeRequest(ctx context.Context, mmUserID string, raw map[string]any) (ArtifactRequest, ArtifactOwnership, error) {
	parsed, err := ParseArtifactRequestMap(raw)
	if err != nil {
		return ArtifactRequest{}, ArtifactOwnership{}, err
	}
	if err := m.AssertChannelMember(ctx, mmUserID, parsed.ChannelID); err != nil {
		return ArtifactRequest{}, ArtifactOwnership{}, err
	}
	fileInfo, _, err := m.getJSON(ctx, "files/"+parsed.MattermostFileID+"/info")
	if err != nil {
		return ArtifactRequest{}, ArtifactOwnership{}, err
	}
	postInfo, _, err := m.getJSON(ctx, "posts/"+parsed.SourcePostID)
	if err != nil {
		return ArtifactRequest{}, ArtifactOwnership{}, err
	}
	if err := assertAttachmentBinding(parsed, fileInfo, postInfo); err != nil {
		return ArtifactRequest{}, ArtifactOwnership{}, err
	}
	props, _ := postInfo["props"].(map[string]any)
	octogeeProps, _ := props["octogee"].(map[string]any)
	if err := assertRunBinding(parsed, postInfo, octogeeProps); err != nil {
		return ArtifactRequest{}, ArtifactOwnership{}, err
	}
	name, _ := fileInfo["name"].(string)
	mimeType, _ := fileInfo["mime_type"].(string)
	size, okSize := intFromAny(fileInfo["size"])
	if name == "" || jstext.Length(name) > 512 || mimeType != "application/pdf" || !okSize || size < 1 || size > MaxPDFBytes {
		return ArtifactRequest{}, ArtifactOwnership{}, errors.New("Mattermost artifact file metadata is invalid or unsupported")
	}
	chInfo, _, err := m.getJSON(ctx, "channels/"+parsed.ChannelID)
	if err != nil {
		return ArtifactRequest{}, ArtifactOwnership{}, err
	}
	chID, _ := chInfo["id"].(string)
	teamID, _ := chInfo["team_id"].(string)
	if chID != parsed.ChannelID || teamID == "" {
		return ArtifactRequest{}, ArtifactOwnership{}, &AccessDeniedError{Message: "Mattermost artifact channel is not workspace-bound"}
	}
	wsSlug, wsOwnerUID, active, err := ResolveActiveArtifactWorkspaceSlug(ctx, m.resolver, teamID)
	if err != nil {
		return ArtifactRequest{}, ArtifactOwnership{}, err
	}
	if !active {
		return ArtifactRequest{}, ArtifactOwnership{}, &AccessDeniedError{Message: "Mattermost artifact workspace is not active"}
	}
	parsed.Filename = name
	parsed.MediaType = "application/pdf"
	parsed.ByteLength = size
	if runID, ok := octogeeProps["runId"].(string); ok && runID != "" {
		parsed.RunID = runID
	} else {
		parsed.RunID = ""
	}
	return parsed, ArtifactOwnership{
		WorkspaceSlug:     wsSlug,
		WorkspaceOwnerUID: wsOwnerUID,
	}, nil
}

func assertAttachmentBinding(req ArtifactRequest, fileInfo, postInfo map[string]any) error {
	fID, _ := fileInfo["id"].(string)
	fPostID, _ := fileInfo["post_id"].(string)
	pID, _ := postInfo["id"].(string)
	pChID, _ := postInfo["channel_id"].(string)
	fileIDs, _ := postInfo["file_ids"].([]any)
	attached := false
	for _, item := range fileIDs {
		if s, ok := item.(string); ok && s == req.MattermostFileID {
			attached = true
			break
		}
	}
	if fID != req.MattermostFileID || fPostID != req.SourcePostID || pID != req.SourcePostID || pChID != req.ChannelID || !attached {
		return &AccessDeniedError{Message: "Mattermost artifact is not attached to the claimed source post"}
	}
	return nil
}

func assertRunBinding(req ArtifactRequest, postInfo, octogeeProps map[string]any) error {
	rootID, _ := postInfo["root_id"].(string)
	mainRoot, _ := octogeeProps["mainRootPostId"].(string)
	if req.SourcePostID != req.RunRootPostID && rootID != req.RunRootPostID && mainRoot != req.RunRootPostID {
		return &AccessDeniedError{Message: "Mattermost artifact run root is not proven by the source post"}
	}
	if req.RunID != "" {
		if postRunID, ok := octogeeProps["runId"].(string); ok && postRunID != req.RunID {
			return &AccessDeniedError{Message: "Mattermost artifact run id does not match the source post"}
		}
	}
	return nil
}

type MattermostSourceReader struct {
	baseURL    string
	adminToken string
	client     *http.Client
}

func NewMattermostSourceReader(mmBaseURL, adminToken string, client *http.Client) (*MattermostSourceReader, error) {
	base, err := ValidateInternalMattermostBaseURL(mmBaseURL)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(adminToken) == "" {
		return nil, errors.New("mattermost admin token is required")
	}
	if client == nil {
		client = &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	return &MattermostSourceReader{baseURL: base, adminToken: adminToken, client: client}, nil
}

func (m *MattermostSourceReader) Open(ctx context.Context, mmFileID string) (ArtifactSourceStream, error) {
	if !MattermostIDRe.MatchString(mmFileID) {
		return ArtifactSourceStream{}, &ContractError{Message: "invalid Mattermost fileId"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.baseURL+"/api/v4/files/"+mmFileID, nil)
	if err != nil {
		return ArtifactSourceStream{}, err
	}
	req.Header.Set("Authorization", "Bearer "+m.adminToken)
	req.Header.Set("Accept", "application/pdf")
	resp, err := m.client.Do(req)
	if err != nil {
		return ArtifactSourceStream{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || resp.Body == nil {
		if resp.Body != nil {
			_ = resp.Body.Close()
		}
		return ArtifactSourceStream{}, fmt.Errorf("Mattermost artifact source failed: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength > 0 && resp.ContentLength > MaxPDFBytes {
		_ = resp.Body.Close()
		return ArtifactSourceStream{}, errors.New("Mattermost artifact source length is invalid or too large")
	}
	return ArtifactSourceStream{
		Body:       resp.Body,
		ByteLength: resp.ContentLength,
		MediaType:  "application/pdf",
	}, nil
}

type FleetBlobArtifactStore struct {
	Store fleetbroker.BlobStore
}

func (s *FleetBlobArtifactStore) Put(ctx context.Context, artifactID string, attempt int, kind string, pageNumber int, body []byte, digest string) (ArtifactOutputObject, error) {
	if s.Store == nil {
		return ArtifactOutputObject{}, errors.New("artifact blob store unavailable")
	}
	if !SHA256HexRe.MatchString(artifactID) || attempt < 1 || !SHA256HexRe.MatchString(digest) || len(body) < 1 {
		return ArtifactOutputObject{}, errors.New("invalid artifact output payload")
	}
	var objectPath, mediaType string
	if kind == "markdown" {
		objectPath = fmt.Sprintf("chat-artifacts/%s/attempts/%d/markdown.md", artifactID, attempt)
		mediaType = "text/markdown; charset=utf-8"
	} else if kind == "page" {
		if pageNumber < 1 || pageNumber > 500 {
			return ArtifactOutputObject{}, errors.New("invalid artifact page number")
		}
		objectPath = fmt.Sprintf("chat-artifacts/%s/attempts/%d/pages/%d.webp", artifactID, attempt, pageNumber)
		mediaType = "image/webp"
	} else {
		return ArtifactOutputObject{}, errors.New("invalid artifact output kind")
	}
	if err := s.Store.Save(ctx, objectPath, body, mediaType, "0"); err != nil {
		return ArtifactOutputObject{}, err
	}
	return ArtifactOutputObject{
		Kind:       kind,
		PageNumber: pageNumber,
		ObjectPath: objectPath,
		MediaType:  mediaType,
		ByteLength: len(body),
		SHA256:     digest,
	}, nil
}

func (s *FleetBlobArtifactStore) Open(ctx context.Context, output ArtifactOutputObject) (BlobPayload, error) {
	if s.Store == nil {
		return BlobPayload{}, errors.New("artifact blob store unavailable")
	}
	if !validObjectPath.MatchString(output.ObjectPath) {
		return BlobPayload{}, errors.New("invalid artifact object path")
	}
	obj, err := s.Store.Download(ctx, output.ObjectPath)
	if err != nil || obj == nil {
		return BlobPayload{}, errors.New("artifact object not found")
	}
	if len(obj.Bytes) != output.ByteLength {
		return BlobPayload{}, errors.New("invalid artifact object byte length")
	}
	sum := sha256.Sum256(obj.Bytes)
	if hex.EncodeToString(sum[:]) != output.SHA256 {
		return BlobPayload{}, errors.New("invalid artifact object checksum")
	}
	return BlobPayload{
		Bytes:      obj.Bytes,
		ByteLength: len(obj.Bytes),
		MediaType:  output.MediaType,
	}, nil
}

func (s *FleetBlobArtifactStore) Delete(ctx context.Context, output ArtifactOutputObject) error {
	if s.Store == nil {
		return nil
	}
	if !validObjectPath.MatchString(output.ObjectPath) {
		return errors.New("invalid artifact object path")
	}
	return s.Store.Delete(ctx, output.ObjectPath, "")
}
