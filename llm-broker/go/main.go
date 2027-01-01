package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/broker"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/control"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

func buildAppDeps(
	getenv func(string) string,
	state pgstore.StateReader,
	tokenRaw pgstore.RawTokenLookup,
	ledger pgstore.UsageLedger,
	secretReader pgstore.SecretReader,
	httpClient *http.Client,
	logger *Logger,
	nowFn func() int64,
) (broker.AppDeps, error) {
	rails := broker.PlatformRailRegistry()
	providerKeys := map[model.ModelBrokerProvider]string{
		model.ProviderAnthropic:  getenv("ANTHROPIC_API_KEY"),
		model.ProviderOpenRouter: getenv("OPENROUTER_API_KEY"),
		model.ProviderOpenAI:     getenv("OPENAI_API_KEY"),
		model.ProviderMeta:       getenv("META_MODEL_API_KEY"),
	}

	hotPathTTLMs := int64(30000)
	if parsed := broker.ParseOptionalLimitNumber(getenv("LLM_BROKER_HOT_PATH_CACHE_TTL_MS")); parsed != nil {
		hotPathTTLMs = int64(*parsed)
	}
	grantTTLMs := hotPathTTLMs
	if parsed := broker.ParseOptionalLimitNumber(getenv("LLM_BROKER_GRANT_CACHE_TTL_MS")); parsed != nil {
		grantTTLMs = int64(*parsed)
	}

	logFn := func(msg string, fields map[string]any) {
		logger.Info(msg, fields)
	}
	resolveGrant := broker.NewCachedOwnerGrantResolver(
		state,
		ledger,
		rails,
		broker.EnvDefaultModelBrokerLimits(getenv),
		grantTTLMs,
		10000,
		nowFn,
		logFn,
	)

	controlHandler := control.NewHandler(control.RouterDeps{
		Ledger:         ledger,
		Rails:          rails,
		Getenv:         getenv,
		Now:            nowFn,
		OnGrantChanged: resolveGrant.InvalidateOwner,
		Logger:         logger,
	})

	parsedVertex, err := broker.VertexProviderConfigFromEnv(getenv)
	if err != nil {
		return broker.AppDeps{}, err
	}
	var vertexCfg *broker.VertexBrokerConfig
	if parsedVertex != nil {
		vertexCfg = &broker.VertexBrokerConfig{
			VertexProviderConfig: *parsedVertex,
			AccessToken:          broker.CreateVertexAccessTokenResolver(httpClient, getenv),
		}
	}

	tokenStore := pgstore.NewCachedTokenStore(tokenRaw, hotPathTTLMs, 10000, nowFn)
	usageStore := broker.NewLedgerUsageStore(ledger, nowFn)
	providerKeyResolver := broker.NewProviderKeyResolver(
		state,
		providerKeys,
		secretReader.ReadSecret,
		hotPathTTLMs,
		10000,
		nowFn,
	)
	houseModelResolver := broker.NewCachedHouseModelResolver(state, 60000, nowFn, func(err error) {
		logger.Error("llm-broker house model dial resolution failed", map[string]any{"err": err.Error()})
	})
	ownerResolver := broker.NewOwnerResolver(state, hotPathTTLMs, 10000, nowFn)
	budgetWebhook := broker.BudgetInterruptionWebhookHandler(getenv, httpClient, "")

	return broker.AppDeps{
		Store:               tokenStore,
		UsageStore:          usageStore,
		ProviderKeys:        providerKeys,
		ProviderKeyResolver: providerKeyResolver,
		Vertex:              vertexCfg,
		ProviderUpstreamBaseURLs: map[model.ModelBrokerProvider]string{
			model.ProviderAnthropic:  getenv("ANTHROPIC_UPSTREAM_BASE_URL"),
			model.ProviderOpenRouter: getenv("OPENROUTER_UPSTREAM_BASE_URL"),
			model.ProviderOpenAI:     getenv("OPENAI_UPSTREAM_BASE_URL"),
		},
		HouseModel: getenv("LLM_BROKER_HOUSE_MODEL"),
		ProviderHouseModels: map[model.ModelBrokerProvider]string{
			model.ProviderAnthropic:  getenv("LLM_BROKER_HOUSE_MODEL"),
			model.ProviderOpenRouter: getenv("LLM_BROKER_OPENROUTER_HOUSE_MODEL"),
			model.ProviderOpenAI:     getenv("LLM_BROKER_OPENAI_HOUSE_MODEL"),
			model.ProviderVertex:     getenv("LLM_BROKER_VERTEX_HOUSE_MODEL"),
		},
		VertexGeminiHouseModel:    getenv("LLM_BROKER_VERTEX_GEMINI_HOUSE_MODEL"),
		RequireHouseModelProvider: true,
		ResolveHouseModel:         houseModelResolver.Resolve,
		HTTPClient:                httpClient,
		Now:                       nowFn,
		OnMeteringError:           meteringErrorLogger(logger),
		GrantResolver:             resolveGrant,
		RequireOwnerGrants:        getenv("LLM_BROKER_REQUIRE_OWNER_GRANTS") == "true",
		OwnerResolver:             ownerResolver,
		SleepStateReader:          state,
		Log:                       logFn,
		Warn:                      logger.Warn,
		OnBudgetInterruption:      budgetWebhook,
		Rails:                     rails,
		ControlHandler:            controlHandler,
		ControlPathMatcher:        control.MatchesControlPath,
	}, nil
}

