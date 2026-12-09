export type ConfigFileSnapshot = {
  path?: string;
  exists?: boolean;
  valid?: boolean;
  hash?: string;
  config?: Record<string, unknown>;
  sourceConfig?: Record<string, unknown>;
  [key: string]: unknown;
};

export declare function readConfigFileSnapshot(opts?: {
  observe?: boolean;
}): Promise<ConfigFileSnapshot>;
