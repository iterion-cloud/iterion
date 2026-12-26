// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";

import { KeycloakSection } from "./KeycloakSection";

afterEach(cleanup);

it("keeps saved login details out of both OIDC client forms", () => {
  render(
    <KeycloakSection
      teamID="t1"
      canManage
      rows={[{
        id: "p1",
        tenant_id: "t1",
        kind: "oidc",
        enabled: true,
        created_at: "2026-10-01T10:00:00Z",
        updated_at: "2026-10-01T10:00:00Z",
      }]}
      onChange={vi.fn()}
      onError={vi.fn()}
    />,
  );
  fireEvent.click(screen.getByRole("button", { name: "Edit" }));
  const hints = (label: string) =>
    screen.getAllByLabelText(label).map((field) => field.getAttribute("autocomplete"));
  expect(hints("Client ID")).toEqual(["off", "off"]);
  expect(hints("Client secret")).toEqual(["new-password", "new-password"]);
});
