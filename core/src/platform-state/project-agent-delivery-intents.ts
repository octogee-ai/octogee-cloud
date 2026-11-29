export type DeliveryKind = "handoff" | "kickoff";

export interface ProjectDeliveryTarget {
  workspaceId: string;
  projectSlug: string;
}

export interface DeliveryIntent {
  startedAt: number;
  postAttempted: boolean;
  recoveryBefore?: string;
}

export interface DeliveryIntentPatch {
  startedAt?: number;
  postAttempted?: true;
  recoveryBefore?: string | null;
}

export interface OpenedDeliveryIntent extends DeliveryIntent {
  created: boolean;
  update(patch: DeliveryIntentPatch): Promise<void>;
}

export interface QueuedProjectHandoff {
  message: string;
  identity: { name: string; emoji: string; persona: string };
  generation: number;
}

export class DeliveryIntentReplacedError extends Error {
  constructor(options?: { cause?: unknown }) {
    super("Project delivery intent changed after it was opened", options);
    this.name = "DeliveryIntentReplacedError";
  }
}

export interface ProjectAgentDeliveryIntentsRepository {
  readonly recordsIntents: boolean;
  openIntent(
    target: ProjectDeliveryTarget,
    kind: DeliveryKind,
    initial: { startedAt: number },
  ): Promise<OpenedDeliveryIntent>;
  readIntent(target: ProjectDeliveryTarget, kind: DeliveryKind): Promise<DeliveryIntent | null>;
  readHandoff(target: ProjectDeliveryTarget): Promise<QueuedProjectHandoff | null>;
  writeHandoff(target: ProjectDeliveryTarget, handoff: QueuedProjectHandoff): Promise<void>;
}
