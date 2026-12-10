export type ExternalContentSource =
  | "email"
  | "webhook"
  | "api"
  | "browser"
  | "channel_metadata"
  | "web_search"
  | "web_fetch"
  | "unknown"
  | (string & {});

export type WrapExternalContentOptions = {
  source: ExternalContentSource;
  sender?: string;
  subject?: string;
  taskName?: string;
  includeWarning?: boolean;
};

export declare function wrapExternalContent(
  content: string,
  options: WrapExternalContentOptions,
): string;

export declare function wrapWebContent(
  content: string,
  source?: "web_search" | "web_fetch",
): string;
