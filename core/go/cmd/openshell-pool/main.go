// Command openshell-pool serves TEST workspace control and usage only.
// Supply one operator-owned JSON configuration path. No default environment,
// implicit database, public listener or plaintext transport is provided.
//
// The Linux CLI launcher installs denyChildren before exec. It permits
// threads only (see TestProviderCannotDetach), so the CLI processes are
// direct children reaped by exec.Cmd.Wait. A separate wait(-1) loop
// would race those waits.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	jsonv1 "encoding/json"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	service "github.com/octogee-ai/octogee-cloud/core/go/openshellservice"
	worker "github.com/octogee-ai/octogee-cloud/core/go/openshellworker"
)

const podListen = "${POD_IP}:9443"

type config struct {
	TrustedRuntime           *trustedRuntime `json:"trustedRuntime,omitempty,case:strict"`
	serverRoots, clientRoots []byte
	ObserveAllocations       bool                     `json:"observeAllocations"`
	AdminPins                map[string]string        `json:"adminPins,omitempty"`
	ProjectID                string                   `json:"projectId,omitempty"`
	Environment              string                   `json:"environment"`
	Listen                   string                   `json:"listen"`
	ClientCA                 string                   `json:"clientCA"`
	ServerCA                 string                   `json:"serverCA,omitempty"`
	ServerCert               string                   `json:"serverCert"`
	ServerKey                string                   `json:"serverKey"`
	DatabaseURLFile          string                   `json:"databaseURLFile"`
	Clients                  []service.Principal      `json:"clients"`
	Routes                   map[string]worker.Config `json:"routes"`
}

func (c config) server(roots *x509.CertPool, h http.Handler) (*http.Server, error) {
	// Only the chart's exact downward-API token permits substitution.
	// Never fall back to an unspecified interface when the pod IP is missing.
	if c.Listen == podListen {
		ip, err := netip.ParseAddr(os.Getenv("POD_IP"))
		if err != nil || !ip.Is4() || !ip.IsPrivate() {
			return nil, errors.New("expected a private IPv4 pod address")
		}
		c.Listen = netip.AddrPortFrom(ip, 9443).String()
	}
	addr, err := netip.ParseAddrPort(c.Listen)
	if err != nil || addr.Port() == 0 || (!addr.Addr().IsLoopback() && !addr.Addr().IsPrivate()) ||
		c.Environment != "test" || roots == nil || h == nil {
		return nil, errors.New("TEST requires a private or loopback listener, client trust and handler")
	}
	security := &tls.Config{MinVersion: tls.VersionTLS13, ClientCAs: roots, ClientAuth: tls.RequireAndVerifyClientCert, SessionTicketsDisabled: true}
	limits := newConnectionLimits(c.Clients)
	security.GetConfigForClient = limits.observeHandshake
	// The service resets the HTTP/1 read deadline once JSON decoding
	// completes (TestHTTP1ReadDeadlineEndsWithBody).
	return &http.Server{
		Addr: c.Listen, Handler: limits.handler(h), ConnContext: connectionContext,
		// Handler.finishBody clears this deadline before dispatch.
		// TestHTTP1ReadDeadlineEndsWithBody exercises the background read.
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 75 * time.Second, IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10,
		TLSConfig: security,
		ErrorLog:  log.New(transportLog{}, "", 0),
		ConnState: limits.state,
	}, nil
}

func databaseConfig(dsn string) (*pgxpool.Config, error) {
	invalid := errors.New("expected a dedicated TEST PostgreSQL URL with verified TLS or a local Unix socket")
	parsed, err := url.Parse(dsn)
	if err != nil || parsed.Scheme != "postgresql" && parsed.Scheme != "postgres" {
		return nil, invalid
	}
	name := strings.TrimPrefix(parsed.Path, "/")
	if strings.TrimSpace(name) == "" || strings.Contains(name, "/") {
		return nil, invalid
	}
	query, err := url.ParseQuery(parsed.RawQuery)
	if err != nil || query.Has("dbname") || query.Has("database") || len(query["sslmode"]) > 1 || len(query["host"]) > 1 || parsed.Hostname() == "" && query.Get("host") == "" {
		return nil, invalid
	}
	db, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, invalid
	}
	conn := db.ConnConfig
	if conn.Database != name || len(conn.Fallbacks) > 0 || (!filepath.IsAbs(conn.Host) && (query.Get("sslmode") != "verify-full" || conn.TLSConfig == nil ||
		conn.TLSConfig.InsecureSkipVerify || conn.TLSConfig.ServerName == "")) {
		return nil, invalid
	}
	db.MinIdleConns = 0
	db.MinConns = 0
	db.MaxConns = 12
	conn.ConnectTimeout = 5 * time.Second
	return db, nil
}

