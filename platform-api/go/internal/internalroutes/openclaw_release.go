package internalroutes

import (
	"context"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var buildTagRe = regexp.MustCompile(`^[0-9a-f]{7,40}-oc([a-z0-9][a-z0-9.-]*)$`)

type OpenClawReleaseStamp struct {
	Version   string `json:"version"`
	UpdatedAt string `json:"updatedAt"`
}

type OpenClawReleaseStore interface {
	GetUser(ctx context.Context, uid string) (*platformstate.PlatformUserRecord, error)
	GetGatewayRoot(ctx context.Context, gatewayID string) (*platformstate.GatewayRoot, error)
	ListSharedGatewayRoots(ctx context.Context) ([]platformstate.GatewayRoot, error)
	GetGatewayRelease(ctx context.Context, gatewayID string, release int) (*platformstate.GatewayRelease, error)
	GetPlatformReleaseImageTag(ctx context.Context) (string, error)
}

type OpenClawReleaseDeps struct {
	Store  OpenClawReleaseStore
	Verify middleware.TokenVerifier
	Logger *servicelogger.Logger
}

func OpenClawVersionFromImageTag(imageTag string) string {
	ref, _, _ := strings.Cut(imageTag, "@")
	m := buildTagRe.FindStringSubmatch(ref)
	if m == nil {
		return ""
	}
	return m[1]
}

func resolvePlatformStamp(ctx context.Context, store OpenClawReleaseStore) (*OpenClawReleaseStamp, string) {
	shared, err := store.ListSharedGatewayRoots(ctx)
	if err != nil {
		return nil, "store_error"
	}
	var live []platformstate.GatewayRelease
	tags := make(map[string]struct{})
	for _, root := range shared {
		if root.DesiredStatus != "running" || root.LiveRelease == nil {
			continue
		}
		rel, err := store.GetGatewayRelease(ctx, root.GatewayID, *root.LiveRelease)
		if err != nil || rel == nil {
			return nil, "missing-live-release"
		}
		live = append(live, *rel)
		tag, _ := rel.Payload["imageTag"].(string)
		if tag != "" {
			tags[tag] = struct{}{}
		}
	}
	var imageTag string
	if len(tags) == 1 {
		for k := range tags {
			imageTag = k
		}
	} else {
		imageTag, err = store.GetPlatformReleaseImageTag(ctx)
		if err != nil {
			return nil, "no-platform-release"
		}
	}
	if imageTag == "" {
		return nil, "no-platform-release"
	}
	version := OpenClawVersionFromImageTag(imageTag)
	if version == "" {
		return nil, "platform-release-has-no-openclaw-version"
	}
	var minCreated int64
	found := false
	for _, rel := range live {
		if t, _ := rel.Payload["imageTag"].(string); t == imageTag {
			if !found || rel.CreatedAt < minCreated {
				minCreated = rel.CreatedAt
				found = true
			}
		}
	}
	if !found {
		return nil, "no-shared-gateway-serving-platform-release"
	}
	return &OpenClawReleaseStamp{
		Version:   version,
		UpdatedAt: time.UnixMilli(minCreated).UTC().Format(time.RFC3339),
	}, ""
}

func resolveUserStamp(ctx context.Context, store OpenClawReleaseStore, uid string, log *servicelogger.Logger) *OpenClawReleaseStamp {
	u, err := store.GetUser(ctx, uid)
	if err != nil || u == nil || u.Gateway == nil {
		return nil
	}
	root, err := store.GetGatewayRoot(ctx, u.Gateway.GatewayID)
	if err != nil || root == nil || root.LiveRelease == nil {
		return nil
	}
	rel, err := store.GetGatewayRelease(ctx, root.GatewayID, *root.LiveRelease)
	if err != nil || rel == nil {
		if log != nil {
			log.Warn("OpenClaw release stamp unavailable", servicelogger.Fields{
				"reason":    "live-release-missing",
				"gatewayId": root.GatewayID,
			})
		}
		return nil
	}
	imageTag, _ := rel.Payload["imageTag"].(string)
	version := OpenClawVersionFromImageTag(imageTag)
	if version == "" {
		return nil
	}
	return &OpenClawReleaseStamp{
		Version:   version,
		UpdatedAt: time.UnixMilli(rel.CreatedAt).UTC().Format(time.RFC3339),
	}
}

func NewOpenClawReleaseHandler(deps OpenClawReleaseDeps) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		stamp, reason := resolvePlatformStamp(r.Context(), deps.Store)
		if stamp == nil {
			if deps.Logger != nil {
				deps.Logger.WarnContext(r.Context(), "OpenClaw release stamp unavailable", servicelogger.Fields{"reason": reason})
			}
			w.Header().Set("Cache-Control", "no-store")
			server.WriteError(w, http.StatusServiceUnavailable, "openclaw_release_unavailable")
			return
		}
		w.Header().Set("Cache-Control", "public, max-age=300")
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"schemaVersion": 1,
			"openclaw":      stamp,
		})
	})

	meHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, ok := middleware.AuthUserFromContext(r.Context())
		if !ok || user.UID == "" {
			server.WriteError(w, http.StatusUnauthorized, "unauthorized")
			return
		}
		stamp := resolveUserStamp(r.Context(), deps.Store, user.UID, deps.Logger)
		w.Header().Set("Cache-Control", "private, no-store")
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"openclaw": stamp,
		})
	})
	mux.Handle("GET /me", middleware.RequireAuthenticatedUser(deps.Verify, meHandler))
	return mux
}
