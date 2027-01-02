import { errorMessage } from "@/lib/errorHints";
import { useEffect, useRef, useState } from "react";
import { ApiError, currentFormGeneration } from "@/api/client";
import { Dialog } from "@/components/ui/Dialog";
import { keepPreviousData, useQuery, useQueryClient } from "@tanstack/react-query";
import { ChevronLeftIcon, ChevronRightIcon } from "@radix-ui/react-icons";
import { InlineBanner } from "@/components/ui/InlineBanner";

import { useAuth } from "@/auth/AuthContext";
import { type UserStatus, type UserView } from "@/api/auth";
import {
  FeatureUnavailableError,
  type AdminUsersResponse,
  listAdminUsers,
  resetAdminUserPassword,
  updateAdminUser,
} from "@/api/admin";

import { Badge, type BadgeVariant } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { CopyButton } from "@/components/ui/CopyButton";
import { EmptyState } from "@/components/ui/EmptyState";
import { Input } from "@/components/ui/Input";
import { Table, THead, Th, TBody, Tr, Td, TableSkeleton } from "@/components/ui/Table";
import ConfirmDialog from "@/components/shared/ConfirmDialog";
import { CloudOnlyNotice } from "@/components/shared/CloudOnlyNotice";
import { useHeaderSlot } from "@/components/shared/useHeaderSlot";
import { useDebounce } from "@/hooks/useDebounce";
import { useServerInfoStore } from "@/store/serverInfo";

import AdminNav from "./AdminNav";
import UserDrawer from "./users/UserDrawer";

const PAGE = 50;

export default function UsersAdminPage() {
  const { user, sessionLineage, formLineage } = useAuth();
  return <UsersConsole key={JSON.stringify([user?.id, user?.is_super_admin, formLineage ?? sessionLineage])} />;
}

