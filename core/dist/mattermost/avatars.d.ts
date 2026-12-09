export declare const AVATAR_MAX_BYTES: number;
export declare const AVATAR_FETCH_TIMEOUT_MS = 10000;
export declare function isPrivateOrReservedIp(ip: string): boolean;
export declare function mmUploadAvatar(userId: string, imageUrl: string): Promise<boolean>;
