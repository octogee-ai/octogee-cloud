#!/usr/bin/env node
import { readFileSync, realpathSync } from "node:fs";
import { userInfo } from "node:os";
import { fileURLToPath } from "node:url";
import { signOperatorToken } from "../../core/dist/operator-token.js";

export const OPERATOR_TOKEN_USAGE =
  "Usage: operator-token.mjs <private-key.pem> [operator] [--audience <audience>]";

export function parseOperatorTokenArgs(argv, env = process.env, defaultSubject = () => userInfo().username) {
  const positional = [];
  let audience;
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === "--audience") {
      const value = argv[i + 1];
      if (value === undefined || value.trim() === "" || value.startsWith("-")) {
        return { kind: "error", message: `--audience requires a non-empty value\n${OPERATOR_TOKEN_USAGE}` };
      }
      audience = value.trim();
      i += 1;
    } else if (arg.startsWith("--audience=")) {
      const value = arg.slice("--audience=".length).trim();
      if (value === "") {
        return { kind: "error", message: `--audience requires a non-empty value\n${OPERATOR_TOKEN_USAGE}` };
      }
      audience = value;
    } else if (arg.startsWith("-")) {
      return { kind: "error", message: `Unknown option: ${arg}\n${OPERATOR_TOKEN_USAGE}` };
    } else {
      positional.push(arg);
    }
  }
  if (positional.length === 0 || positional.length > 2) {
    return { kind: "error", message: OPERATOR_TOKEN_USAGE };
  }
  const [keyFile, explicitSubject] = positional;
  const envAudience = env.FLEET_OPERATOR_TOKEN_AUDIENCE?.trim() ?? "";
  return {
    kind: "ok",
    keyFile,
    subject: explicitSubject ?? defaultSubject(),
    audience: audience ?? (envAudience === "" ? undefined : envAudience),
  };
}

export function mintOperatorToken(
  { keyFile, subject, audience },
  { readFile = (path) => readFileSync(path, "utf8"), sign = signOperatorToken } = {},
) {
  return sign({
    privateKey: readFile(keyFile),
    subject,
    ...(audience !== undefined ? { audience } : {}),
  });
}

function isMain() {
  if (!process.argv[1]) return false;
  try {
    return realpathSync(process.argv[1]) === realpathSync(fileURLToPath(import.meta.url));
  } catch {
    return false;
  }
}

if (isMain()) {
  const parsed = parseOperatorTokenArgs(process.argv.slice(2));
  if (parsed.kind === "error") {
    console.error(parsed.message);
    process.exit(2);
  }
  process.stdout.write(`${mintOperatorToken(parsed)}\n`);
}
