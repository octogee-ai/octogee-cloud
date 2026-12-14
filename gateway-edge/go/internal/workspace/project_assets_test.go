package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRetainedProjectAssets(t *testing.T) {
	project := "demo"
	const prefix = "customers/alice/projects/demo"
	target := BlobTarget{Slug: "alice", ProjectSlug: &project, GCSPrefix: prefix}
	const name = "images/asset.bin"
	original := []byte{0, 1, 2}
	digest := sha256.Sum256(original)
	sha := hex.EncodeToString(digest[:])
	entry := ManifestEntry{Type: "blob", GCSPath: prefix + "/.objects/" + sha, SHA256: sha, Size: 3, MimeType: "application/octet-stream", UploadedAt: "2026-01-01T00:00:00Z"}
	status := func(context.Context, string, []string, string, time.Duration) (string, *GitError) { return "", nil }
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []string{"deleted", "not downloaded", "previous checkout", "remote update", "in-flight edit", "checkout replaced", "stale manifest", "unchanged", "bad sidecar"} {
		t.Run(tc, func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, project)
			must(t, os.MkdirAll(filepath.Join(dir, ".git"), 0700))
			id, err := projectCheckoutIdentity(dir, true)
			must(t, err)
			manifest := Manifest{name: entry}
			local := Manifest{name: entry}
			switch tc {
			case "not downloaded":
				delete(local, name)
			case "previous checkout":
				id = "stale"
			case "remote update":
				current := entry
				current.UploadedAt = "2026-01-03T00:00:00Z"
				manifest[name] = current
			}
			raw, err := SerializeManifest(manifest)
			must(t, err)
			manifestPath := filepath.Join(dir, ManifestObjectSuffix)
			must(t, atomicWriteFile(manifestPath, []byte(raw), 0600))
			if tc == "deleted" {
				receipt, err := json.Marshal(projectRestoreReceipt{Version: 1, Slug: target.Slug, Project: project, Checkout: id, Identity: projectAssetVersion(id, &raw)})
				must(t, err)
				must(t, atomicWriteFile(filepath.Join(parent, ProjectStateDirectory, project+".json"), receipt, 0600))
			}
			if tc == "bad sidecar" {
				must(t, writeMaterializedProjectAssets(dir, "other", id, local))
			} else {
				must(t, writeMaterializedProjectAssets(dir, prefix, id, local))
			}
			path := filepath.Join(dir, name)
			changes := tc == "in-flight edit" || tc == "checkout replaced" || tc == "stale manifest"
			if tc == "unchanged" {
				must(t, atomicWriteFile(path, original, 0600))
			}
			if changes {
				must(t, atomicWriteFile(path, []byte{0, 2, 3}, 0600))
			}
			store := func(_ context.Context, _ BlobTarget, _ string, data []byte, _ string, _ bool) (StoredBlob, error) {
				switch tc {
				case "in-flight edit":
					before, err := os.Stat(path)
					must(t, err)
					must(t, atomicWriteFile(path, []byte{0, 3, 4}, 0600))
					must(t, os.Chtimes(path, before.ModTime(), before.ModTime()))
				case "checkout replaced":
					must(t, os.Remove(filepath.Join(dir, ".git", "octogee-checkout.json")))
					_, err := projectCheckoutIdentity(dir, true)
					must(t, err)
				case "stale manifest":
					must(t, atomicWriteFile(manifestPath, []byte("{}"), 0600))
				default:
					t.Fatal("unexpected upload")
				}
				sum := sha256.Sum256(data)
				hexSum := hex.EncodeToString(sum[:])
				return StoredBlob{SHA256: hexSum, GCSPath: prefix + "/.objects/" + hexSum, Size: int64(len(data))}, nil
			}
			res := DivertWorktreeBinaries(t.Context(), status, store, dir, target, true, nil)
			if failed := len(res.Failures) > 0; failed != (changes || tc == "bad sidecar") {
				t.Errorf("unexpected result: %+v", res)
			}
			saved, ok, err := ReadProjectAssetManifest(dir, prefix)
			must(t, err)
			if !ok {
				t.Fatal("lost manifest")
			}
			if tc == "deleted" || tc == "stale manifest" {
				if len(saved) != 0 {
					t.Fatal("deleted asset resurrected", saved)
				}
			} else if saved[name] != manifest[name] {
				t.Fatal("unexpected manifest change", saved)
			}
			if tc == "bad sidecar" {
				return
			}
			if tc == "deleted" {
				state, err := ReadProjectRestoreState(dir, target.Slug, project)
				must(t, err)
				if state != "ready" {
					t.Fatal("previously restored checkout lost its ready state", state)
				}
			}
			recorded, err := ReadMaterializedProjectAssets(dir, prefix)
			must(t, err)
			_, exists := recorded[name]
			if exists != (tc != "deleted" && tc != "not downloaded" && tc != "previous checkout" && tc != "checkout replaced") {
				t.Fatal("unexpected local materialization", recorded)
			}
		})
	}
}

func TestWorkspaceDiversionKeepsFileOnUploadError(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "alice")
	file := filepath.Join(dir, "asset.bin")
	content := []byte{0, 1, 2}
	if err := atomicWriteFile(file, content, 0600); err != nil {
		t.Fatal(err)
	}
	status := func(context.Context, string, []string, string, time.Duration) (string, *GitError) {
		return "?? asset.bin\x00", nil
	}
	attempts := 0
	store := func(_ context.Context, _ BlobTarget, _ string, data []byte, _ string, immutable bool) (StoredBlob, error) {
		attempts++
		if immutable || string(data) != string(content) {
			t.Fatal("unexpected upload")
		}
		if attempts == 1 {
			return StoredBlob{}, errors.New("offline")
		}
		return StoredBlob{GCSPath: "customers/alice/asset.bin", Size: int64(len(content))}, nil
	}
	divert := func() DivertResult {
		return DivertWorktreeBinaries(t.Context(), status, store, dir, BlobTarget{Slug: "alice", GCSPrefix: "customers/alice"}, false, nil)
	}
	if first := divert(); len(first.Failures) != 1 || attempts != 1 {
		t.Fatal(first)
	}
	if saved, err := os.ReadFile(file); err != nil || string(saved) != string(content) {
		t.Fatal("failed upload lost content", err)
	}
	if retry := divert(); len(retry.Failures) != 0 || len(retry.Diverted) != 1 || attempts != 2 {
		t.Fatal(retry)
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("successful upload left source", err)
	}
}
