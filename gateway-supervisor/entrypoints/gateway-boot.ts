import { pathToFileURL } from "node:url";
import { createDefaultBootDeps, runGatewayBoot } from "../lib/boot-phases/index.js";

export async function main(): Promise<void> {
  const exitCode = await runGatewayBoot(createDefaultBootDeps());
  process.exit(exitCode);
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  main().catch((error) => {
    const message = error instanceof Error ? (error.stack ?? error.message) : String(error);
    process.stderr.write(`[entrypoint] FATAL: ${message}\n`);
    process.exit(1);
  });
}
