// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { ApiKeyView, ApiKeyInventory } from "@/api/byok";
import ApiKeysPanel from "./ApiKeys";

const authority = vi.hoisted(() => ({ manage: true }));
const api = vi.hoisted(() => ({
  listApiKeyInventory: vi.fn(), createApiKey: vi.fn(), deleteApiKey: vi.fn(), updateApiKey: vi.fn(),
}));
vi.mock("@/api/byok", () => api);
vi.mock("@/auth/AuthContext", () => ({ useAuth: () => ({ user: { id: "u1", is_super_admin: true }, orgs: [] }) }));
vi.mock("@/store/serverInfo", () => ({
  useServerInfoStore: (select: (s: { info: { mode: string } }) => unknown) => select({ info: { mode: "cloud" } }),
}));
vi.mock("@/hooks/useCanManageTeam", () => ({ useCanManageTeam: () => authority.manage }));
vi.mock("@/hooks/useConfirm", () => ({ useConfirm: () => ({ confirm: async () => true, dialog: null }) }));
beforeEach(() => { authority.manage = true; });
afterEach(() => { cleanup(); vi.clearAllMocks(); });

function keys(): ApiKeyView[] {
  const base = { scope_team_id: "team-a", is_default: false, created_at: "2026-10-21T08:00:00Z", bots: [] as string[] };
  return [
    // A gateway key: its endpoint and its repository audience are shown,
    // so the operator can verify what a key is bound to without the API.
    { ...base, id: "gw", provider: "openai_compatible", name: "pliage", last4: "7890", base_url: "https://gw.example.test", repos: ["dnum-socialgouv/aides-jeunes"] },
    // The shape a server one release behind returns (the rollback window):
    // no `repos` field at all. The list must not crash on it.
    { ...base, id: "old", provider: "anthropic", name: "legacy", last4: "1111" } as unknown as ApiKeyView,
  ];
}

type PanelProps = Parameters<typeof ApiKeysPanel>[0];

function setup(props: PanelProps = { team: { id: "team-a", name: "Team A" } }, inventory: ApiKeyInventory = { keys: keys() }) {
  api.listApiKeyInventory.mockResolvedValue(inventory);
  const client = new QueryClient({ defaultOptions: { queries: { retry: false }, mutations: { retry: false } } });
  return render(<QueryClientProvider client={client}><ApiKeysPanel {...props} /></QueryClientProvider>);
}

it("shows a gateway key's endpoint and repository audience, and survives a row without repos", async () => {
  setup();
  expect(await screen.findByText("https://gw.example.test")).toBeTruthy();
  expect(screen.getByText("repos: dnum-socialgouv/aides-jeunes")).toBeTruthy();
  expect(screen.getByText("legacy")).toBeTruthy();
});

it("says what a gateway key funds, only for that provider", async () => {
  setup();
  await screen.findByText("pliage");
  fireEvent.click(screen.getByRole("button", { name: "Add key" }));
  expect(screen.queryByText(/funds the gateway routes/)).toBeNull();
  const provider = screen.getByRole("combobox") as HTMLSelectElement;
  fireEvent.change(provider, { target: { value: "openai_compatible" } });
  expect(screen.getByText(/funds the gateway routes/)).toBeTruthy();
  expect(screen.queryByText(/no run spends it yet/)).toBeNull();
  expect(screen.getByPlaceholderText(/Gateway base URL/)).toBeTruthy();
});

// A text input followed by a password input is what a browser takes for a
// login form: it fills the saved username and password into them, and the form
// would seal the operator's password as an API key. The panel is one component
// mounted at three scopes, so each of them is opened.
it.each<[string, PanelProps]>([
  ["a team", { team: { id: "team-a", name: "Team A" } }],
  ["the current user", {}],
  ["the platform", { platform: true }],
])("keeps the browser's saved login out of the add-key form of %s", async (_scope, props) => {
  setup(props);
  await screen.findByText("pliage");
  fireEvent.click(screen.getByRole("button", { name: "Add key" }));

  expect(screen.getByPlaceholderText(/^Name/).getAttribute("autocomplete")).toBe("off");
  const secret = screen.getByPlaceholderText(/^API key/) as HTMLInputElement;
  expect(secret.type).toBe("password");
  // Not "off": a browser ignores it on a password input.
  expect(secret.getAttribute("autocomplete")).toBe("new-password");

  // A gateway key adds the base URL right above the secret, in the place a
  // browser reads as the username.
  fireEvent.change(screen.getByRole("combobox"), { target: { value: "openai_compatible" } });
  expect(screen.getByPlaceholderText(/Gateway base URL/).getAttribute("autocomplete")).toBe("off");
});


it("offers a member only the server-authorized actions on their own key", async () => {
  authority.manage = false;
  const own = keys()[0]!, peer = keys()[1]!;
  setup(undefined, { can_create: true, can_set_default: false, keys: [
    { ...own, can_update: true, can_delete: true, can_share: true, can_set_default: false },
    { ...peer, can_update: false, can_delete: false, can_share: false, can_set_default: false },
  ] });
  await screen.findByText("pliage");
  expect(screen.getByRole("button", { name: "Add key" })).toBeTruthy();
  const owned = within(screen.getByText("pliage").closest("tr")!);
  expect(owned.getByRole("button", { name: "Edit pliage" })).toBeTruthy();
  expect(owned.getByRole("button", { name: "Access to pliage" })).toBeTruthy();
  expect(owned.getByRole("button", { name: "Delete" })).toBeTruthy();
  expect(owned.queryByRole("checkbox")).toBeNull();
  expect(within(screen.getByText("legacy").closest("tr")!).queryByRole("button")).toBeNull();
});

it("honors explicit refusals even when an older session still says administrator", async () => {
  setup(undefined, { can_create: false, can_set_default: false, keys: keys().map(key => ({ ...key, can_update: false, can_delete: false, can_share: false, can_set_default: false })) });
  await screen.findByText("pliage");
  for (const name of ["Add key", /^Edit/, "Delete", /^Access/]) expect(screen.queryByRole("button", { name })).toBeNull();
});
