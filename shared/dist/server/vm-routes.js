import { readFileSync, statSync } from "node:fs";
import { isValidGatewayId } from "../types/glm.js";
export function parseVmRoutes(text) {
    const parsed = JSON.parse(text);
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
        throw new Error("vm routes file must be a JSON object of gatewayId -> internal IP");
    }
    const routes = {};
    for (const [gatewayId, ip] of Object.entries(parsed)) {
        if (!isValidGatewayId(gatewayId))
            throw new Error(`vm routes: invalid gateway id ${gatewayId}`);
        if (typeof ip !== "string" || !/^[0-9a-fA-F.:]+$/.test(ip))
            throw new Error(`vm routes: invalid address for ${gatewayId}`);
        routes[gatewayId] = ip;
    }
    return routes;
}
export function createVmRoutesResolver(opts) {
    const readFile = opts.readFile ?? ((path) => readFileSync(path, "utf8"));
    const mtimeOf = opts.mtimeOf ?? ((path) => {
        try {
            return statSync(path).mtimeMs;
        }
        catch {
            return null;
        }
    });
    let loadedMtime;
    let routes = {};
    const load = () => {
        const mtime = mtimeOf(opts.filePath);
        if (mtime === loadedMtime)
            return routes;
        if (mtime === null) {
            loadedMtime = null;
            routes = {};
            return routes;
        }
        let loaded;
        try {
            loaded = parseVmRoutes(readFile(opts.filePath));
        }
        catch (err) {
            opts.log("[gateway-router] vm routes unreadable; keeping the previous table", {
                error: err instanceof Error ? err.message : String(err),
            });
            return routes;
        }
        routes = loaded;
        loadedMtime = mtime;
        opts.logInfo("[gateway-router] vm routes loaded", { count: Object.keys(routes).length });
        return routes;
    };
    return (gatewayId) => {
        const ip = load()[gatewayId];
        if (!ip)
            return undefined;
        const host = ip.includes(":") ? `[${ip}]` : ip;
        return `http://${host}:${opts.edgePort}`;
    };
}
