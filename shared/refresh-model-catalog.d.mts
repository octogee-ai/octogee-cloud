import type { ModelCatalogEntry } from "./types/model-catalog.js";

export declare const OPENROUTER_CATALOG_SOURCE: string;

export declare const CATALOG_OUTPUT_PATHS: {
  openrouterTs: string;
  coreGoJson: string;
  prebootGo: string;
  brokerGo: string;
};

export interface UntrackedDirectModel {
  provider: string;
  id: string;
  name: string;
  cost: Record<string, unknown>;
}

export interface RefreshModelCatalogOptions {
  repoRoot?: string;
  source?: string;
  today?: string;
  fetchImpl?: typeof fetch;
  syncOnly?: boolean;
  inputFile?: string;
  payload?: unknown;
  openclawCheckout?: string;
}

export interface RefreshModelCatalogResult {
  source: string;
  updatedAt: string;
  openrouterCount: number;
  written: string[];
  untrackedDirectModels: UntrackedDirectModel[];
}

export declare function renderOpenRouterTs(
  entries: readonly ModelCatalogEntry[],
  updatedAt: string,
  source?: string,
): string;

export declare function renderCoreCatalogJson(
  openRouterEntries: readonly ModelCatalogEntry[],
): string;

export declare function renderPrebootOpenRouterGo(
  openRouterEntries: readonly ModelCatalogEntry[],
): string;

export declare function renderBrokerOpenRouterGo(
  openRouterEntries: readonly ModelCatalogEntry[],
): string;

export declare function readExistingOpenRouterTs(sourceText: string): {
  entries: ModelCatalogEntry[];
  updatedAt: string;
};

export declare function findUntrackedOpenClawDirectModels(
  openclawCheckout?: string,
): Promise<UntrackedDirectModel[]>;

export declare function refreshModelCatalog(
  options?: RefreshModelCatalogOptions,
): Promise<RefreshModelCatalogResult>;
