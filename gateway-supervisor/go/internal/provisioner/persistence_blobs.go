package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/prestopflush"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
)

var departedUserGitStateRoots = []string{
	"git-metadata",
	"git-metadata-quarantine",
	"git-source-switch-locks",
	"git-worktree-quarantine",
	"git-metadata-source-switch-backups",
}

func requestGatewayEdgePersistence(ctx context.Context, slug, mode string, lookup func(string) string, httpClient *http.Client) (*http.Response, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	tokenPath := strings.TrimSpace(lookup("OCTOGEE_API_SA_TOKEN_PATH"))
	if tokenPath == "" {
		tokenPath = "/var/run/secrets/octogee-gateway-broker/token"
	}
	rawTok, err := os.ReadFile(tokenPath)
	if err != nil {
		return nil, err
	}
	tok := strings.TrimSpace(string(rawTok))
	if tok == "" {
		return nil, errors.New("project flush has no gateway credential")
	}
	baseURL := strings.TrimRight(strings.TrimSpace(lookup("GATEWAY_EDGE_INTERNAL_URL")), "/")
	if baseURL == "" {
		baseURL = "http://127.0.0.1:3001"
	}
	route := mode
	bodyObj := map[string]any{"slug": slug}
	timeout := 10 * time.Minute
	if mode == "autosave" {
		route = "flush"
		bodyObj["autosave"] = true
	} else if mode == "idle" {
		timeout = 5 * time.Second
	}
	payload, _ := json.Marshal(bodyObj)
	return fleetbroker.InternalFetch(ctx, fleetbroker.FetchOptions{
		Method:     http.MethodPost,
		URL:        baseURL + "/internal/projects/" + route,
		Headers:    map[string]string{"content-type": "application/json", "x-k8s-sa-token": tok},
		Body:       payload,
		Timeout:    timeout,
		LookupEnv:  lookup,
		HTTPClient: httpClient,
	})
}

func persistUserFilesWithMode(ctx context.Context, slug, mode string, lookup func(string) string, httpClient *http.Client) error {
	resp, err := requestGatewayEdgePersistence(ctx, slug, mode, lookup, httpClient)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if mode == "checkpoint" {
			return errors.New("Workspace checkpoint could not be verified. Save pending workspace changes before retrying.")
		}
		return fmt.Errorf("project remote save failed: HTTP %d; retain local work", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	var res map[string]any
	if err := json.Unmarshal(raw, &res); err != nil || res == nil {
		return errors.New("project remote save acknowledgement is invalid")
	}
	projectsVal, okNum := jsonNumberFloat(res["projects"])
	if mode == "autosave" && res["deferred"] == true && okNum && projectsVal == 0 {
		return nil
	}
	if _, hasDeferred := res["deferred"]; hasDeferred || !okNum || projectsVal < 0 {
		return errors.New("project remote save acknowledgement is invalid")
	}
	if mode == "checkpoint" && res["workspaceCheckpoint"] != true {
		return errors.New("project remote save acknowledgement is invalid")
	}
	return nil
}

func AutosaveSharedUserFiles(ctx context.Context, slug string, lookup func(string) string, httpClient *http.Client) error {
	if lookup == nil {
		lookup = os.Getenv
	}
	if lookup("GATEWAY_CLASS") != "shared" || !identity.IsValidUsername(slug) {
		return errors.New("Shared autosave requires its gateway identity and user slug")
	}
	return persistUserFilesWithMode(ctx, slug, "autosave", lookup, httpClient)
}

func CheckpointBuilderWorkspace(ctx context.Context, slug string, lookup func(string) string, httpClient *http.Client) error {
	if lookup == nil {
		lookup = os.Getenv
	}
	claimSlug, _ := identity.UserClaimSlug(lookup)
	if !identity.IsValidUsername(slug) || claimSlug != slug {
		return errors.New("workspace checkpoint requires this user's slug")
	}
	return persistUserFilesWithMode(ctx, slug, "checkpoint", lookup, httpClient)
}

func SharedPersistenceIdle(ctx context.Context, slug string, lookup func(string) string, httpClient *http.Client) bool {
	if lookup == nil {
		lookup = os.Getenv
	}
	if lookup("GATEWAY_CLASS") != "shared" || !identity.IsValidUsername(slug) {
		return false
	}
	resp, err := requestGatewayEdgePersistence(ctx, slug, "idle", lookup, httpClient)
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false
	}
	var doc map[string]any
	if json.NewDecoder(resp.Body).Decode(&doc) != nil || doc == nil {
		return false
	}
	return doc["idle"] == true
}

