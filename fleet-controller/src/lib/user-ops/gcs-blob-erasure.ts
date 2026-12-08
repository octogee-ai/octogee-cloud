import { GoogleAuth } from "google-auth-library";
import type { UserDataScope } from "./user-lifecycle-product.js";

type Scope = Pick<UserDataScope, "uid" | "slug" | "chatArtifactIds">;
type Request = (url: URL, method: "GET" | "DELETE") => Promise<unknown>;
type ObjectVersion = { name: string; generation: string };

function ownedPrefixes({ uid, slug, chatArtifactIds }: Scope): string[] {
  if (!/^[A-Za-z0-9_-]+$/u.test(uid) || (slug && !/^[a-z0-9-]+$/u.test(slug)) ||
      chatArtifactIds.some(id => !/^[a-f0-9]{64}$/u.test(id))) {
    throw new Error("invalid user scope for GCS blob erasure");
  }
  return [
    `avatars/${uid}/`, `post-covers/${uid}/`, `agent-imports/${uid}/`,
    ...(slug ? [`customers/${slug}/`] : []),
    ...Array.from(new Set(chatArtifactIds), id => `chat-artifacts/${id}/`),
  ];
}

function objectVersion(value: unknown, prefix: string): ObjectVersion {
  const item = value as Partial<ObjectVersion> | null;
  if (typeof item?.name !== "string" || !item.name.startsWith(prefix) ||
      typeof item.generation !== "string" || !/^[1-9]\d*$/u.test(item.generation)) {
    throw new Error("invalid GCS erasure target");
  }
  return { name: item.name, generation: item.generation };
}

export function createGcsUserBlobErasure(
  environment: NodeJS.ProcessEnv = process.env,
  request?: Request,
) {
  if (environment.BLOB_STORE_BACKEND !== "gcs") return undefined;
  const auth = new GoogleAuth({ scopes: ["https://www.googleapis.com/auth/devstorage.read_write"] });
  const send = request ?? (async (url, method) => {
    const client = await auth.getClient();
    return (await client.request({ url: url.href, method })).data;
  });
  function bucketObjects(): string {
    const bucket = environment.BLOB_GCS_BUCKET;
    if (!bucket) throw new Error("BLOB_GCS_BUCKET is required for GCS blob erasure");
    return `https://storage.googleapis.com/storage/v1/b/${encodeURIComponent(bucket)}/o`;
  }

  async function* versions(prefix: string): AsyncGenerator<ObjectVersion> {
    const url = new URL(bucketObjects());
    url.searchParams.set("prefix", prefix);
    url.searchParams.set("versions", "true");
    url.searchParams.set("fields", "items(name,generation),nextPageToken");
    const seen = new Set<string>();
    for (;;) {
      const page = await send(url, "GET") as { items?: unknown[]; nextPageToken?: string } | null;
      if (page === null || typeof page !== "object" || Array.isArray(page) ||
          (page.items !== undefined && !Array.isArray(page.items))) throw new Error("invalid GCS erasure listing");
      for (const item of page.items ?? []) yield objectVersion(item, prefix);
      if (!Object.hasOwn(page, "nextPageToken")) return;
      const token = page.nextPageToken;
      if (typeof token !== "string" || !token || seen.has(token)) throw new Error("invalid GCS erasure page token");
      seen.add(token);
      url.searchParams.set("pageToken", token);
    }
  }

  return {
    async erase(scope: Scope): Promise<void> {
      for (const prefix of ownedPrefixes(scope)) {
        const targets: ObjectVersion[] = [];
        for await (const target of versions(prefix)) targets.push(target);
        for (const { name, generation } of targets) {
          const url = new URL(`${bucketObjects()}/${encodeURIComponent(name)}`);
          url.searchParams.set("generation", generation);
          url.searchParams.set("ifGenerationMatch", generation);
          try {
            await send(url, "DELETE");
          } catch (error) {
            if ((error as { response?: { status?: number } } | null)?.response?.status !== 404) throw error;
          }
        }
      }
    },
    async remaining(scope: Scope): Promise<string[]> {
      const result: string[] = [];
      for (const prefix of ownedPrefixes(scope)) {
        for await (const { name } of versions(prefix)) {
          result.push(`gcs/${name}`);
          break;
        }
      }
      return result;
    },
  };
}
