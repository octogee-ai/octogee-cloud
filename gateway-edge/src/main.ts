import { waitForInstalledSharedMaintenanceGate } from "@octogee/core/shared-maintenance-startup";
import { initializeCheckpointEdge } from "@octogee/shared/server/hobby-checkpoint-gate";
import { installBrokeredUserIdentity } from "@octogee/core/identity/brokered-user-identity-provider";

await waitForInstalledSharedMaintenanceGate("gateway-edge", process.env);
await initializeCheckpointEdge(true);

installBrokeredUserIdentity(process.env);
await import("./index.js");