function UsersConsole() {
  const { user: me, mfaRecordsArmed } = useAuth();
  const isSuper = me?.is_super_admin ?? false;
  // User administration is a cloud-mode console (/api/admin/users isn't
  // registered locally) — gate on server_info BEFORE fetching so local
  // mode never fires a doomed 404 request.
  const serverInfo = useServerInfoStore((s) => s.info);
  const isCloud = serverInfo?.mode === "cloud";

  const queryClient = useQueryClient();
  // The offset requested by the pagination buttons; the query refetches on
  // change. keepPreviousData holds the previous page's rows on screen while
  // the next one loads — the manual fetch replaced them only on response.
  const [offset, setOffset] = useState(0);
  // Server-side search: the match is an email PREFIX (or an exact id), so
  // an operator holding an address finds the account without paging the
  // whole platform. Debounced — one request per settled query, not per
  // keystroke.
  const [search, setSearch] = useState("");
  const debouncedSearch = useDebounce(search.trim(), 250);
  const query = useQuery({
    queryKey: ["admin-users", offset, debouncedSearch],
    queryFn: () => listAdminUsers({ offset, limit: PAGE, q: debouncedSearch }),
    enabled: isSuper && isCloud,
    placeholderData: keepPreviousData,
  });
  // The account whose file is open. Null = no drawer.
  const [openUserID, setOpenUserID] = useState<string | null>(null);
  const users = query.data?.users ?? [];
  // Server-echoed offset — while a page is in flight this stays on the
  // previous page's value, like the manual fetch did.
  const effOffset = query.data?.offset ?? offset;
  // Drives the initial TableSkeleton only — pagination/refetch keep the
  // table on screen (isPending stays false once any page exists).
  const loaded = !query.isPending;
  const unavailable = query.error instanceof FeatureUnavailableError;
  // Mutation failures share the banner with the fetch error (mutation wins,
  // like the old single slot); the fetch error hides while a page load is
  // in flight, which the manual refresh achieved by clearing it up front.
  const [mutErr, setMutErr] = useState<string | null>(null);
  const err =
    mutErr ??
    (query.error && !unavailable && !query.isFetching
      ? errorMessage(query.error)
      : null);
  const [mutBusy, setMutBusy] = useState(false);
  const busy = mutBusy || query.isFetching;
  const [confirm, setConfirm] = useState<{
    user: UserView;
    action: "disable" | "enable" | "grant" | "revoke" | "force_change" | "reset_password";
  } | null>(null);
  // One-shot temp password issued by reset_password — shown until
  // dismissed; the server never returns it again.
  const [tempIssued, setTempIssued] = useState<{
    email: string;
    password: string;
  } | null>(null);

  const [resetReceipt, setResetReceipt] = useState(false);
  const attempt = useRef(0);

  useEffect(() => {
    const leave = () => {
      attempt.current++;
      setTempIssued(null);
      setConfirm(null);
      setMutBusy(false);
    };
    window.addEventListener("pagehide", leave);
    return () => {
      window.removeEventListener("pagehide", leave);
      leave();
    };
  }, []);

  useHeaderSlot({
    left: <span className="text-sm font-semibold">Users</span>,
    right: <span className="text-xs text-fg-muted">{users.length} user(s)</span>,
  });

  if (!isSuper) {
    return (
      <div className="p-6">
        <p className="text-sm text-fg-muted">Super-admin only.</p>
      </div>
    );
  }

  // Deliberate local-mode gate: no fetch fired. While server_info is still
  // loading we fall through to the skeleton below instead of flashing this
  // notice on cloud.
  if (serverInfo && !isCloud) {
    return (
      <div className="h-full overflow-auto">
        <div className="max-w-5xl mx-auto p-3 sm:p-6">
          <CloudOnlyNotice feature="User administration" />
        </div>
      </div>
    );
  }

  if (unavailable) {
    return (
      <div className="p-6">
        <EmptyState
          title="User console not enabled"
          message="The /api/admin/users endpoint isn't available on this server."
        />
      </div>
    );
  }

  const runAction = async () => {
    if (!confirm || mutBusy) return;
    const id = ++attempt.current;
    const generation = currentFormGeneration();
    const current = () => id === attempt.current && generation === currentFormGeneration();
    setConfirm(null);
    setResetReceipt(false);
    const target = confirm.user;
    setMutBusy(true);
    try {
      switch (confirm.action) {
        case "disable":
          await updateAdminUser(target.id, { status: "disabled" });
          break;
        case "enable":
          await updateAdminUser(target.id, { status: "active" });
          break;
        case "force_change":
          await updateAdminUser(target.id, { status: "pending_password_change" });
          break;
        case "grant":
          await updateAdminUser(target.id, { is_super_admin: true });
          break;
        case "revoke":
          await updateAdminUser(target.id, { is_super_admin: false });
          break;
        case "reset_password": {
          const res = await resetAdminUserPassword(target.id);
          if (!current()) return;
          // A receipt confirms the reset but cannot deliver a second copy.
          if ("done" in res) {
            if (res.done !== true || !res.act_id) throw new Error("Missing reset confirmation");
            setResetReceipt(true);
          } else if (typeof res.temp_password === "string" && res.temp_password) {
            setTempIssued({ email: target.email, password: res.temp_password });
          } else throw new Error("Missing temporary password");
          break;
        }
      }
      if (!current()) return;
      setMutErr(null);
      await Promise.all([
        queryClient.invalidateQueries({ queryKey: ["admin-users"] }),
        queryClient.invalidateQueries({ queryKey: ["admin-user", target.id] }),
      ]);
    } catch (e) {
      if (!current()) return;
      if (e instanceof ApiError && e.status === 409 && e.errorCode === "password_managed") {
        // A failed refetch must not offer actions the server just refused.
        queryClient.setQueriesData<AdminUsersResponse>({ queryKey: ["admin-users"] }, (page) => {
          if (!page?.users.some((u) => u.id === target.id)) return undefined;
          return {
            ...page,
            users: page.users.map((u) => u.id === target.id ? { ...u, password_managed: true } : u),
          };
        });
        setMutErr(null);
        await Promise.all([
          queryClient.invalidateQueries({ queryKey: ["admin-users"] }),
          queryClient.invalidateQueries({ queryKey: ["admin-user", target.id] }),
        ]);
        return;
      }
      setMutErr(confirm.action === "reset_password"
        ? "Could not confirm the reset. Check the account before trying again."
        : errorMessage(e));
    } finally {
      if (id === attempt.current) setMutBusy(false);
    }
  };

  const guardSelfDemote = (u: UserView): string | null => {
    if (u.id === me?.id) {
      return "You can't change your own super-admin status here. Ask another super-admin.";
    }
    return null;
  };

  return (
    <div className="h-full overflow-auto">
      <div className="max-w-5xl mx-auto p-3 sm:p-6 space-y-4">
        <AdminNav />

        {err && (
          <InlineBanner tone="danger" layout="inline">
            {err}
          </InlineBanner>
        )}

        {resetReceipt && (
          <InlineBanner tone="warning" layout="inline" dismissable onDismiss={() => setResetReceipt(false)}>
            Reset confirmed. The temporary password can no longer be shown.
            Reset again if the user still needs a password.
          </InlineBanner>
        )}

        {tempIssued && (
          <Dialog
            open
            title={`Temporary password for ${tempIssued.email}`}
            onOpenChange={open => { if (!open) setTempIssued(null); }}
            footer={<Button onClick={() => setTempIssued(null)}>Dismiss</Button>}
          >
            <div className="flex items-center gap-2">
              <code className="font-mono text-sm break-all">{tempIssued.password}</code>
              <CopyButton value={tempIssued.password} label="Copy temp password" />
            </div>
            <p className="mt-3 text-sm">
              This password appears only once. Share it privately with the verified account owner.
              They must enter it as their current password and choose a new one at their next sign-in.
            </p>
          </Dialog>
        )}

        <div>
          <label htmlFor="admin-users-search" className="sr-only">
            Search accounts by email or id
          </label>
          <Input
            size="md"
            id="admin-users-search"
            type="search"
            placeholder="Search by email prefix, or paste a user id…"
            value={search}
            onChange={(e) => {
              setSearch(e.target.value);
              // Back to the first page: a query typed while paged forward
              // would answer "no users on this page" and read as "no match".
              setOffset(0);
            }}
          />
        </div>

        <section className="bg-surface-1 border border-border-subtle rounded-[var(--radius-lg)] shadow-[var(--shadow-sm)] overflow-hidden">
          {!loaded ? (
            <div className="p-3">
              <TableSkeleton rows={5} cols={5} />
            </div>
          ) : users.length === 0 ? (
            <EmptyState
              message={
                debouncedSearch
                  ? `No account matches "${debouncedSearch}". The match is an email prefix or an exact user id — not a substring.`
                  : "No users on this page."
              }
            />
          ) : (
          <Table caption="Platform users">
            <THead>
              <Th>Email</Th>
              <Th>Name</Th>
              <Th>Status</Th>
              <Th>Super-admin</Th>
              <Th align="right">Actions</Th>
            </THead>
            <TBody>
              {users.map((u) => (
                <Tr key={u.id} className="align-top">
                  <Td>
                    <button
                      type="button"
                      className="text-accent-text hover:underline text-left"
                      onClick={() => setOpenUserID(u.id)}
                    >
                      {u.email}
                    </button>
                    <div className="text-caption text-fg-subtle font-mono">{u.id}</div>
                  </Td>
                  <Td className="text-fg-muted">{u.name ?? "—"}</Td>
                  <Td>
                    <StatusPill status={u.status} />
                  </Td>
                  <Td>
                    {u.is_super_admin ? (
                      <span className="text-warning-fg text-xs">yes</span>
                    ) : (
                      <span className="text-fg-muted text-xs">no</span>
                    )}
                  </Td>
                  <Td align="right" className="space-x-1 whitespace-nowrap">
                    {/* Named for the question it answers, not for the widget
                        it opens: the account's orgs, teams and provenance. */}
                    <Button size="sm" variant="ghost" onClick={() => setOpenUserID(u.id)}>
                      Access &amp; origin
                    </Button>
                    {/* An erased account is a pseudonym: the server refuses
                        every write below (409 user_erased), so none is offered. */}
                    {u.status === "erased" ? null : u.status === "disabled" ? (
                      <Button size="sm" variant="ghost" disabled={mutBusy} onClick={() => setConfirm({ user: u, action: "enable" })}>
                        Re-enable
                      </Button>
                    ) : (
                      <Button
                        size="sm"
                        variant="ghost"
                        className="text-danger"
                        disabled={mutBusy}
                        onClick={() => setConfirm({ user: u, action: "disable" })}
                      >
                        Disable
                      </Button>
                    )}
                    {u.status !== "erased" && (
                      <>
                    {u.password_managed ? (
                      <span role="status" className="text-sm text-fg-muted">Password managed by the deployment. Rotate the password in the deployment configuration and restart the servers.</span>
                    ) : (
                      <>
                        <Button
                          size="sm"
                          variant="ghost"
                          disabled={mutBusy}
                          onClick={() => setConfirm({ user: u, action: "force_change" })}
                        >
                          Force password change
                        </Button>
                        <Button
                          size="sm"
                          variant="ghost"
                          disabled={mutBusy}
                          onClick={() => setConfirm({ user: u, action: "reset_password" })}
                        >
                          Reset password
                        </Button>
                      </>
                    )}
                    {u.is_super_admin ? (
                      <Button
                        size="sm"
                        variant="ghost"
                        className="text-warning-fg"
                        disabled={mutBusy || guardSelfDemote(u) != null}
                        title={guardSelfDemote(u) ?? "Revoke super-admin"}
                        onClick={() => setConfirm({ user: u, action: "revoke" })}
                      >
                        Revoke super-admin
                      </Button>
                    ) : (
                      <Button
                        size="sm"
                        variant="ghost"
                        className="text-warning-fg"
                        disabled={mutBusy || guardSelfDemote(u) != null}
                        title={guardSelfDemote(u) ?? "Grant super-admin"}
                        onClick={() => setConfirm({ user: u, action: "grant" })}
                      >
                        Grant super-admin
                      </Button>
                    )}
                      </>
                    )}
                  </Td>
                </Tr>
              ))}
            </TBody>
          </Table>
          )}
        </section>

        <div className="flex justify-between items-center">
          <Button
            size="sm"
            variant="ghost"
            leadingIcon={<ChevronLeftIcon />}
            disabled={busy || effOffset === 0}
            onClick={() => setOffset(Math.max(0, effOffset - PAGE))}
          >
            Previous
          </Button>
          <div className="text-xs text-fg-muted">
            Page offset {effOffset}
          </div>
          <Button
            size="sm"
            variant="ghost"
            trailingIcon={<ChevronRightIcon />}
            disabled={busy || users.length < PAGE}
            onClick={() => setOffset(effOffset + PAGE)}
          >
            Next
          </Button>
        </div>
      </div>

      {openUserID && (
        <UserDrawer userID={openUserID} onClose={() => setOpenUserID(null)} />
      )}

      <ConfirmDialog
        open={confirm !== null}
        title={confirmTitle(confirm?.action)}
        message={confirmMessage(confirm, mfaRecordsArmed)}
        confirmLabel={confirm?.action === "enable" ? "Re-enable" : "Confirm"}
        confirmVariant={
          confirm?.action === "disable" || confirm?.action === "revoke" || confirm?.action === "reset_password"
            ? "danger"
            : "default"
        }
        onConfirm={() => void runAction()}
        onCancel={() => setConfirm(null)}
      />
    </div>
  );
}

