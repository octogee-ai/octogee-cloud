package internalroutes

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
	"golang.org/x/sync/errgroup"
)

const maxAttachmentBytes = 25 << 20

var attachmentID = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func attachmentName(raw string) string {
	raw = raw[strings.LastIndexAny(raw, "/\\")+1:]
	raw = strings.TrimSpace(strings.Map(func(c rune) rune {
		if c < 32 || c == 127 || strings.ContainsRune("?#%", c) {
			return -1
		}
		return c
	}, raw))
	name := []rune(raw)
	raw = string(name[:min(120, len(name))])
	if raw == "" || raw == "." || raw == ".." {
		return "file"
	}
	return raw
}

type issueAsset struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	ContentType string `json:"contentType"`
	CreatedAt   string `json:"createdAt"`
	URL         string `json:"url"`
}

func (t *workspaceTarget) attachmentPrefix(path string) string {
	return t.prefix + "/.issue-assets/" + strings.TrimPrefix(path, "/issues/") + "/"
}

func (t *workspaceTarget) issueAssets(ctx context.Context, path string) ([]issueAsset, error) {
	out := []issueAsset{}
	if t.blobs == nil {
		return out, nil
	}
	prefix := t.attachmentPrefix(path)
	keys, err := t.blobs.ListPrefix(ctx, prefix)
	if err != nil {
		return nil, err
	}
	for _, key := range keys {
		suffix, ok := strings.CutPrefix(key, prefix)
		id, name, found := strings.Cut(suffix, "/")
		if !ok || !found || !attachmentID.MatchString(id) || name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
			continue
		}
		out = append(out, issueAsset{ID: id, Name: name})
	}
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(6)
	for i := range out {
		group.Go(func() error {
			asset := &out[i]
			key := prefix + asset.ID + "/" + asset.Name
			meta, err := t.blobs.Metadata(ctx, key)
			if err != nil || meta == nil {
				return badAsset
			}
			asset.Size, _ = strconv.ParseInt(meta.Size, 10, 64)
			asset.CreatedAt = meta.TimeCreated
			asset.ContentType = meta.ContentType
			if asset.ContentType == "" {
				asset.ContentType = "application/octet-stream"
			}
			asset.URL, err = t.urlFor(ctx, key)
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].CreatedAt < out[j].CreatedAt })
	return out, nil
}

func (t *workspaceTarget) attachment(w http.ResponseWriter, r *http.Request, path string) {
	ctx := r.Context()
	var upload workspaceUpload
	if r.Method == "POST" {
		b, ok := multipartWorkspace(w, r, issueAttachmentUpload)
		if !ok {
			return
		}
		upload = b["upload"].(workspaceUpload)
	}
	// GitHub and Gitea both share issue numbers with pull requests.
	if _, err := t.issue(ctx, path); err != nil {
		if errors.Is(err, errIssueMissing) {
			server.WriteError(w, 404, "Issue not found")
		} else {
			server.WriteError(w, 502, "issue_provider_failed")
		}
		return
	}
	if t.blobs == nil {
		server.WriteError(w, 503, "blob_store_unavailable")
		return
	}
	prefix := t.attachmentPrefix(path)
	if r.Method == "DELETE" {
		id := r.PathValue("assetId")
		if !attachmentID.MatchString(id) {
			server.WriteError(w, 404, "Attachment not found")
			return
		}
		prefix += id + "/"
		keys, err := t.blobs.ListPrefix(ctx, prefix)
		if err != nil {
			server.WriteError(w, 502, "attachment_listing_failed")
			return
		}
		if len(keys) == 0 {
			server.WriteError(w, 404, "Attachment not found")
			return
		}
		for _, key := range keys {
			if !strings.HasPrefix(key, prefix) || t.blobs.Delete(ctx, key, "") != nil {
				server.WriteError(w, 502, "attachment_delete_failed")
				return
			}
		}
		server.WriteJSON(w, 200, fileObject{"removed": true})
		return
	}
	asset := issueAsset{ID: leaseUUID(), Name: attachmentName(upload.filename), Size: int64(len(upload.data)), ContentType: upload.mime}
	if asset.ContentType == "" {
		asset.ContentType = "application/octet-stream"
	}
	key := prefix + asset.ID + "/" + asset.Name
	url, err := t.urlFor(ctx, key)
	if err != nil || t.blobs.Save(ctx, key, upload.data, asset.ContentType, "0") != nil {
		server.WriteError(w, 502, "attachment_upload_failed")
		return
	}
	asset.URL = url
	asset.CreatedAt = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	server.WriteJSON(w, 201, fileObject{"attachment": asset})
}
