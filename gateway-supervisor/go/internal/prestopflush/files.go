package prestopflush

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

type LocalUserPubKey struct {
	Slug   string
	PubKey string
}

func ListOnDiskUserSlugs(openclawDir string) []string {
	customersDir := filepath.Join(openclawDir, "customers")
	entries, err := os.ReadDir(customersDir)
	if err != nil {
		return nil
	}
	var slugs []string
	for _, entry := range entries {
		info, err := os.Lstat(filepath.Join(customersDir, entry.Name()))
		if err != nil {
			continue
		}
		if info.Mode()&os.ModeSymlink == 0 && info.IsDir() {
			slugs = append(slugs, entry.Name())
		}
	}
	return slugs
}

func customerKeysDir(openclawDir string) string {
	return filepath.Join(openclawDir, "customer-keys")
}

func ReadLocalUserPubKey(openclawDir, slug string) string {
	raw, err := os.ReadFile(filepath.Join(customerKeysDir(openclawDir), slug, "id_ed25519.pub"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func ListLocalUserPubKeys(openclawDir string) ([]LocalUserPubKey, error) {
	dir := customerKeysDir(openclawDir)
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var keys []LocalUserPubKey
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pubKey := ReadLocalUserPubKey(openclawDir, entry.Name())
		if pubKey == "" {
			return nil, fmt.Errorf("[git] local SSH public key is missing for %s", entry.Name())
		}
		keys = append(keys, LocalUserPubKey{Slug: entry.Name(), PubKey: pubKey})
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i].Slug < keys[j].Slug })
	return keys, nil
}

type PersistenceDeps struct {
	LookupEnv  func(string) string
	HTTPClient *http.Client
	ReadToken  func(path string) (string, error)
}

func defaultPersistenceDeps(deps PersistenceDeps) PersistenceDeps {
	if deps.LookupEnv == nil {
		deps.LookupEnv = os.Getenv
	}
	if deps.HTTPClient == nil {
		deps.HTTPClient = &http.Client{}
	}
	if deps.ReadToken == nil {
		deps.ReadToken = func(p string) (string, error) {
			raw, err := os.ReadFile(p)
			if err != nil {
				return "", err
			}
			return string(raw), nil
		}
	}
	return deps
}

func PersistUserProjects(ctx context.Context, slug string, deps PersistenceDeps) error {
	deps = defaultPersistenceDeps(deps)
	claimSlug, _ := identity.UserClaimSlug(deps.LookupEnv)
	if !identity.IsValidUsername(slug) || claimSlug != slug {
		return errors.New("project flush requires this user's slug")
	}
	return persistUserFiles(ctx, slug, deps)
}

func PersistSharedUserFiles(ctx context.Context, slug string, deps PersistenceDeps) error {
	deps = defaultPersistenceDeps(deps)
	if deps.LookupEnv("GATEWAY_CLASS") != "shared" || !identity.IsValidUsername(slug) {
		return errors.New("Shared checkpoint requires its gateway identity and user slug")
	}
	return persistUserFiles(ctx, slug, deps)
}

func persistUserFiles(ctx context.Context, slug string, deps PersistenceDeps) error {
	tokenPath := strings.TrimSpace(deps.LookupEnv("OCTOGEE_API_SA_TOKEN_PATH"))
	if tokenPath == "" {
		tokenPath = "/var/run/secrets/octogee-gateway-broker/token"
	}
	tokenRaw, err := deps.ReadToken(tokenPath)
	if err != nil {
		return err
	}
	token := strings.TrimSpace(tokenRaw)
	if token == "" {
		return errors.New("project flush has no gateway credential")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(deps.LookupEnv("GATEWAY_EDGE_INTERNAL_URL")), "/")
	if baseURL == "" {
		baseURL = "http://127.0.0.1:3001"
	}
	payload, _ := json.Marshal(map[string]any{"slug": slug})
	resp, err := fleetbroker.InternalFetch(ctx, fleetbroker.FetchOptions{
		Method:     http.MethodPost,
		URL:        baseURL + "/internal/projects/flush",
		Headers:    map[string]string{"content-type": "application/json", "x-k8s-sa-token": token},
		Body:       payload,
		Timeout:    10 * time.Minute,
		HTTPClient: deps.HTTPClient,
	})
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("project remote save failed: HTTP %d; retain local work", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	var receipt map[string]any
	if err := json.Unmarshal(raw, &receipt); err != nil || receipt == nil {
		return errors.New("project remote save acknowledgement is invalid")
	}
	if _, hasDeferred := receipt["deferred"]; hasDeferred {
		return errors.New("project remote save acknowledgement is invalid")
	}
	projectsVal, ok := receipt["projects"].(float64)
	if !ok || projectsVal < 0 || projectsVal != float64(int64(projectsVal)) {
		return errors.New("project remote save acknowledgement is invalid")
	}
	return nil
}

type userStateDir struct {
	rel    string
	device uint64
}

func userFileStateDirectories(root, slug string) ([]userStateDir, error) {
	if !identity.IsValidUsername(slug) {
		return nil, errors.New("Invalid user slug")
	}
	var dirs []userStateDir
	for _, parent := range []string{"customers", "git-metadata", "customer-keys"} {
		rel := filepath.Join(parent, slug)
		info, err := os.Lstat(filepath.Join(root, rel))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("User state is not a directory: %s", rel)
		}
		var dev uint64
		if st, ok := info.Sys().(*syscall.Stat_t); ok {
			dev = uint64(st.Dev)
		}
		dirs = append(dirs, userStateDir{rel: rel, device: dev})
	}
	return dirs, nil
}

func defaultSyncPath(ctx context.Context, target string) error {
	syncBin := "/usr/bin/sync"
	if _, err := os.Stat(syncBin); err != nil {
		syncBin = "sync"
	}
	return exec.CommandContext(ctx, syncBin, "-f", target).Run()
}

func FlushUserFiles(
	ctx context.Context,
	root string,
	slug string,
	persistProjects func(context.Context, string) error,
	syncPath func(context.Context, string) error,
) error {
	if !identity.IsValidUsername(slug) {
		return errors.New("Invalid user slug")
	}
	workspace := filepath.Join(root, "customers", slug)
	info, err := os.Lstat(workspace)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("User workspace is not a directory: %s", slug)
	}
	if persistProjects != nil {
		if err := persistProjects(ctx, slug); err != nil {
			return err
		}
	}
	if syncPath == nil {
		syncPath = defaultSyncPath
	}
	dirs, err := userFileStateDirectories(root, slug)
	if err != nil {
		return err
	}
	synced := map[uint64]bool{}
	for _, src := range dirs {
		if src.device != 0 && synced[src.device] {
			continue
		}
		if err := syncPath(ctx, filepath.Join(root, src.rel)); err != nil {
			return err
		}
		if src.device != 0 {
			synced[src.device] = true
		}
	}
	return nil
}

func FlushAllUserFiles(
	ctx context.Context,
	root string,
	slugs []string,
	hasExplicitSlugs bool,
	persistProjects func(context.Context, string) error,
	syncPath func(context.Context, string) error,
) error {
	targets := slugs
	if !hasExplicitSlugs {
		entries, err := os.ReadDir(filepath.Join(root, "customers"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		targets = nil
		for _, entry := range entries {
			if entry.IsDir() && identity.IsValidUsername(entry.Name()) {
				targets = append(targets, entry.Name())
			}
		}
	}
	var errs []string
	for _, slug := range targets {
		if err := FlushUserFiles(ctx, root, slug, persistProjects, syncPath); err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", slug, err))
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("User file flush failed: %s", strings.Join(errs, "; "))
	}
	return nil
}