// The proxy reaches a shared instance. Check the resolved database and
// role before service.New runs any schema initialization.
func (c config) database(dsn string) (*pgxpool.Config, error) {
	opts, err := databaseConfig(dsn)
	if err != nil || c.Listen != podListen {
		return opts, err
	}
	conn := opts.ConnConfig
	if ok, _ := regexp.MatchString(`^[a-z][a-z0-9-]{0,24}-test$`, c.ProjectID); !ok || conn.Database != "openshell_pool_test" || conn.User != "openshell_pool_app" ||
		conn.Host != "/cloudsql/"+c.ProjectID+":us-central1:octogee-platform-test" ||
		conn.Port != 5432 || conn.TLSConfig != nil || len(conn.RuntimeParams) != 0 {
		return nil, errors.New("expected dedicated TEST database, role and proxy socket")
	}
	return opts, nil
}

func readConfig(path string) (config, error) {
	var cfg config
	f, err := os.Open(path)
	if err != nil {
		return cfg, errors.New("cannot open configuration")
	}
	defer f.Close()
	// Keep legacy case folding without also accepting inserted hyphens or
	// underscores. V2 rejects duplicate bindings even across case variants.
	if json.UnmarshalRead(f, &cfg, json.RejectUnknownMembers(true),
		json.MatchCaseInsensitiveNames(true), jsonv1.MatchCaseSensitiveDelimiter(true)) != nil || cfg.Environment != "test" || len(cfg.Clients) == 0 || len(cfg.Routes) == 0 {
		return cfg, errors.New("expected TEST configuration with worker routes")
	}
	if cfg.Listen != podListen && (cfg.AdminPins != nil || cfg.ProjectID != "" || cfg.ServerCA != "" || os.Getenv("POD_IP") != "" || os.Getenv("KUBERNETES_SERVICE_HOST") != "") {
		return cfg, errors.New("pod configuration requires the downward API listener")
	}
	if err := service.ValidatePrincipals(cfg.Clients); err != nil {
		return cfg, err
	}
	for _, p := range cfg.Clients {
		if _, ok := cfg.Routes[p.WorkerID]; p.Role == "worker" && !ok {
			return cfg, errors.New("unknown worker identity")
		}
	}
	if cfg.TrustedRuntime != nil && !cfg.validRuntime() {
		return cfg, errRuntime
	}
	return cfg, nil
}

func run(ctx context.Context, path string) error {
	// The command is the private container's namespace init. Its exit
	// tears down all workers, including after an unexpected CLI re-exec.
	// Local qualification uses the library with disposable fixtures only.
	if runtime.GOOS != "linux" || os.Getpid() != 1 {
		return errors.New("run the TEST controller as PID 1 in its own Linux container")
	}
	return runController(ctx, path, os.TempDir())
}

