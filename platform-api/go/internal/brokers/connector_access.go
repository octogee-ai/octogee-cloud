package brokers

import (
	"context"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type cloneRepo struct {
	Owner string `json:"owner"`
	Repo  string `json:"repo"`
}

var canvasFilePattern = regexp.MustCompile(`^[A-Za-z0-9._/-]{1,200}$`)

func cloneRuntimeMatches(ctx context.Context, store ConnectorTokenBrokerStore, b middleware.BoundTenant, root *platformstate.GatewayRoot, rt *platformstate.FleetRegistryRecord, slug string) bool {
	uid := b.OwnerUID
	user, err := store.GetUser(ctx, uid)
	if err != nil || user == nil || user.Gateway == nil || user.Gateway.GatewayID == "" || user.Slug == nil || *user.Slug != slug {
		return false
	}
	if user.Gateway.GatewayID == b.GatewayID {
		a, err := store.GetAssignment(ctx, b.GatewayID, uid)
		return err == nil && a != nil && a.State == "serving" && a.GatewayID == b.GatewayID && a.Slug == slug && fleetbroker.ConnectorRuntimeMatches(b, root, rt, false)
	}
	if !fleetbroker.ConnectorRuntimeMatches(b, root, rt, true) {
		return false
	}
	ops, err := store.ListOperationsForUID(ctx, uid, "migrate-user", []string{"running"})
	if err != nil {
		return false
	}
	matches := 0
	for _, op := range ops {
		if op.Kind == "migrate-user" && op.Status == "running" && op.Input["uid"] == uid && op.Input["fromGatewayId"] == user.Gateway.GatewayID && op.Input["toGatewayId"] == b.GatewayID && op.CutoverCommittedAt == nil && (op.CancellationRequestedAt == nil || op.MigrationCancellationDeferred()) {
			matches++
		}
	}
	return matches == 1
}

func connectorAuthorized(ctx context.Context, store ConnectorTokenBrokerStore, b middleware.BoundTenant, uid, id, kind string, access map[string]any) (cloneRepo, bool) {
	var empty cloneRepo
	if uid == "" || uid != b.OwnerUID || strings.Contains(uid, "/") {
		return empty, false
	}
	root, err := store.GetGatewayRoot(ctx, b.GatewayID)
	if err != nil || root == nil || root.BuilderSlug == nil {
		return empty, false
	}
	rt, err := store.GetFleetRegistry(ctx, b.GatewayID)
	if err != nil || rt == nil {
		return empty, false
	}
	if kind == "project-clone" || kind == "owner-runtime" {
		if access["builderSlug"] != *root.BuilderSlug || root.GatewayClass != "isolated" {
			return empty, false
		}
	}
	if kind == "project-clone" {
		if !cloneRuntimeMatches(ctx, store, b, root, rt, *root.BuilderSlug) {
			return empty, false
		}
	} else if !fleetbroker.ConnectorRuntimeMatches(b, root, rt, false) {
		return empty, false
	}
	if id == "github" {
		rows, err := store.ListProjectsByOwner(ctx, uid)
		if err != nil {
			return empty, false
		}
		for _, p := range rows {
			if p.RepoSource["workingCopy"] != nil {
				return empty, false
			}
		}
	}
	switch kind {
	case "":
		return empty, true
	case "owner-runtime":
		ws, err := store.GetWorkspace(ctx, *root.BuilderSlug)
		return empty, err == nil && ws != nil && ws.OwnerUID == uid
	case "project-clone", "project", "public-canvas":
		slug, _ := access["workspaceSlug"].(string)
		if kind == "project-clone" {
			slug = *root.BuilderSlug
		}
		pid, _ := access["projectSlug"].(string)
		p, err := store.GetWorkspaceProject(ctx, slug, pid)
		if err != nil || p == nil || p.RepoSource["provider"] != id {
			return empty, false
		}
		if kind == "project" {
			if access["requestingUid"] != uid {
				return empty, false
			}
			if p.OwnerUID == uid {
				return empty, true
			}
			rows, err := store.ListProjectMembers(ctx, slug, pid, uid)
			return empty, err == nil && len(rows) > 0
		}
		if p.OwnerUID != uid {
			return empty, false
		}
		if kind == "public-canvas" {
			if p.Visibility == nil || *p.Visibility != "public" && *p.Visibility != "unlisted" {
				return empty, false
			}
			file := "README.md"
			if p.CanvasFile != nil && canvasFilePattern.MatchString(*p.CanvasFile) && !strings.HasPrefix(*p.CanvasFile, "/") && !strings.Contains("/"+*p.CanvasFile+"/", "/../") {
				file = *p.CanvasFile
			}
			return empty, access["canvasPath"] == file
		}
		if p.CheckoutEnabled != nil && !*p.CheckoutEnabled || p.RepoSource["workingCopy"] != nil {
			return empty, false
		}
		owner, _ := p.RepoSource["owner"].(string)
		repo, _ := p.RepoSource["repo"].(string)
		return cloneRepo{Owner: owner, Repo: repo}, owner != "" && repo != ""
	}
	return empty, false
}
