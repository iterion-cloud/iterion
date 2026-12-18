import type { Locator, Page } from "@playwright/test";
import { expect, test } from "@playwright/test";

import { studio } from "../lib/paths";
import {
  assertTargetSize,
  scanTargetSize,
  TARGET_SIZE_FLOOR_PX,
  TARGET_SIZE_WAIVERS,
  waiverMatches,
  type TargetGeometry,
  type TargetSizeWaiver,
} from "./targetSize";

// studio-a11y.target-size — SC 2.5.8 (WCAG 2.2 AA) judged in a REAL engine.
//
// The jsdom axe net (src/__tests__/a11y) declares wcag22aa — whose only rule
// is `target-size` — and passes it outright, because without layout every
// element measures 0×0 and axe reads that as a pass (#2765). This spec is
// the other half: the same rule, in Chromium, over the shipped surfaces,
// with a verdict per surface and an explicit, justified waiver list
// (./targetSize.ts) separating a true sub-24px violation from a documented
// exception.
//
// WIRED TO THE ADVISORY, NOT THE GATE — the decided trigger (#2765, Q47a):
// the studio-e2e-advisory workflow runs this spec on its schedule and on
// workflow_dispatch; it never joins the per-PR sweep, so this file lives
// outside playwright.config.ts's testDir. Run it locally:
//
//   devbox run -- task test:a11y:target-size     # builds the binary, skips
//                                                # cleanly without chromium
//   corepack pnpm -C studio test:a11y:target-size
//
// Both need the e2e prerequisites: the iterion binary (task build — the SPA
// is embedded at build time) and the Playwright chromium
// (task test:e2e:ui:install).

interface Surface {
  /** The name waivers reference and reports lead with. */
  name: string;
  /** Where the scanner navigates. */
  path: string;
  /** What proves the surface actually rendered — a scan of a half-booted
   *  page is a verdict on nothing. */
  ready: (page: Page) => Promise<void>;
}

// The declared surface list. A surface joins only with a comment saying why
// it is here; a surface leaves by deletion, never by commenting-out.
const SURFACES: Surface[] = [
  {
    // The runs list — the studio's landing surface after Home, standing in
    // for the pre-auth login page #2765's surface wishlist leads with: the
    // login view is a CLOUD-only screen (the local server holds an implicit
    // session, and Login.tsx bounces an authenticated visitor straight into
    // the studio — the rgaa demo's scope notes already list login among the
    // cloud-only screens its sample cannot reach). No local server mode
    // renders it, so the cheap clean surface here is the seeded runs list.
    name: "runs-list",
    path: studio("/runs"),
    ready: async (page) => {
      await expect(
        page.getByRole("row").filter({ hasText: "/demo-bot/main.bot" }),
      ).toContainText("finished");
    },
  },
  {
    // The launch form — the surface #2765 names: it renders VarFieldInput's
    // bool branch (the 14px checkbox) once the Bot options disclosure is
    // open. The known finding is waivered-and-documented in
    // TARGET_SIZE_WAIVERS; deleting that waiver must fail this test.
    name: "launch-form",
    path: studio("/runs/new?file=bots/a11y-bool-vars/main.bot"),
    ready: async (page) => {
      await expect(
        page.getByRole("heading", { name: "A11y Bool Vars" }),
      ).toBeVisible();
      // bool vars are never required (src/lib/varValidation.tsx), so the
      // fixture's `flag` lands in the optional disclosure — open it.
      await page.getByRole("button", { name: /^Bot options/ }).click();
      await expect(page.locator("#var-flag")).toBeVisible();
    },
  },
];

for (const surface of SURFACES) {
  test(`${surface.name}: every target meets SC 2.5.8 or carries a documented waiver`, async ({
    page,
  }) => {
    await page.goto(surface.path);
    await surface.ready(page);
    const scan = await assertTargetSize(page, surface.name);
    // The ledger is part of the verdict: print what was waived so a green
    // run still SHOWS its exceptions.
    for (const { geometry, waiver } of scan.waived) {
      if (waiver.decision === "spacing") {
        expect(geometry.kind, geometry.selector).toBe("wcag-spacing-exception");
      }
      console.log(
        `[target-size] ${surface.name}: waived ${geometry.selector} ` +
          `(${geometry.widthPx}×${geometry.heightPx}px, ${geometry.kind}, ` +
          `decision: ${waiver.decision}) — ${waiver.justification}`,
      );
    }
  });
}

// The harness's own invariant: a spacing waiver rests on spacing:MET, so it
// can never claim an axe violation (spacing:failed).
test("a spacing waiver never covers an axe violation", () => {
  const waiver: TargetSizeWaiver = {
    surface: "runs-list",
    selector: 'title="Filter by',
    maxNodes: 2,
    decision: "spacing",
    justification: "test waiver",
  };
  const geometry: TargetGeometry = {
    selector: 'button.w-5[title="Filter by Demo Fixture"]',
    tag: "button",
    kind: "wcag-spacing-exception",
    widthPx: 20,
    heightPx: 20,
    html: "<button>",
    containers: [],
    inlineCandidate: false,
    equivalentCandidate: false,
  };
  expect(waiverMatches(waiver, geometry)).toBe(true);
  expect(waiverMatches(waiver, { ...geometry, kind: "axe-violation" })).toBe(
    false,
  );
});

