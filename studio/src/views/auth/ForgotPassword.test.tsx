// @vitest-environment jsdom
import { afterEach, expect, it } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { useServerInfoStore } from "@/store/serverInfo";
import type { ServerInfo } from "@/api/types";
import ForgotPassword from "./ForgotPassword";

const initial = useServerInfoStore.getState();
afterEach(() => {
  cleanup();
  useServerInfoStore.setState(initial);
});

it.each([true, false])("explains managed recovery before submission (email: %s)", (email_enabled) => {
  useServerInfoStore.setState({ info: { email_enabled } as ServerInfo });
  render(<ForgotPassword />);
  expect(screen.queryByText(/contact the operator/i)).not.toBeNull();
  if (email_enabled) {
    expect(screen.getByText(/enter your email to request/i)).toBeTruthy();
    expect(screen.queryByText(/we[’']ll send/i)).toBeNull();
  }
  expect(Boolean(screen.queryByLabelText("Email"))).toBe(email_enabled);
});
