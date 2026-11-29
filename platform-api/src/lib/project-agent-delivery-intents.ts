import {
  DeliveryIntentReplacedError,
  type DeliveryIntent,
  type DeliveryIntentPatch,
  type DeliveryKind,
  type OpenedDeliveryIntent,
  type ProjectAgentDeliveryIntentsRepository,
  type ProjectDeliveryTarget,
  type QueuedProjectHandoff,
} from "@octogee/core/platform-state";

export {
  DeliveryIntentReplacedError,
  type DeliveryIntent,
  type DeliveryIntentPatch,
  type DeliveryKind,
  type OpenedDeliveryIntent,
  type ProjectDeliveryTarget,
  type QueuedProjectHandoff,
};

export type ProjectAgentDeliveryIntents = ProjectAgentDeliveryIntentsRepository;

function noIntentStore(): never {
  throw new Error("No project agent delivery intent store is installed");
}

export const NO_PROJECT_AGENT_DELIVERY_INTENTS: ProjectAgentDeliveryIntents = {
  recordsIntents: false,
  openIntent: async () => noIntentStore(),
  readIntent: async () => noIntentStore(),
  readHandoff: async () => noIntentStore(),
  writeHandoff: async () => noIntentStore(),
};

let active: ProjectAgentDeliveryIntents = NO_PROJECT_AGENT_DELIVERY_INTENTS;

export function installProjectAgentDeliveryIntents(intents: ProjectAgentDeliveryIntents): void {
  active = intents;
}

export function projectAgentDeliveryIntents(): ProjectAgentDeliveryIntents {
  return active;
}
