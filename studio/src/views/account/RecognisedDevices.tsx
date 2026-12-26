import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { errorCodeOf } from "@/api/auth";
import { Button } from "@/components/ui/Button";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { useConfirm } from "@/hooks/useConfirm";
import {
  listRememberedDevices, revokeRememberedDevice, revokeRememberedDevices,
} from "@/api/devices";

async function revoke(id: string | null) {
  await (id ? revokeRememberedDevice(id) : revokeRememberedDevices());
}

function describeDeviceError(error: unknown): string {
  switch (errorCodeOf(error)) {
    case "step_up_required": return "Confirm a fresh second-factor proof to manage recognised devices.";
    case "restricted_session": return "This action needs full access to your account.";
    default: return "The request could not be completed. Try again.";
  }
}

export default function RecognisedDevices() {
  const { confirm, dialog } = useConfirm();
  const [busy, setBusy] = useState<string | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const devices = useQuery({ queryKey: ["remembered-devices"], queryFn: () => listRememberedDevices(), retry: false });

  const act = async (id: string | null) => {
    const ok = await confirm({
      title: id ? "Revoke this device?" : "Revoke all remembered devices?",
      message: "The next sign-in from a revoked device is treated as a new device and may ask for the held-factor challenge when risk rules apply.",
      confirmLabel: id ? "Revoke device" : "Revoke all",
      confirmVariant: "danger",
    });
    if (!ok) return;
    setBusy(id ?? "all");
    setErr(null);
    try {
      await revoke(id);
      await devices.refetch();
    } catch (e) {
      setErr(describeDeviceError(e));
    } finally {
      setBusy(null);
    }
  };

  return (
    <section className="space-y-3 rounded border border-border-subtle bg-surface-1 p-4 text-sm">
      {dialog}
      <div>
        <h3 className="font-medium">Recognised devices</h3>
        <p className="mt-0.5 text-xs text-fg-subtle">
          Devices remembered after a sign-in that proved a held factor. They only feed the risk evaluation; they never replace a proof.
        </p>
      </div>
      {err && <InlineBanner tone="danger" layout="inline">{err}</InlineBanner>}
      {devices.isError ? <InlineBanner tone="danger" layout="inline">{describeDeviceError(devices.error)}</InlineBanner>
        : devices.isPending ? <p className="text-xs text-fg-muted">Loading devices…</p>
        : !devices.data.length ? <p className="text-xs text-fg-muted">No remembered devices.</p>
        : <>
          <ul className="space-y-2">
            {devices.data.map((d) => <li key={d.id} className="flex flex-wrap items-center justify-between gap-2 border-t border-border-subtle pt-2">
              <div className="min-w-0 text-xs">
                <p className="break-all text-fg-default">{d.user_agent || "Unknown client"}</p>
                <p className="text-fg-muted">Last seen {d.last_seen_at}{d.network ? " · " + d.network : ""}</p>
              </div>
              <Button size="sm" variant="danger" aria-label={"Revoke " + (d.user_agent || "device")} loading={busy === d.id} onClick={() => void act(d.id)}>Revoke</Button>
            </li>)}
          </ul>
          <Button size="sm" variant="danger" loading={busy === "all"} onClick={() => void act(null)}>Revoke all devices</Button>
        </>}
    </section>
  );
}