func NewHTTPServer(handler http.Handler) *http.Server {
	return &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       90 * time.Second,
	}
}

func openBrokerStores(
	ctx context.Context,
	getenv func(string) string,
	outboundClient *http.Client,
) (*pgxpool.Pool, *pgstore.PostgresStateStore, *pgstore.PostgresUsageLedger, *pgstore.LazyRuntimeSecretReader, error) {
	dbSettings, err := pgstore.DatabaseSettingsFromEnvironment(getenv)
	if err != nil {
		return nil, nil, nil, nil, err
	}
	pool, err := pgstore.NewPool(ctx, dbSettings, "llm-broker")
	if err != nil {
		return nil, nil, nil, nil, err
	}
	secretPoolFn := func(context.Context) (pgstore.DBQuerier, error) {
		return pool, nil
	}
	stateStore := pgstore.NewPostgresStateStore(pool, pgstore.DefaultPlatformStateSchema)
	usageLedger := pgstore.NewPostgresUsageLedger(pool, pgstore.DefaultPlatformStateSchema)
	secretReader := pgstore.NewLazyRuntimeSecretReader(getenv, secretPoolFn, outboundClient, pgstore.DefaultPlatformStateSchema)
	return pool, stateStore, usageLedger, secretReader, nil
}

func run(ctx context.Context, getenv func(string) string, logger *Logger, onListen func(net.Addr)) error {
	outboundClient := &http.Client{
		Transport: broker.DefaultOutboundTransport(),
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	defer outboundClient.CloseIdleConnections()

	pool, stateStore, usageLedger, secretReader, err := openBrokerStores(ctx, getenv, outboundClient)
	if err != nil {
		return err
	}
	defer pool.Close()

	nowFn := func() int64 { return time.Now().UnixMilli() }
	deps, err := buildAppDeps(
		getenv,
		stateStore,
		stateStore,
		usageLedger,
		secretReader,
		outboundClient,
		logger,
		nowFn,
	)
	if err != nil {
		return err
	}
	deps.SpendLeaseStore = pgstore.NewPostgresSpendLeaseStore(pool, pgstore.DefaultPlatformStateSchema, nowFn)
	handler, err := broker.NewBrokerHandler(deps)
	if err != nil {
		return err
	}

	portStr := strings.TrimSpace(getenv("PORT"))
	if portStr == "" {
		portStr = "3010"
	}
	ln, err := net.Listen("tcp", ":"+portStr)
	if err != nil {
		return err
	}
	actualPort := ln.Addr().(*net.TCPAddr).Port
	buildSHA := strings.TrimSpace(getenv("BUILD_SHA"))
	if buildSHA == "" {
		buildSHA = "unknown"
	}
	logger.Info("llm-broker listening", map[string]any{
		"port":      actualPort,
		"rails":     deps.Rails.RailIDs,
		"sha":       buildSHA,
		"goVersion": runtime.Version(),
	})
	if onListen != nil {
		onListen(ln.Addr())
	}

	srv := NewHTTPServer(handler)
	errCh := make(chan error, 1)
	go func() {
		serveErr := srv.Serve(ln)
		if errors.Is(serveErr, http.ErrServerClosed) {
			serveErr = nil
		}
		errCh <- serveErr
	}()

	select {
	case serveErr := <-errCh:
		return serveErr
	case <-ctx.Done():
		shutdownTimeout := 30 * time.Second
		if raw := strings.TrimSpace(getenv("LLM_BROKER_SHUTDOWN_TIMEOUT_SECONDS")); raw != "" {
			if secs, parseErr := strconv.Atoi(raw); parseErr == nil && secs > 0 && secs <= 120 {
				shutdownTimeout = time.Duration(secs) * time.Second
			}
		}
		handler.BeginDrain()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
		return <-errCh
	}
}

func main() {
	logger, err := NewLogger("llm-broker", os.Getenv, os.Stdout)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := run(ctx, os.Getenv, logger, nil); err != nil {
		logger.Fatal("llm-broker exited with error", map[string]any{"error": err.Error()})
		os.Exit(1)
	}
}

func meteringErrorLogger(logger *Logger) func(error) {
	return func(err error) {
		if err == nil {
			return
		}
		fields := map[string]any{"err": err.Error()}
		var unrecorded *broker.UsageNotRecordedError
		if errors.As(err, &unrecorded) {
			for k, v := range unrecorded.LogFields() {
				fields[k] = v
			}
		}
		logger.Error("llm-broker usage metering failed", fields)
	}
}
