// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it } from "vitest";

import { AgentSkippedNotice } from "./MergeConflictView";

afterEach(cleanup);

describe("AgentSkippedNotice", () => {
  it("names each file the agent left conflicted, with its reason", () => {
    render(
      <AgentSkippedNotice
        skipped={[
          { path: "b.txt", reason: "the resolver returned no resolution for it" },
          { path: "c.txt", reason: "c.txt was not shown to the resolver" },
        ]}
      />,
    );
    const notice = screen.getByRole("status");
    expect(notice.textContent).toContain("The agent left 2 files conflicted");
    expect(notice.textContent).toContain("b.txt — the resolver returned no resolution for it");
    expect(notice.textContent).toContain("c.txt — c.txt was not shown to the resolver");
  });

  it("shows nothing when the agent left no file conflicted", () => {
    const { container } = render(<AgentSkippedNotice skipped={[]} />);
    expect(container.textContent).toBe("");
  });
});