// An equivalent waiver rests on the at-rest equivalent candidate unless it
// names the focused presentation (the sr-only skip link), which the at-rest
// scan cannot measure; a spacing-passing node with no candidate is not
// equivalent by default.
test("an equivalent waiver needs a candidate unless it names the focused presentation", () => {
  const waiver: TargetSizeWaiver = {
    surface: "runs-list",
    selector: "not-sr-only",
    tag: "a",
    decision: "equivalent",
    justification: "test waiver",
  };
  const geometry: TargetGeometry = {
    selector: "a.not-sr-only",
    tag: "a",
    kind: "wcag-spacing-exception",
    widthPx: 1,
    heightPx: 1,
    html: "<a>",
    containers: [],
    inlineCandidate: false,
    equivalentCandidate: false,
  };
  expect(waiverMatches(waiver, geometry)).toBe(false);
  expect(
    waiverMatches(waiver, { ...geometry, equivalentCandidate: true }),
  ).toBe(true);
  const focused: TargetSizeWaiver = { ...waiver, focusedEquivalent: true };
  expect(waiverMatches(focused, geometry)).toBe(true);
  expect(
    waiverMatches(focused, { ...geometry, kind: "axe-violation" }),
  ).toBe(false);
});

// A rounded corner can send a click to the row behind the button even
// when the bounding box is 24×24. Check the center of each corner pixel.
async function expectTargetCorners(button: Locator, action: string) {
  const hits = await button.evaluate((el, floor) => {
    const box = el.getBoundingClientRect();
    const cx = box.left + box.width / 2;
    const cy = box.top + box.height / 2;
    const inset = (floor - 1) / 2;
    const offsets = [-inset, inset];
    return offsets.flatMap((dx) =>
      offsets.map((dy) => el.contains(document.elementFromPoint(cx + dx, cy + dy))),
    );
  }, TARGET_SIZE_FLOOR_PX);
  expect.soft(hits, `${action} corner hits`).toEqual([true, true, true, true]);
}

// The floor is in CSS pixels, even with a smaller default font. A spacing
// exception would still leave part of the target outside its hit area.
for (const font of ["default", "12px"]) {
  test(`attach and filter buttons meet the floor and work with ${font} text`, async ({
    page,
  }) => {
    await page.goto(studio("/runs"));
    if (font !== "default") {
      await page.evaluate((size) => {
        document.documentElement.style.fontSize = size;
      }, font);
    }
    const table = page.getByRole("table", { name: /^Runs by state group/ });
    const filters = table.getByRole("button", { name: /^Filter by / });
    await expect(filters).toHaveCount(2);
    for (const bot of ["demo-bot", "preview-bot"]) {
      const row = table.getByRole("row").filter({ hasText: `/${bot}/main.bot` });
      const grip = row.getByRole("button", { name: /^Attach .+ to the assistant$/ });
      const filter = row.getByRole("button", { name: /^Filter by / });
      for (const button of [grip, filter]) {
        await expect(button).toBeVisible();
        const box = await button.boundingBox();
        if (!box) throw new Error(`Missing target: ${button}`);
        const { width, height } = box;
        const action = button === grip ? "attach" : "filter";
        console.log(`[target-size] ${font} ${bot} ${action} ${width}×${height} CSS px`);
        expect(width, `${bot} ${action} width`).toBeGreaterThanOrEqual(TARGET_SIZE_FLOOR_PX);
        expect(height, `${bot} ${action} height`).toBeGreaterThanOrEqual(TARGET_SIZE_FLOOR_PX);
        await expectTargetCorners(button, `${bot} ${action}`);
      }

      // Exercise the new padding at the left edge, away from each glyph.
      const position = { x: 1, y: TARGET_SIZE_FLOOR_PX / 2 };
      await expect(grip).toHaveAttribute("draggable", "true");
      await grip.click({ position });
      await expect(grip).toBeFocused();
      await page.keyboard.press("Tab");
      await expect(filter).toBeFocused();
      // The global keyboard focus outline also sets a radius on its target.
      await expectTargetCorners(filter, `${bot} focused filter`);
      await page.keyboard.press("Shift+Tab");
      await expect(grip).toBeFocused();
      await expectTargetCorners(grip, `${bot} focused attach`);
      await filter.click({ position });
      await expect(filters).toHaveCount(1);
      await expect(row).toBeVisible();
      await filter.press("Enter");
      await expect(filters).toHaveCount(2);
    }
  });
}

// Render two adjacent targets that match the table checkbox waiver except
// for their spacing. Both must still surface as real axe violations.
test("crowded checkboxes cannot use the runs list spacing waiver", async ({
  page,
}) => {
  await page.setContent(`
    <style>input { margin: 0; width: 14px; height: 14px }</style>
    <table><tr><td>
      <input type="checkbox" aria-label="First"><input type="checkbox" aria-label="Second">
    </td></tr></table>
  `);
  const scan = await scanTargetSize(page, "runs-list");
  expect(scan.findings).toHaveLength(2);
  for (const finding of scan.findings) {
    expect(finding).toMatchObject({
      kind: "axe-violation",
      tag: "input",
      widthPx: 14,
      heightPx: 14,
      containers: ["table"],
    });
  }
});

// A waiver naming a surface nobody scans is a dead claim — the same way a
// waiver matching no node is.
test("every waiver names a declared surface", () => {
  const names = new Set(SURFACES.map((s) => s.name));
  const orphans = TARGET_SIZE_WAIVERS.filter((w) => !names.has(w.surface));
  expect(orphans).toEqual([]);
});
