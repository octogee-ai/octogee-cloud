// Source-only helpers for consumers checking their own integration repositories.
export {
  auditDependencyCoverage, dependencyReferenceId, inventoryRepository,
  validateCoverageFile, validateExceptionFile,
  type DependencyInventory, type DependencyReferenceIdentity,
} from "../../scripts/lib/dependency-inventory.js";
export { auditDependabotCoverage, parseDependabotConfig } from "../../scripts/lib/dependabot-coverage.js";
export { dockerfileLocalFileDeps } from "../../scripts/lib/dockerfile-local-file-deps.js";
export { validateIgnorePolicyFile } from "../../scripts/lib/osv-scanner-ignore-policy.js";
