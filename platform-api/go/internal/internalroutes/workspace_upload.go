package internalroutes

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image"
	"image/color"
	_ "image/gif"
	_ "image/jpeg"
	"image/png"
	"io"
	"mime"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type workspaceUpload struct {
	data        []byte
	mime        string
	filename    string
	noThumbnail bool
}

type uploadScope int

const (
	publicAssetUpload uploadScope = iota
	issueAttachmentUpload
	gatewayAssetUpload
)

func multipartWorkspace(w http.ResponseWriter, r *http.Request, scope uploadScope) (fileObject, bool) {
	attachment := scope == issueAttachmentUpload
	fail := func(status int, msg string) {
		if scope == gatewayAssetUpload {
			msg = "invalid_workspace_blob"
		}
		server.WriteError(w, status, msg)
	}
	reader, err := r.MultipartReader()
	if err != nil {
		fail(400, "Multipart upload required")
		return nil, false
	}
	b := fileObject{}
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			fail(400, "Invalid multipart upload")
			return nil, false
		}
		name := part.FormName()
		file := part.FileName() != ""
		if scope == gatewayAssetUpload && (file && name != "file" || name == "project") {
			fail(400, "Unexpected upload field")
			return nil, false
		}
		limit := int64(1024)
		if file {
			limit = 100 << 20
			if attachment {
				limit = maxAttachmentBytes
			}
			name = "upload"
		} else if name != "path" && name != "slug" && name != "project" {
			fail(400, "Invalid field")
			return nil, false
		}
		if _, dup := b[name]; dup {
			fail(400, "Duplicate field")
			return nil, false
		}
		data, err := io.ReadAll(io.LimitReader(part, limit+1))
		if size := int64(len(data)); size > limit || file && size == limit {
			if attachment && file {
				server.WriteJSON(w, 413, fileObject{"error": "Attachment too large", "maxBytes": maxAttachmentBytes})
			} else {
				fail(413, "Upload too large")
			}
			return nil, false
		}
		if err != nil {
			fail(400, "Invalid upload")
			return nil, false
		}
		if file {
			b[name] = workspaceUpload{data: data, mime: part.Header.Get("Content-Type"), filename: part.FileName()}
		} else {
			b[name] = string(data)
		}
	}
	if b["upload"] == nil || !attachment && (bodyString(b, "path") == "" || bodyString(b, "slug") == "") {
		fail(400, "Missing upload fields")
		return nil, false
	}
	for _, k := range []string{"slug", "project"} {
		if v := r.URL.Query().Get(k); v != "" && (!attachment || b[k] != nil) && v != bodyString(b, k) {
			fail(400, "Conflicting upload target")
			return nil, false
		}
	}
	return b, true
}

func (t *workspaceTarget) validAssetName(name string) bool {
	return allowedManifestPath(name) && validViewPath(name) && (t.project != "" || name != "projects" && !strings.HasPrefix(name, "projects/"))
}
func (t *workspaceTarget) blobRequest(w http.ResponseWriter, r *http.Request, b fileObject) {
	if t.blobs == nil {
		server.WriteError(w, 503, "blob_store_unavailable")
		return
	}
	if t.github || t.checkpoint != "" {
		server.WriteJSON(w, 409, fileObject{"error": "Not available for GitHub-backed projects", "code": "GITHUB_READ_ONLY"})
		return
	}
	if t.member {
		server.WriteError(w, 403, "Forbidden")
		return
	}
	if r.URL.Path == "/extract-zip" {
		t.extractZip(w, r, b)
		return
	}
	ctx := r.Context()
	name := bodyString(b, "path")
	if !t.validAssetName(name) {
		server.WriteError(w, 400, "Invalid asset path")
		return
	}
	if r.URL.Path == "/delete-blob" {
		if fileFailure(w, t.removeAsset(ctx, name, "")) {
			return
		}
		server.WriteJSON(w, 200, fileObject{"success": true, "deleted": name})
		return
	}
	u, ok := b["upload"].(workspaceUpload)
	if !ok {
		server.WriteError(w, 400, "Missing file")
		return
	}
	thumb, err := t.uploadAsset(ctx, name, u)
	if fileFailure(w, err) {
		return
	}
	result := fileObject{"success": true, "path": name, "manifestUpdated": true}
	if thumb != "" {
		result["thumbnailUrl"] = thumb
	}
	server.WriteJSON(w, 200, result)
}

