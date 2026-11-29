export declare const platformStateStore: import("../platform-state/store.js").PlatformStateStore;
export declare function withSubscriptionOwner<T>(uid: string, work: () => Promise<T>): Promise<T>;
