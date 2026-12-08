import { afterEach, describe, expect, it, vi } from "vitest";
import { staticUserEntitlements } from "@octogee/shared/types/user-entitlements";
import type { ProductRuntime } from "../app.js";

vi.mock("@octogee/core/identity/platform-state-store", async (importOriginal) => {
  const { createDocumentFixtureStore } = await import("@octogee/core-testing/journal-store");
  return {
    ...(await importOriginal<typeof import("@octogee/core/identity/platform-state-store")>()),
    platformStateStore: createDocumentFixtureStore(new Map()),
  };
});

const { createPlatformApp } = await import("../app.js");
const { platformStateStore } = await import("@octogee/core/identity/platform-state-store");
const { FeaturePolicy, configuredFeatureFlagProvider } = await import("../lib/feature-policy.js");
const { NO_PROJECT_PRESENTATION, projectPresentation, installProjectPresentation } =
  await import("@octogee/core/identity/project-presentation");
const { NO_BROKER_RECORDS } = await import("../lib/broker-records.js");
const { NO_WORKSPACE_STORAGE_ACCOUNTING, installWorkspaceStorageAccounting, workspaceStorageAccounting } =
  await import("@octogee/shared/types/workspace-storage-quota");
const { NO_PROJECT_AGENT_DELIVERY_INTENTS, installProjectAgentDeliveryIntents, projectAgentDeliveryIntents } =
  await import("../lib/project-agent-delivery-intents.js");
const { ADMIT_EVERY_PROJECT_CREATE, installProjectCreateAdmission, projectCreateAdmission } =
  await import("../lib/project-create-admission.js");
const { PLATFORM_RECIPE_STARTER_FILES, installProjectStarterFiles, projectStarterFiles } =
  await import("../lib/project-starter-files.js");
const { userAccounts } = await import("@octogee/core/identity/user-accounts");
const { NO_CONNECTOR_DISCONNECTED, connectorDisconnected, installConnectorDisconnected } =
  await import("../lib/connector-disconnect.js");
const { noUserAccounts } = await import("@octogee/core/user-account");

afterEach(() => {
  vi.unstubAllEnvs();
  installProjectPresentation(NO_PROJECT_PRESENTATION);
  installWorkspaceStorageAccounting(NO_WORKSPACE_STORAGE_ACCOUNTING);
  installProjectAgentDeliveryIntents(NO_PROJECT_AGENT_DELIVERY_INTENTS);
  installConnectorDisconnected(NO_CONNECTOR_DISCONNECTED);
  installProjectCreateAdmission(ADMIT_EVERY_PROJECT_CREATE);
  installProjectStarterFiles(PLATFORM_RECIPE_STARTER_FILES);
});

function productWith(runtime: Partial<ProductRuntime>) {
  return {
    entitlements: staticUserEntitlements,
    validateBoot: () => undefined,
    createRuntime: (): ProductRuntime => ({
      featurePolicy: new FeaturePolicy(configuredFeatureFlagProvider({})),
      clusterRoutes: () => [],
      apiRoutes: () => [],
      internalRoutes: () => [],
      onBudgetInterruption: () => undefined,
      onUserProvisioned: async () => undefined,
      shutdown: async () => undefined,
      ...runtime,
    }),
  };
}

