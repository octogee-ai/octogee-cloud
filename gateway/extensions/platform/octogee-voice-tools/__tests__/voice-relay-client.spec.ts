import { once } from "node:events";
import type { AddressInfo } from "node:net";
import { afterEach, describe, expect, it, vi } from "vitest";
import { WebSocketServer } from "ws";
import { createVoiceRelayClient } from "../voice-relay-client.js";

function streamOf(chunks: Buffer[]): Response {
  const body = new ReadableStream<Uint8Array>({
    start(controller) {
      for (const chunk of chunks) controller.enqueue(new Uint8Array(chunk));
      controller.close();
    },
  });
  return new Response(body, { status: 200, headers: { "content-type": "audio/pcm", "x-voice-sample-rate": "24000" } });
}

describe("voice relay client — tts", () => {
  it("re-frames the relay's byte stream into whole PCM16 samples no matter where the network splits it", async () => {
    const pcm = Buffer.alloc(2 * 1001);
    for (let i = 0; i < 1001; i++) pcm.writeInt16LE(((i * 7919) % 65536) - 32768, i * 2);
    const splits = [pcm.subarray(0, 1), pcm.subarray(1, 300), pcm.subarray(300, 301), pcm.subarray(301, 1503), pcm.subarray(1503)];
    const fetchImpl = vi.fn(async () => streamOf(splits));
    const client = createVoiceRelayClient({ baseUrl: "https://relay.local", gatewayId: "gw-mom", tokenPath: "/nonexistent/token", fetchImpl });
    const frames: Buffer[] = [];
    for await (const frame of client.tts({ text: "hello" })) frames.push(frame);
    for (const frame of frames) expect(frame.length % 2).toBe(0);
    expect(frames.length).toBeGreaterThan(1);
    expect(Buffer.concat(frames).equals(pcm)).toBe(true);
    const init = (fetchImpl.mock.calls[0] as unknown as [string, RequestInit])[1];
    expect(JSON.parse(String(init.body))).toMatchObject({ gatewayId: "gw-mom", text: "hello" });
  });

  it("surfaces relay refusals with the status and body", async () => {
    const fetchImpl = vi.fn(async () => new Response(JSON.stringify({ error: "too_many_tts_requests" }), { status: 429 }));
    const client = createVoiceRelayClient({ baseUrl: "https://relay.local", gatewayId: "gw-mom", tokenPath: "/nonexistent/token", fetchImpl });
    const drain = async () => {
      const seen: Buffer[] = [];
      for await (const chunk of client.tts({ text: "hello" })) seen.push(chunk);
      return seen;
    };
    await expect(drain()).rejects.toMatchObject({ name: "VoiceRelayError", status: 429, message: expect.stringContaining("too_many_tts_requests") });
  });

  it("cancels the relay's response when playback stops early", async () => {
    const cancel = vi.fn();
    const body = new ReadableStream<Uint8Array>({ pull: (controller) => controller.enqueue(new Uint8Array(480)), cancel });
    const client = createVoiceRelayClient({ baseUrl: "https://relay.local", gatewayId: "gw-mom", tokenPath: "/nonexistent/token", fetchImpl: async () => new Response(body) });
    for await (const frame of client.tts({ text: "hello" })) {
      expect(frame.length).toBe(480);
      break;
    }
    expect(cancel).toHaveBeenCalledOnce();
  });
});

describe("voice relay client — stt", () => {
  afterEach(() => { vi.useRealTimers(); });

  it("closes the connection after the final transcript when the relay leaves it open", async () => {
    const relay = new WebSocketServer({ host: "127.0.0.1", port: 0 });
    try {
      await once(relay, "listening");
      const closed = vi.fn();
      relay.on("connection", (socket) => {
        socket.on("close", closed);
        socket.send(JSON.stringify({ type: "final", text: "good morning" }));
      });
      const onFinal = vi.fn();
      const onError = vi.fn();
      const { port } = relay.address() as AddressInfo;
      createVoiceRelayClient({ baseUrl: `http://127.0.0.1:${port}`, gatewayId: "gw-mom", tokenPath: "/nonexistent/token" }).openStt({ onFinal, onError });
      await vi.waitFor(() => expect(closed).toHaveBeenCalledOnce(), { timeout: 1_000 });
      expect(onFinal).toHaveBeenCalledExactlyOnceWith("good morning");
      expect(onError).not.toHaveBeenCalled();
    } finally {
      for (const socket of relay.clients) socket.terminate();
      relay.close();
    }
  }, 2_000);

  it("reports a connection that cannot be created and stops waiting for it", async () => {
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    const error = await new Promise<Error>((resolve) => {
      createVoiceRelayClient({ baseUrl: "http://not a host", gatewayId: "gw-mom", tokenPath: "/nonexistent/token" }).openStt({ onError: resolve });
    });
    expect(error.message).toContain("Invalid URL");
    expect(vi.getTimerCount()).toBe(0);
  }, 2_000);
});