func (t *workspaceTarget) editManifest(ctx context.Context, name string, entry fileObject, git bool) error {
	for range 3 {
		var current workspaceManifest
		var revision string
		var err error
		if git {
			current, revision, err = t.readAssets(ctx, "")
		} else {
			current, revision, err = t.readBlobManifest(ctx)
		}
		if err != nil {
			return err
		}
		if entry == nil {
			delete(current, name)
		} else {
			current[name] = entry
		}
		data, err := json.MarshalIndent(current, "", "  ")
		if err != nil {
			return err
		}
		data = append(data, '\n')
		if git {
			action := "save"
			if entry == nil {
				action = "delete"
			}
			method := "POST"
			body := fileObject{"message": "assets: " + action + " " + name, "content": base64.StdEncoding.EncodeToString(data)}
			if revision != "" {
				method = "PUT"
				body["sha"] = revision
			}
			out, status, err := t.request(ctx, method, fileSuffix(manifestPath), body)
			if err != nil {
				return err
			}
			if status == 409 || status == 422 {
				continue
			}
			if status/100 != 2 || bodyString(agentObject(agentObject(out)["content"]), "sha") == "" {
				return badAsset
			}
			return nil
		}
		if revision == "" {
			return badAsset
		}
		err = t.blobs.Save(ctx, t.prefix+"/"+manifestPath, data, "application/json", revision)
		if !errors.Is(err, fleetbroker.ErrBlobPreconditionFailed) {
			return err
		}
	}
	return fleetbroker.ErrBlobPreconditionFailed
}

func (t *workspaceTarget) removeAsset(ctx context.Context, name, revision string) error {
	if t.project != "" {
		return t.editManifest(ctx, name, nil, true)
	}
	if err := t.blobs.Delete(ctx, t.prefix+"/"+name, revision); err != nil && !errors.Is(err, fleetbroker.ErrBlobNotFound) {
		return err
	}
	if err := t.blobs.Delete(ctx, t.prefix+"/.thumbs/"+name+".png", ""); err != nil && !errors.Is(err, fleetbroker.ErrBlobNotFound) {
		return err
	}
	return t.editManifest(ctx, name, nil, false)
}

func (t *workspaceTarget) uploadAsset(ctx context.Context, name string, u workspaceUpload) (string, error) {
	mimeType, _, _ := mime.ParseMediaType(u.mime)
	if mimeType == "" {
		mimeType, _, _ = mime.ParseMediaType(mime.TypeByExtension(path.Ext(name)))
	}
	if mimeType == "" {
		mimeType = "application/octet-stream"
	}
	key, condition := t.prefix+"/"+name, ""
	entry := fileObject{"type": "blob", "size": len(u.data), "mimeType": mimeType, "uploadedAt": time.Now().UTC().Format(time.RFC3339Nano)}
	if t.project != "" {
		digest := sha256.Sum256(u.data)
		sha := hex.EncodeToString(digest[:])
		key = t.prefix + "/.objects/" + sha
		condition = "0"
		entry["sha256"] = sha
	}
	entry["gcsPath"] = key
	err := t.blobs.Save(ctx, key, u.data, mimeType, condition)
	if err != nil && (t.project == "" || !errors.Is(err, fleetbroker.ErrBlobPreconditionFailed)) {
		return "", err
	}
	if t.project != "" {
		meta, err := t.blobs.Metadata(ctx, key)
		if err != nil || meta == nil || meta.Size != strconv.Itoa(len(u.data)) {
			return "", badAsset
		}
		if meta.MD5Hash != "" {
			sum := md5.Sum(u.data)
			if meta.MD5Hash != base64.StdEncoding.EncodeToString(sum[:]) {
				return "", badAsset
			}
		}
	}
	thumb := ""
	var data []byte
	if !u.noThumbnail {
		data = thumbnailPNG(name, u.data)
	}
	if len(data) > 0 {
		thumbKey := t.prefix + "/.thumbs/" + name + ".png"
		if err := t.blobs.Save(ctx, thumbKey, data, "image/png", ""); err == nil {
			entry["hasThumbnail"] = true
			thumb, _ = t.urlFor(ctx, thumbKey)
		}
	}
	if err := t.editManifest(ctx, name, entry, false); err != nil {
		return "", err
	}
	if t.project != "" {
		if err := t.editManifest(ctx, name, entry, true); err != nil {
			return "", err
		}
	}
	return thumb, nil
}
func NewWorkspaceBlobWriter(blobs fleetbroker.BlobStore) func(ctx context.Context, slug, name string, data []byte) error {
	return func(ctx context.Context, slug, name string, data []byte) error {
		if blobs == nil {
			return errors.New("blob_store_unavailable")
		}
		target := workspaceTarget{prefix: "customers/" + slug, blobs: blobs}
		if !platformstate.ValidUsername(slug) || !target.validAssetName(name) {
			return badAsset
		}
		_, err := target.uploadAsset(ctx, name, workspaceUpload{data: data, noThumbnail: true})
		return err
	}
}

