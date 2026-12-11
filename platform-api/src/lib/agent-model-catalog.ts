import {
  claudeCliRuntimeConfig,
  codexRuntimeConfig,
  GOOGLE_PLAN_MODEL_LABELS,
  googlePlanRuntimeConfig,
} from "@octogee/core/model-credential-materializer";
import { houseModelRefFrom } from "@octogee/core/byot-sync";
import { catalogEntryForModelRef, modelRefForCatalogEntry } from "@octogee/shared/types/agent-models";
import { MODEL_CATALOG } from "@octogee/shared/types/model-catalog";
import type { ModelCredentialSubscriptionProviderId } from "@octogee/shared/types/model-credentials";

export function houseModelOption(value: unknown) {
  const ref = houseModelRefFrom(value);
  return { ref, label: catalogEntryForModelRef(ref)!.label };
}

function subscriptionRuntimeFor(provider: ModelCredentialSubscriptionProviderId) {
  if (provider === "anthropic") return claudeCliRuntimeConfig();
  if (provider === "google") return googlePlanRuntimeConfig();
  return codexRuntimeConfig();
}

export function agentModelCatalog(providers: readonly ModelCredentialSubscriptionProviderId[]) {
  const subscriptions = providers.flatMap((provider) => {
    const runtime = subscriptionRuntimeFor(provider);
    return Object.keys(runtime.modelsDef).map((ref) => {
      const id = ref.slice(ref.indexOf("/") + 1);
      const entry = MODEL_CATALOG.find((model) =>
        model.id === `${provider}/${id}` || (model.provider === provider && model.id === id),
      );
      const label =
        (provider === "google" ? GOOGLE_PLAN_MODEL_LABELS[ref] : undefined) ?? entry?.label ?? id;
      return { ref, provider, id, label, billing: "subscription" as const };
    });
  });
  return [
    ...subscriptions,
    ...MODEL_CATALOG.map((entry) => ({
      ref: modelRefForCatalogEntry(entry),
      provider: entry.provider,
      id: entry.id,
      label: entry.label,
      billing: "platform" as const,
      ...(typeof entry.contextTokens === "number" ? { contextTokens: entry.contextTokens } : {}),
      reasoningEfforts: entry.reasoningEfforts,
      ...(entry.defaultReasoningEffort ? { defaultReasoningEffort: entry.defaultReasoningEffort } : {}),
    })),
  ];
}
