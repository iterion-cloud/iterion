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
import WorkspaceEditDialog from "./EditDialog";
import {
  applyWorkspaceEdit,
  previewWorkspaceEdit,
  type WorkspaceConfiguration,
} from "@/api/botWorkspace";
vi.mock("@/auth/AuthContext", () => ({
  useAuth: () => ({ user: { id: "editor-test" } }),
}));
vi.mock("@/api/botWorkspace", () => ({
  applyWorkspaceEdit: vi.fn(),
  previewWorkspaceEdit: vi.fn(),
}));
const expected = {
  integration_id: "one",
  version: 2,
  webhook_id: "wh-one",
  webhook_version: 7,
};
const observation: WorkspaceConfiguration = {
  team_id: "t1",
  bot: "revi",
  target: "one",
  source: "webhook",
  can_manage: true,
  defaults_visible: true,
  observed_at: "now",
  settings: [
    {
      name: "mode",
      override: "old",
      value: "old",
      inherited: "parent",
      source: "installation override",
    },
  ],
  notices: [],
  edit: {
    expected,
    bots: ["revi", "converse"],
    launch_vars: { mode: "old", unrelated: "keep" },
    routing: { strict: true, overrides: [{ selector: "*", model: "kept" }] },
    pool: null,
  },
};
let n = 0;
function mount(kind: "variables" | "funding" = "variables") {
  const context = {
    team: `t-${++n}`,
    bot: "revi",
    target: "one",
    tab: "configuration" as const,
  };
  const onClose = vi.fn(),
    onSaved = vi.fn().mockResolvedValue(undefined);
  const view = render(
    <WorkspaceEditDialog
      context={context}
      data={observation}
      kind={kind}
      onClose={onClose}
      onSaved={onSaved}
    />,
  );
  return { ...view, context, onClose, onSaved };
}
beforeEach(() => {
  vi.clearAllMocks();
  vi.mocked(previewWorkspaceEdit).mockResolvedValue({
    ...observation,
    preview: true,
  });
  vi.mocked(applyWorkspaceEdit).mockResolvedValue(
    {} as Awaited<ReturnType<typeof applyWorkspaceEdit>>,
  );
});
afterEach(cleanup);
it("reviews a field edit before writing, preserving unrelated pins and exact revisions", async () => {
  const app = mount();
  fireEvent.change(screen.getByLabelText("mode"), { target: { value: "new" } });
  fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
  await screen.findByRole("button", { name: "Apply changes" });
  expect(applyWorkspaceEdit).not.toHaveBeenCalled();
  expect(previewWorkspaceEdit).toHaveBeenCalledWith(app.context, {
    expected,
    launch_vars: { mode: "new", unrelated: "keep" },
  });
  expect(screen.getByText(/revi, converse/)).toBeTruthy();
  fireEvent.click(screen.getByRole("button", { name: "Apply changes" }));
  await screen.findByRole("status");
  expect(applyWorkspaceEdit).toHaveBeenCalledWith(
    app.context.team,
    "one",
    { expected, launch_vars: { mode: "new", unrelated: "keep" } },
    false,
  );
});
it("requires an explicit removal gesture and retains the draft on stale revision", async () => {
  mount();
  fireEvent.click(screen.getAllByRole("button", { name: /^Use inherited / })[0]!);
  fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
  const apply = await screen.findByRole("button", { name: "Apply changes" });
  expect((apply as HTMLButtonElement).disabled).toBe(true);
  fireEvent.click(screen.getByRole("checkbox"));
  vi.mocked(applyWorkspaceEdit).mockRejectedValue(
    new Error("revision changed"),
  );
  fireEvent.click(apply);
  await screen.findByText(/revision changed/);
  expect(screen.getByLabelText("mode").getAttribute("placeholder")).toBe(
    "Inherited",
  );
  expect(vi.mocked(applyWorkspaceEdit).mock.calls[0]?.[3]).toBe(true);
});
it("reports pending approval without claiming applied and preserves other routing fields", async () => {
  mount("funding");
  fireEvent.change(screen.getByLabelText("Allowed providers"), {
    target: { value: "zai" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
  await screen.findByRole("button", { name: "Apply changes" });
  expect(vi.mocked(previewWorkspaceEdit).mock.calls[0]?.[1].routing).toEqual({
    strict: true,
    overrides: [{ selector: "*", model: "kept" }],
    providers: ["zai"],
  });
  vi.mocked(applyWorkspaceEdit).mockResolvedValue({
    pending_approval: true,
    approval_id: "a1",
  } as Awaited<ReturnType<typeof applyWorkspaceEdit>>);
  fireEvent.click(screen.getByRole("button", { name: "Apply changes" }));
  await screen.findByText(/Nothing has been applied yet/);
});
it("requires a new preview after changing a reviewed draft", async () => {
  mount();
  fireEvent.change(screen.getByLabelText("mode"), { target: { value: "new" } });
  fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
  await screen.findByRole("button", { name: "Apply changes" });
  fireEvent.click(screen.getByRole("button", { name: "Back to edit" }));
  fireEvent.change(screen.getByLabelText("mode"), {
    target: { value: "newer" },
  });
  expect(screen.queryByRole("button", { name: "Apply changes" })).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
  await waitFor(() => expect(previewWorkspaceEdit).toHaveBeenCalledTimes(2));
  expect(
    vi.mocked(previewWorkspaceEdit).mock.calls[1]?.[1].launch_vars?.mode,
  ).toBe("newer");
});

vi.mock("@/api/pools", () => ({
  listMyPools: async () => [],
  listOrgPools: async () => [],
}));

it("keeps separators while typing two provider IDs and reviews the parsed policy", async () => {
  mount("funding");
  const input = screen.getByLabelText("Allowed providers") as HTMLInputElement;
  for (const char of "openai, zai")
    fireEvent.change(input, { target: { value: input.value + char } });
  expect(input.value).toBe("openai, zai");
  fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
  await screen.findByRole("button", { name: "Apply changes" });
  expect(
    vi.mocked(previewWorkspaceEdit).mock.calls[0]?.[1].routing?.providers,
  ).toEqual(["openai", "zai"]);
});
it("retains a newer draft when a previous save completes after navigation", async () => {
  let release!: (v: Awaited<ReturnType<typeof applyWorkspaceEdit>>) => void;
  vi.mocked(applyWorkspaceEdit).mockImplementation(
    () =>
      new Promise((resolve) => {
        release = resolve;
      }),
  );
  const app = mount();
  const tree = () => (
    <WorkspaceEditDialog
      context={app.context}
      data={observation}
      kind="variables"
      onClose={app.onClose}
      onSaved={app.onSaved}
    />
  );
  fireEvent.change(screen.getByLabelText("mode"), {
    target: { value: "submitted" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
  fireEvent.click(await screen.findByRole("button", { name: "Apply changes" }));
  app.unmount();
  const restored = render(tree());
  fireEvent.change(screen.getByLabelText("mode"), {
    target: { value: "newer draft" },
  });
  await act(async () =>
    release({} as Awaited<ReturnType<typeof applyWorkspaceEdit>>),
  );
  restored.unmount();
  render(tree());
  expect((screen.getByLabelText("mode") as HTMLInputElement).value).toBe(
    "newer draft",
  );
});
it("edits models through role routing while preserving hidden legacy declarations", async () => {
  const data = {
    ...observation,
    model_roles: [{ selector: "revi/reviewer", label: "Review" }],
    edit: {
      ...observation.edit!,
      launch_vars: {
        ...observation.edit!.launch_vars,
        ITERION_VIBE_MODEL_CLAUDE: "legacy",
      },
    },
  };
  const context = {
    team: `roles-${++n}`,
    bot: "revi",
    target: "one",
    tab: "configuration" as const,
  };
  const app = render(
    <WorkspaceEditDialog
      context={context}
      data={data}
      kind="variables"
      onClose={() => {}}
      onSaved={async () => {}}
    />,
  );
  expect(screen.queryByLabelText("ITERION_VIBE_MODEL_CLAUDE")).toBeNull();
  fireEvent.change(screen.getByLabelText("mode"), { target: { value: "new" } });
  fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
  await screen.findByRole("button", { name: "Apply changes" });
  expect(
    vi.mocked(previewWorkspaceEdit).mock.calls[0]?.[1].launch_vars
      ?.ITERION_VIBE_MODEL_CLAUDE,
  ).toBe("legacy");
  app.unmount();
  render(
    <WorkspaceEditDialog
      context={context}
      data={data}
      kind="funding"
      onClose={() => {}}
      onSaved={async () => {}}
    />,
  );
  fireEvent.change(screen.getByLabelText("Model · Review"), {
    target: { value: "deepseek-v4.1-flash" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
  await screen.findByRole("button", { name: "Apply changes" });
  const proposal = vi.mocked(previewWorkspaceEdit).mock.calls.slice(-1)[0]?.[1];
  expect(proposal?.launch_vars).toBeUndefined();
  expect(proposal?.routing?.overrides).toEqual([
    { selector: "*", model: "kept" },
    { selector: "revi/reviewer", model: "deepseek-v4.1-flash" },
  ]);
  expect(screen.queryByText(/ITERION_VIBE/)).toBeNull();
});

it("preserves disjoint cells and ordering when editing a role, and restricts supervisor fields", async () => {
  const overrides = [
    { selector: "revi/reviewer", effort: "high" },
    { selector: "revi/reviewer", model: "kept-model", provider: "openai" },
    { selector: "*", model: "fallback" },
  ];
  const data = {
    ...observation,
    model_roles: [
      { selector: "revi/reviewer", label: "Review" },
      { selector: "revi/supervisor:pacer", label: "Review supervisor" },
    ],
    edit: { ...observation.edit!, routing: { overrides } },
  };
  render(
    <WorkspaceEditDialog
      context={{
        team: `split-${++n}`,
        bot: "revi",
        target: "one",
        tab: "configuration",
      }}
      data={data}
      kind="funding"
      onClose={() => {}}
      onSaved={async () => {}}
    />,
  );
  expect(
    (screen.getByLabelText("Model · Review") as HTMLInputElement).value,
  ).toBe("kept-model");
  expect(screen.queryByLabelText("Provider · Review supervisor")).toBeNull();
  expect(
    screen.queryByLabelText("Reasoning effort · Review supervisor"),
  ).toBeNull();
  fireEvent.change(screen.getByLabelText("Reasoning effort · Review"), {
    target: { value: "low" },
  });
  fireEvent.click(screen.getByRole("button", { name: "Review changes" }));
  await screen.findByRole("button", { name: "Apply changes" });
  expect(
    vi.mocked(previewWorkspaceEdit).mock.calls[0]?.[1].routing?.overrides,
  ).toEqual([
    { selector: "revi/reviewer", effort: "low" },
    ...overrides.slice(1),
  ]);
});
