import { spawnSync } from "node:child_process";
import { generateKeyPairSync } from "node:crypto";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";
import { mintOperatorToken, parseOperatorTokenArgs } from "../ops/operator-token.mjs";

const scriptPath = resolve(import.meta.dirname, "../ops/operator-token.mjs");
const tempDirs: string[] = [];

afterEach(() => {
  for (const dir of tempDirs.splice(0)) rmSync(dir, { recursive: true, force: true });
});

function writeKeyFile() {
  const dir = mkdtempSync(join(tmpdir(), "octogee-operator-token-"));
  tempDirs.push(dir);
  const { privateKey } = generateKeyPairSync("ed25519");
  const keyFile = join(dir, "operator.pem");
  writeFileSync(keyFile, privateKey.export({ type: "pkcs8", format: "pem" }).toString(), { mode: 0o600 });
  return keyFile;
}

describe("parseOperatorTokenArgs", () => {
  it("parses key file, optional subject, and --audience flag", () => {
    expect(parseOperatorTokenArgs(["key.pem", "ada", "--audience", "prod"], {}, () => "fallback")).toEqual({
      kind: "ok",
      keyFile: "key.pem",
      subject: "ada",
      audience: "prod",
    });
    expect(parseOperatorTokenArgs(["key.pem", "--audience=test"], {}, () => "fallback")).toEqual({
      kind: "ok",
      keyFile: "key.pem",
      subject: "fallback",
      audience: "test",
    });
  });

  it("falls back to FLEET_OPERATOR_TOKEN_AUDIENCE and lets --audience override it", () => {
    expect(parseOperatorTokenArgs(["key.pem"], { FLEET_OPERATOR_TOKEN_AUDIENCE: "prod" }, () => "ada")).toEqual({
      kind: "ok",
      keyFile: "key.pem",
      subject: "ada",
      audience: "prod",
    });
    expect(
      parseOperatorTokenArgs(["key.pem", "--audience=test"], { FLEET_OPERATOR_TOKEN_AUDIENCE: "prod" }, () => "ada"),
    ).toEqual({
      kind: "ok",
      keyFile: "key.pem",
      subject: "ada",
      audience: "test",
    });
  });

  it.each([
    [[], /Usage:/],
    [["key.pem", "--audience"], /non-empty value/],
    [["key.pem", "--audience="], /non-empty value/],
    [["key.pem", "--unknown"], /Unknown option/],
  ])("refuses invalid args %j", (argv, pattern) => {
    expect(parseOperatorTokenArgs(argv, {}, () => "ada")).toEqual({
      kind: "error",
      message: expect.stringMatching(pattern),
    });
  });
});

describe("mintOperatorToken", () => {
  it("forwards audience when configured and omits it when absent", () => {
    const sign = vi.fn(() => "signed.jwt.token");
    const readFile = vi.fn(() => "PEM");

    expect(mintOperatorToken({ keyFile: "k.pem", subject: "ada", audience: "prod" }, { readFile, sign })).toBe(
      "signed.jwt.token",
    );
    expect(sign).toHaveBeenCalledWith({ privateKey: "PEM", subject: "ada", audience: "prod" });

    sign.mockClear();
    expect(mintOperatorToken({ keyFile: "k.pem", subject: "ada", audience: undefined }, { readFile, sign })).toBe(
      "signed.jwt.token",
    );
    expect(sign).toHaveBeenCalledWith({ privateKey: "PEM", subject: "ada" });
  });
});

describe("scripts/ops/operator-token.mjs CLI", () => {
  it("exits 2 on invalid arguments", () => {
    const missing = spawnSync(process.execPath, [scriptPath], { encoding: "utf8" });
    expect(missing.status).toBe(2);
    expect(missing.stderr).toContain("Usage:");

    const emptyAud = spawnSync(process.execPath, [scriptPath, "key.pem", "--audience="], { encoding: "utf8" });
    expect(emptyAud.status).toBe(2);
    expect(emptyAud.stderr).toContain("--audience requires a non-empty value");
  });

  it("prints a signed JWT for valid arguments", () => {
    const keyFile = writeKeyFile();
    const res = spawnSync(process.execPath, [scriptPath, keyFile, "ada", "--audience", "test"], {
      env: { PATH: process.env.PATH ?? "" },
      encoding: "utf8",
    });
    expect(res.status).toBe(0);
    expect(res.stdout.trim().split(".")).toHaveLength(3);
  });
});
