import { platformStateStore } from "@octogee/core/identity/platform-state-store";
import { installUserIdentityProvider } from "@octogee/core/http/auth";
import {
  configureAgentChannelPurposeFromEnv,
  userIdentityProviderFromEnv,
} from "./lib/oidc-user-identity-provider.js";
import { createPlatformApp } from "./app.js";
import { serveApi } from "./serve.js";

configureAgentChannelPurposeFromEnv(process.env);
installUserIdentityProvider(userIdentityProviderFromEnv(process.env, platformStateStore));
serveApi(createPlatformApp());
