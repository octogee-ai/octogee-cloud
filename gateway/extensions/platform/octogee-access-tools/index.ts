import { definePluginEntry, type OpenClawPluginApi } from "openclaw/plugin-sdk/plugin-entry";
import { computerApprovalHook, type VmConfig } from "./computer-approval.js";

export default definePluginEntry({
  id: "octogee-access-tools",
  name: "Octogee VM Authorization",
  description: "Authorize agent VM operations in the owning workspace.",
  register(api: OpenClawPluginApi) {
    const config = (api.pluginConfig ?? {}) as VmConfig;
    api.on("before_tool_call", computerApprovalHook(config));
  },
});
