package main

import (
	"context"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/config"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/hosts"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/service"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
	_ "golang.org/x/crypto/ssh"
)

func run() error {
	log := logger.New("provisioning-service")
	cfg, err := config.LoadConfig(os.Getenv)
	if err != nil {
		log.Error("provisioning service failed to start", map[string]any{"error": err.Error()})
		return err
	}

	var ca []byte
	if cfg.TokenReviewCAFile != "" {
		ca, err = os.ReadFile(cfg.TokenReviewCAFile)
		if err != nil {
			log.Error("provisioning service failed to start", map[string]any{"error": err.Error()})
			return err
		}
	}

	reviewer, err := auth.NewTokenReviewer(auth.TokenReviewerOptions{
		URL:      cfg.TokenReviewURL,
		Audience: types.ServiceAudience,
		ReviewerToken: func(_ context.Context) (string, error) {
			raw, err := os.ReadFile(cfg.TokenReviewTokenFile)
			if err != nil {
				return "", err
			}
			return strings.TrimSpace(string(raw)), nil
		},
		CA: ca,
	})
	if err != nil {
		log.Error("provisioning service failed to start", map[string]any{"error": err.Error()})
		return err
	}

	chat, git := hosts.HostsFromConfig(cfg.Hosts, log, nil)
	if cfg.Hosts.Kind == "fake" {
		log.Warn("provisioning service is using fake host adapters; for tests only", nil)
	}

	ctx, stopSignals := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stopSignals()

	svc, err := service.Start(ctx, service.Options{
		Database:        cfg.Database,
		DatabaseSchema:  cfg.DatabaseSchema,
		CredentialKey:   cfg.CredentialKey,
		Reviewer:        reviewer,
		CallerNamespace: cfg.CallerNamespace,
		RoleTable:       cfg.CallerRoles,
		Chat:            chat,
		Git:             git,
		Log:             log,
		ReplicaID:       cfg.ReplicaID,
		Port:            cfg.Port,
		Limits:          cfg.Limits,
		ChangeRetention: time.Duration(cfg.ChangeRetentionSeconds) * time.Second,
	})
	if err != nil {
		log.Error("provisioning service failed to start", map[string]any{"error": err.Error()})
		return err
	}

	log.Info("provisioning service listening", map[string]any{
		"port":         cfg.Port,
		"hostAdapters": cfg.Hosts.Kind,
		"replica":      cfg.ReplicaID,
	})

	<-ctx.Done()
	log.Info("provisioning service stopping", map[string]any{"signal": "shutdown"})
	stopCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := svc.Stop(stopCtx); err != nil {
		log.Error("provisioning service stop failed", map[string]any{"error": err.Error()})
		return err
	}
	return nil
}

func main() {
	if err := run(); err != nil {
		os.Exit(1)
	}
}
