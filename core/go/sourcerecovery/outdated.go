package sourcerecovery

import (
	"context"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const (
	agentsOutdated  = "the owner's agents changed since this recovery was requested; request a new one"
	gatewayOutdated = "the gateway or its users changed since this recovery was requested; request a new one"
)

// Outdated names what changed between the authority captured in input and
// today's records, or returns "" when nothing did. It compares only the
// records themselves: work in progress on the gateway, or a project agent
// without a store, can settle and leaves the captured authority valid.
func Outdated(ctx context.Context, tx *platformstate.Store, r *platformstate.GatewayRoot, input Object) (string, error) {
	rows, err := tx.Gateways.ListAssignments(ctx, r.GatewayID, 0)
	if err != nil {
		return "", err
	}
	var assignments, stores []Object
	for _, row := range rows {
		assignment, err := assignmentObject(row)
		if err != nil {
			return "", err
		}
		assignments = append(assignments, assignment)
		records, err := tx.AgentStores.List(ctx, row.UID)
		if err != nil {
			return "", err
		}
		for _, s := range records {
			if ownerStore(s) {
				stores = append(stores, storeObject(row, s))
			}
		}
	}
	if !Same(assignments, input["assignments"]) {
		return gatewayOutdated, nil
	}
	sortStores(stores)
	if !Same(stores, input["postgresAgentStores"]) {
		return agentsOutdated, nil
	}
	if root, err := identity(r); err == nil && !Same(root, input["root"]) {
		return gatewayOutdated, nil
	}
	return "", nil
}
