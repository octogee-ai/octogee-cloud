import type { ChatArtifactJobsRepository } from "../chat-artifacts.js";
import type { PostgresSession } from "./session.js";
export declare function createPostgresChatArtifactJobsRepository(session: PostgresSession): ChatArtifactJobsRepository;
