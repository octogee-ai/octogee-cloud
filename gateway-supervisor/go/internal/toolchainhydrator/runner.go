package toolchainhydrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
)

type Config struct {
	Root                string
	PreinstalledRoot    string
	CachePath           string
	PackageJsonPath     string
	PackageLockPath     string
	PackageLockSha256   string
	GroupsPath          string
	GroupsSha256        string
	FallbackRegistryURL string
	GatewayID           string
	BuilderSlug         string
	ReadinessURL        string
}

func envValue(lookup func(string) string, key, fallback string) string {
	v := strings.TrimSpace(lookup(key))
	if v == "" {
		return fallback
	}
	return v
}

func IsolatedToolchainRoot(lookup func(string) string) string {
	if v := strings.TrimSpace(lookup("OCTOGEE_BUILDER_TOOLCHAIN_ROOT")); v != "" {
		return v
	}
	home := strings.TrimSpace(lookup("HOME"))
	if home == "" {
		home = "/home/node"
	}
	return filepath.Join(home, ".octogee", "toolchains")
}

func ResolveConfig(lookup func(string) string) Config {
	if lookup == nil {
		lookup = os.Getenv
	}
	port := envValue(lookup, "FLEET_CONTROLLER_PORT", "3003")
	slug, _ := identity.UserClaimSlug(lookup)
	return Config{
		Root:                IsolatedToolchainRoot(lookup),
		PreinstalledRoot:    envValue(lookup, "OCTOGEE_BUILDER_PREINSTALLED_TOOLCHAIN", ""),
		CachePath:           envValue(lookup, "NPM_CONFIG_CACHE", ""),
		PackageJsonPath:     envValue(lookup, "OCTOGEE_BUILDER_TOOLCHAIN_PACKAGE_JSON_PATH", "/octogee/toolchain/package.json"),
		PackageLockPath:     envValue(lookup, "OCTOGEE_BUILDER_TOOLCHAIN_PACKAGE_LOCK_PATH", "/octogee/toolchain/package-lock.json"),
		PackageLockSha256:   envValue(lookup, "OCTOGEE_BUILDER_TOOLCHAIN_LOCK_SHA256", ""),
		GroupsPath:          envValue(lookup, "OCTOGEE_BUILDER_TOOL_GROUPS_PATH", "/octogee/toolchain/groups.json"),
		GroupsSha256:        envValue(lookup, "OCTOGEE_BUILDER_TOOL_GROUPS_SHA256", ""),
		FallbackRegistryURL: envValue(lookup, "OCTOGEE_BUILDER_NPM_FALLBACK_REGISTRY", DefaultFallbackRegistry),
		GatewayID:           envValue(lookup, "GATEWAY_ID", ""),
		BuilderSlug:         slug,
		ReadinessURL:        fmt.Sprintf("http://127.0.0.1:%s/toolchain-ready", port),
	}
}

type BrokerClient interface {
	NPMRegistryCredentials(ctx context.Context, slug string) (fleetbroker.NPMRegistryCredentials, error)
	UIDForSlug(ctx context.Context, slug string) (string, error)
	SetToolchainStatus(ctx context.Context, uid, status string) error
}

type guardedBrokerClient struct {
	client     BrokerClient
	log        func(string)
	mu         sync.Mutex
	retirement error
}

func GuardRetiredRuntimeBrokerClient(client BrokerClient, logFn func(string)) BrokerClient {
	return &guardedBrokerClient{client: client, log: logFn}
}

func (g *guardedBrokerClient) wrap(call func() error) error {
	g.mu.Lock()
	ret := g.retirement
	g.mu.Unlock()
	if ret != nil {
		return hydrationErr(RuntimeRetiredReason, ret)
	}
	err := call()
	if err == nil {
		return nil
	}
	if !fleetbroker.IsRetiredVMBindingDenial(err) {
		return err
	}
	g.mu.Lock()
	if g.retirement == nil {
		g.log("[isolated-toolchain] broker reports this computer's runtime retired; stopping npm credential and toolchain status requests")
		g.retirement = err
	}
	g.mu.Unlock()
	return hydrationErr(RuntimeRetiredReason, err)
}

func (g *guardedBrokerClient) NPMRegistryCredentials(ctx context.Context, slug string) (fleetbroker.NPMRegistryCredentials, error) {
	var res fleetbroker.NPMRegistryCredentials
	err := g.wrap(func() error {
		var callErr error
		res, callErr = g.client.NPMRegistryCredentials(ctx, slug)
		return callErr
	})
	return res, err
}

func (g *guardedBrokerClient) UIDForSlug(ctx context.Context, slug string) (string, error) {
	var res string
	err := g.wrap(func() error {
		var callErr error
		res, callErr = g.client.UIDForSlug(ctx, slug)
		return callErr
	})
	return res, err
}

func (g *guardedBrokerClient) SetToolchainStatus(ctx context.Context, uid, status string) error {
	return g.wrap(func() error {
		return g.client.SetToolchainStatus(ctx, uid, status)
	})
}

type StatusPublication struct {
	client      BrokerClient
	builderSlug string
	mu          sync.Mutex
	cachedUID   string
	published   string
}