function StatusPill({ status }: { status: UserStatus }) {
  const variant: Record<UserStatus, BadgeVariant> = {
    active: "success",
    disabled: "danger",
    pending_password_change: "warning",
    erased: "neutral",
  };
  return <Badge variant={variant[status] ?? "neutral"}>{status}</Badge>;
}

function confirmTitle(a?: string): string {
  switch (a) {
    case "disable":
      return "Disable user?";
    case "enable":
      return "Re-enable user?";
    case "force_change":
      return "Force password change?";
    case "reset_password":
      return "Reset password?";
    case "grant":
      return "Grant super-admin?";
    case "revoke":
      return "Revoke super-admin?";
  }
  return "Confirm action";
}

function confirmMessage(
  c: { user: UserView; action: string } | null,
  armed?: boolean,
): React.ReactNode {
  if (!c) return null;
  switch (c.action) {
    case "disable":
      return (
        <>
          The account will be disabled and every active session revoked. The user will fail
          to sign in until you re-enable the account.
        </>
      );
    case "enable":
      return "The account will be re-enabled. Existing tokens are not restored automatically.";
    case "force_change":
      return (
        <>
          Marks the account as <code>pending_password_change</code>. The next sign-in attempt
          is redirected to the forced-rotation flow — where the user must still enter their
          CURRENT password. Use this to require a rotation, not to recover a lost password
          (that&apos;s &quot;Reset password&quot;).
        </>
      );
    case "reset_password":
      return (
        <>
          <p>Reset the password for <strong className="break-all">{c.user.email}</strong>?
            This revokes all active sessions. A disabled account stays disabled.</p>
          <p>When multi-factor protection is active, this also removes all authenticators and
            recovery codes and disables personal access tokens.</p>
          <p>{armed === undefined ? "The server did not report whether protection was active."
            : armed ? "Protection was active at the last check." : "Protection was inactive at the last check."}
            {" "}The server handling the reset may have a different status.</p>
          <p>You may need to sign in again with a fresh proof.
            Save the temporary password when it appears. The user must change it at the next sign-in.</p>
        </>
      );
    case "grant":
      return "Grants platform-wide super-admin privileges. This bypasses every team-level gate.";
    case "revoke":
      return "The user loses platform-wide privileges. Team-level roles are preserved.";
  }
  return null;
}
