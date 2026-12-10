import * as fs from "fs";
import * as path from "path";
import { fileURLToPath } from "url";
import { describe, it, expect } from "vitest";

const __filename = fileURLToPath(import.meta.url);
const __dirname = path.dirname(__filename);

const PROVISION_SRC = path.resolve(__dirname, "../mattermost/provision.ts");
const MATTERMOST_SRC = path.resolve(__dirname, "../mattermost.ts");
const CHANNEL_HOST_SRC = path.resolve(__dirname, "../channel-host/mattermost.ts");

describe("coach is a MM bot — creation contract", () => {
  it("retires legacy core/src/mattermost/provision.ts in favor of provisioning-service", () => {
    expect(fs.existsSync(PROVISION_SRC)).toBe(false);
    const mattermostSrc = fs.readFileSync(MATTERMOST_SRC, "utf-8");
    expect(mattermostSrc).toContain('export const DEFAULT_AGENT_BOT_DISPLAY_NAME = "Octo";');
    expect(mattermostSrc).not.toContain("provisionMattermostUser");
  });

  it("the Mattermost channel host creates bots via POST /bots with display_name", () => {
    const src = fs.readFileSync(CHANNEL_HOST_SRC, "utf-8");
    const ensureBotIdx = src.indexOf("async ensureBot(");
    expect(ensureBotIdx).toBeGreaterThan(-1);
    const block = src.slice(ensureBotIdx, src.indexOf("ensureChannel:", ensureBotIdx));
    expect(block).toMatch(/"POST", "\/bots"/);
    expect(block).toMatch(/display_name:\s*displayName/);
    expect(block).not.toMatch(/first_name:/);
    expect(block).not.toMatch(/nickname:/);
  });
});
