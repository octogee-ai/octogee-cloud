// Hermetic script fixtures. Import only from a Vitest test environment.
export { describeProviderSecretAuthority, FUNCTION_END } from "../../scripts/__tests__/fixtures/provider-secret-authority.js";
export { runAgainstFakes, testCentral } from "../../scripts/__tests__/fixtures/secret-script-fakes.js";
export { bootstrapNamespace, verifySecrets, type Namespace } from "../../scripts/__tests__/fixtures/verify-secrets.js";
