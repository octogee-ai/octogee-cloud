import { createServiceLogger } from "@octogee/shared/server/service-logger";
import { createGatewayRouterServer } from "./server.js";

export const logger = createServiceLogger("gateway-router");

const PORT = Number(process.env.PORT ?? "3001");

const server = createGatewayRouterServer({
  env: process.env,
  log: (message, meta) => logger.error(message, meta),
  warn: (message, meta) => logger.warn(message, meta),
  info: (message, meta) => logger.info(message, meta),
});

if (process.env.NODE_ENV !== "test") {
  server.listen(PORT, () => {
    logger.info(`gateway-router boot — listening on port ${PORT}`, {
      port: PORT,
      namespace: process.env.K8S_NAMESPACE || "default",
      sha: process.env.BUILD_SHA || "unknown",
    });
  });
}

export default server;