func (r *RuntimeTracker) isMounted(slug string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.mountedUsers, slug)
}

// A replacement Shared pod can have a complete broker roster before it owns
// the handoff or has restored any local checkouts. Only background saves may
// defer here. Explicit migration and shutdown flushes still require receipts.
func PersistAssignedSharedUsers(ctx context.Context, gate *surgeopenclaw.ReadinessGate, runtime *RuntimeTracker,
	readUsers func(context.Context) ([]string, error), persist func(context.Context, string) error, logFn func(string)) {
	if logFn == nil {
		logFn = func(string) {}
	}
	released := func() bool {
		ok, err := gate.Released()
		if err != nil {
			logFn(fmt.Sprintf("[project-autosave] handoff check failed: %v", err))
			return false
		}
		if !ok {
			logFn("[project-autosave] deferred until handoff is released for this pod")
		}
		return ok
	}
	if ctx.Err() != nil || !released() {
		return
	}
	slugs, err := readUsers(ctx)
	if err != nil {
		logFn(fmt.Sprintf("[project-autosave] assigned user read failed: %v", err))
		return
	}
	deferred := 0
	for _, slug := range slugs {
		if ctx.Err() != nil || !released() {
			return
		}
		if !runtime.isMounted(slug) {
			deferred++
			continue
		}
		if err := persist(ctx, slug); err != nil {
			logFn(fmt.Sprintf("[project-autosave:%s] %v; local work retained", slug, err))
		}
	}
	if deferred > 0 {
		logFn(fmt.Sprintf("[project-autosave] deferred %d assigned saves pending local mount", deferred))
	}
}

func PersistAssignedIsolatedUser(ctx context.Context, slug string, runtime *RuntimeTracker,
	readUsers func(context.Context) ([]string, error), persist func(context.Context, string) error, logFn func(string)) error {
	if logFn == nil {
		logFn = func(string) {}
	}
	if ctx.Err() != nil || slug == "" {
		return nil
	}
	if runtime != nil && !runtime.isMounted(slug) {
		return nil
	}
	slugs, err := readUsers(ctx)
	if err != nil {
		logFn(fmt.Sprintf("[project-autosave] assigned user read failed: %v", err))
		return nil
	}
	if !slices.Contains(slugs, slug) {
		return nil
	}
	return persist(ctx, slug)
}

type ProjectAutosaveLoop struct {
	mu      sync.Mutex
	closed  bool
	pending bool
	running bool
	save    func(context.Context) error
	logFn   func(string)
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

func StartProjectAutosave(ctx context.Context, save func(context.Context) error, logFn func(string), startImmediately bool, interval time.Duration) *ProjectAutosaveLoop {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	runCtx, cancel := context.WithCancel(ctx)
	loop := &ProjectAutosaveLoop{
		save:   save,
		logFn:  logFn,
		ctx:    runCtx,
		cancel: cancel,
	}
	loop.wg.Add(1)
	go func() {
		defer loop.wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				loop.Wake()
			}
		}
	}()
	if startImmediately {
		loop.Wake()
	}
	return loop
}

func (p *ProjectAutosaveLoop) Wake() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.pending = true
	start := !p.running
	if start {
		p.running = true
	}
	p.mu.Unlock()
	if start {
		p.wg.Add(1)
		go p.run()
	}
}

func (p *ProjectAutosaveLoop) run() {
	defer p.wg.Done()
	for {
		p.mu.Lock()
		if !p.pending || p.closed || p.ctx.Err() != nil {
			p.running = false
			p.mu.Unlock()
			return
		}
		p.pending = false
		p.mu.Unlock()

		if err := p.save(p.ctx); err != nil && p.ctx.Err() == nil {
			p.logFn(fmt.Sprintf("[project-autosave] %v; local work retained", err))
		}
	}
}

func (p *ProjectAutosaveLoop) Close() {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.cancel()
	p.wg.Wait()
}

