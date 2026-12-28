import { describe, expect, it } from "vitest";
import {
  CONNECTOR_CATALOG,
  MICROSOFT_SCOPES,
  type ConnectorId,
} from "./connectors.js";
import { IMAGE_TAG_PATTERN } from "./image-tag.js";
import { OPENCLAW_PROTOCOL_VERSION } from "./openclaw-wire.js";

describe("connector catalog", () => {
  it("keeps connector ids unique and typed for consumers", () => {
    const ids: ConnectorId[] = CONNECTOR_CATALOG.map((connector) => connector.id);

    expect(new Set(ids).size).toBe(ids.length);
    expect(ids).toContain("github");
    expect(ids).toContain("gemini");
    expect(ids).toContain("openai-compatible");
  });

  it("pins Microsoft offline access for refreshable OAuth captures", () => {
    expect(MICROSOFT_SCOPES).toContain("offline_access");
  });

  it("requires field-capture connectors to declare capture fields", () => {
    for (const connector of CONNECTOR_CATALOG) {
      if (connector.captureMethods.includes("fields")) {
        expect(connector.captureFields?.length, connector.id).toBeGreaterThan(0);
      }
    }
  });
});

describe("shared runtime constants", () => {
  it("accepts generated image tags and rejects unsafe tags", () => {
    expect(IMAGE_TAG_PATTERN.test("60535e46")).toBe(true);
    expect(IMAGE_TAG_PATTERN.test("60535e46-ocgw1.2")).toBe(true);
    expect(IMAGE_TAG_PATTERN.test(`60535e46-ocgw1.2@sha256:${"a".repeat(64)}`)).toBe(true);
    expect(IMAGE_TAG_PATTERN.test(`preview-8c356bb1@sha256:${"a".repeat(64)}`)).toBe(false);
    expect(IMAGE_TAG_PATTERN.test("latest")).toBe(false);
    expect(IMAGE_TAG_PATTERN.test("60535e46_OC")).toBe(false);
  });

  it("pins the OpenClaw wire protocol version", () => {
    expect(OPENCLAW_PROTOCOL_VERSION).toBe(4);
  });
});
