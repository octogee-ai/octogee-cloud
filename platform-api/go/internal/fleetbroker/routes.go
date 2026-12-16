package fleetbroker

import (
	"net/http"
)

func NewHandler(deps FleetDeps) http.Handler {
	if deps.NpmCapabilities == nil {
		deps.NpmCapabilities = NewInMemoryNpmCacheCapabilityStore(0, nil)
	}
	if deps.VmHome == nil && deps.Blobs != nil {
		deps.VmHome = &BlobVmHomeStore{Blobs: deps.Blobs}
	}
	deps.watches = &assignmentWatches{store: deps.Store, aggregates: []string{"assignments", "builders", "gateways"}}
	deps.vmWatches = &assignmentWatches{store: deps.Store, aggregates: []string{"fleetRegistry"}}
	deps.workspaceWatches = &assignmentWatches{store: deps.Store, aggregates: []string{"workspaceMembers", "workspaceProjects", "workspaceChannels", "workspaceProjectMembers"}, workspace: true}
	mux := http.NewServeMux()
	registerSnapshotAndBlobRoutes(mux, deps)
	registerProvisioningRoutes(mux, deps)
	registerRuntimeAndAnchorRoutes(mux, deps)
	return mux
}
