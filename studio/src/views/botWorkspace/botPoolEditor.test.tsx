// @vitest-environment jsdom
import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import BotPoolEditor from "./BotPoolEditor";
import {
  getBotPoolAttachment,
  putBotPoolAttachment,
  deleteBotPoolAttachment,
  type PoolAttachment,
} from "@/api/pools";
vi.mock("@/auth/AuthContext", () => ({
  useAuth: () => ({ user: { id: "pool-editor-test" } }),
}));
vi.mock("@/api/pools", () => ({
  listMyPools: async () => [],
  listOrgPools: async () => [],
  getBotPoolAttachment: vi.fn(),
  putBotPoolAttachment: vi.fn(),
  deleteBotPoolAttachment: vi.fn(),
}));
const base: PoolAttachment = {
  scope_id: "bot:t1:vigie",
  attached: false,
  pool_id: "",
  enabled: false,
  strategy: {},
  limits: {},
};
let n = 0;
function mount(canManage = true) {
  const context = {
    team: `t-${++n}`,
    bot: "vigie",
    target: "none",
    tab: "configuration" as const,
  };
  return {
    context,
    ...render(
      <QueryClientProvider
        client={
          new QueryClient({ defaultOptions: { queries: { retry: false } } })
        }
      >
        <BotPoolEditor context={context} canManage={canManage} />
      </QueryClientProvider>,
    ),
  };
}
beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(getBotPoolAttachment).mockResolvedValue(base);
  vi.mocked(putBotPoolAttachment).mockResolvedValue({
    ...base,
    attached: true,
    pool_id: "pool-1",
    enabled: true,
  });
});
afterEach(cleanup);
it("creates bot-wide funding without a repository and with an absent-state precondition", async () => {
  const app = mount();
  fireEvent.click(
    await screen.findByRole("button", { name: "Edit bot funding" }),
  );
  fireEvent.change(screen.getByLabelText("Shared funding pool"), {
    target: { value: "attach" },
  });
  fireEvent.change(screen.getByLabelText("Pool ID"), {
    target: { value: "pool-1" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
  expect(putBotPoolAttachment).not.toHaveBeenCalled();
  expect(screen.getByText(/including any repository contexts/)).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Apply changes" }));
  await screen.findByText(/Bot funding attachment saved/);
  expect(putBotPoolAttachment).toHaveBeenCalledWith(
    app.context.team,
    "vigie",
    expect.objectContaining({ pool_id: "pool-1", expected_absent: true }),
  );
});
it("preserves strategy and limits and passes the existing revision", async () => {
  const initial = {
    ...base,
    attached: true,
    pool_id: "before",
    enabled: true,
    updated_at: "2026-12-01T10:00:00Z",
    strategy: { mode: "least_consumed", margin_pct: 75 },
    limits: { max_usd_per_day: 3, max_runs_per_day: 5 },
  };
  vi.mocked(getBotPoolAttachment).mockResolvedValue(initial);
  mount();
  fireEvent.click(
    await screen.findByRole("button", { name: "Edit bot funding" }),
  );
  fireEvent.change(screen.getByLabelText("Shared funding pool"), {
    target: { value: "inherit" },
  });
  fireEvent.change(screen.getByLabelText("Shared funding pool"), {
    target: { value: "attach" },
  });
  fireEvent.change(screen.getByLabelText("Pool ID"), {
    target: { value: "after" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
  // Only the pool changed: the preserved strategy must not appear as a removal.
  expect(screen.getAllByText("After:")).toHaveLength(1);
  expect(screen.getByText("After:").parentElement?.textContent).toContain(
    "after",
  );
  expect(screen.queryByText("Strategy")).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Apply changes" }));
  await waitFor(() =>
    expect(putBotPoolAttachment).toHaveBeenCalledWith(
      expect.any(String),
      "vigie",
      expect.objectContaining({
        pool_id: "after",
        expected_updated_at: initial.updated_at,
        mode: "least_consumed",
        margin_pct: 75,
        max_usd_per_day: 3,
        max_runs_per_day: 5,
      }),
    ),
  );
});
it("does not offer writes to a viewer", async () => {
  mount(false);
  await screen.findByText(/Bot-wide shared pool: Inherited/);
  expect(screen.queryByRole("button", { name: "Edit bot funding" })).toBeNull();
});
it("removes only the bot attachment with its saved revision", async () => {
  vi.mocked(getBotPoolAttachment).mockResolvedValue({
    ...base,
    attached: true,
    pool_id: "one",
    enabled: true,
    updated_at: "rev",
  });
  mount();
  fireEvent.click(
    await screen.findByRole("button", { name: "Edit bot funding" }),
  );
  fireEvent.change(screen.getByLabelText("Shared funding pool"), {
    target: { value: "inherit" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
  fireEvent.click(screen.getByRole("button", { name: "Apply changes" }));
  await waitFor(() =>
    expect(deleteBotPoolAttachment).toHaveBeenCalledWith(
      expect.any(String),
      "vigie",
      "rev",
    ),
  );
});

it("keeps a newer bot funding draft after a previous save completes", async () => {
  let release!: (v: PoolAttachment) => void;
  vi.mocked(getBotPoolAttachment).mockResolvedValue({
    ...base,
    attached: true,
    enabled: true,
    pool_id: "original",
    updated_at: "revision",
  });
  vi.mocked(putBotPoolAttachment).mockImplementation(
    () =>
      new Promise((resolve) => {
        release = resolve;
      }),
  );
  const app = mount();
  const tree = () => (
    <QueryClientProvider
      client={
        new QueryClient({ defaultOptions: { queries: { retry: false } } })
      }
    >
      <BotPoolEditor context={app.context} canManage />
    </QueryClientProvider>
  );
  fireEvent.click(
    await screen.findByRole("button", { name: "Edit bot funding" }),
  );
  fireEvent.change(screen.getByLabelText("Pool ID"), {
    target: { value: "submitted" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
  fireEvent.click(screen.getByRole("button", { name: "Apply changes" }));
  app.unmount();
  const restored = render(tree());
  fireEvent.click(
    await screen.findByRole("button", { name: "Edit bot funding" }),
  );
  fireEvent.change(screen.getByLabelText("Pool ID"), {
    target: { value: "newer draft" },
  });
  await act(async () => release(base));
  restored.unmount();
  render(tree());
  fireEvent.click(
    await screen.findByRole("button", { name: "Edit bot funding" }),
  );
  expect((screen.getByLabelText("Pool ID") as HTMLInputElement).value).toBe(
    "newer draft",
  );
});
