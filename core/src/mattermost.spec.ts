import { describe, expect, it } from "vitest";
import * as mattermost from "./mattermost.js";

describe("mattermost public barrel", () => {
  it("exports the Mattermost runtime surface used by scripts and services", () => {
    expect(mattermost).toEqual(expect.objectContaining({
      DEFAULT_AGENT_BOT_DISPLAY_NAME: "Octo",
      DEFAULT_TEAM_CHANNELS_TO_ARCHIVE: ["town-square", "off-topic", "general"],
      USER_PAT_DESCRIPTION: expect.any(String),
      DEFAULT_AGENT_PAT_DESCRIPTION: expect.any(String),
      userChannelMembers: expect.any(Function),
      createProjectChannel: expect.any(Function),
      destroyMmChannel: expect.any(Function),
      destroyMmUser: expect.any(Function),
      ensureAdminCredentials: expect.any(Function),
      getMmAdminToken: expect.any(Function),
      getMmUserChannels: expect.any(Function),
      mintAndPersistDefaultAgentToken: expect.any(Function),
      mmApiCall: expect.any(Function),
      mmUploadAvatar: expect.any(Function),
      revokeAndMintUserPat: expect.any(Function),
    }));
    expect(mattermost).not.toHaveProperty("provisionMattermostUser");
  });
});
