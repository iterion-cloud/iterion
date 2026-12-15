// Vitest setup, applied to every test file (vite.config.ts `test.setupFiles`).
//
// Testing Library's async queries — findBy*, waitFor — give up after 1 s by
// default. That is a wall-clock budget, not a work budget: it is exceeded by a
// loaded machine rather than by a defect, and when it is, the failure reads
// exactly like a real one ("Unable to find role=..."). Measured on CI: one file
// out of 239 red on a 13m50s job, on a head whose only change was a markdown
// file; the same tests pass locally in ~200 ms. Reproduced by starving this
// very setting to 1 ms, which reproduces the CI error verbatim.
//
// 3 s buys 3x headroom. It must also stay well under Vitest's own per-test
// timeout, because that is a wall clock too and whichever expires first writes
// the message: Testing Library's names the element, Vitest's ("Test timed out
// in 5000ms") names nothing. vite.config.ts raises testTimeout to 15 s so that
// order holds by construction rather than by a margin a loaded runner can eat.
//
// Guarded on `document` because 134 of the 239 files run in the fast Node
// environment (vite.config.ts) — only DOM files opt into jsdom with a per-file
// `// @vitest-environment jsdom`. The import is dynamic to spare those 134
// files a module load they would never use; it is NOT a safety guard —
// @testing-library/dom builds throwing stubs behind this same predicate rather
// than failing at import.
//
// Does not govern `vi.waitFor`: Testing Library's fake-timer detection tests
// `typeof jest !== "undefined"`, always false here, so prefer Testing Library's
// own `waitFor` in DOM tests. For the same reason this setting is inert under
// `vi.useFakeTimers()`, where a Testing Library `waitFor` runs on real timers
// that the test has frozen and dies at Vitest's 5 s timeout instead.
if (typeof document !== "undefined") {
  const { configure } = await import("@testing-library/dom");
  configure({ asyncUtilTimeout: 3000 });
}

// A component that unmounts at cleanup can leave a timer behind: a Radix focus
// scope (every Dialog, Drawer, Popover) dispatches its unmount event from a
// setTimeout(0). After a file's last test nothing waits for it, and once
// Vitest has torn the jsdom environment down it fires anyway: `new
// CustomEvent` is then Node's, jsdom's dispatchEvent refuses it, and the run
// fails on an unhandled error although every test passed (#4328). One
// macrotask after each DOM test lets every timer of 0 ms scheduled before it
// run while the environment is still up. Vitest runs a file's afterEach
// hooks before this one (sequence.hooks "stack"), so it follows the file's
// own cleanup. Under fake timers it does not wait: a real wait would never
// end, and a fake timer left pending never fires on its own anyway.
// teardown.dom.test.tsx holds both.
if (typeof document !== "undefined") {
  const { afterEach, vi } = await import("vitest");
  afterEach(() =>
    vi.isFakeTimers() ? undefined : new Promise<void>((resolve) => setTimeout(resolve, 0)),
  );
}