func NewRetriableStatusPublication(client BrokerClient, builderSlug string) *StatusPublication {
	return &StatusPublication{client: client, builderSlug: builderSlug}
}

func (p *StatusPublication) assignedUID(ctx context.Context) (string, error) {
	p.mu.Lock()
	cached := p.cachedUID
	p.mu.Unlock()
	if cached != "" {
		return cached, nil
	}
	uid, err := p.client.UIDForSlug(ctx, p.builderSlug)
	if err != nil {
		return "", err
	}
	if uid == "" {
		return "", errors.New("configured user is not assigned to this gateway")
	}
	p.mu.Lock()
	p.cachedUID = uid
	p.mu.Unlock()
	return uid, nil
}

func artifactKey(a StatusArtifact) string {
	return fmt.Sprintf("%d\x00%s\x00%s", a.SchemaVersion, a.Status, a.UpdatedAt)
}

func (p *StatusPublication) PublishStatus(ctx context.Context, artifact StatusArtifact) error {
	uid, err := p.assignedUID(ctx)
	if err != nil {
		return err
	}
	if err := p.client.SetToolchainStatus(ctx, uid, artifact.Status); err != nil {
		return err
	}
	p.mu.Lock()
	p.published = artifactKey(artifact)
	p.mu.Unlock()
	return nil
}

func (p *StatusPublication) EnsureReadyPublished(ctx context.Context, artifact StatusArtifact) error {
	key := artifactKey(artifact)
	p.mu.Lock()
	already := p.published == key
	p.mu.Unlock()
	if already {
		return nil
	}
	return p.PublishStatus(ctx, artifact)
}

var defaultHTTPClient = &http.Client{Timeout: 30 * time.Second}

func ProbeUserInteractiveReadiness(ctx context.Context, readinessURL string, client *http.Client) bool {
	if client == nil {
		client = defaultHTTPClient
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, readinessURL, nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}

type hydrationFailureKind int

const (
	failureNone hydrationFailureKind = iota
	failureRetry
	failureAssignment
	failureTerminal
	failureRetired
)

func classifyHydrationFailure(err error) hydrationFailureKind {
	var hErr *HydrationError
	if !errors.As(err, &hErr) {
		return failureRetry
	}
	if hErr.ReasonCode == RuntimeRetiredReason {
		return failureRetired
	}
	if deterministicFailureRe.MatchString(hErr.ReasonCode) {
		return failureTerminal
	}
	if hErr.ReasonCode == "npm-proxy-credentials-unavailable" {
		return failureAssignment
	}
	return failureRetry
}

func hydrationFailureReason(err error) string {
	var hErr *HydrationError
	if !errors.As(err, &hErr) {
		return "reason=internal-error error=" + err.Error()
	}
	if hErr.Cause == nil {
		return "reason=" + hErr.ReasonCode
	}
	return fmt.Sprintf("reason=%s error=%s", hErr.ReasonCode, hErr.Cause.Error())
}

func describeHydrationFailure(attempt int, err error, kind hydrationFailureKind) string {
	if kind == failureRetired {
		return "[isolated-toolchain] runtime retired; hydration stopped until the gateway restarts"
	}
	next := "retrying"
	if kind == failureTerminal {
		next = "not retrying until the gateway restarts"
	}
	return fmt.Sprintf("[isolated-toolchain] hydration attempt %d failed %s; %s", attempt, hydrationFailureReason(err), next)
}

type LoopOptions struct {
	ProbeInteractiveReadiness func(context.Context) bool
	Hydrate                   func(context.Context, int) (StatusArtifact, error)
	EnsureReadyPublished      func(context.Context, StatusArtifact) error
	WriteStatus               func(context.Context, string) error
	Log                       func(string)
	Sleep                     func(context.Context, time.Duration)
	WaitForShutdown           func(context.Context)
	InitialBackoff            time.Duration
	MaxBackoff                time.Duration
}

func defaultSleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
	case <-t.C:
	}
}

func WaitForShutdown(ctx context.Context) {
	<-ctx.Done()
}

