function rolloutConvergenceTimeoutPrefix(gatewayId: string, imageTag: string): string {
  return `roll of ${gatewayId} to ${imageTag} did not converge within `;
}

export function rolloutConvergenceTimeoutMessage(gatewayId: string, imageTag: string, timeoutMs: number): string {
  return `${rolloutConvergenceTimeoutPrefix(gatewayId, imageTag)}${timeoutMs}ms`;
}

export function isRolloutConvergenceTimeoutMessage(gatewayId: string, imageTag: string, message: string | undefined): boolean {
  const prefix = rolloutConvergenceTimeoutPrefix(gatewayId, imageTag);
  return message?.startsWith(prefix) === true && /^[1-9]\d*ms(?: — .+)?$/u.test(message.slice(prefix.length));
}
