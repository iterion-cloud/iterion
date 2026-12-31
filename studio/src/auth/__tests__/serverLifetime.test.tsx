// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { changeMyPassword } from "@/api/auth";
import { currentActNotice, dismissNotice, leaveActContext, subscribeActNotices } from "@/api/actNotices";
import { announceActLifetime } from "@/api/credentialAct";
import { useServerInfoStore } from "@/store/serverInfo";
import { AuthProvider, useAuth } from "../AuthContext";

function State() {
  return <div>{useAuth().status}</div>;
}

afterEach(() => {
  cleanup();
  leaveActContext();
  useServerInfoStore.setState({ info: null });
  announceActLifetime(undefined);
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

it.each(["store first", "probe first", "offline"])("uses both boot observations with %s", async order => {
  const profile = { user: { id: "alice" }, session_lineage: "first", orgs: [] };
  let clock = Date.now();
  vi.spyOn(Date, "now").mockImplementation(() => clock);
  let reads = 0;
  let writes = 0;
  vi.stubGlobal("fetch", async (url: string) => {
    if (url.endsWith("/auth/me")) return Response.json(profile);
    if (url.endsWith("/server/info")) {
      reads++;
      if (order === "offline" && reads === 1) throw new TypeError("offline");
      const shorter = order === "probe first" ? reads === 1 : order === "store first" && reads === 2;
      return Response.json({ auth_required: true, credential_act_ttl_ms: shorter ? 100 : 60000 });
    }
    if (!url.endsWith("/me/password")) throw new Error("unrelated fetch");
    if (++writes === 1) {
      clock += 500;
      throw new TypeError("lost");
    }
    return Response.json({}, { status: 422 });
  });
  const unsubscribe = subscribeActNotices(() => {});
  try {
    if (order !== "probe first") await useServerInfoStore.getState().refresh();
    render(<AuthProvider><State /></AuthProvider>);
    await screen.findByText("authenticated");
    if (order === "probe first") await useServerInfoStore.getState().refresh();
    const result = changeMyPassword("one", "two").catch(() => undefined);
    await new Promise(resolve => setTimeout(resolve, 10));
    const prompt = currentActNotice();
    if (prompt) dismissNotice(prompt, true);
    await result;
    expect(writes).toBe(order === "offline" ? 2 : 1);
    expect(!!prompt).toBe(order === "offline");
  } finally {
    unsubscribe();
  }
});