func runController(ctx context.Context, path, tmp string) error {
	// PID 1 exclusively owns this private tmpfs, including on a restart
	// with unreadable configuration or an expired serving certificate.
	cfg, configErr := readConfig(path)
	if cfg.Listen == podListen || os.Getenv("POD_IP") != "" {
		volume, err := ownSnapshots(tmp)
		if err != nil {
			return err
		}
		defer volume.Close()
		if err := clearSnapshots(tmp); err != nil {
			return errors.New("cannot clear private credential snapshot")
		}
	}
	if configErr != nil {
		return configErr
	}
	if cfg.TrustedRuntime != nil {
		node := os.Getenv("POD_NODE")
		if node == "" || node != os.Getenv("EXPECTED_NODE") || runtime.GOOS != "linux" || os.Geteuid() != 59244 || os.Getegid() != 65532 {
			return errRuntime
		}
	}
	roots := x509.NewCertPool()
	pem, err := os.ReadFile(cfg.ClientCA)
	if err != nil || !roots.AppendCertsFromPEM(pem) {
		return errors.New("invalid client CA")
	}
	cert, err := cfg.loadServingTLS(os.Open)
	if err != nil {
		return err
	}
	if cfg.Listen == podListen {
		cfg.clientRoots = pem
		if err := cfg.validatePodTLS(cert, time.Now()); err != nil {
			return err
		}
		snapshots, err := freshSnapshots(tmp)
		if err != nil {
			return errors.New("cannot create private credential snapshot")
		}
		defer os.RemoveAll(snapshots)
		if err := cfg.snapshotRoutes(snapshots, time.Now()); err != nil {
			return err
		}
	}
	url, err := os.ReadFile(cfg.DatabaseURLFile)
	if err != nil {
		return errors.New("cannot read TEST database configuration")
	}
	opts, err := cfg.database(strings.TrimSpace(string(url)))
	if err != nil {
		return err
	}

	// Validate transport before initializing persistent state.
	var api http.Handler
	server, err := cfg.server(roots, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { api.ServeHTTP(w, r) }))
	if err != nil {
		return err
	}
	server.TLSConfig.Certificates = []tls.Certificate{cert}
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return errors.New("cannot bind TEST listener")
	}
	defer listener.Close()
	var probe net.Listener
	if cfg.Listen == podListen {
		probe, err = net.Listen("tcp4", readinessAddr)
		if err != nil {
			return errors.New("cannot bind loopback readiness listener")
		}
		defer probe.Close()
	}
	deadline := time.Now().Add(20 * time.Second)
	initCtx, stopInit := context.WithDeadline(ctx, deadline)
	defer stopInit()
	if cfg.Listen == podListen {
		var release func()
		ctx, release, err = ownController(initCtx, ctx, opts)
		if err != nil {
			return err
		}
		defer release()
		stopInit()
		initCtx, stopInit = context.WithDeadline(ctx, deadline)
		defer stopInit()
		opts.MaxConns--
	}
	db, err := pgxpool.NewWithConfig(initCtx, opts)
	if err != nil {
		return errors.New("cannot open TEST database")
	}
	defer guardPoolClose(server, db, 25*time.Second)()
	svc, err := service.NewWithAllocationMeter(initCtx, db, cfg.Routes, cfg.ObserveAllocations)
	if err != nil {
		return errors.New("cannot initialize TEST pool routes or database")
	}
	api, err = service.NewHandler(svc, cfg.Clients)
	if err != nil {
		return err
	}

	if err := context.Cause(initCtx); err != nil {
		return err
	}
	ctx, stopController := context.WithCancel(ctx)
	defer stopController()
	var recovered atomic.Pointer[meterProbe]
	var runtimeErr error
	dispatchAll := func(dispatch context.Context) {
		if cfg.TrustedRuntime != nil {
			// Join before releasing the DB fence, even on a listener failure.
			done := make(chan struct{})
			go func() {
				defer close(done)
				runtimeErr = cfg.runRuntime(dispatch, db, svc, &recovered)
				stopController()
			}()
			defer func() { <-done }()
		}
		svc.RunOwned(dispatch, ownership(ctx))
	}
	serveErr := serve(ctx, server, listener, dispatchAll, 15*time.Second, probe, func(ctx context.Context) error {
		if probe := recovered.Load(); cfg.TrustedRuntime != nil && (probe == nil || !(*probe)(ctx)) {
			return errRuntime
		}
		if err := cfg.validatePodTLS(cert, time.Now()); err != nil {
			return err
		}
		return db.Ping(ctx)
	})
	return errors.Join(serveErr, runtimeErr)
}

