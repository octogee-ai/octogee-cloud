import * as http from "node:http";
import type { Socket } from "node:net";
import { Duplex } from "node:stream";
import type { Express } from "express";

export interface DispatchRequest {
  method: string;
  path: string;
  headers?: Record<string, string>;
  body?: unknown;
  rawBody?: Buffer | string;
}

export interface DispatchResponse {
  status: number;
  headers: Record<string, string | string[] | undefined>;
  text: string;
  body: unknown;
}

class InMemorySocket extends Duplex {
  remoteAddress = "127.0.0.1";
  remotePort = 0;

  override _read(): void {}

  override _write(
    _chunk: Buffer | string,
    _encoding: BufferEncoding,
    callback: (error?: Error | null) => void,
  ): void {
    callback();
  }

  setTimeout(): this {
    return this;
  }

  setNoDelay(): this {
    return this;
  }

  setKeepAlive(): this {
    return this;
  }

  ref(): this {
    return this;
  }

  unref(): this {
    return this;
  }
}

export async function dispatch(app: Express, input: DispatchRequest): Promise<DispatchResponse> {
  const reqSocket = new InMemorySocket();
  const resSocket = new InMemorySocket();
  const req = new http.IncomingMessage(reqSocket as unknown as Socket);
  req._read = () => {};
  req.method = input.method.toUpperCase();
  req.url = input.path;

  const headers: Record<string, string> = {};
  for (const [key, value] of Object.entries(input.headers ?? {})) {
    headers[key.toLowerCase()] = value;
  }

  let payload: Buffer | null = null;
  if (input.rawBody !== undefined) {
    payload = Buffer.isBuffer(input.rawBody) ? input.rawBody : Buffer.from(input.rawBody, "utf8");
  } else if (input.body !== undefined) {
    payload = Buffer.from(JSON.stringify(input.body), "utf8");
    if (!headers["content-type"]) {
      headers["content-type"] = "application/json";
    }
  }
  if (payload !== null && !headers["content-length"]) {
    headers["content-length"] = String(payload.byteLength);
  }
  req.headers = headers;

  const res = new http.ServerResponse(req);
  res.assignSocket(resSocket as unknown as Socket);

  const responseChunks: Buffer[] = [];
  const origWrite = res.write.bind(res);
  const origEnd = res.end.bind(res);

  res.write = ((...args: unknown[]) => {
    const chunk = args[0];
    if (chunk !== undefined && chunk !== null && typeof chunk !== "function") {
      responseChunks.push(Buffer.isBuffer(chunk) ? chunk : Buffer.from(String(chunk)));
    }
    return (origWrite as (...a: unknown[]) => boolean)(...args);
  }) as typeof res.write;

  const done = new Promise<DispatchResponse>((resolve, reject) => {
    res.on("finish", () => {
      const text = Buffer.concat(responseChunks).toString("utf8");
      const outHeaders: Record<string, string | string[] | undefined> = {};
      for (const [k, v] of Object.entries(res.getHeaders())) {
        if (typeof v === "number") outHeaders[k.toLowerCase()] = String(v);
        else outHeaders[k.toLowerCase()] = v;
      }
      let parsed: unknown = undefined;
      if (text.length > 0) {
        try {
          parsed = JSON.parse(text);
        } catch {
          parsed = text;
        }
      }
      resolve({
        status: res.statusCode,
        headers: outHeaders,
        text,
        body: parsed,
      });
    });
    res.on("error", reject);
  });

  res.end = ((...args: unknown[]) => {
    const chunk = args[0];
    if (chunk !== undefined && chunk !== null && typeof chunk !== "function") {
      responseChunks.push(Buffer.isBuffer(chunk) ? chunk : Buffer.from(String(chunk)));
    }
    return (origEnd as (...a: unknown[]) => http.ServerResponse)(...args);
  }) as typeof res.end;

  app(req, res);

  if (payload !== null && payload.byteLength > 0) {
    req.push(payload);
  }
  req.push(null);

  return done;
}
