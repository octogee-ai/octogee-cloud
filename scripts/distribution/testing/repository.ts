// Source-only helpers for consumers checking their own integration repositories.
export {
  auditDependencyCoverage, dependencyReferenceId, inventoryRepository,
  validateCoverageFile, validateExceptionFile,
  type DependencyInventory, type DependencyReferenceIdentity,
} from "../../lib/dependency-inventory.js";
export { auditDependabotCoverage, parseDependabotConfig } from "../../lib/dependabot-coverage.js";
export { dockerfileLocalFileDeps } from "../../lib/dockerfile-local-file-deps.js";
export { validateIgnorePolicyFile } from "../../lib/osv-scanner-ignore-policy.js";
