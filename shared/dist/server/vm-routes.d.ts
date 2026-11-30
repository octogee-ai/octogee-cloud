export type VmRoutes = Record<string, string>;
export declare function parseVmRoutes(text: string): VmRoutes;
export interface VmRoutesResolverOptions {
    filePath: string;
    edgePort: number;
    readFile?: (path: string) => string;
    mtimeOf?: (path: string) => number | null;
    log: (message: string, meta?: Record<string, unknown>) => void;
    logInfo: (message: string, meta?: Record<string, unknown>) => void;
}
export declare function createVmRoutesResolver(opts: VmRoutesResolverOptions): (gatewayId: string) => string | undefined;
