// Hermetic script fixtures. Import only from a Vitest test environment.
export { describeProviderSecretAuthority, FUNCTION_END } from "../../__tests__/fixtures/provider-secret-authority.js";
export { runAgainstFakes, testCentral } from "../../__tests__/fixtures/secret-script-fakes.js";
export { bootstrapNamespace, verifySecrets, type Namespace } from "../../__tests__/fixtures/verify-secrets.js";
