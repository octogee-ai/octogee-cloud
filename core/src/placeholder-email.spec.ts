import { afterEach, describe, expect, it } from "vitest";
import {
  DEFAULT_PLACEHOLDER_EMAIL_DOMAIN,
  installPlaceholderEmailDomain,
  isPlaceholderEmail,
  placeholderEmail,
} from "./placeholder-email.js";

const DOMAIN_SLOT = Symbol.for("platform.placeholderEmailDomain");
const originalOctogeeEnv = process.env.OCTOGEE_PLACEHOLDER_EMAIL_DOMAIN;
const originalFallbackEnv = process.env.PLACEHOLDER_EMAIL_DOMAIN;

function clearInstalledDomain(): void {
  delete (globalThis as Record<symbol, unknown>)[DOMAIN_SLOT];
}

afterEach(() => {
  clearInstalledDomain();
  if (originalOctogeeEnv === undefined) delete process.env.OCTOGEE_PLACEHOLDER_EMAIL_DOMAIN;
  else process.env.OCTOGEE_PLACEHOLDER_EMAIL_DOMAIN = originalOctogeeEnv;
  if (originalFallbackEnv === undefined) delete process.env.PLACEHOLDER_EMAIL_DOMAIN;
  else process.env.PLACEHOLDER_EMAIL_DOMAIN = originalFallbackEnv;
});

describe("placeholder email", () => {
  it("addresses an account with no email at a reserved domain by default", () => {
    delete process.env.OCTOGEE_PLACEHOLDER_EMAIL_DOMAIN;
    delete process.env.PLACEHOLDER_EMAIL_DOMAIN;
    expect(placeholderEmail("acme")).toBe("acme@users.invalid");
    expect(isPlaceholderEmail("acme@users.invalid")).toBe(true);
  });

  it("addresses it at the domain the composition root installs", () => {
    installPlaceholderEmailDomain("accounts.example");
    expect(placeholderEmail("acme")).toBe("acme@accounts.example");
    expect(isPlaceholderEmail("acme@accounts.example")).toBe(true);
    expect(isPlaceholderEmail("acme@users.invalid")).toBe(false);
  });

  it("falls back to OCTOGEE_PLACEHOLDER_EMAIL_DOMAIN and PLACEHOLDER_EMAIL_DOMAIN before the default", () => {
    process.env.PLACEHOLDER_EMAIL_DOMAIN = "fallback.example";
    expect(placeholderEmail("acme")).toBe("acme@fallback.example");
    expect(isPlaceholderEmail("acme@fallback.example")).toBe(true);

    process.env.OCTOGEE_PLACEHOLDER_EMAIL_DOMAIN = "primary.example";
    expect(placeholderEmail("acme")).toBe("acme@primary.example");
    expect(isPlaceholderEmail("acme@primary.example")).toBe(true);
    expect(isPlaceholderEmail("acme@fallback.example")).toBe(false);

    installPlaceholderEmailDomain("installed.example");
    expect(placeholderEmail("acme")).toBe("acme@installed.example");
  });

  it("refuses an invalid env-configured placeholder domain", () => {
    process.env.OCTOGEE_PLACEHOLDER_EMAIL_DOMAIN = "Invalid..Domain";
    expect(() => placeholderEmail("acme")).toThrow("placeholder email domain");
  });

  it.each(["ada@example.com", "ada@notusers.invalid", "ada@users.invalid.example.com"])("does not take %s for a placeholder", email => {
    expect(isPlaceholderEmail(email)).toBe(false);
  });

  it.each(["", "@users.invalid", "users", "Users.Invalid", "users..invalid", "-users.invalid"])("refuses to install %j as a domain", domain => {
    expect(() => installPlaceholderEmailDomain(domain)).toThrow("placeholder email domain");
  });

  it("allows installing the default domain explicitly", () => {
    installPlaceholderEmailDomain(DEFAULT_PLACEHOLDER_EMAIL_DOMAIN);
    expect(placeholderEmail("acme")).toBe(`acme@${DEFAULT_PLACEHOLDER_EMAIL_DOMAIN}`);
  });
});
