// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { PartialCostNote } from "./index";

afterEach(cleanup);

// #4819: the response counts the runs whose cost scan failed, and the
// dashboard says what that does to its figures.
describe("PartialCostNote", () => {
  it("says nothing of a cost summed whole", () => {
    const { container } = render(<PartialCostNote count={0} />);
    expect(container.textContent).toBe("");
  });

  it("says nothing when the server does not count", () => {
    const { container } = render(<PartialCostNote />);
    expect(container.textContent).toBe("");
  });

  it("names the count and what it means for the totals", () => {
    render(<PartialCostNote count={2} />);
    const note = screen.getByRole("note");
    expect(note.textContent).toContain("Partial cost: 2 runs could not be summed");
    expect(note.textContent).toContain("so the totals may be short");
    expect(note.textContent).toContain("The server log says which, once per run.");
  });

  it("speaks of one run in the singular", () => {
    render(<PartialCostNote count={1} />);
    const note = screen.getByRole("note");
    expect(note.textContent).toContain("Partial cost: 1 run could not be summed");
    expect(note.textContent).toContain("once per run.");
  });
});