// A forced http.Server.Close can return before its handlers unwind. Hold
// a shared lock for the lifetime of each callback, including its defers.
// Late callbacks observe cancellation before touching shared resources.
func trackHandlers(work context.Context, handlers *sync.RWMutex, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handlers.RLock()
		defer handlers.RUnlock()
		if work.Err() != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func serve(ctx context.Context, server *http.Server, listener net.Listener, runQueue func(context.Context), grace time.Duration, probe net.Listener, ping func(context.Context) error) (err error) {
	if ctx.Err() != nil {
		if errors.Is(context.Cause(ownership(ctx)), errOwnershipLost) {
			return errOwnershipLost
		}
		return nil
	}
	defer func() {
		if errors.Is(context.Cause(ownership(ctx)), errOwnershipLost) {
			err = errors.Join(err, errOwnershipLost)
		}
	}()
	// The signal requests a drain. Propagating it to BaseContext would
	// abort in-flight provider calls and database transactions immediately.
	work, cancel := context.WithCancel(ownership(ctx))
	defer cancel()
	var handlers sync.RWMutex
	server.Handler = trackHandlers(work, &handlers, server.Handler)
	server.BaseContext = func(net.Listener) context.Context { return work }
	served := make(chan error, 2)
	var health *http.Server
	if probe != nil {
		health = &http.Server{
			Handler: trackHandlers(work, &handlers, readyHandler(ping)), ReadHeaderTimeout: 2 * time.Second,
			WriteTimeout: 3 * time.Second, IdleTimeout: 5 * time.Second, BaseContext: server.BaseContext,
		}
		go func() { served <- health.Serve(probe) }()
	}
	// Stop dispatch immediately, independently of the HTTP drain.
	dispatch, stopDispatch := context.WithCancel(ctx)
	defer stopDispatch()
	stopped := make(chan struct{})
	go func() { defer close(stopped); runQueue(dispatch) }()
	go func() { served <- server.ServeTLS(listener, "", "") }()
	select {
	case <-ctx.Done():
		err = nil
	case err = <-served:
		if err != nil {
			err = errors.New("TEST listener failed")
		}
	}
	if health != nil {
		_ = health.Close()
	}
	stopDispatch()
	closeCtx, stop := context.WithTimeout(context.Background(), grace)
	defer stop()
	// Shutdown closes idle TLS peers synchronously and can block before
	// checking its deadline. Cancel active work independently at grace.
	defer context.AfterFunc(closeCtx, cancel)()
	if shutdownErr := server.Shutdown(closeCtx); shutdownErr != nil || closeCtx.Err() != nil {
		cancel()
		_ = server.Close()
		err = errors.New("TEST shutdown exceeded grace period")
	}
	cancel()
	// No handler can enter the application after cancel. Wait for those
	// already inside before run's deferred database close.
	awaitCleanup(&handlers, stopped)
	return err
}

func awaitCleanup(handlers *sync.RWMutex, stopped <-chan struct{}) {
	handlers.Lock()
	handlers.Unlock()
	<-stopped
}

// The PID 1 deadline starts when HTTP shutdown begins. Only stop it
// after every handler and the database pool have finished. A startup
// error before Serve still needs bounded pool closure.
func guardPoolClose(server *http.Server, db *pgxpool.Pool, limit time.Duration) func() {
	arm := sync.OnceValue(func() func() { return forceExitAfter(limit) })
	server.RegisterOnShutdown(func() { arm() })
	return func() {
		defer arm()()
		db.Close()
	}
}

func forceExitAfter(limit time.Duration) func() {
	// Do not wait on logging during forced exit. Status 124 indicates timeout.
	timer := time.AfterFunc(limit, func() { os.Exit(124) })
	return func() { timer.Stop() }
}

func fatal(err error) {
	// Pool cleanup disarms its watchdog before run returns. A blocked
	// stderr must not leave PID 1 alive while reporting the final error.
	forceExitAfter(time.Second)
	log.Fatal(err)
}

func main() {
	if len(os.Args) != 2 {
		fmt.Fprintln(os.Stderr, "usage: openshell-pool <config.json> | ready")
		os.Exit(2)
	}
	if os.Args[1] == "ready" {
		if checkReady("http://"+readinessAddr+"/ready") != nil {
			os.Exit(1)
		}
		return
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	// Let a second signal terminate a stuck drain, even if a handler
	// or provider ignores cancellation beyond the shutdown grace.
	context.AfterFunc(ctx, cancel)
	if err := run(ctx, os.Args[1]); err != nil {
		fatal(err)
	}
}
