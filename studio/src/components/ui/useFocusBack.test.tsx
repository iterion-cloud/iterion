// @vitest-environment jsdom
import { useState } from "react";
import { afterEach, describe, expect, it } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";

import { Dialog } from "./Dialog";
import { Drawer } from "./Drawer";

afterEach(cleanup);

function Page({ Of, field = false }: { Of: typeof Dialog | typeof Drawer; field?: boolean }) {
  const [open, setOpen] = useState(false);
  return (
    <>
      <button type="button" onClick={() => setOpen(true)}>Open</button>
      <Of open={open} onOpenChange={setOpen} title="A form">
        {field && <input aria-label="Field" autoFocus />}
        <button type="button">Inside</button>
      </Of>
    </>
  );
}

async function openAndClose(node: Parameters<typeof render>[0]) {
  render(node);
  const button = screen.getByRole("button", { name: "Open" });
  button.focus();
  fireEvent.click(button);
  const dialog = await screen.findByRole("dialog");
  await waitFor(() => expect(dialog.contains(document.activeElement)).toBe(true));
  fireEvent.keyDown(dialog, { key: "Escape" });
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  return button;
}

describe("a dialog that closes", () => {
  it.each([["Dialog", Dialog], ["Drawer", Drawer]])("gives the focus back to what opened it: %s", async (_, Of) => {
    const button = await openAndClose(<Page Of={Of} />);
    await waitFor(() => expect(document.activeElement).toBe(button));
  });

  it("gives it back when a field of its own took it at once", async () => {
    const button = await openAndClose(<Page Of={Dialog} field />);
    await waitFor(() => expect(document.activeElement).toBe(button));
  });
});
