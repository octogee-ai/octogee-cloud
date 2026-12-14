import { waitForInstalledSharedMaintenanceGate } from "@octogee/core/shared-maintenance-startup";
import { installBrokeredUserIdentity } from "@octogee/core/identity/brokered-user-identity-provider";

await waitForInstalledSharedMaintenanceGate("gateway-edge", process.env);

installBrokeredUserIdentity(process.env);
await import("./index.js");
