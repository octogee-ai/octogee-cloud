package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/config"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/hosts"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/httpapi"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/metrics"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/store"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/worker"
)

type Options struct {
	Database        config.DatabaseSettings
	DatabaseSchema  string
	CredentialKey   []byte
	Reviewer        auth.Reviewer
	CallerNamespace string
	RoleTable       map[string][]string
	Chat            hosts.ChatHost
	Git             hosts.GitHost
	Log             *logger.Logger
	ReplicaID       string
	Host            string
	Port            int
	LeaseDuration   time.Duration
	ResyncAfter     time.Duration
	Heartbeat       time.Duration
	Concurrency     int
	DisableWorker   bool
	Limits          config.CallerLimits
	ChangeRetention time.Duration
}

type RunningService struct {
	DB       *store.Database
	Store    *store.ProvisioningStore
	Queue    *worker.WorkQueue
	Probes   *httpapi.ProbeState
	Worker   *worker.Worker
	Notifier *store.ChangeNotifier
	Metrics  *metrics.Metrics
	Server   *http.Server
	URL      string
	serveErr chan error
}

func Start(ctx context.Context, opts Options) (*RunningService, error) {
	db, err := store.OpenDatabase(ctx, opts.Database, opts.DatabaseSchema, opts.Log)
	if err != nil {
		return nil, err
	}
	cleanupDB := true
	defer func() {
		if cleanupDB {
			db.Close()
		}
	}()

	fromVer, toVer, err := db.Migrate(ctx)
	if err != nil {
		return nil, err
	}
	if fromVer != toVer && opts.Log != nil {
		opts.Log.Info("database schema upgraded", map[string]any{
			"schema": opts.DatabaseSchema,
			"from":   fromVer,
			"to":     toVer,
		})
	}

	provStore := store.NewProvisioningStore(db, opts.ChangeRetention)
	queue := worker.NewWorkQueue(db, worker.QueueOptions{
		Holder:      opts.ReplicaID,
		Log:         opts.Log,
		LeaseDur:    opts.LeaseDuration,
		ResyncAfter: opts.ResyncAfter,
	})
	creds, err := store.NewPostgresCredentialStore(db, opts.CredentialKey)
	if err != nil {
		return nil, err
	}
	notifier := store.NewChangeNotifier(db, opts.Log)
	if err := notifier.Start(ctx); err != nil {
		return nil, err
	}
	cleanupNotifier := true
	defer func() {
		if cleanupNotifier {
			notifier.Stop()
		}
	}()

	m := metrics.New()
	w := worker.NewWorker(worker.WorkerDependencies{
		Attempt: worker.AttemptDependencies{
			DB:          db,
			Queue:       queue,
			Credentials: creds,
			Chat:        opts.Chat,
			Git:         opts.Git,
			Metrics:     m,
			Log:         opts.Log,
			Heartbeat:   opts.Heartbeat,
		},
		Notifier: notifier,
		Store:    provStore,
	}, opts.Concurrency)

	probes := httpapi.NewProbeState(db, queue, opts.Log)
	probes.Refresh(ctx)
	probes.Start(0)
	cleanupProbes := true
	defer func() {
		if cleanupProbes {
			probes.Stop()
		}
	}()

	handler := httpapi.NewHandler(httpapi.Dependencies{
		Store:           provStore,
		Queue:           queue,
		Credentials:     creds,
		Git:             opts.Git,
		Notifier:        notifier,
		Reviewer:        opts.Reviewer,
		CallerNamespace: opts.CallerNamespace,
		RoleTable:       opts.RoleTable,
		Metrics:         m,
		Log:             opts.Log,
		Limits:          opts.Limits,
		Probes:          probes,
	})

	host := opts.Host
	if host == "" {
		host = "0.0.0.0"
	}
	ln, err := net.Listen("tcp", fmt.Sprintf("%s:%d", host, opts.Port))
	if err != nil {
		return nil, err
	}
	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	serveErr := make(chan error, 1)
	go func() {
		err := srv.Serve(ln)
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
		close(serveErr)
	}()

	if !opts.DisableWorker {
		w.Start()
	}

	cleanupProbes = false
	cleanupNotifier = false
	cleanupDB = false

	addr := ln.Addr().(*net.TCPAddr)
	return &RunningService{
		DB:       db,
		Store:    provStore,
		Queue:    queue,
		Probes:   probes,
		Worker:   w,
		Notifier: notifier,
		Metrics:  m,
		Server:   srv,
		URL:      fmt.Sprintf("http://127.0.0.1:%d", addr.Port),
		serveErr: serveErr,
	}, nil
}

func (s *RunningService) Stop(ctx context.Context) error {
	s.Probes.Stop()
	shutdownErr := s.Server.Shutdown(ctx)
	if shutdownErr != nil {
		_ = s.Server.Close()
	}
	s.Worker.Stop()
	s.Notifier.Stop()
	s.DB.Close()
	return shutdownErr
}
