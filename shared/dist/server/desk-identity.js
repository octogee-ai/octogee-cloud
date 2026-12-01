import { mkdir, readFile, rename, writeFile } from "node:fs/promises";
import path from "node:path";
import { characterSvg } from "../types/agent-characters.js";
import { parseAgentLook } from "../types/agent-look.js";
import { parseTimeZone } from "../types/time-zone.js";
export const DESK_CONFIG_DIR = ".config/octogee";
export const localDeskIdentityFs = {
    readFile: (file) => readFile(file, "utf8").catch((error) => {
        if (error.code === "ENOENT")
            return null;
        throw error;
    }),
    writeFile: (file, content, mode) => writeFile(file, content, { mode }),
    mkdir: async (dir) => { await mkdir(dir, { recursive: true }); },
    rename: (from, to) => rename(from, to),
};
export function parseDeskIdentity(value) {
    if (!value || typeof value !== "object")
        return null;
    const { builderName, agentName, look, timeZone } = value;
    const valid = parseAgentLook(look);
    if (typeof builderName !== "string" || typeof agentName !== "string" || !valid)
        return null;
    if (timeZone !== null && timeZone !== undefined && !parseTimeZone(timeZone))
        return null;
    return { builderName, agentName, look: valid, timeZone: typeof timeZone === "string" ? timeZone : null };
}
export class MalformedDeskFileError extends Error {
    file;
    quarantined;
    constructor(file, quarantined) {
        super(`${file} is not a JSON object; moved aside to ${quarantined}`);
        this.file = file;
        this.quarantined = quarantined;
    }
}
async function readStoredDesk(fs, file, now) {
    const raw = await fs.readFile(file);
    if (raw === null)
        return null;
    let parsed;
    try {
        parsed = JSON.parse(raw);
    }
    catch {
        parsed = undefined;
    }
    if (parsed && typeof parsed === "object" && !Array.isArray(parsed))
        return parsed;
    const quarantined = `${file}.malformed-${now()}`;
    await fs.rename(file, quarantined);
    throw new MalformedDeskFileError(file, quarantined);
}
export function deskIdentityUnchanged(stored, desk) {
    if (!stored)
        return false;
    const look = parseAgentLook(stored.look);
    return stored.builderName === desk.builderName
        && stored.agentName === desk.agentName
        && look !== null && look.style === desk.look.style && look.color === desk.look.color
        && (stored.timeZone ?? null) === desk.timeZone;
}
export async function writeDeskIdentity(fs, desktopHome, desk, now = Date.now) {
    const dir = path.join(desktopHome, DESK_CONFIG_DIR);
    const jsonPath = path.join(dir, "desk.json");
    const svgPath = path.join(dir, "desk.svg");
    const stored = await readStoredDesk(fs, jsonPath, now);
    if (deskIdentityUnchanged(stored, desk) && (await fs.readFile(svgPath)) === characterSvg(desk.look))
        return { written: false };
    const next = {
        ...(typeof stored?.note === "string" ? { note: stored.note } : {}),
        builderName: desk.builderName,
        agentName: desk.agentName,
        look: desk.look,
        timeZone: desk.timeZone,
    };
    await fs.mkdir(dir);
    await replaceFile(fs, jsonPath, `${JSON.stringify(next, null, 2)}\n`, now);
    await replaceFile(fs, svgPath, characterSvg(desk.look), now);
    return { written: true };
}
async function replaceFile(fs, file, content, now) {
    const pending = `${file}.${now()}.pending`;
    await fs.writeFile(pending, content, 0o644);
    await fs.rename(pending, file);
}
