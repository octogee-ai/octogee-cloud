import { describe, expect, it } from "vitest";
import {
  CONNECTOR_CATALOG,
  GOOGLE_CAPABILITY_SCOPES,
  GOOGLE_DRIVE_FULL_READ_SCOPE,
  GOOGLE_IDENTITY_SCOPE,
  GOOGLE_SCOPES,
  googleAuthRequestScopes,
  googleCapabilitiesFromScopes,
  googleDriveFullReadGranted,
  googleEscalationRequestScopes,
  parseGooglePickedFiles,
  type GoogleCapability,
} from "./connectors.js";

describe("google capability bundles", () => {
  it("maps each capability card to its single data scope", () => {
    expect(GOOGLE_CAPABILITY_SCOPES).toEqual({
      calendar: ["https://www.googleapis.com/auth/calendar.events"],
      gmail: ["https://www.googleapis.com/auth/gmail.modify"],
      drive: ["https://www.googleapis.com/auth/drive.file"],
      tasks: ["https://www.googleapis.com/auth/tasks"],
      contacts: ["https://www.googleapis.com/auth/contacts.readonly"],
    });
  });

  it("keeps identity separate so bundles stay pure data scopes", () => {
    expect(GOOGLE_IDENTITY_SCOPE).toBe("https://www.googleapis.com/auth/userinfo.email");
    for (const scopes of Object.values(GOOGLE_CAPABILITY_SCOPES)) {
      expect(scopes).not.toContain(GOOGLE_IDENTITY_SCOPE);
    }
  });

  it.each<[GoogleCapability, string]>([
    ["calendar", "https://www.googleapis.com/auth/calendar.events"],
    ["gmail", "https://www.googleapis.com/auth/gmail.modify"],
    ["drive", "https://www.googleapis.com/auth/drive.file"],
    ["tasks", "https://www.googleapis.com/auth/tasks"],
    ["contacts", "https://www.googleapis.com/auth/contacts.readonly"],
  ])("requests %s with its data scope and identity, and recognizes it in a grant of either order", (capability, scope) => {
    expect(googleAuthRequestScopes(capability)).toEqual([scope, GOOGLE_IDENTITY_SCOPE]);
    expect(googleCapabilitiesFromScopes([scope, GOOGLE_IDENTITY_SCOPE])).toEqual([capability]);
    expect(googleCapabilitiesFromScopes([GOOGLE_IDENTITY_SCOPE, scope])).toEqual([capability]);
  });

  it("drive full read is declared for verification but part of no default bundle", () => {
    expect(GOOGLE_DRIVE_FULL_READ_SCOPE).toBe("https://www.googleapis.com/auth/drive.readonly");
    for (const cap of Object.keys(GOOGLE_CAPABILITY_SCOPES) as GoogleCapability[]) {
      expect(googleAuthRequestScopes(cap)).not.toContain(GOOGLE_DRIVE_FULL_READ_SCOPE);
    }
  });

  it("GOOGLE_SCOPES is the default-requestable union", () => {
    expect(GOOGLE_SCOPES).toEqual([
      "https://www.googleapis.com/auth/calendar.events",
      "https://www.googleapis.com/auth/gmail.modify",
      "https://www.googleapis.com/auth/drive.file",
      "https://www.googleapis.com/auth/tasks",
      "https://www.googleapis.com/auth/contacts.readonly",
      GOOGLE_IDENTITY_SCOPE,
    ]);
  });
});

describe("googleCapabilitiesFromScopes", () => {
  it("ignores unknown scopes and handles missing input", () => {
    expect(googleCapabilitiesFromScopes(["openid", GOOGLE_DRIVE_FULL_READ_SCOPE])).toEqual([]);
    expect(googleCapabilitiesFromScopes(undefined)).toEqual([]);
    expect(googleCapabilitiesFromScopes(null)).toEqual([]);
  });

  it("orders capabilities stably: calendar, gmail, drive, tasks, contacts", () => {
    expect(
      googleCapabilitiesFromScopes([
        "https://www.googleapis.com/auth/contacts.readonly",
        "https://www.googleapis.com/auth/tasks",
        "https://www.googleapis.com/auth/drive.file",
        "https://www.googleapis.com/auth/gmail.modify",
        "https://www.googleapis.com/auth/calendar.events",
      ]),
    ).toEqual(["calendar", "gmail", "drive", "tasks", "contacts"]);
  });
});

describe("google catalog entry — platform client", () => {
  const google = CONNECTOR_CATALOG.find((m) => m.id === "google")!;

  it("is oauth-web only, agent-runtime, implemented, requesting the default union", () => {
    expect(google.captureMethods).toEqual(["oauth-web"]);
    expect(google.consumption).toBe("agent-runtime");
    expect(google.implemented).toBe(true);
    expect(google.scopes).toEqual(GOOGLE_SCOPES);
    expect(google).not.toHaveProperty("clientSource");
    expect(google).not.toHaveProperty("platformScopes");
  });

  it("the tagline gestures at the wider suite in eight words or fewer", () => {
    expect(google.tagline.split(" ").length).toBeLessThanOrEqual(8);
    expect(google.tagline).toMatch(/more/i);
  });
});

describe("obsidian catalog entry", () => {
  const obsidian = CONNECTOR_CATALOG.find((m) => m.id === "obsidian")!;

  it("uses local pairing so account and vault passwords never enter the PWA", () => {
    expect(obsidian).toMatchObject({
      captureMethods: ["local-pairing"],
      consumption: "agent-runtime",
      implemented: true,
    });
    expect(obsidian.captureFields).toBeUndefined();
  });
});

describe("google drive full-read escalation", () => {
  it("drive-full requests keep drive.file and add the declared read-all scope", () => {
    expect(googleEscalationRequestScopes("drive-full")).toEqual([
      "https://www.googleapis.com/auth/drive.file",
      GOOGLE_DRIVE_FULL_READ_SCOPE,
      GOOGLE_IDENTITY_SCOPE,
    ]);
    expect(googleEscalationRequestScopes("nope")).toBeNull();
  });

  it("full read derives from the granted drive.readonly scope", () => {
    expect(googleDriveFullReadGranted([GOOGLE_DRIVE_FULL_READ_SCOPE])).toBe(true);
    expect(googleDriveFullReadGranted(["https://www.googleapis.com/auth/drive.file"])).toBe(false);
    expect(googleDriveFullReadGranted(undefined)).toBe(false);
  });

  it("drive.readonly alone still does not light the drive capability card", () => {
    expect(googleCapabilitiesFromScopes([GOOGLE_DRIVE_FULL_READ_SCOPE])).toEqual([]);
  });
});

describe("google picked files", () => {
  it("normalizes picker docs to id/name/mimeType and drops malformed entries", () => {
    expect(
      parseGooglePickedFiles([
        { id: "f1", name: "Plan.pdf", mimeType: "application/pdf", extra: "x" },
        { id: "", name: "bad", mimeType: "t" },
        { id: "f2", name: 42, mimeType: "t" },
        "junk",
      ]),
    ).toEqual([{ id: "f1", name: "Plan.pdf", mimeType: "application/pdf" }]);
    expect(parseGooglePickedFiles("nope")).toEqual([]);
  });
});
