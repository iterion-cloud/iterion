// @vitest-environment jsdom
// A Radix focus scope dispatches its unmount event from a setTimeout(0) it
// schedules as it unmounts, which a dialog does at cleanup, after the test.
// setup.ts lets that timer run before the next test or the end of the file.
// A timer that outlives its file fires into a torn-down jsdom: `new
// CustomEvent` is then Node's, jsdom's dispatchEvent refuses it, and Vitest
// fails the run on an unhandled error although every test passed.
import * as RD from "@radix-ui/react-dialog";
import { cleanup, render } from "@testing-library/react";
import { afterAll, afterEach, beforeAll, describe, expect, it, vi } from "vitest";

const UNMOUNT = "focusScope.autoFocusOnUnmount";
const seen: string[] = [];
const dispatch = EventTarget.prototype.dispatchEvent;

beforeAll(() => {
  EventTarget.prototype.dispatchEvent = function (this: EventTarget, event: Event) {
    if (event.type === UNMOUNT) seen.push(event.type);
    return dispatch.call(this, event);
  };
});
afterAll(() => {
  EventTarget.prototype.dispatchEvent = dispatch;
});
afterEach(cleanup);

describe("a dialog that cleanup unmounts", () => {
  it("is open until the test ends", () => {
    render(
      <RD.Root open>
        <RD.Portal>
          <RD.Content>
            <RD.Title>Title</RD.Title>
            <RD.Description>Description</RD.Description>
          </RD.Content>
        </RD.Portal>
      </RD.Root>,
    );
    expect(seen).toEqual([]);
  });

  it("has run its focus scope's unmount timer before the next test starts", () => {
    expect(seen).toEqual([UNMOUNT]);
  });
});

// A test that ends with fake timers still installed: the wait after it must
// not hang on a timer nothing advances (it would fail the hook at its timeout).
describe("a test that ends under fake timers", () => {
  afterAll(() => {
    vi.useRealTimers();
  });

  it("ends with fake timers on", () => {
    vi.useFakeTimers();
    expect(vi.isFakeTimers()).toBe(true);
  });
});
