import { useId, useState, type FormEvent } from "react";

import { Button } from "@/components/ui/Button";
import { Drawer } from "@/components/ui/Drawer";
import { FieldLabel } from "@/components/ui/FieldLabel";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Input } from "@/components/ui/Input";
import { RadioGroup } from "@/components/ui/RadioGroup";
import { Select } from "@/components/ui/Select";
import { useAuth } from "@/auth/AuthContext";
import { createGatewayKey, creationOf, spendCreation, type GatewayIssued, type GatewayMember, type NewGatewayKey } from "@/api/llmGateway";

import { personName } from "./budget";
import { expiresAt, type Expiry } from "./expiry";
import { ExpiryField } from "./ExpiryField";
import { LimitFields } from "./LimitFields";
import { NO_LIMITS, readLimits } from "./limits";
import { useGatewayWrite } from "./useGatewayWrite";

type Owner = "team" | "member" | "bot";

/**
 * CreateKeyDrawer issues a key. From the page of a team, an administrator says who
 * uses it and limits it. From their account, somebody creates their own, which is
 * said too: the server gives the key of an administrator to the team otherwise.
 */
export function CreateKeyDrawer({
  team,
  by,
  onIssued,
  onClose,
}: {
  team: string;
  by: { self: string } | { members: GatewayMember[]; offered: string[] };
  onIssued: (issued: GatewayIssued) => void;
  onClose: () => void;
}) {
  const id = useId();
  const admin = "members" in by ? by : undefined;
  const { user } = useAuth();
  const [name, setName] = useState("");
  const [owner, setOwner] = useState<Owner>("team");
  const [member, setMember] = useState("");
  const [bot, setBot] = useState("");
  const [expiry, setExpiry] = useState<Expiry>("");
  const [draft, setDraft] = useState(NO_LIMITS);
  const [invalid, setInvalid] = useState<string | null>(null);
  const { busy, failure, run, clear } = useGatewayWrite();
  // What the last try asked for, by whom.
  const [asked, setAsked] = useState("");

  const read = (): Omit<NewGatewayKey, "request"> | string => {
    const body: Omit<NewGatewayKey, "request"> = { name: name.trim() };
    if (!body.name) return "Give the key a name, to find it again.";
    const expires = expiresAt(expiry);
    if (expires === null) return "Choose the last day the key works.";
    if (expires) body.expires_at = expires;
    if ("self" in by) return { ...body, member: by.self };
    if (owner === "member") {
      if (!member) return "Choose the member who uses the key.";
      body.member = member;
    }
    if (owner === "bot") {
      if (!bot.trim()) return "Write the name of the bot that uses the key.";
      body.bot = bot.trim();
    }
    const limits = readLimits(draft);
    return "error" in limits ? limits.error : { ...body, ...limits };
  };

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const body = read();
    setInvalid(typeof body === "string" ? body : null);
    if (typeof body === "string") return;
    // The days, not the instant: "in 30 days" is another one at each try.
    const asks = JSON.stringify([user?.id, team, { ...body, expires_at: expiry }]);
    setAsked(asks);
    const issued = await run(() => createGatewayKey(team, { ...body, request: creationOf(asks) }));
    if (!issued) return;
    spendCreation(asks);
    onIssued(issued);
  };

  // The request was used: what is submitted next is another key.
  const used = failure?.code === "gateway_key_exists";

  return (
    <Drawer
      open
      onOpenChange={(v) => { if (!v) onClose(); }}
      title="New key"
      description={admin ? "The budgets of the team and of its organization still apply." : "It spends from your own budget in this team."}
      footer={
        <>
          <Button variant="ghost" onClick={onClose}>{used ? "Close" : "Cancel"}</Button>
          {!used && <Button variant="primary" type="submit" form={id} loading={busy}>Create the key</Button>}
        </>
      }
    >
      <form id={id} className="space-y-4" onSubmit={(e) => void submit(e)}>
        <div>
          <FieldLabel htmlFor={`${id}-name`}>Name</FieldLabel>
          <Input
            id={`${id}-name`}
            size="md"
            maxLength={100}
            autoComplete="off"
            placeholder={admin ? "ci-documentation" : "my laptop"}
            value={name}
            onChange={(e) => setName(e.target.value)}
          />
        </div>
        {admin && (
          <>
            <RadioGroup
              name={`${id}-owner`}
              label="Who uses it"
              value={owner}
              onChange={(v) => setOwner(v as Owner)}
              options={[
                { value: "team", label: "The team: a service, a script, a pipeline" },
                { value: "member", label: "One member, within their own budget", disabled: admin.members.length === 0 },
                { value: "bot", label: "A bot" },
              ]}
            />
            {owner === "member" && (
              <Select size="md" aria-label="Member" value={member} onChange={(e) => setMember(e.target.value)}>
                <option value="">Choose a member…</option>
                {admin.members.map((m) => <option key={m.user_id} value={m.user_id}>{personName(m)}</option>)}
              </Select>
            )}
            {owner === "bot" && (
              <Input size="md" aria-label="Bot" placeholder="revi" autoComplete="off" value={bot} onChange={(e) => setBot(e.target.value)} />
            )}
          </>
        )}
        <ExpiryField value={expiry} onChange={setExpiry} />
        {admin && <LimitFields draft={draft} onChange={setDraft} offered={admin.offered} />}
        {invalid && <InlineBanner tone="danger" layout="inline">{invalid}</InlineBanner>}
        {failure && (
          <InlineBanner
            tone="danger"
            layout="inline"
            action={used && <Button size="sm" onClick={() => { spendCreation(asked); clear(); }}>Create another key</Button>}
          >
            {failure.text}
          </InlineBanner>
        )}
      </form>
    </Drawer>
  );
}
