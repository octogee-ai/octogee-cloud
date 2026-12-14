package workspace

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
)

func sameAsset(left, right ManifestEntry) bool {
	if left.HasThumbnail != nil && right.HasThumbnail != nil && *left.HasThumbnail == *right.HasThumbnail {
		right.HasThumbnail = left.HasThumbnail
	}
	return left == right
}

// One checkout pass owns a pair of manifests. The Git manifest describes all
// assets. Only the local checkout's materialization record proves that an
// absent file was once present, so a sparse checkout cannot delete a remote file.
type projectAssetEdit struct {
	root, prefix, checkout string
	manifest, local        Manifest
	original, prior        Manifest
}

func beginProjectAssets(root, prefix string) (*projectAssetEdit, error) {
	id, err := projectCheckoutIdentity(root, true)
	if err != nil {
		return nil, err
	}
	original, _, err := ReadProjectAssetManifest(root, prefix)
	if err != nil {
		return nil, err
	}
	if original == nil {
		original = Manifest{}
	}
	prior, err := readMaterializedAssets(root, prefix, id)
	if err != nil {
		return nil, err
	}
	edit := &projectAssetEdit{root: root, prefix: prefix, checkout: id, original: original, prior: prior, manifest: maps.Clone(original), local: maps.Clone(prior)}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	for name, previous := range prior {
		current, exists := original[name]
		if !exists {
			delete(edit.local, name)
			continue
		}
		if current.GCSPath != previous.GCSPath || current.UploadedAt != previous.UploadedAt {
			continue
		}
		if _, err := dir.Lstat(name); os.IsNotExist(err) {
			delete(edit.manifest, name)
			delete(edit.local, name)
		} else if err != nil {
			return nil, err
		}
	}
	return edit, nil
}

func (a *projectAssetEdit) save() error {
	manifestChanged := !maps.EqualFunc(a.original, a.manifest, sameAsset)
	localChanged := !maps.EqualFunc(a.prior, a.local, sameAsset)
	if !manifestChanged && !localChanged {
		return nil
	}
	// A broker upload may outlive its checkout. Never acknowledge on behalf
	// of a replacement checkout or overwrite a concurrent manifest change.
	current, err := projectCheckoutIdentity(a.root, false)
	if err != nil {
		return err
	}
	if current != a.checkout {
		return errors.New("project checkout changed during asset edit")
	}
	live, _, err := ReadProjectAssetManifest(a.root, a.prefix)
	if err != nil {
		return err
	}
	if live == nil {
		live = Manifest{}
	}
	local, err := readMaterializedAssets(a.root, a.prefix, current)
	if err != nil {
		return err
	}
	if !maps.EqualFunc(a.original, live, sameAsset) || !maps.EqualFunc(a.prior, local, sameAsset) {
		return errors.New("project assets changed during remote save")
	}
	if manifestChanged {
		if err := a.writeManifest(); err != nil {
			return err
		}
	}
	if localChanged {
		return writeMaterializedProjectAssets(a.root, a.prefix, current, a.local)
	}
	return nil
}

type projectRestoreReceipt struct {
	Version  int    `json:"version"`
	Slug     string `json:"slug"`
	Project  string `json:"project"`
	Checkout string `json:"checkout"`
	Identity string `json:"identity"`
}

// Keep an existing, matching restore receipt current. A changed or incomplete
// restore must stay unready even when new local files have been uploaded.
func (a *projectAssetEdit) writeManifest() error {
	path := filepath.Join(filepath.Dir(a.root), ProjectStateDirectory, filepath.Base(a.root)+".json")
	var receipt projectRestoreReceipt
	ready := false
	if raw, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(raw, &receipt) != nil || receipt.Version != 1 || "customers/"+receipt.Slug+"/projects/"+receipt.Project != a.prefix {
			return errors.New("project restore owner differs")
		}
		state, err := ReadProjectRestoreState(a.root, receipt.Slug, receipt.Project)
		if err != nil {
			return err
		}
		ready = state == "ready" && receipt.Checkout == a.checkout
	} else if !os.IsNotExist(err) {
		return err
	}
	updated, err := SerializeManifest(a.manifest)
	if err != nil {
		return err
	}
	if _, err := ParseManifest(a.prefix+"/"+ManifestObjectSuffix, updated); err != nil {
		return err
	}
	if err := atomicWriteFile(filepath.Join(a.root, ManifestObjectSuffix), []byte(updated), 0600); err != nil {
		return err
	}
	if !ready {
		return nil
	}
	receipt.Identity = projectAssetVersion(a.checkout, &updated)
	encoded, err := json.Marshal(receipt)
	if err != nil {
		return err
	}
	return atomicWriteFile(path, encoded, 0600)
}
