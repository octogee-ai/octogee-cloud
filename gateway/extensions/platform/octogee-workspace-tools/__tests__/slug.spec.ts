import { describe, expect, it } from "vitest";
import { WorkspaceToolError } from "../errors.js";
import { extractSlug, resolveLane, resolveSlug } from "../slug.js";

describe("workspace lane of an agent", () => {
  it.each<[unknown, { slug: string; project: string | null } | "no-agent" | "not-coach"]>([
    ["octogee-acme-coach", { slug: "acme", project: null }],
    ["octogee-wild-card-coach", { slug: "wild-card", project: null }],
    ["octogee-alice-proj-orbit-coach", { slug: "alice", project: "orbit" }],
    ["octogee-wild-card-proj-a-coach", { slug: "wild-card", project: "a" }],
    [`octogee-alice-proj-${"p".repeat(16)}-coach`, { slug: "alice", project: "p".repeat(16) }],
    [`octogee-alice-proj-${"p".repeat(17)}-coach`, "not-coach"],
    ["octogee-alice-proj--coach", "not-coach"],
    ["octogee-alice-proj-Orbit-coach", "not-coach"],
    ["octogee-alice-proj-orbit-proj-moon-coach", "not-coach"],
    ["octogee-acme-operator", "not-coach"],
    ["octogee--coach", "not-coach"],
    ["some-random-agent", "not-coach"],
    ["xoctogee-acme-coach", "not-coach"],
    ["octogee-acme-coach2", "not-coach"],
    ["", "no-agent"],
    [undefined, "no-agent"],
    [42, "no-agent"],
  ])("reads %j as %j", (agentId, expected) => {
    if (typeof expected === "string") {
      for (const resolve of [resolveLane, resolveSlug]) {
        expect(() => resolve({ agentId })).toThrow(WorkspaceToolError);
        expect(() => resolve({ agentId })).toThrow(expect.objectContaining({ code: expected }));
      }
      expect(extractSlug(agentId as string)).toBeNull();
      return;
    }
    expect(resolveLane({ agentId })).toEqual(expected);
    expect(resolveSlug({ agentId })).toBe(expected.slug);
    expect(extractSlug(agentId as string)).toBe(expected.slug);
  });
});
