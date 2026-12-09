import type { ClientBase } from "pg";
import type { FleetBrokerAgentAnchor } from "@octogee/shared/types/fleet-broker";
/** The caller holds the fresh target's transaction and the source writer is fenced. */
export declare function transferAgentTranscripts(client: ClientBase, source: FleetBrokerAgentAnchor, target: FleetBrokerAgentAnchor): Promise<void>;