func StartBlobSyncLoop(ctx context.Context, syncBlobs func(context.Context) error, logFn func(string), interval time.Duration) func() {
	if interval <= 0 {
		interval = 5 * time.Minute
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	logFn(fmt.Sprintf("[blob-sync] Periodic sync every %ds", int(interval.Seconds())))
	runCtx, cancel := context.WithCancel(ctx)
	var (
		mu       sync.Mutex
		inFlight bool
		wg       sync.WaitGroup
	)
	wg.Add(1)
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-runCtx.Done():
				return
			case <-ticker.C:
				mu.Lock()
				busy := inFlight
				if !busy {
					inFlight = true
				}
				mu.Unlock()
				if busy {
					continue
				}
				if err := syncBlobs(runCtx); err != nil && runCtx.Err() == nil {
					logFn(fmt.Sprintf("[blob-sync] Error: %v", err))
				}
				mu.Lock()
				inFlight = false
				mu.Unlock()
			}
		}
	}()
	return func() {
		cancel()
		wg.Wait()
	}
}

func RemoveDepartedUserFileState(openclawDir, slug string, logFn func(string)) error {
	if !identity.IsValidUsername(slug) {
		return errors.New("Invalid user slug")
	}
	for _, root := range departedUserGitStateRoots {
		if err := os.RemoveAll(filepath.Join(openclawDir, root, slug)); err != nil {
			return err
		}
	}
	if err := removeBrokerTokenExpiriesForSlug(brokerTokenExpiryDirectory(openclawDir), slug, logFn); err != nil {
		return fmt.Errorf("remove broker token expiries: %w", err)
	}
	if err := os.RemoveAll(filepath.Join(openclawDir, "customers", slug)); err != nil {
		return err
	}
	_ = clearMigratingInPin(filepath.Join(openclawDir, "customers"), slug)
	return nil
}

func NewBrokeredBlobSyncForSlug(openclawDir string, broker *fleetbroker.Client, logFn func(string)) func(context.Context, string) error {
	store := prestopflush.NewBrokeredBlobStore(broker, nil)
	customersDir := filepath.Join(openclawDir, "customers")
	return func(ctx context.Context, slug string) error {
		return prestopflush.BlobSyncForSlug(ctx, customersDir, slug, store, false, logFn)
	}
}

func NewBrokeredBlobSyncAll(openclawDir string, broker *fleetbroker.Client, logFn func(string)) func(context.Context) error {
	store := prestopflush.NewBrokeredBlobStore(broker, nil)
	customersDir := filepath.Join(openclawDir, "customers")
	return func(ctx context.Context) error {
		return prestopflush.BlobSyncAll(ctx, customersDir, func(string) prestopflush.BlobStore { return store }, false, logFn)
	}
}

func SyncAssignedUserBlobs(ctx context.Context, openclawDir string, runtime *RuntimeTracker,
	readUsers func(context.Context) ([]string, error), syncSlug func(context.Context, string) error, logFn func(string)) error {
	if logFn == nil {
		logFn = func(string) {}
	}
	if ctx.Err() != nil {
		return nil
	}
	if runtime != nil && len(runtime.MountedUsers()) == 0 {
		return nil
	}
	slugs, err := readUsers(ctx)
	if err != nil {
		return fmt.Errorf("assigned user read failed: %w", err)
	}
	customersDir := filepath.Join(openclawDir, "customers")
	for _, slug := range slugs {
		if ctx.Err() != nil {
			return nil
		}
		if runtime != nil && !runtime.isMounted(slug) {
			continue
		}
		info, sErr := os.Lstat(filepath.Join(customersDir, slug))
		if sErr != nil || info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			continue
		}
		if err := syncSlug(ctx, slug); err != nil {
			logFn(fmt.Sprintf("⚠ [blob-sync] %s: %v", slug, err))
		}
	}
	return nil
}

func NewAssignedBrokeredBlobSyncAll(openclawDir string, runtime *RuntimeTracker, broker *fleetbroker.Client, logFn func(string)) func(context.Context) error {
	syncSlug := NewBrokeredBlobSyncForSlug(openclawDir, broker, logFn)
	return func(ctx context.Context) error {
		return SyncAssignedUserBlobs(ctx, openclawDir, runtime, broker.ProvisionedUserSlugs, syncSlug, logFn)
	}
}
