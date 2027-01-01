import { expect, it, vi } from "vitest";

/** The chat and web extensions each carry this client, so both specs run the same rows. */

const TURN = { agentId: "octogee-alice-coach", turnId: "turn-1", runId: "run-1" };
const OK = null;
const NO_CONTEXT = /requires active turn context/;
const NO_TOKEN = /missing gateway token/;
const UNREACHABLE = "unreachable";

interface Scenario {
  input?: { agentId?: unknown; turnId?: string; runId?: string };
  gatewayToken?: string;
  reply?: { status: number; error?: string } | typeof UNREACHABLE;
}

/** Name, scenario, refusal while rolling out, refusal under enforcement. A row without a reply must send nothing. */
const OUTCOMES: Array<[string, Scenario, RegExp | null, RegExp | null]> = [
  ["200", { reply: { status: 200 } }, OK, OK],
  ["404", { reply: { status: 404 } }, OK, /denied \(404\)/],
  ["503", { reply: { status: 503 } }, OK, /denied \(503\)/],
  ["403 turn_not_found", { reply: { status: 403, error: "turn_not_found" } }, OK, /denied \(403\)/],
  ["403 forbidden", { reply: { status: 403, error: "forbidden" } }, /denied \(403\)/, /denied \(403\)/],
  ["401 turn_not_found", { reply: { status: 401, error: "turn_not_found" } }, /denied \(401\)/, /denied \(401\)/],
  ["500", { reply: { status: 500 } }, /denied \(500\)/, /denied \(500\)/],
  ["an unreachable edge", { reply: UNREACHABLE }, /connection reset/, /connection reset/],
  ["a turn without a run", { input: { ...TURN, runId: undefined }, reply: { status: 200 } }, OK, OK],
  ["a run without a turn", { input: { ...TURN, turnId: undefined }, reply: { status: 200 } }, OK, OK],
  ["no agent", { input: { ...TURN, agentId: undefined } }, OK, NO_CONTEXT],
  ["a blank agent", { input: { ...TURN, agentId: "  " } }, OK, NO_CONTEXT],
  ["neither turn nor run", { input: { agentId: TURN.agentId } }, OK, NO_CONTEXT],
  ["no gateway token", { gatewayToken: "" }, OK, NO_TOKEN],
  ["a blank gateway token", { gatewayToken: "  " }, OK, NO_TOKEN],
];

/** Values of TURN_CAPABILITY_ENFORCE and whether an untracked turn is then refused. */
const ENFORCE_VALUES: Array<[string | undefined, boolean]> = [
  ["true", true], ["1", true], [" TRUE ", true],
  [undefined, false], ["false", false], ["0", false], ["", false],
];

type Escalate = (
  input: NonNullable<Scenario["input"]>,
  options: { edgeUrl: string; gatewayToken: string; fetchImpl: never },
) => Promise<void>;

async function escalateOnce(escalate: Escalate, scenario: Scenario, enforce: string | undefined) {
  vi.stubEnv("TURN_CAPABILITY_ENFORCE", enforce);
  const input = scenario.input ?? TURN;
  const requests: unknown[] = [];
  const fetchImpl = async (url: string, init: RequestInit) => {
    requests.push({ url, method: init.method, headers: init.headers, body: JSON.parse(String(init.body)) });
    if (!scenario.reply || scenario.reply === UNREACHABLE) throw new Error("connection reset");
    return new Response(JSON.stringify({ error: scenario.reply.error }), { status: scenario.reply.status });
  };
  const result = await escalate(input, {
    edgeUrl: "http://edge.test/", gatewayToken: scenario.gatewayToken ?? "gw", fetchImpl: fetchImpl as never,
  }).then(() => null, (error: Error) => error);
  vi.unstubAllEnvs();
  expect(requests).toEqual(scenario.reply ? [{
    url: "http://edge.test/internal/turn-capability/taint",
    method: "POST",
    headers: { "Content-Type": "application/json", Authorization: "Bearer gw" },
    body: JSON.parse(JSON.stringify({ ...input, taintClass: "untrusted_external" })),
  }] : []);
  return result;
}

export function itEscalatesTurnTaint(escalate: Escalate, errorCode?: string): void {
  it.each(OUTCOMES)("handles %s while rolling out and under enforcement", async (_name, scenario, rollout, enforced) => {
    for (const [enforce, refusal] of [[undefined, rollout], ["true", enforced]] as const) {
      const error = await escalateOnce(escalate, scenario, enforce);
      if (refusal === OK) expect(error).toBeNull();
      else expect(error).toMatchObject({ message: expect.stringMatching(refusal), ...(errorCode ? { code: errorCode } : {}) });
    }
  });

  it.each(ENFORCE_VALUES)("with TURN_CAPABILITY_ENFORCE=%j refuses an untracked turn: %s", async (enforce, refused) => {
    const error = await escalateOnce(escalate, { reply: { status: 404 } }, enforce);
    expect(error !== null).toBe(refused);
  });
}