func thumbnailPNG(name string, data []byte) []byte {
	switch strings.ToLower(path.Ext(name)) {
	case ".jpg", ".jpeg", ".png", ".gif":
	default:
		return nil
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 32_000_000/cfg.Height {
		return nil
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil
	}
	edge := max(cfg.Width, cfg.Height)
	width, height := max(1, cfg.Width*128/edge), max(1, cfg.Height*128/edge)
	dst := image.NewNRGBA(image.Rect(0, 0, width, height))
	for y := range height {
		for x := range width {
			p := src.At(src.Bounds().Min.X+x*cfg.Width/width, src.Bounds().Min.Y+y*cfg.Height/height)
			dst.SetNRGBA(x, y, color.NRGBAModel.Convert(p).(color.NRGBA))
		}
	}
	var out bytes.Buffer
	if png.Encode(&out, dst) != nil {
		return nil
	}
	return out.Bytes()
}

func (t *workspaceTarget) extractZip(w http.ResponseWriter, r *http.Request, b fileObject) {
	name := bodyString(b, "zipPath")
	if t.project != "" || !t.validAssetName(name) || !strings.EqualFold(path.Ext(name), ".zip") {
		server.WriteError(w, 400, "Invalid zipPath")
		return
	}
	ctx := r.Context()
	key := t.prefix + "/" + name
	meta, err := t.blobs.Metadata(ctx, key)
	if errors.Is(err, fleetbroker.ErrBlobNotFound) || meta == nil && err == nil {
		server.WriteError(w, 404, "Archive not found")
		return
	}
	if fileFailure(w, err) {
		return
	}
	size, err := strconv.ParseInt(meta.Size, 10, 64)
	if err != nil || size < 0 || size > 200<<20 {
		server.WriteError(w, 413, "Archive too large")
		return
	}
	obj, err := t.blobs.Download(ctx, key)
	if fileFailure(w, err) {
		return
	}
	if obj == nil || int64(len(obj.Bytes)) != size {
		server.WriteError(w, 409, "Archive changed")
		return
	}
	archive, err := zip.NewReader(bytes.NewReader(obj.Bytes), size)
	if err != nil {
		server.WriteError(w, 400, "Invalid archive")
		return
	}
	base := strings.TrimSuffix(name, path.Ext(name))
	var total uint64
	seen := map[string]bool{}
	for _, file := range archive.File {
		if file.FileInfo().IsDir() {
			continue
		}
		target := base + "/" + file.Name
		if !file.Mode().IsRegular() || !t.validAssetName(target) || seen[target] {
			server.WriteError(w, 400, "Invalid archive entry")
			return
		}
		if file.UncompressedSize64 > 50<<20 || len(seen) >= 10000 {
			server.WriteError(w, 413, "Archive limits exceeded")
			return
		}
		total += file.UncompressedSize64
		if total > 500<<20 {
			server.WriteError(w, 413, "Archive limits exceeded")
			return
		}
		seen[target] = true
	}
	git, blobs := []string{}, []string{}
	for _, file := range archive.File {
		if file.FileInfo().IsDir() {
			continue
		}
		target := base + "/" + file.Name
		stream, err := file.Open()
		if err != nil {
			server.WriteError(w, 400, "Invalid archive entry")
			return
		}
		content, err := io.ReadAll(io.LimitReader(stream, int64(file.UncompressedSize64)+1))
		stream.Close()
		if err != nil || uint64(len(content)) != file.UncompressedSize64 {
			server.WriteError(w, 400, "Invalid archive entry")
			return
		}
		if textExtension.MatchString(path.Ext(target)) {
			_, err = t.putContent(ctx, target, base64.StdEncoding.EncodeToString(content), "zip-extract: "+file.Name)
			git = append(git, target)
		} else {
			_, err = t.uploadAsset(ctx, target, workspaceUpload{data: content})
			blobs = append(blobs, target)
		}
		if fileFailure(w, err) {
			return
		}
	}
	if fileFailure(w, t.removeAsset(ctx, name, meta.Generation)) {
		return
	}
	server.WriteJSON(w, 200, fileObject{"success": true, "extracted": fileObject{"git": git, "blob": blobs}})
}
