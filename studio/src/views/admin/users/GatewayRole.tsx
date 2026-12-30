import { Checkbox } from "@/components/ui/Checkbox";
import type { Confirmer } from "@/hooks/useConfirm";
import { useServerInfoStore } from "@/store/serverInfo";
import type { AdminUserDetail } from "@/api/admin";
import { setGatewayAdmin } from "@/api/llmGatewayPlatform";

/**
 * GatewayRole gives and takes the role that administers the LLM gateway, and
 * nothing else: everywhere, or over one organization of the account.
 */
export function GatewayRole({
  detail,
  busy,
  run,
  confirm,
}: {
  detail: AdminUserDetail;
  busy: boolean;
  run: (fn: () => Promise<unknown>) => Promise<unknown>;
  confirm: Confirmer;
}) {
  const served = useServerInfoStore((s) => s.info?.llm_gateway_enabled === true);
  if (!served) return null;
  const { user, orgs } = detail;

  const change = async (on: boolean, where: string, org?: string) => {
    const sure = !on || await confirm({
      title: `Make ${user.email} an administrator of the LLM gateway?`,
      message: `They decide what ${where} may spend on it.`,
      confirmLabel: "Give the role",
    });
    if (sure) await run(() => setGatewayAdmin(user.id, on, org));
  };

  return (
    <section className="mb-5 space-y-2">
      <h3 className="font-medium">LLM gateway</h3>
      {user.is_super_admin && (
        <p className="text-caption text-fg-subtle">A super-admin administers all of it, with or without this role.</p>
      )}
      <div className="flex flex-col gap-2">
        <Checkbox
          label="Administers the whole gateway: every budget, the providers and the models"
          checked={!!user.gateway_admin}
          disabled={busy}
          onChange={(e) => void change(e.target.checked, "every organization")}
        />
        {orgs.map((o) => {
          const name = o.org_name || o.org_id;
          return (
            <Checkbox
              key={o.org_id}
              label={`Shares the budget of ${name} between its teams`}
              checked={!!o.gateway_admin}
              disabled={busy}
              onChange={(e) => void change(e.target.checked, `each team of ${name}`, o.org_id)}
            />
          );
        })}
      </div>
    </section>
  );
}
