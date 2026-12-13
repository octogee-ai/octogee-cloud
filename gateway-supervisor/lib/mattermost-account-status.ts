export interface MattermostAccountStatus {
  accountId?: string;
  lastStartAt?: number | null;
  running?: boolean;
  connected?: boolean;
  lifecycle?: string;
}

// OpenClaw sets connected on socket open, before the bot authenticates.
// Older gateways omit lifecycle and can only report running and connected.
export function mattermostAccountReady(
  account: MattermostAccountStatus | undefined,
): account is MattermostAccountStatus & { running: true; connected: true; lifecycle?: "ready" } {
  return account?.running === true && account.connected === true &&
    (account.lifecycle === undefined || account.lifecycle === "ready");
}
