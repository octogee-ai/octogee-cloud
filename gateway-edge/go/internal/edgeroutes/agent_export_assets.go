package edgeroutes

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"sort"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

type exportAssets struct {
	Manifest workspace.Manifest `json:"manifest"`
	Deleted  []string           `json:"deleted"`
}

func readExportAssets(ctx context.Context, client *workspace.HTTPBrokerBlobClient, dir, slug, project string) (exportAssets, error) {
	assets := exportAssets{Deleted: []string{}}
	prefix := "customers/" + slug
	var err error
	if project != "" {
		prefix += "/projects/" + project
		assets.Manifest, _, err = workspace.ReadProjectAssetManifest(dir, prefix)
		if err != nil {
			return assets, err
		}
	}
	if assets.Manifest == nil {
		assets.Manifest, err = client.ReadExportManifest(ctx, slug, project)
		if err != nil {
			return assets, err
		}
	}
	if len(assets.Manifest) > workspace.MaxManifestEntries {
		return assets, errors.New("authored export exceeds capture limit")
	}
	if project == "" {
		return assets, nil
	}
	prior, err := workspace.ReadMaterializedProjectAssets(dir, prefix)
	if err != nil {
		return assets, err
	}
	// A locally deleted materialized file must not be resurrected from storage.
	for name, entry := range prior {
		current, ok := assets.Manifest[name]
		if !ok || !reflect.DeepEqual(entry, current) {
			continue
		}
		if _, err := os.Lstat(filepath.Join(dir, name)); os.IsNotExist(err) {
			assets.Deleted = append(assets.Deleted, name)
		} else if err != nil {
			return assets, err
		}
	}
	sort.Strings(assets.Deleted)
	return assets, nil
}

func mergeExportAssets(ctx context.Context, client *workspace.HTTPBrokerBlobClient, slug, project, staging string, local []exportFile, assets exportAssets) ([]exportFile, error) {
	seen := make(map[string]bool, len(local)+len(assets.Deleted))
	var total int64
	for _, f := range local {
		seen[f.Path] = true
		total += int64(f.Size)
	}
	for _, name := range assets.Deleted {
		seen[name] = true
	}
	files := local
	for name, entry := range assets.Manifest {
		if seen[name] || !AuthoredAgentPath(name, project == "") {
			continue
		}
		if entry.Size < 0 || entry.Size > maxAgentExportFileBytes || total+entry.Size > maxAgentExportTotalBytes || len(files) >= maxAgentExportFiles {
			return nil, errors.New("authored asset exceeds export size limit")
		}
		data, err := client.ReadPinnedBlob(ctx, slug, project, name, entry)
		if err != nil {
			return nil, err
		}
		out, dest, err := stageExportFile(staging, name)
		if err != nil {
			return nil, err
		}
		_, err = out.Write(data)
		if closeErr := out.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(data)
		files = append(files, exportFile{Path: name, SHA256: hex.EncodeToString(sum[:]), Size: len(data), Mode: "100644", staged: dest})
		total += entry.Size
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}
