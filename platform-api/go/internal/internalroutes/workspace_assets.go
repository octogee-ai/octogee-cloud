package internalroutes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
)

type workspaceManifest map[string]fileObject

const manifestPath = ".files/manifest.json"

var digestFormat = regexp.MustCompile("^[a-f0-9]{64}$")
var badAsset = errors.New("invalid workspace asset")

func allowedManifestPath(name string) bool {
	if len(name) > 1024 || strings.ContainsAny(name, "\\\x00") {
		return false
	}
	for _, part := range strings.Split(name, "/") {
		switch part {
		case "", "runtime-state", "__proto__", "constructor", "prototype":
			return false
		}
		if strings.HasPrefix(part, ".") {
			return false
		}
	}
	return true
}

func parseWorkspaceManifest(prefix string, raw []byte) (workspaceManifest, error) {
	var out workspaceManifest
	if json.Unmarshal(raw, &out) != nil || out == nil {
		return nil, badAsset
	}
	for name, row := range out {
		if !allowedManifestPath(name) || row["type"] != "blob" {
			return nil, badAsset
		}
		want := prefix + "/" + name
		if sha, ok := row["sha256"]; ok {
			digest, _ := sha.(string)
			if !digestFormat.MatchString(digest) {
				return nil, badAsset
			}
			want = prefix + "/.objects/" + digest
		}
		n, ok := row["size"].(float64)
		if !ok || n < 0 || n >= 1<<53 || float64(int64(n)) != n || row["gcsPath"] != want {
			return nil, badAsset
		}
		if _, ok := row["mimeType"].(string); !ok {
			return nil, badAsset
		}
		if _, ok := row["uploadedAt"].(string); !ok {
			return nil, badAsset
		}
		if val, ok := row["hasThumbnail"]; ok {
			if _, valid := val.(bool); !valid {
				return nil, badAsset
			}
		}
	}
	return out, nil
}

func (t *workspaceTarget) readAssets(ctx context.Context, ref string) (workspaceManifest, string, error) {
	if t.github {
		return workspaceManifest{}, "", nil
	}
	if t.project != "" {
		raw, status, err := t.request(ctx, "GET", fileContents(manifestPath, ref), nil)
		if err != nil {
			return nil, "", err
		}
		if status != 404 {
			row := agentObject(raw)
			data := bodyString(row, "content")
			if status != 200 || row["encoding"] != "base64" || len(data) > 14<<20 {
				return nil, "", badAsset
			}
			decoded, err := base64.StdEncoding.DecodeString(data)
			if err != nil {
				return nil, "", err
			}
			manifest, err := parseWorkspaceManifest(t.prefix, decoded)
			return manifest, bodyString(row, "sha"), err
		}
		if ref != "" {
			return workspaceManifest{}, "", nil
		}
		entries, _, err := t.readBlobManifest(ctx)
		return entries, "", err
	}
	return t.readBlobManifest(ctx)
}

func (t *workspaceTarget) readBlobManifest(ctx context.Context) (workspaceManifest, string, error) {
	if t.blobs == nil {
		return workspaceManifest{}, "0", nil
	}
	raw, err := t.blobs.Download(ctx, t.prefix+"/"+manifestPath)
	if errors.Is(err, fleetbroker.ErrBlobNotFound) || (raw == nil && err == nil) {
		return workspaceManifest{}, "0", nil
	}
	if err != nil {
		return nil, "", err
	}
	out, err := parseWorkspaceManifest(t.prefix, raw.Bytes)
	return out, raw.Revision, err
}
func (t *workspaceTarget) urlFor(ctx context.Context, key string) (string, error) {
	if t.blobs == nil || !strings.HasPrefix(key, t.prefix+"/") {
		return "", badAsset
	}
	signed, err := t.blobs.SignedURL(ctx, fleetbroker.BlobSignedURLInput{Action: "read", GCSPath: key}, time.Now().Add(time.Hour))
	if err != nil || signed == nil {
		return "", badAsset
	}
	return signed.URL, nil
}
