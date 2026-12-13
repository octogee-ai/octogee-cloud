package userclaim

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
)

func MarkOwnedBootOverlayApplied(lookup func(string) string, now func() int64) (string, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	gatewayID := strings.TrimSpace(lookup("GATEWAY_ID"))
	if gatewayID == "" {
		return "", errors.New("GATEWAY_ID is required")
	}
	openclawDir := strings.TrimSpace(lookup("OPENCLAW_DIR"))
	if openclawDir == "" {
		openclawDir = identity.DefaultOpenClawDir
	}
	claim, err := identity.MarkUserClaimOverlayApplied(openclawDir, gatewayID, now())
	if err != nil {
		return "", err
	}
	return claim.BuilderSlug, nil
}

func Execute(args []string, lookup func(string) string, now func() int64, logger *servicelogger.Logger) int {
	if logger == nil {
		logger = servicelogger.New("builder-claim")
	}
	if len(args) == 0 || args[0] != "mark-overlay-applied" {
		logger.Error("[user-claim] Fatal: usage: user-claim.ts mark-overlay-applied")
		return 1
	}
	slug, err := MarkOwnedBootOverlayApplied(lookup, now)
	if err != nil {
		logger.Error(fmt.Sprintf("[user-claim] Fatal: %s", err.Error()))
		return 1
	}
	logger.Info(fmt.Sprintf("[user-claim] overlay applied for %s before OpenClaw starts", slug))
	return 0
}

func Run(args []string) int {
	return Execute(args, os.Getenv, nil, nil)
}
