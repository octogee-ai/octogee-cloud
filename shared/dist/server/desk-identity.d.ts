import type { FleetBrokerConfiguredUserDesk } from "../types/fleet-broker.js";
export declare const DESK_CONFIG_DIR = ".config/octogee";
export interface DeskIdentityFs {
    readFile(path: string): Promise<string | null>;
    writeFile(path: string, content: string, mode: number): Promise<void>;
    mkdir(path: string): Promise<void>;
    rename(from: string, to: string): Promise<void>;
}
export declare const localDeskIdentityFs: DeskIdentityFs;
export declare function parseDeskIdentity(value: unknown): FleetBrokerConfiguredUserDesk | null;
export declare class MalformedDeskFileError extends Error {
    readonly file: string;
    readonly quarantined: string;
    constructor(file: string, quarantined: string);
}
export declare function deskIdentityUnchanged(stored: Record<string, unknown> | null, desk: FleetBrokerConfiguredUserDesk): boolean;
export declare function writeDeskIdentity(fs: DeskIdentityFs, desktopHome: string, desk: FleetBrokerConfiguredUserDesk, now?: () => number): Promise<{
    written: boolean;
}>;
