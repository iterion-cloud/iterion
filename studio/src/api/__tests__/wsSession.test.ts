import { afterEach, expect, it, vi } from "vitest";
import { buildWsUrl } from "@/lib/wsUrl";
import { fileWatcher } from "../ws";

vi.mock("@/lib/wsUrl", () => ({ buildWsUrl: vi.fn() }));

class Socket {
  static opened: Socket[] = [];
  onmessage: ((ev: { data: string }) => void) | null = null;
  onclose: (() => void) | null = null;
  close = vi.fn();
  constructor(public url: string) { Socket.opened.push(this); }
}

afterEach(() => {
  fileWatcher.disconnect();
  Socket.opened.length = 0;
  vi.unstubAllGlobals();
  vi.useRealTimers();
});

it("discards a ticket resolved for a prior root, stops idle delivery and dials the new session", async () => {
  vi.stubGlobal("WebSocket", Socket);
  vi.useFakeTimers();
  let resolve!: (url: string) => void;
  vi.mocked(buildWsUrl).mockReturnValueOnce(new Promise<string>(done => { resolve = done; }))
    .mockResolvedValueOnce("second").mockResolvedValueOnce("third");
  fileWatcher.connect();
  fileWatcher.disconnect();
  fileWatcher.connect();
  resolve("first");
  await vi.advanceTimersByTimeAsync(0);
  expect(Socket.opened.map(s => s.url)).toEqual(["second"]);
  const idle = Socket.opened[0];
  if (!idle) throw new Error("Expected an open socket");
  fileWatcher.disconnect();
  expect(idle.close).toHaveBeenCalledOnce();
  expect(idle.onmessage).toBeNull();
  expect(idle.onclose).toBeNull();
  fileWatcher.connect();
  await vi.advanceTimersByTimeAsync(30_000);
  expect(Socket.opened.map(s => s.url)).toEqual(["second", "third"]);
});