describe("createPlatformApp product ports", () => {
  it("leaves project presentation unremembered without a product", () => {
    createPlatformApp();

    expect(projectPresentation()).toBe(NO_PROJECT_PRESENTATION);
  });

  it("installs the product's project presentation", () => {
    const presentation = { ...NO_PROJECT_PRESENTATION, remembersChannels: true };

    createPlatformApp({ product: productWith({ projectPresentation: presentation }) });

    expect(projectPresentation()).toBe(presentation);
  });

  it("reads user accounts from platform state without a product", async () => {
    createPlatformApp();

    expect(userAccounts()).not.toBe(noUserAccounts);
    await expect(userAccounts().get("nobody")).resolves.toBeNull();
  });

  it("refuses to start when the product's broker records have no user account reader", () => {
    expect(() => createPlatformApp({ product: productWith({ brokerRecords: NO_BROKER_RECORDS }) }))
      .toThrow("The product's broker records must supply a user account reader");
  });

  it("installs platform state workspace storage accounting without a product", () => {
    installWorkspaceStorageAccounting({ ...NO_WORKSPACE_STORAGE_ACCOUNTING });

    createPlatformApp();

    expect(workspaceStorageAccounting()).toBe(platformStateStore.storageAccounting);
  });

  it("installs the product's workspace storage accounting", () => {
    const accounting = { ...NO_WORKSPACE_STORAGE_ACCOUNTING };

    createPlatformApp({ product: productWith({ workspaceStorageAccounting: accounting }) });

    expect(workspaceStorageAccounting()).toBe(accounting);
  });

  it("installs platform state project agent delivery intents without a product", () => {
    installProjectAgentDeliveryIntents({ ...NO_PROJECT_AGENT_DELIVERY_INTENTS });

    createPlatformApp();

    expect(projectAgentDeliveryIntents()).toBe(platformStateStore.projectAgentDeliveryIntents);
  });

  it("installs the product's project agent delivery intents", () => {
    const intents = { ...NO_PROJECT_AGENT_DELIVERY_INTENTS, recordsIntents: true };

    createPlatformApp({ product: productWith({ projectAgentDeliveryIntents: intents }) });

    expect(projectAgentDeliveryIntents()).toBe(intents);
  });

  it("does nothing more on connector disconnect without a product", () => {
    createPlatformApp();

    expect(connectorDisconnected()).toBe(NO_CONNECTOR_DISCONNECTED);
  });

  it("installs the product's connector disconnect hook", () => {
    const disconnected = async () => undefined;

    createPlatformApp({ product: productWith({ connectorDisconnected: disconnected }) });

    expect(connectorDisconnected()).toBe(disconnected);
  });

  it("admits every project create without a product", async () => {
    installProjectCreateAdmission(async () => ({ allowed: false, status: 403, body: {} }));

    createPlatformApp();

    expect(projectCreateAdmission()).toBe(ADMIT_EVERY_PROJECT_CREATE);
    await expect(projectCreateAdmission()({ uid: "u", workspaceId: "w", projectSlug: "p", source: "ui" }))
      .resolves.toEqual({ allowed: true });
  });

  it("keeps the platform recipe starter without a product", async () => {
    installProjectStarterFiles(async () => []);

    createPlatformApp();

    expect(projectStarterFiles()).toBe(PLATFORM_RECIPE_STARTER_FILES);
    await expect(projectStarterFiles()({
      uid: "u",
      workspaceId: "w",
      projectSlug: "p",
      projectType: null,
      recipe: "vite-static",
      starter: null,
    })).resolves.toBeNull();
  });

  it("installs the product's project starter files", () => {
    const starterFiles = async () => [];

    createPlatformApp({ product: productWith({ projectStarterFiles: starterFiles }) });

    expect(projectStarterFiles()).toBe(starterFiles);
  });

  it("installs the product's project create admission", () => {
    const admission = async () => ({ allowed: true as const });

    createPlatformApp({ product: productWith({ projectCreateAdmission: admission }) });

    expect(projectCreateAdmission()).toBe(admission);
  });

  it("installs webhook fallback for connector disconnect when PRODUCT_EVENTS_WEBHOOK_URL is configured and no product callback is supplied", () => {
    vi.stubEnv("PRODUCT_EVENTS_WEBHOOK_URL", "http://product-api.internal:3002");
    vi.stubEnv("INTERNAL_PROXY_SIGNING_KEY", "test-signing-key");

    createPlatformApp();

    expect(connectorDisconnected()).not.toBe(NO_CONNECTOR_DISCONNECTED);
  });
});
