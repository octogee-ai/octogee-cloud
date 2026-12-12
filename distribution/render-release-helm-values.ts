import { renderReleaseHelmValues } from "../scripts/ops/render-release-helm-values.js";

try {
  if (process.argv.length !== 3) throw new Error("Expected one full release SHA");
  process.stdout.write(await renderReleaseHelmValues(process.argv[2]!));
} catch (error) {
  console.error(error instanceof Error ? error.message : String(error));
  process.exitCode = 1;
}
