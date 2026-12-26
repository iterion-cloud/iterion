import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";

import { type AgoraDevice, listAgoraDevices, revokeAgoraDevice } from "@/api/agora";
import ConfirmDialog from "@/components/shared/ConfirmDialog";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { EmptyState } from "@/components/ui/EmptyState";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Table, THead, Th, TBody, Tr, Td, TableSkeleton } from "@/components/ui/Table";
import { useAsyncAction } from "@/hooks/useAsyncAction";
import { errorMessage } from "@/lib/errorHints";
import { formatDateTime } from "@/lib/format";

// AgoraDevicesPanel lists the devices the account approved for Agora, with
// their last use, and revokes them. A device is approved from its client, on
// the /agora-auth page.
export default function AgoraDevicesPanel() {
  const queryClient = useQueryClient();
  const query = useQuery({ queryKey: ["agora-devices"], queryFn: listAgoraDevices });
  const [revoking, setRevoking] = useState<AgoraDevice | null>(null);
  const { busy, error, run } = useAsyncAction();
  const orgNames = new Map(query.data?.organizations.map((o) => [o.id, o.name]));

  const revoke = async () => {
    if (!revoking) return;
    await run(async () => {
      await revokeAgoraDevice(revoking.id);
      await queryClient.invalidateQueries({ queryKey: ["agora-devices"] });
    });
    setRevoking(null);
  };

  const err = error ?? (query.error ? errorMessage(query.error) : null);

  return (
    <section className="space-y-3">
      <div>
        <h2 className="text-lg font-semibold">Agora devices</h2>
        <p className="text-xs text-fg-subtle mt-0.5">
          Each device reaches Agora in one organisation, and nothing else in iterion.
        </p>
      </div>
      {err && (
        <InlineBanner tone="danger" layout="inline">
          {err}
        </InlineBanner>
      )}
      {query.isPending ? (
        <TableSkeleton rows={2} cols={6} />
      ) : !query.data ? null : query.data.devices.length === 0 ? (
        <EmptyState message="No devices yet. Sign in from an Agora client to add one." />
      ) : (
        <Table caption="Agora devices">
          <THead>
            <Th>Device</Th>
            <Th>Organisation</Th>
            <Th>Status</Th>
            <Th>Approved</Th>
            <Th>Expires</Th>
            <Th>Last used</Th>
            <Th align="right">Actions</Th>
          </THead>
          <TBody>
            {query.data.devices.map((d) => (
              <Tr key={d.id}>
                <Td>
                  {d.label}
                  <div className="font-mono text-caption text-fg-subtle">{d.id}</div>
                </Td>
                <Td className="text-xs text-fg-muted">{orgNames.get(d.org_id) ?? d.org_id}</Td>
                <Td>
                  <Badge variant={d.active ? "success" : "neutral"}>{d.active ? "active" : "inactive"}</Badge>
                </Td>
                <Td className="text-xs text-fg-muted">{formatDateTime(d.issued_at)}</Td>
                <Td className="text-xs text-fg-muted">{d.expires_at ? formatDateTime(d.expires_at) : "never"}</Td>
                <Td className="text-xs text-fg-muted">{d.last_used_at ? formatDateTime(d.last_used_at) : "never"}</Td>
                <Td align="right">
                  <Button
                    size="sm"
                    variant="ghost"
                    className="text-danger"
                    aria-label={`Revoke ${d.label}`}
                    onClick={() => setRevoking(d)}
                  >
                    Revoke
                  </Button>
                </Td>
              </Tr>
            ))}
          </TBody>
        </Table>
      )}
      <ConfirmDialog
        open={revoking !== null}
        title={`Revoke ${revoking?.label ?? ""}?`}
        message="The device loses access to Agora at its next request, for good. It can come back only as a new device."
        confirmLabel="Revoke"
        confirmVariant="danger"
        busy={busy}
        onConfirm={() => void revoke()}
        onCancel={() => setRevoking(null)}
      />
    </section>
  );
}
