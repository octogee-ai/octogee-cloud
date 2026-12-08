export interface ChatArtifactRequest {
    mattermostFileId: string;
    channelId: string;
    sourcePostId: string;
    runRootPostId: string;
    runId?: string;
    filename: string;
    mediaType: "application/pdf";
    byteLength: number;
}
export interface ChatArtifactMarkdownObject {
    kind: "markdown";
    objectPath: string;
    mediaType: "text/markdown; charset=utf-8";
    byteLength: number;
    sha256: string;
}
export interface ChatArtifactPageObject {
    kind: "page";
    pageNumber: number;
    objectPath: string;
    mediaType: "image/webp";
    byteLength: number;
    sha256: string;
}
export type ChatArtifactOutputObject = ChatArtifactMarkdownObject | ChatArtifactPageObject;
export type ChatArtifactJobStatus = "queued" | "processing" | "ready" | "unsupported" | "failed";
export interface ChatArtifactJob {
    schemaVersion: 1;
    artifactId: string;
    ownerUid: string;
    workspaceSlug: string;
    workspaceOwnerUid: string;
    request: ChatArtifactRequest;
    status: ChatArtifactJobStatus;
    attempt: number;
    createdAt: string;
    updatedAt: string;
    lease?: {
        workerId: string;
        tokenHash: string;
        expiresAt: string;
    };
    staged?: {
        markdown?: ChatArtifactMarkdownObject;
        pages: ChatArtifactPageObject[];
    };
    source?: {
        sha256: string;
        byteLength: number;
        verifiedAt: string;
    };
    result?: {
        markdown: ChatArtifactMarkdownObject;
        pages: ChatArtifactPageObject[];
        converter: {
            name: string;
            version: string;
        };
        completedAt: string;
    };
    failure?: {
        code: string;
        message: string;
        completedAt: string;
    };
}
export interface ChatArtifactJobsRepository {
    createIfAbsent(job: ChatArtifactJob): Promise<ChatArtifactJob>;
    listForOwner(uid: string): Promise<ChatArtifactJob[]>;
    get(artifactId: string): Promise<ChatArtifactJob | null>;
    deleteForOwner(uid: string): Promise<void>;
    findClaimable(now: string, limit: number): Promise<string[]>;
    transact(artifactId: string, update: (job: ChatArtifactJob | null) => ChatArtifactJob): Promise<ChatArtifactJob>;
}
