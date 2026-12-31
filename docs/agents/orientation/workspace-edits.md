# Workspace edits and review

Managers can edit installation variables or funding (model roles, provider allowlist and
pool attachment) from the exact webhook workspace. A structured form leads to
an explicit before/after review; removing a variable requires a named removal
acknowledgement. Empty strings remain real overrides. Other routing fields and
credential pins are preserved; changing a provider or pool does not grant key
access. Advanced editors remain satellites.

The manager-only `edit` snapshot names the installation and webhook revisions,
the stored declarations and all affected bots. A divergent, pending or fork
projection withholds the contextual editor rather than editing a guessed scope.
`POST /workspace/configuration/preview` validates the exact snapshot and uses
the existing resolvers on an in-memory hypothetical webhook. It neither writes
nor probes a provider. The preview is conditional against current projected
defaults: provisioning rebuilds inherited values from current bot definitions,
and parent policies and delivery inputs can still change.

Apply calls the existing repo-bots PATCH with the reviewed identity/revisions.
The optional expectation survives org-approval storage (including BSON), and is
checked again after acquiring the provisioning lease and reading the webhook.
A changed installation or webhook is a conflict, not a silent rebase. Older
clients without expectations retain their existing semantics. Pending approval
is shown as pending, never applied. Success refreshes the actual observation;
failed writes retain the draft. Repository drafts are held in memory under the
actor/team/bot/installation/source identity, including their original revision.
Reloading loses unsaved drafts; retained drafts warn on browser unload.

Vigie and other bots without a repository keep their existing rich configuration
editor and revision/approval flow. A separate bot-in-team pool attachment editor
shows a declaration comparison and calls the existing attachment commands.
Its scope is **all contexts of this bot in this team**, not just the no-repository
filter. Existing strategy/limits survive a pool change. Updates/deletes carry
the saved timestamp; first creation uses `expected_absent`, backed by atomic
create-if-absent in memory and Mongo. Pool consent remains enforced by the same
writer. This declaration preview does not predict one schedule's funding; the
schedule adapter remains outside this slice.

## One normal path, scoped commands

`ChangeReviewDialog` owns the shared edit/review/apply interaction, retained-draft
confirmation, errors and receipts. Repository and bot-wide funding still call
their respective existing writers; they are not interchangeable scopes.
Installation settings link to the contextual workspace and collapse raw
operator controls into an advanced satellite. Vigie retains its rich editor.

The Cloud workspace uses typed DB routing for model choices, by role. Its
inventory compiles the selected bot behind the source-read permission: agents,
judges, LLM routers and supervisors. Deterministic routers are excluded.
Supervisors accept a model only. One selector may span multiple entries:
editing one field preserves the other cells and their order. The server
remains authoritative for routing validation, locks and funding eligibility.

Historical deployment variables (`ITERION_*`) and the retired `mono_family`
are preserved but omitted from the normal form. This is not a migration or
proof that every legacy Cloud bot is environment-free. Current Revi roles
already inherit model routing; old vendor-labelled variables do not select
their models. Actual provider/model choices remain visible and editable.
No stored installation or credential is changed just by reading this view.
