import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { useSearch } from "wouter";

import { approveAgoraDevice, listAgoraDevices } from "@/api/agora";
import { useAuth } from "@/auth/AuthContext";
import { Button } from "@/components/ui/Button";
import { CopyButton } from "@/components/ui/CopyButton";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Input } from "@/components/ui/Input";
import { Select } from "@/components/ui/Select";
import { Spinner } from "@/components/ui/Spinner";
import { errorMessage } from "@/lib/errorHints";
import { formatDateTime } from "@/lib/format";

// AgoraAuthPage is the browser half of an Agora client's sign-in (ADR-194):
// the signed-in person picks an organisation and approves, and the page hands
// the client a one-time code, by redirect to its loopback listener or on
// screen when it runs on another machine. Standalone (no AppShell).
//
// The code is bound to the client's PKCE challenge: without the verifier,
// which never leaves the client, it opens nothing. The token itself never
// reaches the browser.
//
// Query: code_challenge (S256), label or device (a renewal), and optionally
// redirect_uri with state.
export default function AgoraAuthPage() {
  const params = new URLSearchParams(useSearch());
  const challenge = params.get("code_challenge") ?? "";
  const method = params.get("code_challenge_method") ?? "S256";
  const deviceID = params.get("device") ?? "";
  const redirectURI = params.get("redirect_uri");
  const state = params.get("state");
  const { user } = useAuth();

  const query = useQuery({ queryKey: ["agora-devices"], queryFn: listAgoraDevices });
  const renewed = deviceID ? query.data?.devices.find((d) => d.id === deviceID) : undefined;
  const organizations = (query.data?.organizations ?? []).filter((o) => !renewed || o.id === renewed.org_id);

  const [picked, setPicked] = useState("");
  const orgID = picked || (organizations.length === 1 ? organizations[0]!.id : "");
  const [typed, setTyped] = useState<string | null>(null);
  const label = typed ?? params.get("label") ?? "";
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const [shown, setShown] = useState<{ code: string; expires_at: string } | null>(null);
  const [cancelled, setCancelled] = useState(false);

  const invalid = !challenge || method !== "S256" || (redirectURI !== null && !isLoopback(redirectURI));

  const finish = (extra: Record<string, string>) => {
    const u = new URL(redirectURI!);
    // The client's own query must not answer in place of this page.
    for (const k of ["code", "error"]) u.searchParams.delete(k);
    for (const [k, v] of Object.entries(extra)) u.searchParams.set(k, v);
    if (state) u.searchParams.set("state", state);
    window.location.replace(u.toString());
  };

  const approve = async () => {
    setBusy(true);
    setError(null);
    try {
      const answer = await approveAgoraDevice({
        org_id: orgID,
        code_challenge: challenge,
        ...(deviceID ? { device_id: deviceID } : { label: label.trim() }),
      });
      if (redirectURI === null) {
        setShown(answer);
        setBusy(false);
      } else {
        finish({ code: answer.code });
      }
    } catch (e) {
      setError(errorMessage(e));
      setBusy(false);
    }
  };

  const cancel = () => {
    if (redirectURI === null) setCancelled(true);
    else finish({ error: "access_denied" });
  };

  const body = () => {
    if (invalid) {
      return (
        <InlineBanner tone="danger" layout="inline">
          Invalid request. Start again from your Agora client.
        </InlineBanner>
      );
    }
    if (cancelled) {
      return <p className="text-sm text-fg-muted">Nothing was granted. You can close this page.</p>;
    }
    if (shown) {
      return (
        <>
          <p className="text-sm text-fg-muted">
            Paste this code into the Agora client you started. It works once, until{" "}
            {formatDateTime(shown.expires_at)}.
          </p>
          <div className="flex items-center gap-2 bg-surface-0 border border-border-subtle rounded p-2 font-mono text-xs break-all">
            <span className="flex-1">{shown.code}</span>
            <CopyButton value={shown.code} variant="icon" />
          </div>
          <InlineBanner tone="warning" layout="inline">
            Give this code to nobody. Whoever asks you for it is asking for access to Agora in your name.
          </InlineBanner>
        </>
      );
    }
    if (query.isPending) return <Spinner size="sm" label="Loading your organisations" />;
    if (query.error) {
      return (
        <InlineBanner tone="danger" layout="inline">
          {errorMessage(query.error)}
        </InlineBanner>
      );
    }
    if (deviceID && !renewed) {
      return (
        <InlineBanner tone="danger" layout="inline">
          This device is not one of yours, or it is revoked. Start again from your Agora client as a new device.
        </InlineBanner>
      );
    }
    if (organizations.length === 0) {
      return (
        <InlineBanner tone="warning" layout="inline">
          Agora is not enabled for any of your organisations. An organisation administrator can enable it under
          Governance.
        </InlineBanner>
      );
    }
    return (
      <>
        <p className="text-sm text-fg-muted">
          {renewed ? (
            <>
              An Agora client asks for a new token for your device <strong>{renewed.label}</strong>. Its current token
              stops working.
            </>
          ) : (
            <>An Agora client asks to act for you as a new device.</>
          )}{" "}
          It gets access to Agora in the organisation you pick{user?.email ? `, as ${user.email}` : ""}, and to nothing
          else in iterion.
        </p>
        <InlineBanner tone="warning" layout="inline">
          Approve only if you started this sign-in yourself, just now.
        </InlineBanner>
        <label className="block text-sm">
          <div className="text-xs text-fg-muted mb-1">Organisation</div>
          <Select value={orgID} onChange={(e) => setPicked(e.target.value)}>
            <option value="">Pick an organisation</option>
            {organizations.map((o) => (
              <option key={o.id} value={o.id}>
                {o.name}
              </option>
            ))}
          </Select>
        </label>
        {!renewed && (
          <label className="block text-sm">
            <div className="text-xs text-fg-muted mb-1">Device name</div>
            <Input value={label} maxLength={80} onChange={(e) => setTyped(e.target.value)} />
          </label>
        )}
        {error && (
          <InlineBanner tone="danger" layout="inline">
            {error}
          </InlineBanner>
        )}
        <div className="flex gap-2">
          <Button
            variant="primary"
            loading={busy}
            disabled={!orgID || (!renewed && !label.trim())}
            onClick={() => void approve()}
          >
            Approve
          </Button>
          <Button variant="ghost" disabled={busy} onClick={cancel}>
            Cancel
          </Button>
        </div>
        <p className="text-caption text-fg-subtle">
          You can revoke this device any time from Account → Access tokens.
        </p>
      </>
    );
  };

  return (
    <div className="min-h-screen flex items-center justify-center bg-surface-0 p-4">
      <div className="w-full max-w-md bg-surface-1 border border-border-subtle rounded-[var(--radius-lg)] p-6 space-y-4 shadow-[var(--shadow-lg)]">
        <h1 className="text-headline font-semibold">{deviceID ? "Renew an Agora device" : "Approve an Agora device"}</h1>
        {body()}
      </div>
    </div>
  );
}

// isLoopback accepts the one shape a client's own listener has: plain http on
// a loopback host with a port, and nothing that would send the code elsewhere.
export function isLoopback(uri: string): boolean {
  try {
    const u = new URL(uri);
    return (
      u.protocol === "http:" &&
      ["127.0.0.1", "[::1]", "localhost"].includes(u.hostname) &&
      u.port !== "" &&
      u.username === "" &&
      u.password === "" &&
      u.hash === ""
    );
  } catch {
    return false;
  }
}
