import { describe, expect, it } from "vitest";
import {
  GATEWAY_CLASSES,
  modelCredentialEntryById,
  OPENCLAW_PROTOCOL_VERSION,
  OpenclawWireError,
  resolveGatewayClass,
  resolveSizingTier,
} from "./index.js";

describe("shared type barrel", () => {
  it("re-exports public runtime helpers from the root shared entrypoint", () => {
    expect(GATEWAY_CLASSES).toEqual(["shared", "isolated"]);
    expect(resolveGatewayClass({ gatewayClass: "isolated" })).toBe("isolated");
    expect(resolveSizingTier({ sizingTier: "m" }).tier).toBe("m");
    expect(modelCredentialEntryById("openai").displayName).toBe("OpenAI API key");
    expect(OPENCLAW_PROTOCOL_VERSION).toBe(4);
    expect(new OpenclawWireError("timeout", "late").code).toBe("timeout");
  });
});