func RunHydrationLoop(ctx context.Context, opts LoopOptions) error {
	logFn := opts.Log
	if logFn == nil {
		logFn = servicelogger.New("builder-toolchain-hydrator").Info
	}
	sleepFn := opts.Sleep
	if sleepFn == nil {
		sleepFn = defaultSleep
	}
	waitShutdown := opts.WaitForShutdown
	if waitShutdown == nil {
		waitShutdown = WaitForShutdown
	}
	initialBackoff := opts.InitialBackoff
	if initialBackoff <= 0 {
		initialBackoff = 5 * time.Second
	}
	maxBackoff := opts.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = 5 * time.Minute
	}

	pendingWritten := false
	for ctx.Err() == nil {
		if opts.ProbeInteractiveReadiness(ctx) {
			break
		}
		if !pendingWritten {
			if err := opts.WriteStatus(ctx, "pending"); err != nil {
				return err
			}
			pendingWritten = true
		}
		sleepFn(ctx, time.Second)
	}
	if ctx.Err() != nil {
		return nil
	}

	attempt := 0
	backoff := initialBackoff
	for ctx.Err() == nil {
		attempt++
		status, err := opts.Hydrate(ctx, attempt)
		if ctx.Err() != nil {
			return nil
		}
		if err != nil {
			kind := classifyHydrationFailure(err)
			logFn(describeHydrationFailure(attempt, err, kind))
			if kind == failureTerminal || kind == failureRetired {
				waitShutdown(ctx)
				return nil
			}
			delay := backoff
			if kind == failureAssignment {
				delay = initialBackoff
			}
			sleepFn(ctx, delay)
			if kind == failureAssignment {
				backoff = initialBackoff
			} else {
				backoff *= 2
				if backoff > maxBackoff {
					backoff = maxBackoff
				}
			}
			continue
		}

		if status.Status == "ready" {
			for ctx.Err() == nil && opts.EnsureReadyPublished != nil {
				pubErr := opts.EnsureReadyPublished(ctx, status)
				if pubErr == nil {
					break
				}
				if ctx.Err() != nil || isRuntimeRetired(pubErr) {
					break
				}
				sleepFn(ctx, initialBackoff)
			}
			if ctx.Err() == nil {
				waitShutdown(ctx)
			}
			return nil
		}

		sleepFn(ctx, backoff)
		backoff *= 2
		if backoff > maxBackoff {
			backoff = maxBackoff
		}
	}
	return nil
}

type RunnerDependencies struct {
	Config                      Config
	Client                      BrokerClient
	HTTPClient                  *http.Client
	Log                         func(string)
	RegistryCredentialsProvider func(context.Context) (fleetbroker.NPMRegistryCredentials, error)
}

func RunHydrator(ctx context.Context, deps RunnerDependencies) error {
	logFn := deps.Log
	if logFn == nil {
		logFn = servicelogger.New("builder-toolchain-hydrator").Info
	}
	rawClient := deps.Client
	if rawClient == nil {
		rawClient = fleetbroker.NewClient(deps.Config.GatewayID, "", fleetbroker.ClientOptions{
			HTTPClient: deps.HTTPClient,
		})
	}
	client := GuardRetiredRuntimeBrokerClient(rawClient, logFn)
	publication := NewRetriableStatusPublication(client, deps.Config.BuilderSlug)
	credsProvider := deps.RegistryCredentialsProvider
	if credsProvider == nil {
		credsProvider = func(c context.Context) (fleetbroker.NPMRegistryCredentials, error) {
			return client.NPMRegistryCredentials(c, deps.Config.BuilderSlug)
		}
	}
	httpClient := deps.HTTPClient
	if httpClient == nil {
		httpClient = defaultHTTPClient
	}

	return RunHydrationLoop(ctx, LoopOptions{
		ProbeInteractiveReadiness: func(c context.Context) bool {
			return ProbeUserInteractiveReadiness(c, deps.Config.ReadinessURL, httpClient)
		},
		Hydrate: func(c context.Context, attempt int) (StatusArtifact, error) {
			att := attempt
			return Hydrate(c, HydrateOptions{
				Root:                        deps.Config.Root,
				PreinstalledRoot:            deps.Config.PreinstalledRoot,
				CachePath:                   deps.Config.CachePath,
				PackageJsonPath:             deps.Config.PackageJsonPath,
				PackageLockPath:             deps.Config.PackageLockPath,
				PackageLockSha256:           deps.Config.PackageLockSha256,
				GroupsPath:                  deps.Config.GroupsPath,
				GroupsSha256:                deps.Config.GroupsSha256,
				FallbackRegistryURL:         deps.Config.FallbackRegistryURL,
				RegistryCredentialsProvider: credsProvider,
				Attempt:                     &att,
				PublishStatus:               publication.PublishStatus,
				Log:                         logFn,
			})
		},
		EnsureReadyPublished: func(c context.Context, artifact StatusArtifact) error {
			err := publication.EnsureReadyPublished(c, artifact)
			if err != nil && !isRuntimeRetired(err) {
				logFn(fmt.Sprintf("[isolated-toolchain] ready status publication unavailable; retrying error=%s", err.Error()))
			}
			return err
		},
		WriteStatus: func(c context.Context, st string) error {
			return WriteToolchainStatus(c, deps.Config.Root, StatusArtifact{
				SchemaVersion: 1,
				Status:        st,
				UpdatedAt:     time.Now().UTC().Format("2006-01-02T15:04:05.000Z"),
			}, publication.PublishStatus, logFn)
		},
		Log: logFn,
	})
}

func Run(_ []string) int {
	logger := servicelogger.New("builder-toolchain-hydrator")
	cfg := ResolveConfig(os.Getenv)
	if cfg.GatewayID == "" || cfg.BuilderSlug == "" {
		logger.Error("[isolated-toolchain] fatal runner error (Error)")
		return 1
	}
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	if err := RunHydrator(ctx, RunnerDependencies{
		Config: cfg,
		Log:    logger.Info,
	}); err != nil {
		logger.Error("[isolated-toolchain] fatal runner error (Error)")
		return 1
	}
	return 0
}
