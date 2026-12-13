package octoproject

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"syscall"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

type restoreState struct {
	Version  int    `json:"version"`
	Slug     string `json:"slug"`
	Project  string `json:"project"`
	Checkout string `json:"checkout"`
	Identity string `json:"identity"`
}

func assetBudget(destination string) (int64, error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(destination, &st); err != nil {
		return 0, err
	}
	return max(0, int64(st.Bavail)*int64(st.Bsize)-freeSpaceHeadroomBytes), nil
}

func checkoutState(input HydrateInput, create bool) (restoreState, error) {
	checkout, err := projectCheckoutIdentity(input.Destination, create)
	if err != nil || checkout == "" {
		return restoreState{}, err
	}
	raw, exists, err := readProjectFile(input.Destination, ".files", projectManifestFile, false)
	if err != nil {
		return restoreState{}, err
	}
	var manifest any
	if exists {
		manifest = raw
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode([]any{checkout, manifest}); err != nil {
		return restoreState{}, err
	}
	digest := sha256.Sum256(bytes.TrimSuffix(b.Bytes(), []byte("\n")))
	return restoreState{1, input.Slug, input.Project, checkout, hex.EncodeToString(digest[:])}, nil
}

func markRestored(input HydrateInput) error {
	state, err := checkoutState(input, true)
	if err != nil {
		return err
	}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return writeProjectFile(filepath.Dir(input.Destination), projectStateDirectory, input.Project+".json", string(data), true, false)
}

func PrepareAssets(ctx context.Context, client HydrationClient, httpClient *http.Client, usersRoot, slug, project string, checkpoint bool) error {
	if !identity.IsValidUsername(slug) || !identity.IsValidProjectID(project) {
		return errors.New("invalid project asset owner")
	}
	input := HydrateInput{Slug: slug, Project: project, Destination: filepath.Join(usersRoot, slug, "projects", project), PreserveExisting: true, AllowDeferred: true, MarkRestoreReady: true}
	raw, exists, err := readProjectFile(filepath.Dir(input.Destination), projectStateDirectory, project+".json", false)
	if err != nil {
		return err
	}
	if exists {
		var prior restoreState
		if json.Unmarshal([]byte(raw), &prior) != nil || prior.Version != 1 || prior.Slug != slug || prior.Project != project {
			return errors.New("project restore owner differs")
		}
		state, err := checkoutState(input, false)
		if err != nil {
			return err
		}
		if state == prior {
			return nil
		}
	}
	if checkpoint {
		return markRestored(input)
	}
	input.MaxBytes, err = assetBudget(input.Destination)
	if err != nil {
		return err
	}
	_, err = Hydrate(ctx, client, httpClient, usersRoot, input)
	return err
}
