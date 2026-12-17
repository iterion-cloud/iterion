#!/usr/bin/env python3
"""Executable model of ADR-189 (docs/adr/189-a-session-carries-its-assurance-and-
every-session-mint-passes-the-second-factor-gate.md).

It encodes, rule by rule, section 2 (Rules 1-11: anchors, protection, writers,
re-anchoring, trust, counting, requirements, the held-factor challenge), the four
contracts and the step-up rule of section 3, the deadlines, holds, minimum levels and
compiled maximum ages of section 4, the class withdrawals of section 5, the
identity-provider semantics of section 6, the personal access tokens of section 7, the
resets of section 8 and the dormancy of section 9, as the record states them. Each
function names the rule it encodes.

The scenario table is the record's Witnesses table; slice 1 turns it into
pkg/auth/mfa/provenance_test.go. The mutant table re-introduces, one at a time, a
defect a review round found or a rule the record forbids: each mutant must turn at
least one scenario red. The leave-one-out section prints, per rule, the scenarios that
need it.

Run: python3 -I model.py   (standard library only). Exit status 0 when every scenario
holds and every mutant is killed, 1 otherwise.
"""

import sys

MAIL = "mail"
MUT = set()  # the active mutant, empty for the record's rules


def org_anchor(org, provider):
    """Rule 1: one anchor per identity provider of an org."""
    return "org:%s/%s" % (org, provider)


LEVEL_RANK = {"aal1": 1, "aal2": 2, "phishing_resistant": 3}
PRIMARY_KINDS = {"password", "link", "passkey"}
SECOND_FACTOR_KINDS = {"totp", "webauthn"}
CHALLENGE_KINDS = {"totp", "webauthn", "recovery"}                         # Rule 11
REQUIREMENT_SECOND_KINDS = {"totp", "webauthn", "recovery", "email_otp"}  # Rule 8
METHOD_LEVEL = {"password": "aal1", "link": "aal1", "passkey": "phishing_resistant",
                "totp": "aal2", "recovery": "aal2", "webauthn": "phishing_resistant",
                "email_otp": "aal1"}
PLATFORM_DEFAULT_CLASSES = {"pq", "interim", "symmetric", "symmetric_legacy"}  # section 5
# Section 4: the compiled platform defaults of a step-up proof's maximum age, in minutes.
COMPILED_MAX_AGE = {"platform": 10, "sign_in_config": 15, "account_security": 15,
                    "credentials": 60, "members": None, "org_settings": None}
# Section 3: an org role permits an act on the org's configuration from admin up; the GitHub-team
# gate grants member at most (capGitHubRole).
ROLE_RANK = {"member": 1, "admin": 2, "owner": 3}
# Section 6: required_amr names methods; mfa alone names none (Entra ID and Google assert it after
# an email one-time code or an SMS too), and a mailbox method is never a second factor.
BARE_AMR = {"mfa", "mca", "ngcmfa", "wiaormfa"}
FIRST_FACTOR_AMR = {"pwd", "pin", "kba", "user", "wia", "rsa", "x509", "rba", "geo"}
MAILBOX_AMR = {"email", "emailotp", "otp", "sms", "tel"}
# Section 6: the closed allow-list of amr values that stand for a second factor, per issuer family.
AMR_ALLOW = {"generic": {"hwk", "sc", "pop"},  # decision 2: Google and GitHub are never flagged
             "entra": {"hwk", "fido", "totp", "hotp"},
             "okta": {"pop", "phr"}}
# Section 6: what a set may add beside its allow-listed method, never alone: a knowledge factor or a
# biometric; and the possession values a family documents with user verification, which stand alone.
AMR_COMPANION = {"pwd", "pin", "face", "fpt", "iris", "retina", "vbm"}
AMR_LONE = {"entra": {"fido", "hwk"}}
# Entra ID asserts hwk only for Windows Hello for Business and multi-factor certificate
# authentication, both phishing-resistant. Google documents swk as "a software key such as a
# Passkey", with no user verification; Okta's FastPass without user verification is one factor and
# its passkey authenticator signs a key without a PIN by default: those count only beside pwd. A
# push is excluded by the family lists.
# Section 6: a push never stands for the second factor.
AMR_PUSH = {"entra": {"swk", "rsa", "ngcmfa"}, "okta": {"swk", "okta_verify"}, "generic": {"swk"}}


def push_values(family):
    """The values a push asserts at a family that no other rule refuses already: rsa is a
    first-factor method and ngcmfa an aggregate, each refused by its own rule."""
    return AMR_PUSH.get(family, set()) - BARE_AMR - FIRST_FACTOR_AMR - MAILBOX_AMR
FAMILY_DEFAULT_SET = {"entra": ("fido",), "okta": ("pwd", "pop"), "generic": ("hwk", "pin")}


def family_of(issuer, declared=None):
    """Section 6: a provider's issuer family is a field of its configuration, defaulted from its
    issuer (Entra ID's and Google's are recognized); Okta's custom domains declare it."""
    if declared is not None:
        return declared
    if issuer.startswith("https://login.microsoftonline.com/") and issuer.endswith("/v2.0"):
        return "entra"
    return "generic"
RECOVERY_SLICE = 1   # Slices: the administrator's factor reset and iterion admin mfa reset
SIGNALS_SLICE = 5    # Slices: adaptive signals; the platform refuses on_risk before them


def requirements_armed(w):
    """Section 9: requirements and deadlines arm with mfa-enforcement-armed."""
    return w.armed or "dormant_ignored" in MUT


def step_ups_armed(w):
    """Section 9: step-up categories, their minimum levels and maximum ages, the token refusals
    they bring and idp_satisfies_mfa arm with mfa-step-up-armed; arming one slice never arms a
    later one."""
    if "dormant_ignored" in MUT:
        return True
    if "one_step_arms_all" in MUT:
        return w.armed
    return w.step_up_armed


def policy_edit_category():
    """Section 3: editing an org's or a team's mfa_policies is a sign_in_config act."""
    return None if "policy_edit_uncategorized" in MUT else "sign_in_config"


# ---------------------------------------------------------------- the world

class Provider:
    """Section 6: an identity provider; org None is a deployment-level one. auth_time says
    whether its ID token asserts an authentication time (requested where it supports it)."""

    def __init__(self, pid, org=None, flagged=False, required_amr=(), asserted_amr=(),
                 sig_class="interim", issuer="https://idp.example/a", auth_time=True,
                 client="client-1", jwks="https://idp.example/a/jwks",
                 discovery="https://idp.example/a/.well-known/openid-configuration", claims="default",
                 family=None):
        self.flag_log = []                     # Rule 4: the provider's trust record, (when, on) per change
        self.pid, self.org, self.flagged = pid, org, flagged
        self.required_amr, self.asserted_amr = tuple(required_amr), tuple(asserted_amr)
        self.sig_class, self.issuer, self.auth_time = sig_class, issuer, auth_time
        self.client, self.jwks, self.discovery, self.claims = client, jwks, discovery, claims
        self.family = family_of(issuer, family)  # section 6: the issuer family its amr values come from
        self.default_role = "member"           # grantMembership's role for a sign-in through it
        self.set_under = self.configuration()  # section 6: what the flag was set under

    @property
    def flagged(self):
        return self._flagged

    @flagged.setter
    def flagged(self, on):
        self._flagged = bool(on)
        if not self.flag_log or self.flag_log[-1][1] != self._flagged:
            self.flag_log.append((next_id(), self._flagged))

    def on_since(self, seq):
        """Rule 4: the trust record was on at any time since seq."""
        return log_on_since(self.flag_log, seq)

    def configuration(self):
        """Section 6: the issuer, the discovery and JWKS locations, the client and the claim
        mapping a flag stands under."""
        return (self.issuer, self.discovery, self.jwks, self.client, self.claims)

    def flag(self, methods=None, asserted=None):
        """Turn idp_satisfies_mfa on with a required_amr (a set, or a list of alternative sets; by
        default its family's usual one); its tokens assert the first set unless told otherwise."""
        if methods is None:
            methods = FAMILY_DEFAULT_SET[self.family]
        self.flagged, self.required_amr = True, tuple(methods)
        first = amr_sets(self.required_amr)[0] if self.required_amr else ()
        self.asserted_amr = tuple(asserted) if asserted is not None else ("pwd",) + tuple(first) + ("mfa",)
        self.set_under = self.configuration()


def log_on_since(log, seq):
    state = False
    for when, on in log:
        if when <= seq:
            state = on
        elif on:
            return True
    return state


def trust_record_write(w, pid):
    """Rule 4: slice-1 code writes a provider's trust record, off, with a link's entry when none exists, and slice
    6's apply writes one for every provider: the provider's on and off history, which outlives a re-point, the
    provider's deletion and its org's purge."""
    w.trust_records = getattr(w, "trust_records", {})
    if pid in w.providers:
        w.trust_records.setdefault(pid, w.providers[pid].flag_log)


class Req:
    """Section 4: a level's requirement for a role, the one in force now. deadline_passed says
    whether the platform's enrolment grace, counted from the first armed evaluation that finds an
    account failing this level, has run out at the moment a row reads it. setter: the setting
    level, when it is not the level the requirement sits at (an org-set team requirement)."""

    def __init__(self, min_level="aal2", deadline_passed=True, org=None, setter=None):
        self.min_level, self.deadline_passed = min_level, deadline_passed
        self.org, self.setter = org, setter


class Org:
    def __init__(self, oid, providers=(), req=None, email_otp=False, refused_classes=()):
        self.oid, self.providers, self.req = oid, list(providers), req
        self.email_otp, self.refused_classes = email_otp, set(refused_classes)
        self.max_age, self.cat_min_level = {}, {}  # section 4: per step-up category
        self.accepted_algs = None   # section 4: within the accepted classes, None for all
        self.pq_transport = False   # section 4: enrolment requires a post-quantum transport
        self.on_risk = False        # set below the platform, which alone sets on_risk: ignored
        self.github_gate = False    # the org runs the GitHub-team gate
        self.narrowing_hold = False      # section 4: its latest narrowing's hold date has not passed
        self.pre_narrow_fields = None    # section 4: its fields before that narrowing (None: no narrowing)
        self.narrow_reqs = None          # section 4: the requirements in force at it


class Team:
    def __init__(self, tid, org, req=None):
        self.tid, self.org, self.req = tid, org, req


class World:
    def __init__(self):
        self.fleet = "healthy"          # section 9: every live record carries every capability
        self.providers, self.orgs, self.teams = {}, {}, {}
        self.accounts = []              # the accounts an org-level act reaches
        self.super_admin_req = None     # section 9: required for super-admins, seven days of grace
        self.platform_member_req = None  # a requirement the platform sets for an org role
        self.reopened_sig = {}          # sections 4 and 6: provider -> {(class, issuer)}
        self.reopened_factor = set()    # section 5: factor classes the platform reopened
        self.withdrawn = {}             # section 5: class -> True when the withdrawal names it broken
        self.enrol_grace = {}           # section 4: class -> its withdrawal's hold date has not passed
        self.rise_reqs = {}             # section 4: class -> the requirements in force at its withdrawal
        self.max_age = dict(COMPILED_MAX_AGE)
        self.cat_min_level = {}         # section 4: category -> minimum level
        self.armed = True               # section 9: mfa-enforcement-armed (slice 3)
        self.step_up_armed = True       # section 9: mfa-step-up-armed (slice 4)
        self.floor = set()              # section 9: the arm steps a booting binary must know
        self.apply_records = set()      # section 9: arm steps whose ledger entry records an apply
        self.finished = set()           # ADR-190 (#4336): the entry's last apply record carries FinishedAt
        self.acked = set()              # ... and ClaimAcknowledgedAt (Runner.acknowledgeClaim)
        self.apply_done = set()         # ... and its history an apply-done event, which a re-claim keeps
        self.censused_again = set()     # censused after its apply: the next --apply claims it again
        self.snapshots = {"S0"}         # section 2: the records step's role snapshots, each its own record by id
        self.records_snapshot_id = "S0"  # ... the id the step's current apply record names
        self.ledger_entries = set()     # steps whose ledger entry records a census but no apply
        self.key_checks = []            # each live server's secrets_key_checks record: its compiled capability set
        self.slice = 9                  # Slices: the last slice the deployment runs
        self.records_armed = True       # section 9: mfa-records-armed, slice 1's own step
        self.idp_trust_armed = self.webauthn_armed = self.passkey_armed = True   # slices 6, 7, 8
        self.known_kinds = None         # the kinds the serving binary knows (None: every kind)
        self.retired_by_step_up = set()  # section 2: lineages a step-up replaced
        self.removed_by_reuse = []
        self.pending_deletion = set()   # orgs an administrator marked for deletion
        self.accepted_algs, self.pq_transport = None, False   # section 4: the platform's own fields
        self.narrowing_due = True       # section 4: the platform's latest narrowing's hold date has passed
        self.narrow_reqs = None         # section 4: the requirements in force at it (None: every one)
        self.pre_narrow_fields = (None, False)   # section 4: the platform's fields before it

    def add(self, *things):
        for t in things:
            if isinstance(t, Provider):
                self.providers[t.pid] = t
            elif isinstance(t, Org):
                self.orgs[t.oid] = t
            elif isinstance(t, Team):
                self.teams[t.tid] = t
        return self

    def slots(self):
        """Every requirement slot: the platform's two, each org's and each team's."""
        yield self, "super_admin_req"
        yield self, "platform_member_req"
        for o in self.orgs.values():
            yield o, "req"
        for t in self.teams.values():
            yield t, "req"


class Cred:
    def __init__(self, cid, kind, anchors=(), provider=None, cls=None, uv=True, codes=10, lineage=None,
                 alg=None, transport="pq"):
        self.cid, self.kind, self.provider, self.cls, self.uv = cid, kind, provider, cls, uv
        self.alg, self.transport = alg, transport   # section 5: stored with the factor
        self.anchors = frozenset(anchors)
        self.version = 1
        self.anchor_for = 1   # Rule 4: a password's anchor field names the hash it anchors
        self.in_grace = False  # a per-credential hold, as a probe may set it (Rule 11)
        self.codes = codes if kind == "recovery" else None
        self.lineage = lineage  # a link a signed-in session wrote: the lineage that wrote it
        self.born = next_id()   # when its writer wrote it, on the ledger's clock

    @property
    def primary(self):
        return self.kind in PRIMARY_KINDS


class Account:
    def __init__(self, teams=(), super_admin=False):
        self.creds, self.teams, self.super_admin = {}, list(teams), super_admin
        self.default_team = self.teams[0] if self.teams else None
        self.reset_marker = False  # Rule 3: factors reset by an administrator, no enrolment since
        self.sticky = False        # Rule 3: protection lost otherwise than by untainted proofs
        self.role_anchors = {}     # section 3: org -> anchors of the proofs that granted its role
        self.roles = {}            # section 3: org -> role, where set otherwise than by the account's teams
        self.generation = 0        # an account revocation (an email reset) ends older sessions
        self.status = "active"
        self.audit = []
        self.ghosts = []           # Rule 6: what primaries a removal no proof authorized took counted for
        self.exempt = False        # section 4: a time-bounded per-user exemption
        self.team_roles = {}       # team -> role, where a grant set it
        self.legacy_anchors = None  # Rule 4: what slice 1's migration gives a legacy lineage or token
        self.pat_floor = 0          # section 4: tokens minted before the first enrolment stand no more
        self.deadlines = {}         # section 4: setting level -> its deadline (a Req's, or "now")
        self.deadline_min = {}      # section 4: setting level -> the strongest minimum it failed at
        self.deadline_since = {}    # section 4: setting level -> the policy clock when it remembered it
        self.lost = {}              # section 4: setting level -> what its own act, a break or a hold end took
        self.role_for = {}          # Rule 4: org -> the role a grant's anchor field anchors
        self.role_actors = {}       # org -> accounts an org audit row says set its role in place
        self.manifest = {}          # FIX-4: link or passkey id -> (what it counted for, whether it was a source)
        self.manifest_meta = {}     # link or passkey id -> (kind, provider, whether it carried mail, entry's time)
        self.tombstones = []        # FIX-1: removals a binary lacking a step recorded
        self.tokens = []            # the tokens minted on the account (FIX-3's mutant disables them one by one)
        self.role_writes = [(-1, super_admin)]   # the platform role's writes: (when, the value written)
        self.row_seq = -1           # updated_at: every write of the account's row moves it, its login stamp included

    def add(self, *creds):
        for c in creds:
            self.creds[c.cid] = c
        return self

    def primaries(self):
        return [c for c in self.creds.values() if c.primary]

    def orgs(self, w):
        return {w.teams[t].org for t in self.teams}


class Unmet(list):
    """The latest challenge's proofs of an act that met no step-up: Rule 4 records their anchors,
    Rule 3 judges the act as one no proof authorized."""


class Proof:
    """Section 2: a proof carries the anchors its credential holds once the challenge that
    verified it has re-anchored (Rule 1, Rule 5)."""

    def __init__(self, cred, anchors=None, age=0, challenge=0, lineage=0, opening=False,
                 asserted_time=True):
        self.cid, self.kind, self.provider = cred.cid, cred.kind, cred.provider
        self.cls, self.uv = cred.cls, cred.uv
        self.alg, self.transport = getattr(cred, "alg", None), getattr(cred, "transport", "pq")
        self.anchors = frozenset(cred.anchors if anchors is None else anchors)
        self.age, self.challenge, self.lineage = age, challenge, lineage
        self.opening, self.asserted_time = opening, asserted_time
        self.level = METHOD_LEVEL[cred.kind]
        self.generation = 0
        self.unconfirmed = getattr(cred, "unconfirmed", False)   # section 4: no multi-factor proof yet
        self.unmet = getattr(cred, "unmet_written", False)        # written by an act that met no step-up
        self.marked_restricted = False   # opened through no designated password on a marked account
        self.pw_version = getattr(cred, "version", None) if cred.kind == "password" else None

    def moved(self, lineage):
        p = Proof.__new__(Proof)
        p.__dict__.update(self.__dict__)
        p.lineage = lineage
        return p


def prove(w, cred, challenge=0, lineage=0, opening=False, anchors=None):
    """Section 6: an identity provider's proof asserts an authentication time only when its
    ID token carries auth_time."""
    asserted = True
    if cred.kind == "link":
        asserted = w.providers[cred.provider].auth_time
    return Proof(cred, anchors, challenge=challenge, lineage=lineage, opening=opening,
                 asserted_time=asserted)


_SEQ = [0]


def next_id():
    _SEQ[0] += 1
    return _SEQ[0]


def union(proofs):
    return frozenset().union(*[q.anchors for q in proofs]) if proofs else frozenset()


# ---------------------------------------------------------------- section 2

def own_anchor(w, cred):
    """Rule 4: a link to an org's provider always carries that provider's anchor."""
    if cred.kind == "link":
        p = w.providers[cred.provider]
        if p.org is not None:
            return frozenset({org_anchor(p.org, p.pid)})
        if getattr(p, "row_deleted", False) and "deleted_provider_untainted" not in MUT:
            return frozenset({org_anchor("?", p.pid)})   # an org provider no row names: no level trusts it
    return frozenset()


def enrolled(acct):
    """Rule 3: a second factor, held or not, or an unconsumed recovery code on record; a kind the
    binary does not know is enrolled, never absent."""
    kinds = SECOND_FACTOR_KINDS
    if "unknown_kind_absent" in MUT and KNOWN_KINDS_OVERRIDE[0] is not None:
        kinds = SECOND_FACTOR_KINDS & KNOWN_KINDS_OVERRIDE[0]
    return any(c.kind in kinds or (c.kind == "recovery" and c.codes) for c in acct.creds.values())


KNOWN_KINDS_OVERRIDE = [None]
HOLDS_ONLY = [None]   # holds read as running for one question: classes, org ids, "platform"   # the kinds the binary a row runs knows, for the reversal
WRITER_STEPS = [None]   # FIX-1: the arm steps the writing binary knows (None: every step this model knows)


VOID_FLAG_ISSUERS = {"https://accounts.google.com", "accounts.google.com", "https://github.com"}


def flag_void(p):
    """Decision 2: a flag on the deployment-level Google or GitHub connector, or on any provider at Google's
    or GitHub's issuer, is void: it neither protects nor counts, and turning it on is refused."""
    if p.pid in ("google", "github"):
        return True
    if getattr(p, "kind", None) == "github" and "org_github_flaggable" not in MUT:
        return True   # an org's GitHub-team gate (KindGitHub)
    return p.issuer.rstrip("/") in VOID_FLAG_ISSUERS and "void_by_name_only" not in MUT


def guard_first_enrolment(acct):
    """Section 4: a protection a flagged link gave, kept by an act that did not end it, sends the first
    enrolment of an account neither enrolled nor holding a passwordless passkey through the administrator's
    reset."""
    if "flag_kept_judged_at_enrolment" in MUT or (
            not enrolled(acct) and not any(c.kind == "passkey" for c in acct.creds.values())):
        acct.flag_kept = True   # judged at the act: only where a primary's step-up alone could end what it kept
        acct.void_links = None


def sources(w, acct):
    """Rule 3: what protects the account, each by name. A link that carries mail protects
    nothing: the mailbox and the provider could have written it."""
    out = set()
    if enrolled(acct):
        out.add("enrolled")
    if any(c.kind == "passkey" for c in acct.creds.values()):
        out.add("passkey")
    for c in acct.creds.values():
        if (c.kind == "link" and w.providers[c.provider].flagged
                and (w.records_armed or "flag_before_records" in MUT)
                and (MAIL not in c.anchors or "mail_link_protects" in MUT)
                and (not flag_void(w.providers[c.provider]) or "google_flag_protects" in MUT)):
            out.add("flagged:" + c.cid)
    if acct.reset_marker:
        out.add("reset")
    return out


def base_protected(w, acct):
    return bool(sources(w, acct))


def snapshot(w, acct):
    return frozenset(sources(w, acct)), acct.sticky


def protected(w, acct):
    """Rule 3: enrolled, a passkey, a link to a flagged provider, an administrator's reset
    not followed by an enrolment, or a protection lost otherwise than by untainted proofs."""
    reconcile(w, acct)
    return base_protected(w, acct) or (acct.sticky and "sticky_ignored" not in MUT)


def reconcile(w, acct):
    """FIX-4: a link or a passkey the manifest names that is gone with no slice-1 remover's record was removed by
    a binary that does not know Rule 3: an act no proof authorized (Rule 3 keeps the protection it gave, Rule 6
    what it counted for). FIX-1: a removal recorded by a binary that lacked slice 6's step is re-judged: a flagged
    link it took keeps its protection. Only a binary that knows every step refreshes the manifest."""
    if "manifest_ignored" in MUT or getattr(acct, "_reconciling", False):
        return
    meta = getattr(acct, "manifest_meta", {})
    held_refs = getattr(acct, "manifest_cred", {})

    def was_a_source(cid, bit):
        """Rule 3: a gone passkey was a source; a gone link was one when its provider's trust record was on
        at any time since its entry was written and the link carried no mail. Never a stored bit."""
        if "record_source_bit_only" in MUT:
            return bit
        kind, prov, mail, born = meta.get(cid, (None, None, True, 0))
        if kind == "passkey":
            return True
        p = w.providers.get(prov) if prov else None
        if mail or not w.records_armed or prov in ("google", "github"):
            return False   # the deployment-level connectors never
        if p is not None and "record_source_current_issuer" in MUT and flag_void(p):
            return False   # an issuer moved since erases nothing
        rec = getattr(w, "trust_records", {}).get(prov)
        if p is None and "record_dies_with_provider" in MUT:
            rec = None
        if rec is None:
            return "record_source_missing_open" not in MUT   # a trust record lost reads as on
        if "record_never_on_reads_on" in MUT and not any(on for _, on in rec):
            return True
        if "record_source_ever_flagged" in MUT:
            return any(on for _, on in rec)
        if "record_source_resurrects" in MUT:
            return log_on_since(rec, born)
        return log_on_since(rec, max(born, getattr(acct, "protection_ended_seq", 0)))

    def kept_source(cid, why):
        acct.sticky = True
        acct.audit.append(("protection kept", why + cid))
        if meta.get(cid, (None,))[0] == "link":
            guard_first_enrolment(acct)
    for cid, (kept, was_source) in list(acct.manifest.items()):
        if cid not in acct.creds:
            before = None
            if cid in held_refs and "hatch_removal_unbinds" not in MUT:
                acct._reconciling = True   # what the removed credential met, judged with it back for a moment
                acct.creds[cid] = held_refs[cid]
                try:
                    before = met_before(w, acct)
                finally:
                    del acct.creds[cid]
                    acct._reconciling = False
            if meta.get(cid, (None, None))[0] == "link":
                acct.relinkable = getattr(acct, "relinkable", set()) | {(cid, meta[cid][1])}
            del acct.manifest[cid]
            if kept is not None:
                acct.ghosts.append(kept)
            if was_a_source(cid, was_source):
                kept_source(cid, "a removal no slice-1 remover recorded: ")
            if before is not None:
                no_proof_loss(w, acct, before)   # M1: from then, it keeps binding what the removed credential met
    if "writer_stamp_ignored" not in MUT:
        for cid, (kept, was_source) in acct.tombstones:
            if was_a_source(cid, was_source):
                kept_source(cid, "a removal judged without slice 6: ")
    acct.tombstones = []
    if WRITER_STEPS[0] is not None:
        return
    srcs = sources(w, acct)
    acct.manifest_meta = meta
    acct.manifest_cred = held_refs
    for c in acct.creds.values():
        if c.kind in ("link", "passkey") and (c.cid not in acct.manifest or "record_refreshed_on_read" in MUT):
            acct.manifest[c.cid] = (counted_for(c), ("flagged:" + c.cid) in srcs or c.kind == "passkey")
            meta[c.cid] = (c.kind, c.provider, MAIL in c.anchors, c.born)   # written once, by its writer
            if c.kind == "link":
                trust_record_write(w, c.provider)   # with the link's entry, when none exists
            held_refs[c.cid] = c


def forget(acct, cid):
    """A slice-1 remover records its removal: the manifest drops the entry; a binary that lacks slice 6's step
    leaves a tombstone for code that knows it (FIX-1)."""
    entry = acct.manifest.pop(cid, None)
    if entry is not None and WRITER_STEPS[0] is not None and "idp" not in WRITER_STEPS[0]:
        acct.tombstones.append((cid, entry))


def protection_ended(acct):
    """Rule 3: the time the account's protection last ended, which a gone link's source status reads."""
    acct.protection_ended_seq = next_id()


def recovery_pending(w, acct):
    """Rule 3: a protected account one of whose primary credentials carries mail."""
    if "recovery_pending_reads_password" in MUT:
        return protected(w, acct) and "P" in acct.creds and MAIL in acct.creds["P"].anchors
    return protected(w, acct) and any(c.primary and MAIL in c.anchors for c in acct.creds.values())


def after_loss(w, acct, snap, authorizing, why, grant=frozenset()):
    """Rule 3: an act that takes away a source of protection leaves the account protected, even
    while another source remains, unless every proof that authorized it is untainted and, for an
    act on an org's configuration, the actor's grant in that org carries no anchor; an act no
    proof authorized never ends a protection. An untainted act ends only the sources it took,
    never a protection kept so, which only the account's own untainted account_security
    step-up or an administrator's reset ends (step_up, admin_reset)."""
    srcs, was_sticky = snap
    if not (srcs or (was_sticky and "sticky_ignored" not in MUT)):
        return
    now_base = base_protected(w, acct)
    if "split_removal_unmarked" in MUT and now_base:
        return
    lost = not srcs <= sources(w, acct)
    clean = (bool(authorizing) and all(not q.anchors for q in authorizing)
             and not isinstance(authorizing, Unmet))
    if grant and "rule3_ignores_grant" not in MUT:
        clean = False   # the actor's grant in the org carries an anchor
    if not clean:
        if lost or not now_base:
            acct.sticky = True
            acct.audit.append(("protection kept", why))
            if any(s.startswith("flagged:") for s in srcs - sources(w, acct)):
                guard_first_enrolment(acct)
        return
    if now_base:
        return
    if "sticky_cleared_by_any_untainted_act" in MUT:
        acct.sticky = False
    acct.audit.append(("protection ended" if not acct.sticky else "protection kept", why))
    if not acct.sticky:
        protection_ended(acct)


def trust(w, acct, level):
    """Rule 6 (mail is trusted only in an email OTP proof, which counts() handles)."""
    kind = level[0]
    if kind == "platform":
        if "org_provider_counts_for_platform" in MUT:
            return frozenset(org_anchor(o, q) for o in w.orgs for q in w.orgs[o].providers)
        return frozenset()
    if kind == "team":
        return trust(w, acct, ("org", w.teams[level[1]].org))
    if kind == "org":
        return frozenset(org_anchor(level[1], p) for p in w.orgs[level[1]].providers
                         if "trust_by_flag" not in MUT or w.providers[p].flagged)
    if kind == "account":
        reconcile(w, acct)
        if "mail_read_at_sign_in_only" not in MUT:
            read_password(acct, w)   # Rule 4: every slice-1 read of the password applies the hash binding
        keep_mail = "account_trusts_mail" in MUT
        sets = []
        for c in acct.primaries():
            if (w.known_kinds is not None and c.kind not in w.known_kinds | {"password", "link"}
                    and "unknown_primary_counts" not in MUT):
                sets.append(frozenset())   # Rule 4: a primary of a kind it does not know: untainted proofs only
                continue
            cap = getattr(c, "acct_cap", None)
            if (keep_mail or MAIL not in c.anchors) and cap is not None and "primary_write_widens" not in MUT:
                sets.append(c.anchors & cap)   # written in a session: no more than the level trusted then
            elif keep_mail or MAIL not in c.anchors:
                sets.append(c.anchors)
            elif getattr(c, "stands_for", None) is not None and "reset_widens_account_level" not in MUT:
                sets.append(c.stands_for)
        if not sets:
            return frozenset()
        sets += list(acct.ghosts)   # what a removal no proof authorized took keeps counting
        common = frozenset.intersection(*sets)
        if "dangling_trusted" not in MUT:
            common = frozenset(x for x in common if not x.startswith("org:?/"))   # no level trusts it
        return common if keep_mail else common - {MAIL}
    raise ValueError(level)


def org_of(w, level):
    if level[0] == "org":
        return level[1]
    if level[0] == "team":
        return w.teams[level[1]].org
    return None


def hold_runs(w, cls):
    """Section 4: a withdrawal not named broken is a rise; its hold runs until its hold date, its
    time plus the platform's enrolment grace, armed or not."""
    if w.withdrawn.get(cls) is not False:
        return False
    if "~holds_run" in MUT or (HOLDS_ONLY[0] is not None and cls in HOLDS_ONLY[0]):
        return True
    if "hold_needs_arming" in MUT and not requirements_armed(w):
        return False
    return w.enrol_grace.get(cls, False) or "hold_never_ends" in MUT


def platform_hold_runs(w):
    """Section 4: the platform's latest narrowing holds what it excludes until its hold date,
    armed or not."""
    if ("held_ignores_platform_narrowing" in MUT or "~holds_run" in MUT
            or (HOLDS_ONLY[0] is not None and "platform" in HOLDS_ONLY[0])):
        return True
    if "hold_needs_arming" in MUT and not requirements_armed(w):
        return False
    return not w.narrowing_due


def under_hold(w, x, level):
    """Section 4: a factor a rise excludes, counting only under the rise's hold."""
    if x.cls in w.withdrawn:
        return True
    if fields_refuse((w.accepted_algs, w.pq_transport), x.alg, x.transport):
        return True
    org = org_of(w, level)
    return org is not None and fields_refuse(org_fields(w, org, None), x.alg, x.transport)


def req_ident(req, level):
    """Section 4: a requirement's identity under a hold: its setting level and its minimum level."""
    if "hold_identity_by_object" in MUT:
        return id(getattr(req, "base", req))
    return (getattr(req, "setter", None) or level_key(level), req.min_level)


def level_key(level):
    return ("platform",) if level[0] == "platform" else tuple(level)


def slot_ident(owner, attr, r):
    if "hold_identity_by_object" in MUT:
        return id(r)
    key = ("platform",) if attr in ("super_admin_req", "platform_member_req") else (
        ("org", owner.oid) if isinstance(owner, Org) else ("team", owner.tid))
    return (r.setter or key, r.min_level)


def met_at_rise(snapshot, req, level):
    """Section 4: a factor a rise excludes counts, under the rise's hold, for every requirement it
    met before the rise: a minimum level of that setting level in force then (the account level
    imports them)."""
    if req is None or level[0] == "account" or snapshot is None:
        return True
    return req_ident(req, level) in snapshot or "hold_counts_for_new_reqs" in MUT


def holding(w, acct, c):
    """Rule 11: a credential of a class withdrawn without being named broken is held while
    the withdrawal's hold runs (a probe may also set it per credential)."""
    if c.kind == "passkey" and "passkey_grace_ignored" in MUT:
        return False
    return w.withdrawn.get(c.cls) is False and (c.in_grace or hold_runs(w, c.cls))


def class_counts(w, acct, p, level, req=None):
    """Rule 7 and section 5: a class counts where the level accepts it. A class withdrawn
    without being named broken still counts for a requirement that stood before the
    withdrawal, never for one the withdrawal added, and elsewhere while its factor is held.
    The account level judges classes by the platform policy only."""
    if p.kind in ("password", "link"):
        return True
    cls = p.cls
    if w.withdrawn.get(cls) is True and "~unbreak" not in MUT:
        return False
    if fields_refuse((w.accepted_algs, w.pq_transport), p.alg, p.transport):
        if not platform_hold_runs(w):
            return False   # the platform's narrowing, past its hold date, at every level
        if fields_refuse(w.pre_narrow_fields, p.alg, p.transport):
            return False
        if "hold_at_setter_only" in MUT and level[0] != "platform":
            return False
        if not met_at_rise(w.narrow_reqs, req, level):
            return False
    org = org_of(w, level)
    if org is not None and cls in w.orgs[org].refused_classes:
        return False
    if org is not None and "counts_ignore_alg_transport" not in MUT and fields_refuse(
            org_fields(w, org, req), p.alg, p.transport):
        o = w.orgs[org]
        holds = ((getattr(o, "narrowing_hold", False) or "hold_never_ends" in MUT or "~holds_run" in MUT
                  or (HOLDS_ONLY[0] is not None and o.oid in HOLDS_ONLY[0]))
                 and "narrowing_binds_at_once" not in MUT)
        if "hold_at_setter_only" in MUT and level[0] == "team":
            holds = False
        if not (holds and o.pre_narrow_fields is not None
                and not fields_refuse(o.pre_narrow_fields, p.alg, p.transport)
                and met_at_rise(o.narrow_reqs, req, level)):
            return False
    if (level[0] == "account" and req is not None and req.org is not None
            and "account_imports_classes" in MUT and cls in w.orgs[req.org].refused_classes):
        return False
    if cls not in PLATFORM_DEFAULT_CLASSES | w.reopened_factor:
        return False
    if cls in w.withdrawn and not (w.withdrawn[cls] is True and "~unbreak" in MUT):
        c = acct.creds.get(p.cid)
        if req is not None and level[0] != "account":
            return c is not None and holding(w, acct, c) and met_at_rise(w.rise_reqs.get(cls), req, level)
        if "withdrawn_counts_nothing_held" in MUT:
            return False
        return c is not None and holding(w, acct, c)
    return True


def counts(w, acct, proof, level, session, req=None):
    """Rule 7: the level trusts every anchor (Rule 6), allows the method, accepts the class.
    An identity provider's signature class decides only whether its amr is usable (section 6)."""
    if proof.kind == "email_otp" and "email_otp_never_counts" in MUT:
        return False
    if proof.kind == "email_otp":
        if level[0] not in ("org", "team"):
            return False
        if not w.orgs[org_of(w, level)].email_otp:
            return False
        if "no_pairing_ban" in MUT:
            return True
        return not any(MAIL in o.anchors for o in session if o is not proof)
    if MAIL in proof.anchors and not (level[0] == "account" and "account_trusts_mail" in MUT):
        return False
    if not class_counts(w, acct, proof, level, req):
        return False
    return proof.anchors <= trust(w, acct, level)


def amr_sets(required):
    """Section 6: required_amr is a list of alternative method sets; a flat list is one set."""
    if required and all(isinstance(m, str) for m in required):
        return [tuple(required)]
    return [tuple(s) for s in required]


def amr_allowed(family):
    """Section 6: the values a set draws its method from, for an issuer family: a closed allow-list;
    mfa and its aggregates, a push, the first-factor, mailbox and phone methods and unknown values
    never."""
    if "amr_family_ignored" in MUT:
        allow = set().union(*AMR_ALLOW.values())
    else:
        allow = set(AMR_ALLOW.get(family, AMR_ALLOW["generic"]))
    if "bare_mfa_accepted" in MUT:
        allow |= BARE_AMR
    if "first_factor_amr_accepted" in MUT:
        allow |= FIRST_FACTOR_AMR
    if "mailbox_amr_accepted" in MUT:
        allow |= MAILBOX_AMR - {"otp"}
    if "otp_counts" in MUT:
        allow |= {"otp"}
    if "push_counts" in MUT:
        allow |= push_values(family)
    return allow


def amr_set_ok(s, family):
    """Section 6: a set holds at least one allow-listed method; beside it, only a knowledge factor
    or a biometric (never alone); a possession value with nothing beside it stands only where its
    family documents user verification (Entra ID's fido and hwk)."""
    s = set(s)
    allow = amr_allowed(family)
    methods = s & allow
    if not methods:
        return False
    rest = s - allow
    if "companion_refused" in MUT and rest:
        return False
    if rest - AMR_COMPANION:
        return False
    if len(methods) != 1 and "set_names_two_methods" not in MUT:
        return False   # section 6: a set names exactly one method of the allow-list
    if rest or "lone_possession_stands" in MUT:
        return True
    lone = AMR_LONE.get(family, set()) | (FIRST_FACTOR_AMR if "first_factor_amr_accepted" in MUT else set())
    if "entra_hwk_not_lone" in MUT and family == "entra":
        lone = lone - {"hwk"}
    if "okta_lone_stands" in MUT and family == "okta":
        lone = lone | {"pop", "phr"}
    if "amr_family_ignored" in MUT:
        lone = set().union(*AMR_LONE.values())
    if "push_counts" in MUT:
        lone = lone | push_values(family)
    return methods <= lone


def amr_names_methods(required, family="generic"):
    """Section 6: at least one of required_amr's sets is one the allow-list admits."""
    sets = amr_sets(required)
    if "amr_open_list" in MUT:
        return any(set(s) - BARE_AMR - FIRST_FACTOR_AMR - MAILBOX_AMR for s in sets)
    return any(s and amr_set_ok(s, family) for s in sets)


def amr_met(p):
    """Section 6: the token asserts every method of one admitted set; sets are alternatives."""
    sets = [s for s in amr_sets(p.required_amr)
            if s and ("amr_open_list" in MUT or amr_set_ok(s, p.family))]
    if "amr_sets_conjunctive" in MUT:
        sets = [tuple(set().union(*sets))] if sets else []
    return any(set(s) <= set(p.asserted_amr) for s in sets)


def idp_amr_usable(w, p):
    """Section 6: the flag, a required_amr that names methods and that the token asserts, a
    signature class in the allow-list for that provider (pq, interim, and what the platform
    reopened for it under its current issuer)."""
    if p.flagged and not p.required_amr and "flag_alone_counts" in MUT:
        return p.sig_class in ("pq", "interim")
    if flag_void(p) and "google_flag_allowed" not in MUT:
        return False   # decision 2: a flag on Google's or GitHub's connector or issuer counts nowhere
    if not p.flagged or not p.required_amr or not amr_names_methods(p.required_amr, p.family):
        return False
    if not amr_met(p):
        return False
    if "amr_ignores_signature_class" in MUT:
        return True
    return p.sig_class in ("pq", "interim") or (p.sig_class, p.issuer) in w.reopened_sig.get(p.pid, set())


def proof_level(w, p):
    """Section 3: a primary credential's proof is aal1, a passkey's with user verification
    phishing_resistant, an identity-provider proof whose amr stands for the second factor aal2."""
    if p.kind == "link" and "idp_level_always_aal2" not in MUT:
        return "aal2" if multi(w, p) else "aal1"
    if p.kind == "link":
        return "aal2"
    return p.level


def multi(w, proof):
    """Rule 8, second bullet: multi-factor by itself. Before arming, idp_satisfies_mfa
    stands for nothing (section 9)."""
    if proof.kind == "passkey":
        return proof.uv
    if proof.kind == "link":
        if not step_ups_armed(w):
            return False
        if getattr(proof, "unconfirmed", False) and "unconfirmed_multi_elsewhere" not in MUT:
            return False   # section 4: a link another lineage wrote before the first enrolment
        if getattr(proof, "unmet", False) and "unmet_link_multi" not in MUT:
            return False   # a link an act that met no step-up wrote, until proven
        return idp_amr_usable(w, w.providers[proof.provider])
    return False


def _claims(w):
    """Every arm step after mfa-records-armed, its armed state and its claim."""
    out = [("enforcement", w.armed, getattr(w, "enforcement_claim_seq", 0)),
           ("step_up", w.step_up_armed, getattr(w, "step_up_claim_seq", 0))]
    if "writer_steps_late_only" in MUT:
        out = []
    out += [("idp", w.idp_trust_armed, getattr(w, "idp_claim_seq", 0)),
            ("webauthn", w.webauthn_armed, getattr(w, "webauthn_claim_seq", 0)),
            ("passkey", w.passkey_armed, getattr(w, "passkey_claim_seq", 0))]
    running = WRITER_STEPS[0]   # the reading binary applies the rule for the steps it knows only
    return out if running is None else [x for x in out if x[0] in running]


def written_after(c, claim):
    """A record its writer's clock stamped reads as written after a claim unless it precedes it by more than
    the clock-skew bound (stamp_minutes_before: how far before the claim its writer's clock put it)."""
    before = getattr(c, "stamp_minutes_before", None)
    if before is not None:
        return stamped_after_claim(before)
    return getattr(c, "written_seq", 1 << 60) > claim


def stale_writer(w, c):
    """Rule 4: a factor, a passkey or a recovery-code batch written after a step's claim by a binary that
    lacked the claimed step."""
    ws = getattr(c, "writer_steps", None)
    if ws is None:
        return False
    for tag, armed, claim in _claims(w):
        if armed and tag not in ws and written_after(c, claim):
            return True
    return False


def held(w, acct, c):
    """Rule 11: a factor, code or passkey is held when the platform accepts its class, or
    while the hold of a withdrawal that did not name its class broken runs. A binary reads a kind
    it does not know as enrolled, never held. A seed, a credential record or a batch's pepper
    no live ring key opens cannot verify anything."""
    if c.kind not in CHALLENGE_KINDS | {"passkey"}:
        return False
    rk = getattr(c, "ring_key", None)
    if rk is not None and rk not in getattr(w, "live_keys", {rk}):
        return False
    if stale_writer(w, c) and "stale_writer_factor_held" not in MUT:
        return False   # Rule 4: written after a step's claim by a binary that lacked the step
    if w.known_kinds is not None and c.kind not in w.known_kinds:
        return False
    if c.kind == "recovery" and not c.codes:
        return False
    if (fields_refuse((w.accepted_algs, w.pq_transport), getattr(c, "alg", None), getattr(c, "transport", "pq"))
            and not platform_hold_runs(w)):
        return False   # the platform's narrowing, past its hold date: held no more
    if ((w.withdrawn.get(c.cls) is None or (w.withdrawn.get(c.cls) is True and "~unbreak" in MUT))
            and c.cls in PLATFORM_DEFAULT_CLASSES | w.reopened_factor):
        return True
    if c.kind == "passkey" and "passkey_grace_ignored" in MUT:
        return False
    return holding(w, acct, c)


def held_second(w, acct, c):
    return c.kind in SECOND_FACTOR_KINDS and held(w, acct, c)


def held_challenge(w, acct, c):
    """Rule 11: a held second factor or recovery code answers the challenge."""
    return c.kind in CHALLENGE_KINDS and held(w, acct, c)


def held_answer(w, acct, c):
    """Rule 11: a held second factor, a held recovery code or a held passkey answers the
    challenge of a sign-in through another primary credential."""
    if c.kind == "passkey" and "passkey_disarms_challenge" not in MUT:
        return held(w, acct, c)
    return held_challenge(w, acct, c)


def challenged(w, acct):
    """Rule 11: an account that is enrolled or has a passwordless passkey, held or not, is
    challenged at sign-in, and owes a held factor's proof or a multi-factor one."""
    if enrolled(acct):
        return True
    if "passkey_disarms_challenge" in MUT:
        return False
    if "passkey_challenge_needs_held" in MUT:
        return any(c.kind == "passkey" and held(w, acct, c) for c in acct.creds.values())
    return any(c.kind == "passkey" for c in acct.creds.values())


def meets(w, acct, req, level, proofs):
    """Rule 8: a recovery code's proof stands for the second factor only while the account
    has a held second factor."""
    c = [p for p in proofs if counts(w, acct, p, level, proofs, req)]
    need = LEVEL_RANK[req.min_level]

    def second(p):
        if p.kind == "recovery" and "codes_are_a_factor" not in MUT:
            if "held_means_record" in MUT:
                return any(x.kind in SECOND_FACTOR_KINDS for x in acct.creds.values())
            if "codes_ignore_level_classes" in MUT:
                return any(held_second(w, acct, x) for x in acct.creds.values())
            return any(held_second(w, acct, x) and class_counts(w, acct, Proof(x), level, req)
                       and not ("codes_ignore_hold" in MUT and under_hold(w, x, level))
                       for x in acct.creds.values())
        return p.kind in REQUIREMENT_SECOND_KINDS

    if any(p.kind in PRIMARY_KINDS for p in c):
        if any(second(p) and LEVEL_RANK[proof_level(w, p)] >= need for p in c):
            return True
    return any(multi(w, p) and LEVEL_RANK[proof_level(w, p)] >= need for p in c)


def levels_of(w, landing):
    """Rule 9: the levels a request lands through."""
    k = landing[0]
    if k == "team":
        return [("platform",), ("org", w.teams[landing[1]].org), landing]
    if k == "org":
        return [("platform",), landing]
    if k == "account":
        return [("platform",), ("account",)]
    if k == "platform":
        return [("platform",)]
    raise ValueError(landing)


def own_act_loss(w, acct, before):
    """Section 4: the account's own act removing a factor, a passkey or a link it needed there: from
    a level it met, the deadline from now, remembering the minimum; inside a running grace, what it
    still met there restricts it at once until it meets that again."""
    for k, r, lv, lvl in before:
        after = met_level(w, acct, r, lv)
        if rank_of(after) >= rank_of(lvl) or "own_act_gets_grace" in MUT:
            continue
        key = deadline_key(k, r)
        if lvl != r.min_level:
            if "grace_loss_waits" not in MUT:
                lose(w, acct, key, lvl)   # inside a running grace
            continue
        if "own_act_lost_only" in MUT:
            lose(w, acct, key, lvl)
            continue
        acct.deadlines[key] = "now"   # it met the level: the deadline from now
        acct.deadline_min[key] = max([acct.deadline_min.get(key), r.min_level], key=rank_of)
        acct.deadline_since[key] = getattr(w, "policy_clock", 0)


def met_before(w, acct):
    return [(k, r, lv, met_level(w, acct, r, lv)) for k, r, lv in held_to(w, acct)]


def no_proof_loss(w, acct, before):
    """Section 4: a removal no proof authorized keeps binding, until that level's deadline, what the removed
    credential met there, as its ghost keeps counting at the account level (Rule 6)."""
    if "no_proof_removal_unbinds" in MUT:
        return
    for k, r, lv, lvl in before:
        if lvl is not None and rank_of(met_level(w, acct, r, lv)) < rank_of(lvl):
            lose(w, acct, deadline_key(k, r), lvl)


def took(acct, cids):
    """An act no proof authorized took these links: their identities may be linked again (relink)."""
    acct.relinkable = getattr(acct, "relinkable", set()) | {(cid, acct.creds[cid].provider) for cid in cids
                                                            if cid in acct.creds}


def relink(w, acct, session, cid, provider):
    """Section 4: the restricted credential links again the identity a removal no proof authorized took, on
    that identity's fresh proof at its provider (the link flow's retry). Written by an act that met no step-up,
    it is no multi-factor proof and proves no first enrolment until a sign-in proves it (section 3)."""
    if "relink_refused" in MUT:
        return False
    if session and revoked(acct, session) and "relink_ignores_revocation" not in MUT:
        return False
    if (cid, provider) not in getattr(acct, "relinkable", set()) and "relink_any" not in MUT:
        return False
    c = Cred(cid, "link", provider=provider)
    last = [q for q in (session or []) if q.challenge == max(x.challenge for x in session)] if session else []
    c.anchors = union(last) | own_anchor(w, c)
    c.acct_cap = trust(w, acct, ("account",)) | own_anchor(w, c)
    c.lineage = session[-1].lineage if session else None
    c.unmet_written = True
    acct.add(c)
    acct.relinkable.discard((cid, provider))
    return True


def lose(w, acct, key, lvl):
    """Section 4: what the account met at a level before its own act, a class named broken or a
    hold date took it restricts it at once, until it meets that again; the level's deadline stays.
    lost_marks_deadline reverses it: the at-once restriction sets the deadline to now."""
    if "lost_marks_deadline" in MUT:
        acct.deadlines[key] = "now"
        return
    acct.lost[key] = max([acct.lost.get(key), lvl], key=rank_of)


def level_met(w, acct, key, r):
    """Section 4: the account meets its setting level: the strongest minimum level the level failed
    it at while its deadline ran, unless the level's own policy edit, made after the deadline
    remembered it, lowered that requirement. A level's requirements share its class, method and
    trust, so meeting that minimum is meeting every requirement of the level: clearing is per
    level."""
    strong = acct.deadline_min.get(key)
    lowered = getattr(r, "lowered", 0) > acct.deadline_since.get(key, 0)
    if lowered and "lowering_clears_any" not in MUT:
        for k, rr, lv in held_to(w, acct):
            if deadline_key(k, rr) == key and rr is not r and not could_meet(w, acct, rr, lv, lv):
                return False   # it must then meet every requirement of that level in force
    if (strong is not None and LEVEL_RANK[strong] > LEVEL_RANK[r.min_level]
            and not lowered and "deadline_cleared_by_weaker" not in MUT):
        return False
    return True


def deadline_key(key, r):
    """Section 4: the setting level a requirement's deadline is kept under."""
    key = r.setter or key
    if "deadline_per_requirement" in MUT:
        key = (key, id(r))
    if "levels_share_deadline" in MUT:
        key = "account"
    return key


def binds(w, acct, key, r, level):
    """Section 4: one deadline per (account, setting level). A level's requirement binds an
    account that meets it, and one that does not once the level's deadline has passed. The
    deadline is set at the first armed evaluation that finds the account failing the level, the
    platform's enrolment grace from then (from now when the failure is the account's own act, or
    only a class named broken that it met the level with; at a rise's hold date when it met the
    level until then and fails it only because of that rise), kept while it fails, cleared once it
    meets the level, and it outlives a demotion and a departure. It is read only against the
    requirements in force now. During the grace the level still binds the account at the strongest
    requirement its held factors meet there."""
    if r is None:
        return None
    key = deadline_key(key, r)
    if could_meet(w, acct, r, level, level):
        if "met_level_waits_deadline" in MUT and not r.deadline_passed:
            return None
        if key in acct.deadlines and "deadline_kept_once_met" not in MUT and level_met(w, acct, key, r):
            del acct.deadlines[key]
            acct.deadline_min.pop(key, None)
        return r
    if rank_of(r.min_level) > rank_of(acct.deadline_min.get(key)):
        acct.deadline_since[key] = getattr(w, "policy_clock", 0)
    acct.deadline_min[key] = max([acct.deadline_min.get(key), r.min_level], key=rank_of)
    d = acct.deadlines.get(key)
    existed = d is not None
    if d is None:
        if "broken_cuts_grace" in MUT and any(w.withdrawn.values()):
            d = "now"
        elif fails_only_by_hold_end(w, acct, r, level) and "hold_then_fresh_deadline" not in MUT:
            acct.deadline_by_hold = getattr(acct, "deadline_by_hold", set()) | {key}
            ended = getattr(w, "holds_ended_unarmed", set())
            if (ended and "prearming_hold_cuts_grace" not in MUT
                    and (only_by_holds(w, acct, r, level, ended) if "prearming_any_hold" not in MUT
                         else (org_of(w, level) in ended or any(c in ended for c in w.withdrawn)))):
                d = r   # the hold dates passed before arming: the grace from this first armed evaluation
            else:
                d = "now"   # the rise's hold date has passed: the hold was the grace
        else:
            d = r
        acct.deadlines[key] = d
    now_lvl = met_level(w, acct, r, level)
    if d != "now" and not d.deadline_passed and "broken_met_gets_grace" not in MUT:
        unbroken = with_mut("~unbreak", met_level, w, acct, r, level)
        if rank_of(unbroken) > rank_of(now_lvl):
            lose(w, acct, key, unbroken)   # what it met, taken by a class named broken: at once
    if (existed and key not in getattr(acct, "deadline_by_hold", set()) and d != "now"
            and not d.deadline_passed and "hold_end_waits_other_grace" not in MUT):
        held_lvl = with_mut("~holds_run", met_level, w, acct, r, level)
        if rank_of(held_lvl) > rank_of(now_lvl):
            lose(w, acct, key, held_lvl)   # what it met, ended by a hold date: at that date
    if "grace_restricts" in MUT:
        return r
    lost = acct.lost.get(key)
    if lost is not None and rank_of(now_lvl) >= rank_of(lost):
        del acct.lost[key]   # it meets again what it lost: back in the level's grace
        lost = None
    if d == "now" or d.deadline_passed:
        return r
    if "grace_binds_nothing" in MUT:
        return None
    if lost is not None and rank_of(lost) > rank_of(now_lvl):
        held = Req(lost, deadline_passed=True, org=r.org, setter=r.setter)
        held.base = r
        return held   # it met this there before its own act, a break or a hold end took it
    return strongest_met(w, acct, r, level)


def fails_only_by_hold_end(w, acct, r, level):
    """Section 4: the account met the level until a rise's hold date and fails it only because of
    that rise: it would meet it were every hold still running."""
    MUT.add("~holds_run")
    try:
        return could_meet(w, acct, r, level, level)
    finally:
        MUT.discard("~holds_run")


def only_by_holds(w, acct, r, level, ended):
    """Section 4: the account fails the level only because of rises whose hold dates passed before
    requirements were armed: it would meet it were those holds, and only those, still running."""
    HOLDS_ONLY[0] = set(ended)
    try:
        return could_meet(w, acct, r, level, level)
    finally:
        HOLDS_ONLY[0] = None


def strongest_met(w, acct, r, level):
    """Section 4: during a level's grace the level still binds the account at the strongest
    requirement its held factors meet there, at most the one in force."""
    for lvl in sorted(LEVEL_RANK, key=LEVEL_RANK.get, reverse=True):
        if lvl == "aal1" or LEVEL_RANK[lvl] >= LEVEL_RANK[r.min_level]:
            continue
        capped = Req(lvl, deadline_passed=r.deadline_passed, org=r.org, setter=r.setter)
        capped.base = r
        if could_meet(w, acct, capped, level, level):
            return capped
    return None


def with_mut(token, fn, *args):
    """Read the model with an internal reading forced (every hold running, no class broken)."""
    MUT.add(token)
    try:
        return fn(*args)
    finally:
        MUT.discard(token)


def met_level(w, acct, r, level):
    """Section 4: the strongest minimum level of r's setting level the account's credentials, held
    factors and multi-factor proofs, meet there now, at most r's own; None when none."""
    if could_meet(w, acct, r, level, level):
        return r.min_level
    capped = strongest_met(w, acct, r, level)
    return capped.min_level if capped is not None else None


def rank_of(lvl):
    return LEVEL_RANK[lvl] if lvl is not None else 0


def held_to(w, acct):
    """Section 4: each (setting level, requirement, level) the account is held to, armed."""
    if not requirements_armed(w):
        return []
    out = []
    if acct.super_admin and w.super_admin_req is not None:
        out.append((("platform",), w.super_admin_req, ("platform",)))
    if acct.orgs(w) and w.platform_member_req is not None:
        out.append((("platform",), w.platform_member_req, ("platform",)))
    for o in sorted(acct.orgs(w)):
        if w.orgs[o].req is not None:
            out.append((("org", o), w.orgs[o].req, ("org", o)))
    for t in sorted(acct.teams):
        if w.teams[t].req is not None:
            out.append((("team", t), w.teams[t].req, ("team", t)))
    return out


def binding(w, acct, landing):
    """Section 4: an exemption lifts every requirement but the platform's super_admin one."""
    out = _binding(w, acct, landing)
    if acct.exempt:
        keep = binds(w, acct, ("platform",), w.super_admin_req, ("platform",)) if acct.super_admin else None
        if "exemption_lifts_super_admin" in MUT:
            keep = None
        out = [(lv, r) for lv, r in out if keep is not None and r is keep]
    return out


def _binding(w, acct, landing):
    """Rule 9: each (level, requirement) that binds the session. None binds before arming
    (section 9). The platform's super_admin requirement binds at every landing; at a team
    or an org, each level holds the account to its requirement for the account's role there
    under its own trust; at the account level, every requirement that binds the account in
    any of its orgs and teams, whichever level set it, brings its minimum level only."""
    if not requirements_armed(w):
        return []
    out = []
    if acct.super_admin and not (landing[0] == "account" and "account_level_skips_super_admin" in MUT):
        r = binds(w, acct, ("platform",), w.super_admin_req, ("platform",))
        if r:
            out.append((("platform",), r))
    k = landing[0]
    if k in ("team", "org"):
        org = org_of(w, landing)
        if org in acct.orgs(w):
            r = binds(w, acct, ("platform",), w.platform_member_req, ("platform",))
            if r:
                lv = ("org", org) if "platform_req_under_org_trust" in MUT else ("platform",)
                out.append((lv, r))
            r = binds(w, acct, ("org", org), w.orgs[org].req, ("org", org))
            if r:
                out.append((("org", org), r))
        if k == "team" and landing[1] in acct.teams:
            r = binds(w, acct, landing, w.teams[landing[1]].req, landing)
            if r:
                out.append((landing, r))
    if k in ("team", "org") and "strongest_field_merged" in MUT:
        rest = [(lv, r) for lv, r in out if not (acct.super_admin and r is w.super_admin_req)]
        if rest:
            top = max((r.min_level for _, r in rest), key=lambda lv: LEVEL_RANK[lv])
            out = [(lv, r) for lv, r in out if (lv, r) not in rest] + [(("org", org_of(w, landing)), Req(top))]
    if k == "account":
        for org in sorted(acct.orgs(w)):
            r = binds(w, acct, ("platform",), w.platform_member_req, ("platform",))
            if r and armed_can_meet(w, None, r):
                out.append((("account",), Req(r.min_level)))
            r = binds(w, acct, ("org", org), w.orgs[org].req, ("org", org))
            if r and armed_can_meet(w, org, r):
                out.append((("account",), Req(r.min_level, org=org)))
        for t in sorted(acct.teams):
            r = binds(w, acct, ("team", t), w.teams[t].req, ("team", t))
            if r and armed_can_meet(w, w.teams[t].org, r):
                out.append((("account",), Req(r.min_level, org=w.teams[t].org)))
    return out


def armed_can_meet(w, org, r):
    """Rule 9: at the account level a requirement brings its minimum level only while its setting level
    accepts a method, a class and an algorithm, armed, that can meet it."""
    return "account_req_unguarded" in MUT or level_can_meet(w, org, r.min_level)


def reanchor_plan(w, acct, creds, landing):
    """Rule 5: only removes; only the proofs the challenge itself verifies take part; a
    qualifying proof counts at a level of the landing scope and its anchors (with C's own
    provider anchor) are a strict subset of C's; several qualifying sets give their least one
    when it exists, else nothing; every candidate is judged on the anchors held before the
    challenge; an email OTP re-anchors nothing."""
    before = {c.cid: c.anchors for c in creds}
    pre = [Proof(c, before[c.cid]) for c in creds]
    lvls = levels_of(w, landing)
    plan = {}
    for c in creds:
        if c.kind == "email_otp":
            continue
        cands = []
        for p in pre:
            if p.cid == c.cid or p.kind == "email_otp":
                continue
            if not any(counts(w, acct, p, lv, pre) for lv in lvls):
                continue
            own = frozenset() if "provider_sheds_own_anchor" in MUT else own_anchor(w, c)
            s = p.anchors | own
            if "reanchor_replaces" in MUT:
                if s != before[c.cid]:
                    cands.append(s)
            elif s < before[c.cid]:
                cands.append(s)
        if not cands:
            continue
        if "incomparable_pick_first" in MUT:
            plan[c.cid] = (sorted(cands, key=len)[0], c.version)
            continue
        least = [s for s in cands if all(s <= t for t in cands)]
        if least:
            plan[c.cid] = (least[0], c.version)
    return plan


def apply_plan(acct, plan, why):
    """Rule 5: a compare-and-set on the credential's version, so a credential a writer
    replaced meanwhile keeps the anchors that writer gave it."""
    for cid, (anchors, version) in sorted(plan.items()):
        c = acct.creds.get(cid)
        if c is None:
            continue
        if c.version != version and "cas_ignored" not in MUT:
            continue
        c.anchors = anchors
        if cid in acct.manifest and "record_not_updated_on_reanchor" not in MUT:
            acct.manifest[cid] = (counted_for(c), acct.manifest[cid][1])   # in the same write
            acct.manifest_meta[cid] = (c.kind, c.provider, MAIL in c.anchors, next_id())
        acct.audit.append(("reanchor", cid, sorted(anchors), why))


def could_meet(w, acct, req, level, landing):
    """Rule 10, first bullet: held credentials whose proofs, Rule 5 applied between them,
    would meet the requirement; the mailbox counts as held where the level allows the OTP."""
    factors = [c for c in acct.creds.values() if c.kind in REQUIREMENT_SECOND_KINDS
               and (c.kind != "recovery" or c.codes)]
    org = org_of(w, level)
    if (org is not None and w.orgs[org].email_otp and "couldmeet_no_mailbox" not in MUT
            and not any(c.kind == "email_otp" for c in factors)):
        factors.append(Cred("~mailbox", "email_otp", [MAIL], cls="symmetric"))
    for p in acct.primaries():
        for f in [None] + factors:
            creds = [p] + ([f] if f else [])
            plan = reanchor_plan(w, acct, creds, landing)
            proofs = [Proof(c, plan[c.cid][0] if c.cid in plan else c.anchors) for c in creds]
            if meets(w, acct, req, level, proofs):
                return True
    return False


def token_of(session):
    """R33: the personal access token a request's proofs belong to, or None for a session's."""
    for q in session or []:
        t = getattr(q, "token", None)
        if t is not None:
            return t
    return None


def token_stands(w, acct, tok):
    """R33: a token's standing, as CheckStanding and identityFromPAT read it -- its row (revoked, disabled), the
    account's token floors against those it recorded, the account's status --, never its minter's lineage nor the
    account's generation, which a token outlives (section 7: a password change keeps it, a session signed out too)."""
    if token_revoked(acct, tok) or not getattr(tok, "enabled", True):
        return False
    if getattr(tok, "floor", acct.pat_floor) < acct.pat_floor:
        return False
    return acct.status not in ("disabled", "erased")


def _token_row(tok):
    """R33: what a write to a personal access token's row moves -- its revocation, its disabling, its own write
    counter --, or None for a session's write."""
    if tok is None:
        return None
    return getattr(tok, "revoked", False), getattr(tok, "enabled", True), getattr(tok, "row_writes", 0)


def caller_stands(w, acct, session, site):
    """D30: an act's transaction reads again the standing of the credential that makes it -- its lineage's
    revocation and its account's generation --, so a raise that committed after the request's own standing check,
    before the act's reads, ends the act as one that commits during its transaction does (the version). A request
    held between the identity middleware and the act's reads -- a body withheld, which ReadHeaderTimeout alone does
    not bound (pkg/server/server.go:1499) -- otherwise commits for a lineage a raise ended. site names the act."""
    if site + "_trusts_request_standing" in MUT:
        return True
    tok = token_of(session)
    if tok is not None and "token_standing_as_session" not in MUT:
        return token_stands(w, acct, tok)   # R33: its own row and the floors, read again in the transaction
    if any(getattr(q, "access_expired", False) for q in (session or [])):
        return False   # its access token expired while the request was held
    if acct.status in ("disabled", "erased") and "standing_ignores_status" not in MUT:
        return False   # R31: its account's status, read again: a disable or an erasure committed meanwhile
    return not (session and revoked(acct, session))


def bump_stamp(acct):
    """R32: the account's standing stamp, a field of its row that every standing change moves -- a raise outside an
    act, a role write on its grantee -- and that no version check reads, so no loop of such changes starves an act."""
    acct.standing_stamp = getattr(acct, "standing_stamp", 0) + 1


def bump_grant(acct, org):
    """R35: the version of an account's grant in a team and that team's org, which every role writer of that grant
    moves and a flow started there compares: a role write in another team or org moves none of it."""
    acct.grant_stamps = dict(getattr(acct, "grant_stamps", {}))
    acct.grant_stamps[org] = acct.grant_stamps.get(org, 0) + 1


def bump_authority(acct):
    """R35: what a flow a personal access token starts compares of its owner besides the token's own standing -- its
    status and its platform role --, which a raise the token outlives (a session signed out, a reuse revocation) never
    moves."""
    acct.authority_stamp = getattr(acct, "authority_stamp", 0) + 1


def row_key(acct):
    """What a write to an account's row moves, its credential version and its standing stamp: a transaction that
    writes the row reads it at its start and conflicts with any write that lands on it before its commit."""
    return getattr(acct, "version", 0), getattr(acct, "standing_stamp", 0)


def standing_write(w, actor, session, site, role=False):
    """R32 (section 3, The standing at the write): the one helper every write a category gates goes through. One
    transaction reads again its actor's standing -- its access token's expiry, its lineage's revocation, its generation
    and status -- and the authority its admission judged (role: the platform role, read through its annotation), and
    writes its actor's row (R33, _standing_write): a raise, a role revocation or a status change committing during it
    wrote that row too, the write starting again from its reads. It never moves the actor's credential version, so an
    actor's gated writes, its own or a stolen copy's, looped, are no lever on the acts of its account (W2401). R33: a
    personal access token's standing is its own row and the floors (caller_stands, token_stands)."""
    return _standing_write(w, actor, session, site, role)


def _standing_write(w, actor, session, site, role, again=False):
    """R33: the helper's transaction reads its actor's row first and writes it last, by an increment of a write
    counter of its own (row_writes) -- never the standing stamp a flow's callback compares, nor the credential version
    acts commit on, nor a value equal to the one stored, which changes no document and conflicts with nothing: a
    raise, a role revocation or a status change that commits during it wrote that row, and the write starts again
    from its reads (W2602)."""
    key = row_key(actor) + (getattr(actor, "row_writes", 0),)   # its actor's row, as its transaction reads it
    tok = token_of(session)
    tkey = _token_row(tok)   # R33: and the token's row, for a write a personal access token makes
    if session and not caller_stands(w, actor, session, site):
        return False
    if role and "helper_skips_role" not in MUT and not role_read(w, actor):
        return False   # R32: the authority its admission judged, read again: a role revoked since its admission
    inside = getattr(w, "helper_between", None)
    if inside is not None:
        w.helper_between = None
        inside()   # what commits inside its transaction, after its reads, before its commit
    if row_key(actor) + (getattr(actor, "row_writes", 0),) != key and "helper_row_write_noop" not in MUT:
        return False if again else _standing_write(w, actor, session, site, role, again=True)
    if tok is not None and _token_row(tok) != tkey and "helper_skips_token_row" not in MUT:
        return False if again else _standing_write(w, actor, session, site, role, again=True)
    if tok is not None and "helper_skips_token_row" not in MUT:
        tok.row_writes = getattr(tok, "row_writes", 0) + 1   # R33: the token's own write counter, incremented
    if "gated_write_bumps_actor_version" in MUT:
        txn_commit(w, actor)   # the mutant: round 31's text, the actor's credential version written back bumped
    elif "helper_row_write_moves_stamp" in MUT:
        bump_stamp(actor)      # the mutant: the helper's row write taken as a standing change
    else:
        actor.row_writes = getattr(actor, "row_writes", 0) + 1   # R33: a field of its own, incremented
    return True


def expire_access(bearer):
    """The access token of a bearer a request carries expires while the request is held: its middleware judged it
    before."""
    for q in bearer or []:
        q.access_expired = True


def gate_view(primary, lagging):
    """D30 (Reads): every read a sign-in's gate makes -- the password, the factors, codes and passkeys, the marking and
    its designation -- is on the primary, after its root's generation read, as CheckStanding's are: a secondary that
    lags would show the account as it was before an act whose raise the generation read already sees."""
    return lagging if "gate_reads_lagging_secondary" in MUT else primary


def standing_view(primary, lagging):
    """Section 8 (Reads): CheckStanding's and identityFromPAT's reads -- the generation, the lineage, the floors,
    the token's own row -- are on the primary whatever the URI's read preference, as the sign-in's gate reads are."""
    return lagging if "standing_reads_lagging_secondary" in MUT else primary


def txn_commit(w, acct):
    """D29: every act bumps the account's version in its transaction, which commits only on the version it read: two
    concurrent acts on one account conflict, the loser refused (or retried)."""
    if "version_bump_missing" not in MUT:
        acct.version = getattr(acct, "version", 0) + 1


def after_commit_lost(crash_after, piece):
    """A mutant moving piece out of the transaction loses it when the process dies right after the commit."""
    return crash_after == "commit" and piece + "_outside_txn" in MUT


class Died(Exception):
    """A process that dies inside an act: what its writes left stays, nothing after them lands."""


def open_caller_root(w, acct, bearer, spare=False):
    """D29: an act that ends the account's lineages ends its caller's bearer too, and opens its caller's new session
    root at the new generation in the same transaction (NewSessionRoot): a new bearer carrying the caller's lineage
    and proofs on, which no copy of the old one shares; the row reads it in acct.caller_root. spare: a mutant's
    re-stamp of the old bearer, which every copy of it shares."""
    bearer = list(bearer or [])
    if spare:
        root = bearer
    elif "new_root_keeps_lineage" in MUT:
        root = [q.moved(q.lineage) for q in bearer]   # the old lineage's id: a revocation of it ends the root too
    else:
        new, olds = next_id(), {q.lineage for q in bearer}
        root = [q.moved(new) for q in bearer]   # D30: a new root, a lineage of its own (NewSessionRoot)
        if "new_root_leaves_links" not in MUT:
            for c in acct.creds.values():
                if c.kind == "link" and c.lineage in olds:
                    c.lineage = new   # the links its old lineage wrote move to it, as a step-up's new lineage takes them
            w.retired_by_step_up |= olds   # so that lineage's token, presented later, is refused and removes nothing
    for q in root:
        q.generation = acct.generation
    acct.caller_root = root
    return root


def marked_lineage(w, acct, proofs):
    """Section 4: on a marked account, a lineage opened through no designated password reaches only the restricted
    credential at every request, whenever it opened, before the marking included: a marking no revocation precedes --
    the pod's when mfa-records-armed arms it, a boot's, an own removal's -- leaves no older lineage its full power."""
    if not w.records_armed and "unread_pod_enforces_marking" not in MUT:
        return False   # a pod that has not read mfa-records-armed enforces no marking (convergence window)
    if any(getattr(p, "marked_restricted", False) for p in proofs):
        return True
    dv = getattr(acct, "reset_pw_version", None)
    return bool(acct.reset_marker and "marking_restricts_signins_only" not in MUT
                and not any(p.kind == "password" and dv is not None and p.pw_version == dv
                            and (p.cid == "P" or "stand_in_counts_as_designated" in MUT)   # a stand-in names none
                            for p in proofs))


def evaluate(w, acct, proofs, landing):
    """Rule 10, with Rule 11's account that holds no held factor and no code: restricted at
    every request, armed or not, whatever its primary proof, its tokens included."""
    if any(getattr(p, "post_claim", False) for p in proofs) and "post_claim_standin_counts" not in MUT:
        return "restricted"   # section 9: the hatch's dormancy is its own pod's, never a credential the fleet honours
    if marked_lineage(w, acct, proofs):
        return "restricted"   # section 8: a sign-in the marking restricts completes nothing, at every request
    if (challenged(w, acct) and not any(held_answer(w, acct, c) for c in acct.creds.values())
            and "evaluate_ignores_no_held" not in MUT
            and not ("no_held_needs_arming" in MUT and not requirements_armed(w))
            and not ("multi_skips_no_held" in MUT
                     and any(multi(w, p) and counts(w, acct, p, ("account",), proofs) for p in proofs))):
        return "restricted"
    if (any(getattr(p, "risk_skipped", False) for p in proofs) and landing_requires(w, acct, landing)
            and "on_risk_spills" not in MUT
            and ("risk_skip_sticks" in MUT
                 or not any(p.kind in CHALLENGE_KINDS | {"passkey"} and p.cid in acct.creds
                            and held(w, acct, acct.creds[p.cid]) for p in proofs))):
        return "step_up_required"   # section 4: on_risk applies only where every level leaves
                                    # enrolment optional: elsewhere the skipped factor is asked
    primaries = [p for p in proofs if p.kind in PRIMARY_KINDS]
    if (protected(w, acct) and primaries and all(MAIL in p.anchors for p in primaries)
            and not any(p.kind in CHALLENGE_KINDS and p.cid in acct.creds
                        and held(w, acct, acct.creds[p.cid]) for p in proofs)
            and "mail_lineage_heals" not in MUT):
        return "restricted"   # Rule 11: a lineage a mailed primary opened stays restricted
    unmet = [(lv, r) for lv, r in binding(w, acct, landing) if not meets(w, acct, r, lv, proofs)]
    if not unmet:
        return "full"
    if all(could_meet(w, acct, r, lv, landing) for lv, r in unmet):
        return "step_up_required"
    return "restricted"


# ---------------------------------------------------------------- section 3

def counts_at_account(w, acct, cred):
    pr = prove(w, cred)
    return counts(w, acct, pr, ("account",), [pr])


def _own_removal_marks(w, acct):
    """Section 8: once mfa-records-armed is read, an act that leaves the account at the declared address holding no
    factor, code or passkey marks it protected until it enrols in that act's own write, designating as a boot's
    marking does, so its mailbox never resets it untainted between that act and the next boot."""
    if (acct is getattr(w, "declared_admin", None) and w.records_armed and not challenged(w, acct)
            and not acct.reset_marker and "own_removal_leaves_declared_unmarked" not in MUT):
        acct.reset_marker, acct.sticky, acct.flag_kept = True, False, False
        acct.reset_pw_version = _designated(w, acct)


def consume_code(w, acct, cred, authorizing):
    """A recovery code is single use; the last one taken away is an act Rule 3 judges."""
    txn_commit(w, acct)   # D29: the act's transaction bumps the account's version
    was = snapshot(w, acct)
    cred.codes -= 1
    if cred.codes <= 0:
        del acct.creds[cred.cid]
        if "own_code_consumption_unversioned" not in MUT:
            acct.source_version = getattr(acct, "source_version", 0) + 1   # section 3: in the consuming write
        _own_removal_marks(w, acct)
        after_loss(w, acct, was, authorizing, "last recovery code consumed")


def sign_in(w, acct, primary, second=None, landing=None, on_risk=False, risk=False):
    """Opening: Rule 11 (the held-factor challenge, and a mailed primary on a protected
    account), then Rule 5, then Rule 10. Returns (outcome, session proofs); 'challenge'
    opens nothing."""
    landing = landing or ("team", acct.default_team)
    reconcile(w, acct)
    lazy_migrate(w, acct)
    read_password(acct, w)
    acct.row_seq = next_id()   # the login stamp (PatchUser last_login_at) moves updated_at
    gen0 = acct.generation   # NewSessionRoot: the root's generation, read before the gate reads what proves the account
    pc = acct.creds[primary]
    rk = getattr(pc, "ring_key", None)
    if (pc.kind == "passkey" and rk is not None and rk not in getattr(w, "live_keys", {rk})
            and "passkey_signs_in_unopened" not in MUT):
        return "refused", None   # its record no live ring key opens: it verifies nothing
    sc = acct.creds[second] if second else None
    creds = [pc] + ([sc] if sc else [])
    if acct.reset_marker and "reset_any_primary_signs_in" not in MUT:
        def reset_pw(c):   # the password an administrator's reset wrote, or its rotation
            return (c is not None and c.cid == "P" and c.version == getattr(acct, "reset_pw_version", None)
                    and not presented_replaced(w, acct, "signin"))   # presented: checked against replaced verifiers
        if not (reset_pw(pc) or reset_pw(sc)):
            if reset_pw(acct.creds.get("P")):
                return "challenge", None
            pr = prove(w, pc, challenge=next_id(), lineage=next_id(), opening=True)
            if "marked_session_unrestricted" not in MUT:
                pr.marked_restricted = True   # the restricted credential, at every request of this lineage
            return "restricted", stamp(acct, [pr])
    pre = prove(w, pc)
    skipped = False
    if challenged(w, acct):
        counts_acct = counts(w, acct, pre, ("account",), [pre])
        lorg = org_of(w, landing) if landing[0] in ("team", "org") else None
        if not on_risk and "org_sets_on_risk" in MUT and lorg is not None and w.orgs[lorg].on_risk:
            on_risk = True    # section 4: only the platform sets on_risk
        if on_risk and w.slice < SIGNALS_SLICE and "on_risk_before_signals" not in MUT:
            on_risk = False   # section 4: the platform refuses on_risk until the adaptive signals ship
        unproven = ((getattr(pc, "unconfirmed", False) and "unconfirmed_no_risk" not in MUT)
                    or (getattr(pc, "unmet_written", False) and "unmet_link_multi" not in MUT
                        and "unmet_link_no_risk" not in MUT))
        uncounted = not counts_acct and "uncounted_primary_no_risk" not in MUT
        asked = (not on_risk) or risk or uncounted or unproven
        skip = (multi(w, pre) and (counts_acct or "challenge_ignores_account_count" in MUT)
                and not getattr(pc, "unconfirmed", False))
        if sc is not None and sc is not pc and held_answer(w, acct, sc):
            pc.unconfirmed = False   # proven beside a held factor
        skipped = not asked and not skip and not (sc is not None and sc is not pc and held_answer(w, acct, sc))
        if asked and not skip and not (sc is not None and sc is not pc and held_answer(w, acct, sc)):
            if (any(held_answer(w, acct, c) for c in acct.creds.values() if c is not pc)
                    or "no_held_locks_out" in MUT):
                return "challenge", None
            return "restricted", stamp(acct, [prove(w, pc, challenge=next_id(), lineage=next_id(), opening=True)])
    if protected(w, acct) and MAIL in pre.anchors and "mail_primary_completes" not in MUT:
        def clean(c):
            held_factor = held_challenge if "mail_gate_refuses_passkey" in MUT else held_answer
            return c is not pc and (held_factor(w, acct, c)
                                    or (c.primary and counts_at_account(w, acct, c)))
        if not (sc is not None and clean(sc)):
            if any(clean(c) for c in acct.creds.values()):
                return "challenge", None
            return "restricted", stamp(acct, [prove(w, pc, challenge=next_id(), lineage=next_id(), opening=True)])
    for x, y in ((pc, sc), (sc, pc)):
        if (x is not None and y is not None and y is not x and getattr(x, "unmet_written", False)
                and (held_answer(w, acct, y) or (y.primary and (not getattr(y, "unmet_written", False)
                                                                 or "unmet_proven_beside_unmet" in MUT)
                                                 and counts_at_account(w, acct, y)))):
            x.unmet_written = False   # proven beside another primary that counts at the account level, or a held factor
    apply_plan(acct, reanchor_plan(w, acct, creds, landing), "sign-in")
    seq, lineage = next_id(), next_id()
    proofs = [prove(w, c, challenge=seq, lineage=lineage, opening=True) for c in creds]
    for p in proofs:
        p.generation = acct.generation if "signin_reads_generation_last" in MUT else gen0
        p.risk_skipped = skipped
    if sc is not None and sc.kind == "recovery":
        consume_code(w, acct, sc, proofs)
    out = evaluate(w, acct, proofs, landing)
    if out == "step_up_required":
        return "challenge", None
    return out, proofs


def landing_requires(w, acct, landing):
    """Section 4: a level of the landing scope holds the account's role to a requirement, binding
    or still in its grace."""
    if acct.super_admin and w.super_admin_req is not None:
        return True
    k = landing[0]
    if k in ("team", "org"):
        org = org_of(w, landing)
        if org in acct.orgs(w) and (w.platform_member_req is not None or w.orgs[org].req is not None):
            return True
        return k == "team" and landing[1] in acct.teams and w.teams[landing[1]].req is not None
    if k == "account":
        return platform_holds(w, acct) or bool(holding_orgs(w, acct))
    return False


def stamp(acct, proofs):
    """A session's proofs carry the account generation they were opened under."""
    for p in proofs:
        p.generation = acct.generation
    return proofs


def revoked(acct, session):
    """An account revocation (ConfirmPasswordReset's revokeAccount, RevokeUserSessions) ends every older session;
    a reuse revocation ends its lineage."""
    if "reset_keeps_sessions" in MUT:
        return False
    if "lineage_revocation_ignored" not in MUT and any(p.lineage in getattr(acct, "revoked_lineages", ())
                                                        for p in session):
        return True
    return any(p.generation < acct.generation for p in session)


def use(w, acct, session, landing):
    """Use: every request evaluates the scope it lands on (Rule 10)."""
    if revoked(acct, session):
        return "revoked"
    return evaluate(w, acct, session, landing)


def refresh(w, acct, session, previous_landing):
    """Renewal: the refreshed token lands on the stored default team."""
    if revoked(acct, session):
        return "revoked"
    landing = previous_landing if "renewal_keeps_scope" in MUT else ("team", acct.default_team)
    return evaluate(w, acct, session, landing)


def usable_for_change(w, proofs, providers, widens):
    """Section 3: a step-up that changes or removes a provider counts no proof made through
    it and, for an org's provider, none carrying its anchor; one that widens what its amr
    asserts counts untainted proofs only."""
    if not providers or "no_exclusion" in MUT:
        return proofs
    out = list(proofs)
    for provider in providers:
        p = w.providers[provider]
        anchor = org_anchor(p.org, p.pid) if p.org else None
        out = [q for q in out if q.provider != provider and (anchor is None or anchor not in q.anchors)]
    if widens:
        out = [q for q in out if not q.anchors]
    return out


def category_fields(w, acct, category, landing):
    """Section 4: a category's maximum age and minimum level, the strongest of the platform's
    and the landing's org; at the account level, the strongest of the platform's and of any org
    of the account."""
    ages = [w.max_age.get(category)]
    levels = [w.cat_min_level.get(category)]
    if landing[0] in ("team", "org"):
        orgs = [org_of(w, landing)]
    elif landing[0] == "account" and "account_level_platform_categories" not in MUT:
        orgs = sorted(acct.orgs(w))
    else:
        orgs = []
    org_ages = [w.orgs[o].max_age.get(category) for o in orgs]
    if (landing[0] == "account" and "account_level_platform_when_unset" in MUT
            and any(a is not None for a in org_ages)):
        ages = []
    for o in orgs:
        ages.append(w.orgs[o].max_age.get(category))
        lvl = w.orgs[o].cat_min_level.get(category)
        if (lvl is not None and landing[0] == "account" and "unmeetable_minimum_binds" not in MUT
                and not level_can_meet(w, o, lvl)):
            lvl = None
        levels.append(lvl)
    ages = [a for a in ages if a is not None]
    levels = [lv for lv in levels if lv is not None]
    return (min(ages) if ages else None,
            max(levels, key=lambda lv: LEVEL_RANK[lv]) if levels else None)


ALG_CLASS = {"ML-DSA-44": "pq", "ML-DSA-65": "pq", "ML-DSA-87": "pq", "ESP384": "interim", "ESP512": "interim",
             "ES384": "interim", "ES512": "interim", "PS384": "interim", "PS512": "interim"}
METHODS_REACHING = {"aal1": {"password", "link", "totp", "webauthn", "passkey", "email_otp"},
                    "aal2": {"totp", "webauthn", "passkey"},
                    "phishing_resistant": {"webauthn", "passkey"}}
CLASSES_REACHING = {"aal1": {"symmetric", "symmetric_legacy", "interim", "pq"},
                    "aal2": {"symmetric", "symmetric_legacy", "interim", "pq"},
                    "phishing_resistant": {"interim", "pq"}}


def level_can_meet(w, org, lvl):
    """Section 4 and Rule 9: the setting level (the platform for None) accepts a method, a class and an
    algorithm, armed, that can reach lvl: phishing_resistant waits for WebAuthn's or the passkeys' step."""
    if (lvl == "phishing_resistant" and not (w.webauthn_armed or w.passkey_armed)
            and "category_guard_unarmed" not in MUT):
        return False
    refused = w.orgs[org].refused_classes if org is not None else set()
    algs = w.orgs[org].accepted_algs if org is not None else w.accepted_algs
    if org is not None and w.accepted_algs is not None:
        algs = set(w.accepted_algs) if algs is None else set(algs) & set(w.accepted_algs)
    methods = getattr(w, "allowed_methods", None)
    if org is not None and getattr(w.orgs[org], "allowed_methods", None) is not None:
        om = w.orgs[org].allowed_methods
        methods = set(om) if methods is None else set(methods) & set(om)
    if methods is not None and "guard_ignores_methods" not in MUT and not (METHODS_REACHING[lvl] & set(methods)):
        return False
    gone = ({c for c, b in w.withdrawn.items() if b} if "guard_ignores_rise" in MUT else set(w.withdrawn))
    open_classes = (PLATFORM_DEFAULT_CLASSES | w.reopened_factor) - refused - gone
    if algs is not None and "guard_ignores_algorithms" not in MUT:
        by_alg = {ALG_CLASS[a] for a in algs if a in ALG_CLASS}
        open_classes = {c for c in open_classes if c.startswith("symmetric") or c in by_alg}
        return bool(CLASSES_REACHING[lvl] & open_classes)
    return bool(CLASSES_REACHING[lvl] & open_classes) and (algs is None or bool(algs))


def owed(w, acct, p, category):
    """Step-up, second condition: the kind of proof the account owes. An account that is
    enrolled or has a held passkey owes a held factor's proof (a second factor or the passkey),
    a multi-factor proof, or a recovery code's for account_security only; any other account, a
    primary credential's."""
    owes_held = enrolled(acct) if "owed_ignores_passkey" in MUT else challenged(w, acct)
    if owes_held:
        c = acct.creds.get(p.cid)
        if p.kind in SECOND_FACTOR_KINDS | {"passkey"} and c is not None and held(w, acct, c):
            return True
        if multi(w, p):
            return True
        return p.kind == "recovery" and category == "account_security"
    return p.kind in PRIMARY_KINDS


def step_up(w, acct, session, fresh, category, landing, provider=None, widens=False,
            binding_too=True, skip_count=False, enrolment=False, own_factor=False):
    """Step-up: (1) every binding requirement met; (2) a proof that counts at a level of the
    landing scope (at the platform for a platform landing) or at the account level, of the
    kind owed, at or above the category's minimum level and no older than its maximum age.
    A step-up is a challenge (Rule 5) and opens a new lineage, to which the links the
    replaced lineage wrote move. Before mfa-step-up-armed a category asks nothing (section 9),
    except the account's acts on its own factors (enrolment, a factor's or a passkey's removal,
    a recovery-code issue), full account_security step-ups from the slice that ships them,
    which a personal access token never makes. Returns (met, lineage proofs, authorizing)."""
    skip_count = skip_count or "stepup_any_trust" in MUT
    own_factor = own_factor or enrolment
    if "stepup_proof_unbound" not in MUT:
        read_password(acct, w)   # FIX-5: a proof carries what its credential reads as
    if (own_factor and any(getattr(q, "via_token", False) for q in (session or []))
            and "token_manages_factors" not in MUT
            and not ("token_makes_platform_acts" in MUT and category == "platform")):
        return False, None, None
    tok = token_of(session)
    if tok is not None and "token_standing_as_session" not in MUT:
        if not token_stands(w, acct, tok) and "stepup_ignores_revocation" not in MUT:
            return False, None, None   # R33: a token's admission is its row and the floors (Use), not its minter's
    elif session and revoked(acct, session) and "stepup_ignores_revocation" not in MUT:
        return False, None, None   # a revoked session's step-up meets nothing
    if session and not enrolment and marked_lineage(w, acct, session):
        return False, None, None   # the restricted credential reaches the enrolment alone
    fresh_creds = [acct.creds[c] for c in fresh]
    acct.last_step_up_bumps = 0   # what its own request committed (a recovery code consumed), before the act's
    providers = provider if isinstance(provider, list) else ([provider] if provider else [])
    caller_bearer = list(session or [])   # the caller's own client, which moves to the lineage a step-up opens
    session = list(caller_bearer)
    old_lineage = session[-1].lineage if session else None
    v_start, retire = getattr(acct, "version", 0), None
    if fresh_creds:
        part = list(fresh_creds)
        if "reanchor_session_proofs" in MUT:
            part += [acct.creds[q.cid] for q in session if q.cid in acct.creds and q.cid not in fresh]
        apply_plan(acct, reanchor_plan(w, acct, part, landing), "step-up")
        seq, new_lineage = next_id(), next_id()
        lineage = [q.moved(new_lineage) for q in session] + [
            prove(w, c, challenge=seq, lineage=new_lineage) for c in fresh_creds]
        if old_lineage is not None:
            w.retired_by_step_up.add(old_lineage)
            retire = (old_lineage, new_lineage)
            if "rekey_ignored" not in MUT:
                for c in acct.creds.values():
                    if c.kind == "link" and c.lineage == old_lineage:
                        c.lineage = new_lineage
        if "stepup_keeps_code" not in MUT:
            v0 = getattr(acct, "version", 0)
            for c in fresh_creds:
                if c.kind == "recovery" and c.cid in acct.creds:
                    consume_code(w, acct, c, [q for q in lineage if q.challenge == seq])
            acct.last_step_up_bumps = getattr(acct, "version", 0) - v0
    else:
        lineage = session
    def _retire():
        """Section 2: a step-up that is met revokes the lineage it replaces, every copy of its bearer with it; the
        caller's own client moves to the new lineage. It bumps no credential version (R31): an act a copy of the old
        lineage made commits before it or is refused by its transaction's standing read."""
        if retire is None or "stepup_keeps_old_lineage" in MUT:
            return
        acct.revoked_lineages = getattr(acct, "revoked_lineages", set()) | {retire[0]}
        w.step_up_successor = dict(getattr(w, "step_up_successor", {}), **{str(retire[0]): retire[1]})
        for q in caller_bearer:
            q.lineage = retire[1]
        if "stepup_bumps_version" in MUT:
            txn_commit(w, acct)   # the mutant: section 8's current text, a step-up bumping the account's version
            acct.last_step_up_bumps = getattr(acct, "version", 0) - v_start
    if not step_ups_armed(w) and not (enrolment or (own_factor and "own_factor_dormant" not in MUT)):
        last = [q for q in lineage if q.challenge == max(x.challenge for x in lineage)] if lineage else []
        _retire()
        return True, lineage, (last if "unmet_step_up_authorizes" in MUT else Unmet(last))
    if (step_ups_armed(w) and any(getattr(q, "via_token", False) for q in session)
            and category_fields(w, acct, category, landing)[0] is not None
            and "pat_max_age_ignored" not in MUT):
        return False, None, None
    proofs = usable_for_change(w, lineage, providers, widens)
    if binding_too:
        for lv, r in binding(w, acct, landing):
            if not meets(w, acct, r, lv, proofs):
                return False, None, None
    max_age, min_level = category_fields(w, acct, category, landing)
    if enrolment and "enrolment_checks_min_level" not in MUT:
        min_level = None   # section 4: enrolment keeps the maximum age, not the minimum level
    if landing[0] == "platform" and "platform_stepup_account_level" not in MUT:
        lvls = [("platform",)]
    else:
        lvls = levels_of(w, landing) + [("account",)]
    first_enrolment = enrolment and not enrolled(acct)
    for p in sorted(proofs, key=lambda q: -q.challenge):
        if max_age is not None:
            if p.age > max_age:
                continue
            if p.kind == "link" and not p.asserted_time and "no_auth_time_fresh" not in MUT:
                if not (first_enrolment and p.opening) or "no_auth_time_never_enrols" in MUT:
                    continue
        if (getattr(acct.creds.get(p.cid), "unmet_written", False)
                and (own_factor or "unmet_meets_ordinary_stepups" not in MUT)
                and "unmet_link_meets_own_factor" not in MUT):
            continue   # a primary an act that met no step-up wrote meets none until a sign-in proves it
        if (min_level is not None and LEVEL_RANK[proof_level(w, p)] < LEVEL_RANK[min_level]
                and "stepup_ignores_min_level" not in MUT):
            continue
        if not (skip_count or any(counts(w, acct, p, lv, proofs) for lv in lvls)):
            continue
        if ("account_stepup_imports_refusals" in MUT and landing == ("account",) and p.cls
                and any(p.cls in w.orgs[o].refused_classes for o in acct.orgs(w))):
            continue
        if owed(w, acct, p, category):
            authorizing = [q for q in proofs if q.challenge == p.challenge]
            if any(getattr(q, "via_token", False) for q in session) and "token_act_latest_only" not in MUT:
                authorizing = list(session)   # Rule 3: a token's act, every one of its frozen proofs
            if (category == "account_security" and acct.sticky
                    and (not base_protected(w, acct) or "sticky_cleared_by_any_untainted_act" not in MUT)
                    and all(not q.anchors for q in authorizing)):
                acct.sticky = False
                acct.audit.append(("protection ended", "an untainted account_security act"))
                if not base_protected(w, acct):
                    protection_ended(acct)
                if "flag_kept_ends_with_sticky" in MUT:
                    acct.flag_kept = False
            if acct.ghosts and "ghost_cleared_by_any_act" in MUT:
                acct.ghosts = []
            _retire()
            return True, lineage, authorizing
    return False, None, None


# ---------------------------------------------------------------- writers and removers (Rule 4)

def stand_in(old):
    """Rule 6: a mailed password counts, at the account level, for what the password it
    replaced counted for there, a mailed one included; one that replaced none is left out."""
    if old is None:
        return None
    if MAIL in old.anchors:
        if "mailed_chain_broken" in MUT:
            return old.anchors
        return getattr(old, "stands_for", None)
    cap = getattr(old, "acct_cap", None)
    if cap is not None and "primary_write_widens" not in MUT:
        return old.anchors & cap   # what the replaced password counted for there
    return old.anchors


def set_password(acct, anchors, why, secret=None):
    """secret: the declared password a bootstrap installs, which a boot's drift check verifies."""
    old = acct.creds.get("P")
    c = Cred("P", "password", anchors)
    c.secret = secret
    c.version = old.version + 1 if old else 1
    c.anchor_for = c.version   # Rule 4: the anchor field names the hash it anchors
    c.writer_steps = WRITER_STEPS[0]   # FIX-1: the steps its writer knew
    c.written_seq = next_id()          # when, on the ledger's clock
    acct.creds["P"] = c
    acct.audit.append(("write", "P", sorted(c.anchors), why))


def register(w, acct):
    """Open registration, registration by invitation (emailed or not): a new account."""
    set_password(acct, set(), "registration")


def email_reset(w, acct, between=None, link=None, crash_after=None):
    """ConfirmPasswordReset: no anchor on an unprotected account, mail on a protected one. One transaction (D29): the
    link's consumption, the revocation of every session (the raise) and the password write commit together, a spent
    link refusing the reset before any effect. between: a request that lands before its commit; crash_after="commit"
    names the process dying right after it."""
    assert crash_after in (None, "commit")
    txn_commit(w, acct)   # D29: the act's transaction bumps the account's version
    if link is not None and link.get("used"):
        return False   # a spent link resets nothing
    if between is not None:
        between()   # a request racing the reset lands before its commit
    if "reset_always_mail" in MUT:
        mail = True
    elif "reset_never_mail" in MUT:
        mail = False
    else:
        mail = protected(w, acct)
    if "mail_read_at_sign_in_only" not in MUT:
        read_password(acct, w)
    old = acct.creds.get("P")
    if not after_commit_lost(crash_after, "raise"):
        acct.generation += 1   # the raise, in the reset's transaction
    if link is not None and not after_commit_lost(crash_after, "link_consumption"):
        link["used"] = True   # the link's consumption, in the reset's transaction
    set_password(acct, {MAIL} if mail else set(), "email reset")
    if mail:
        acct.creds["P"].stands_for = stand_in(old)
    if acct.status not in ("disabled", "erased"):
        acct.status = "active"   # password_reset.go:338-339
    return True


def _remove_factors(acct):
    for cid in [c.cid for c in acct.creds.values()
                if c.kind in SECOND_FACTOR_KINDS | {"recovery", "passkey"}]:
        forget(acct, cid)
        del acct.creds[cid]


def _admin_act_begin(w, admin, target, credential=True):
    """An act of the administrator on another account -- a role, status or address change, an erasure -- commits on
    its target's credential version, read in its route's own pass before its checks. R32: only a credential act on
    the target -- an address change, an erasure -- moves that version; a role change or a status change moves its
    target's standing stamp instead (section 8 *Serialisation*)."""
    if credential:
        txn_commit(w, target)   # D29: the act's transaction bumps its target's version
    # R33: what its admission judged of its target -- its standing stamp, which every role and status write moves,
    # and its platform role, which the disable alone reads again
    return getattr(target, "version", 0), (getattr(target, "standing_stamp", 0), role_read(w, target),
                                           target.status)   # R34: and its status


def _admin_act_commit(w, admin, session, target, reads, stepped, between=None, site="admin_act", raise_=False):
    """Its transaction reads its actor's standing and platform role again, then commits only on its target's credential
    version its admission read and on its actor's row as the transaction read it: a raise or a role change of the
    actor committing during it writes that row and conflicts with it (R32), held past its checks or between its
    transaction's read and its commit."""
    admitted_at, (stamp_admitted, role_admitted, status_admitted) = reads
    if not caller_stands(w, admin, session, site):
        return "refused"   # its transaction reads its actor's standing again: the chokepoint, at this site
    if not role_read(w, admin) and "admin_act_skips_actor_role" not in MUT:
        return "refused"   # R32: the authority its admission judged, read again
    actor_key = row_key(admin)   # R32: the actor's row, as its transaction reads it
    if between is not None:
        between()   # what commits between its transaction's read and its commit
    if (getattr(target, "version", 0) != admitted_at and "admin_act_ignores_target_version" not in MUT
            and not (raise_ and "raise_refused_on_moved_version" not in MUT)):
        return "conflict"   # a raise (the disable) commits whatever its target's version: only its actor's counts
    if admin is not target and raise_:
        if role_read(w, target) != role_admitted and "disable_skips_target_role" not in MUT:
            return "conflict"   # R33: the disable reads its target's platform role again: a grant since its admission
            #                     asks the platform step-up its admission did not, at its retry
    elif (admin is not target and "admin_act_skips_target_role" not in MUT
          and ((getattr(target, "standing_stamp", 0) != stamp_admitted) if "admin_act_compares_whole_stamp" in MUT
               else ((role_read(w, target), target.status) != (role_admitted, status_admitted)))):
        # R34: what its admission judged of its target -- its platform role, its status --, not every stamp write
        return "conflict"   # R33: its target's standing stamp, moved since its admission by a role or status write
        #                     (or a raise), which its target's credential version does not cover
    if admin is not target and row_key(admin) != actor_key and "admin_act_ignores_actor_raise" not in MUT:
        return "conflict"   # R32: a standing change of its actor during its transaction wrote the actor's row
    if "gated_write_bumps_actor_version" in MUT and admin is not target:
        txn_commit(w, admin)   # the mutant: round 31's text, the actor's credential version written back bumped
    return True


def grant_platform_role(w, admin, session, fresh, target, between=None):
    """Section 3: granting the platform role is a full platform step-up from slice 1, armed or not;
    the role carries an annotation bound to it. Round 31: an act on another account (section 8)."""
    reads = _admin_act_begin(w, admin, target, credential=False)
    if not role_read(w, admin):
        return False   # only a super-admin grants it
    if "role_grant_dormant" not in MUT and not step_up(w, admin, session, list(fresh), "platform",
                                                       ("platform",), own_factor=True)[0]:
        return False
    r = _admin_act_commit(w, admin, session, target, reads, "role_grant_dormant" not in MUT, between,
                          site="role_grant")
    if r is not True:
        return r
    target.super_admin, target.role_annotated = True, True
    target.role_annotated_seq = next_id()   # when a slice-1 writer bound the annotation
    target.role_writes.append((target.role_annotated_seq, True))
    if "role_change_unstamped" not in MUT:
        bump_stamp(target)   # R32: a role writer writes its grantee's standing stamp
        bump_authority(target)   # R35: and its authority, which a flow a token started compares
    return True


def role_read(w, acct):
    """Every super-admin branch reads the role through its annotation."""
    return acct.super_admin if "role_annotation_unread" in MUT else platform_role_read(w, acct)


def revoke_platform_role(w, admin, session, fresh, target):
    """Section 3: revoking the platform role is a full platform step-up from slice 1, armed or not. Round 31: an act
    on another account (section 8)."""
    reads = _admin_act_begin(w, admin, target, credential=False)
    if not role_read(w, admin):
        return False
    if "role_revoke_dormant" not in MUT and not step_up(w, admin, session, list(fresh), "platform",
                                                        ("platform",), own_factor=True)[0]:
        return False
    r = _admin_act_commit(w, admin, session, target, reads, "role_revoke_dormant" not in MUT, site="role_grant")
    if r is not True:
        return r
    target.super_admin, target.role_annotated = False, True
    target.role_annotated_seq = next_id()   # when a slice-1 writer bound the annotation
    target.role_writes.append((target.role_annotated_seq, False))
    if "role_change_unstamped" not in MUT:
        bump_stamp(target)   # R32: a role writer writes its grantee's standing stamp
        bump_authority(target)   # R35: and its authority, which a flow a token started compares
    return True


def admin_set_status(w, admin, session, fresh, target, status, read=None, between=None):
    """Section 3: an administrator's status change of an account that holds the platform role, disabling it,
    re-enabling it or setting pending_password_change (auth_admin.go:96-97), is a full platform step-up from
    slice 1, armed or not, decided from the request whatever the row reads: read, the status the handler read."""
    reads = _admin_act_begin(w, admin, target, credential=False)
    if not role_read(w, admin):
        return False
    dormant = (("sa_disable_dormant" in MUT and status == "disabled")
               or ("sa_status_dormant" in MUT and status != "disabled")
               or ("status_gate_reads_row" in MUT and status == (target.status if read is None else read)))
    if (target.super_admin and not dormant
            and not step_up(w, admin, session, list(fresh), "platform", ("platform",), own_factor=True)[0]):
        return False
    r = _admin_act_commit(w, admin, session, target, reads, target.super_admin and not dormant, between,
                          site="status_change", raise_=status == "disabled")
    if r is not True:
        return r
    if status == "disabled" and target.status == "disabled" and "redisable_bumps" not in MUT:
        return True   # R34: a raise whose object has already ended writes nothing -- a disable of a disabled account
    target.status = status
    if not (status != "disabled" and "status_change_unstamped" in MUT):
        bump_authority(target)   # R35: its status, which a flow a token started compares
    if status == "disabled" and "disable_raises_nothing" not in MUT:
        target.generation += 1   # section 8: an administrator's disable is a raise outside an act
        bump_stamp(target)       # R32: its standing stamp, never the credential version, whatever it read
        target.revoked_before = next_id()   # and the token revocation floor (EndSessionsAndWhatTheyMinted)
    elif "status_change_unstamped" not in MUT:
        bump_stamp(target)   # R33: section 8 Contents -- every status change writes its target's standing stamp
    return True


def disable_super_admin(w, admin, session, fresh, target):
    """Section 3: the administrator's disable or erasure of an account that holds the platform role."""
    return admin_set_status(w, admin, session, fresh, target, "disabled")


def erase_account(w, admin, session, fresh, target):
    """Section 3: the administrator's erasure of an account that holds the platform role is a full platform step-up
    from slice 1, armed or not."""
    reads = _admin_act_begin(w, admin, target)
    if not role_read(w, admin):
        return False
    if (target.super_admin and "sa_erase_dormant" not in MUT
            and not step_up(w, admin, session, list(fresh), "platform", ("platform",), own_factor=True)[0]):
        return False
    r = _admin_act_commit(w, admin, session, target, reads, target.super_admin and "sa_erase_dormant" not in MUT,
                          site="erasure")
    if r is not True:
        return r
    target.status, target.super_admin = "erased", False
    return True


def role_at(acct, seq):
    """The platform role an account held at a time: the value of its last write no later than it."""
    held = False
    for at, value in acct.role_writes:
        if at <= seq:
            held = value
    return held


def platform_role_read(w, acct):
    """Before mfa-records-armed's claim, a role no slice-1 writer annotated reads as its flag does, as today; a role a
    slice-1 writer annotated reads by that annotation alone, before the claim too."""
    if (acct.super_admin and getattr(acct, "role_annotated", None) is False and not w.records_armed
            and "preclaim_annotation_dropped" not in MUT):
        return "role_flag_unbound" in MUT   # a slice-1 annotation an older binary contradicts: unset, before the claim too
    if ("role_unset_before_claim" in MUT and acct.super_admin and not w.records_armed
            and getattr(acct, "role_annotated", None) is None):
        return False
    return _platform_role_read(w, acct)


def _platform_role_read(w, acct):
    """Rule 4: a platform role with no matching annotation reads as unset, but one its account held at the records
    step's claim: the step's pre-claim hook reads the accounts that hold the role after its fleet watch, and the
    latest such read before the claim is the claim's snapshot, which a re-apply never retakes. It decides from the
    claim on, whether or not the apply has reached the account. Neither the row's updated_at, which every write of
    the account moves, its login stamp included, nor the detached, best-effort user.updated audit row decides it."""
    if acct.super_admin and w.records_armed:
        annotated = getattr(acct, "role_annotated", None)
        if (annotated is None and "role_unset_until_apply" in MUT and "records" in w.apply_records
                and "records" not in w.finished):
            annotated = False
        if annotated is None:
            claim = getattr(w, "records_claim_seq", 0)
            if (getattr(w, "role_snapshot_lost", False)
                    or getattr(w, "records_snapshot_id", "S0") not in getattr(w, "snapshots", {"S0"})):
                annotated = False   # no snapshot the apply record names: no unannotated role reads as set
            elif "role_read_trusts_audit_row" in MUT:
                annotated = getattr(acct, "sa_changed_seq", -1) <= claim
            elif "role_read_by_row_stamp" in MUT:
                annotated = acct.row_seq <= claim
            else:
                at = getattr(w, "records_apply_seq", claim) if "role_snapshot_after_claim" in MUT else claim
                annotated = role_at(acct, at)
            annotated = annotated or "apply_annotates_any_role" in MUT
        if not annotated:
            return "role_flag_unbound" in MUT
    return acct.super_admin


def legacy_sa_write(w, acct, audit_lost=False):
    """An older binary sets the platform role in place (PatchUser, auth_admin.go:79), updated_at in the same $set
    (identity/mongo.go:369-384), and writes its user.updated audit row with super_admin_changed
    (auth_admin.go:139-143) by a detached, best-effort insert (audit_helper.go:90-106), which may be lost:
    audit_lost. No annotation."""
    since_claim = getattr(acct, "role_annotated_seq", -1) > getattr(w, "records_claim_seq", 0)
    alone = since_claim and w.records_armed
    if "preclaim_annotation_dropped" not in MUT:
        alone = True   # a role a slice-1 writer annotated reads by that annotation alone, before the claim too
    if (getattr(acct, "role_annotated", None) is not None and alone
            and "snapshot_overrides_slice1_annotation" not in MUT):
        acct.super_admin, acct.role_annotated = True, False   # the slice-1 annotation stays, mismatched
    else:
        acct.super_admin, acct.role_annotated = True, None
    at = next_id()
    acct.role_writes.append((at, True))
    acct.row_seq = at
    if not audit_lost:
        acct.sa_changed_seq = at


def admin_change_address(w, admin, session, fresh, target, address, between=None):
    """Section 3: the administrator's address change of an account that holds the platform role is a
    full platform step-up from slice 1, armed or not."""
    reads = _admin_act_begin(w, admin, target)
    stepped = target.super_admin and "address_change_dormant" not in MUT
    if stepped and not step_up(w, admin, session, list(fresh), "platform", ("platform",), own_factor=True)[0]:
        return False
    r = _admin_act_commit(w, admin, session, target, reads, stepped, between, site="address_change")
    if r is not True:
        return r
    target.address = address
    return True


def admin_reset(w, acct, admin=None, session=None, fresh=(), between=None, crash_after=None,
                between_admission=None):
    """ResetPasswordByAdmin, one transaction (D29): it removes the second factors, recovery codes and passwordless
    passkeys, marks the account protected until its next enrolment, revokes every session of the account
    (password_reset.go:470), floors its tokens and writes a temporary password with no anchor under
    pending_password_change, which proves that enrolment, in one commit. It ships with slice 1. Once records are
    armed, the reset of an account that holds a factor, a code or a passkey asks the platform step-up from the slice
    that ships it, armed or not, with the compiled maximum age, never through a token. Its transaction commits only
    on the account's version its request's standing check read, before its checks, and on its actor's, and reads
    its actor's standing again: between_admission, what commits after its admission was judged, before its
    transaction; between, an act that commits between its transaction's read and its commit; either makes it
    conflict, and its retry reads again. crash_after="commit" names the process dying right after the commit."""
    assert crash_after in (None, "commit")
    txn_commit(w, acct)   # D29: the act's transaction bumps the account's version
    admitted_at = getattr(acct, "version", 0)   # D30: read at its request's standing check, before its checks
    actor_read = getattr(admin, "version", 0) if admin is not None else None   # D30: the version its standing read
    stamp_admitted = getattr(acct, "standing_stamp", 0)   # R33: its target's standing stamp, read at its admission
    role_admitted, status_admitted = role_read(w, acct), acct.status   # R34: what its admission judges of its target
    if w.slice < (3 if "recovery_tools_in_slice_3" in MUT else RECOVERY_SLICE):
        return False
    if admin is not None and not role_read(w, admin):
        return False   # only a super-admin resets
    holds = any(c.kind in SECOND_FACTOR_KINDS | {"recovery", "passkey"} for c in acct.creds.values())
    sa = acct.super_admin and "reset_unenrolled_sa_dormant" not in MUT
    need = (w.records_armed and holds) or (sa and (w.records_armed or "sa_reset_waits_records" not in MUT))
    if (admin is not None and need and "admin_reset_dormant" not in MUT
            and not step_up(w, admin, session, list(fresh), "platform", ("platform",), own_factor=True)[0]):
        return False
    if admin is not None and need and "admin_reset_dormant" not in MUT:
        actor_read += getattr(admin, "last_step_up_bumps", 0)   # its step-up's own request, committed before it
    if between_admission is not None:
        between_admission()   # what commits after its admission was judged and before its transaction
    if admin is not None and not caller_stands(w, admin, session, "reset"):
        return "refused"   # D30: its transaction reads its actor's standing again
    if (admin is not None and admin is not acct and not role_read(w, admin)
            and "admin_act_skips_actor_role" not in MUT):
        return "refused"   # R32: the authority its admission judged, read again
    actor_key = row_key(admin) if admin is not None else None   # R32: its actor's row, as its transaction reads it
    read_version = (getattr(acct, "version", 0) if "act_reads_version_after_admission" in MUT
                    else admitted_at)   # D30: the version its admission judged on
    if between is not None:
        between()   # what commits between the reset's read and its commit
    if getattr(acct, "version", 0) != read_version:
        return "conflict"   # D29: another act committed since its read: the transaction aborts; its retry reads again
    if (admin is not None and admin is not acct and "reset_skips_target_role" not in MUT
            and ((getattr(acct, "standing_stamp", 0) != stamp_admitted) if "reset_compares_whole_stamp" in MUT
                 else ((role_read(w, acct), acct.status) != (role_admitted, status_admitted)))):
        return "conflict"   # R33: its target's standing stamp, moved since its admission (a role or status write, a
        #                     raise): its retry's admission asks the step-up what it finds asks
    if (admin is not None and admin is not acct and row_key(admin) != actor_key
            and "cross_account_act_ignores_actor_raise" not in MUT):
        return "conflict"   # R32: a standing change of its actor during its transaction wrote the actor's row
    if "gated_write_bumps_actor_version" in MUT and admin is not None and admin is not acct:
        txn_commit(w, admin)   # the mutant: round 31's text, the actor's credential version written back bumped
    if "reset_keeps_sessions_admin" not in MUT:
        acct.generation += 1
    if not w.records_armed and "unarmed_reset_protects" not in MUT:
        if "reset_floors_before_records" in MUT:
            acct.pat_floor += 1
        set_password(acct, set(), "administrator's reset")
        acct.status = "pending_password_change"
        return True   # section 9: as today, before records: no factor exists, it protects nothing
    if "reset_keeps_tokens" not in MUT and not after_commit_lost(crash_after, "reset_floor"):
        acct.pat_floor += 1   # section 8: as the first enrolment does, in the reset's transaction
    _remove_factors(acct)
    set_password(acct, set(), "administrator's reset")
    acct.reset_pw_version = acct.creds["P"].version   # the password that proves the next enrolment
    if not after_commit_lost(crash_after, "marking"):
        acct.reset_marker, acct.sticky, acct.flag_kept = True, False, False   # marked in the reset's transaction
    if acct.status == "disabled" and "reset_reenables_disabled" not in MUT:
        return True   # R31: a disabled account stays disabled until its administrator sets it pending_password_change
    acct.status = "pending_password_change"
    return True


def fleet_holds_beyond(w, caps):
    """A live member of the fleet registry holds a capability outside caps; a registry that cannot be read
    tells nothing, so it counts as one."""
    fleet = getattr(w, "fleet", "healthy")
    if fleet == "healthy":
        return bool(set(STEP_CAPABILITY.values()) - set(caps))
    if fleet is None:
        return "assume_applied_fleet_unread" not in MUT
    if (not any(not (isinstance(e, tuple) and e[0] == "runner") for e in fleet)
            and "assume_applied_empty_registry" not in MUT):
        return True   # it lists no live server: it tells nothing either
    for e in fleet:
        held_caps = e[1] if isinstance(e, tuple) else e
        if held_caps is not None and set(held_caps) - set(caps):
            return True
    return False


def offline_ledger_refuses(w, knows, ledger_ok, assume_applied=None):
    """Section 8: the offline tools refuse while the ledger cannot be read or records an apply of a step their
    binary does not know. --assume-applied, for a ledger that cannot be read, logged and audited, is refused while
    the ledger reads, for a named step their binary does not know, and while the fleet registry lists a live member
    holding a capability their binary lacks."""
    if assume_applied is not None and "no_assume_applied" not in MUT:
        if ledger_ok and "assume_applied_while_readable" not in MUT:
            return True
        if (knows is not None and bool(set(assume_applied) - set(knows))
                and "assume_applied_unchecked" not in MUT):
            return True
        caps = {STEP_CAPABILITY[s] for s in (STEP_CAPABILITY if knows is None else knows)}
        return fleet_holds_beyond(w, caps) and "assume_applied_ignores_fleet" not in MUT
    if not ledger_ok:
        return "offline_tools_ignore_unknown_step" not in MUT
    return ((knows is not None and bool(w.apply_records - set(knows)))
            and "offline_tools_ignore_unknown_step" not in MUT)


def offline_reset(w, acct, knows=None, ledger_ok=True, assume_applied=None, crash_after=None):
    """iterion admin mfa reset --email: what the administrator's reset does, in one transaction (D29), a temporary
    password with no anchor under pending_password_change included. Before mfa-records-armed's apply it works as
    today's reset does: a temporary password, sessions revoked, nothing removed, nothing protected. Under
    --assume-applied it acts as if every step its binary knows were applied. crash_after="commit" names the process
    dying right after its commit."""
    assert crash_after in (None, "commit")
    txn_commit(w, acct)   # D29: the act's transaction bumps the account's version
    if offline_ledger_refuses(w, knows, ledger_ok, assume_applied):
        return False
    if assume_applied is None:
        records = w.records_armed
    elif "assume_applied_as_named" in MUT:
        records = "records" in set(assume_applied)
    else:
        records = True
    if "reset_keeps_sessions_admin" not in MUT:
        acct.generation += 1
    if not records and "records_unarmed_offline_reset" not in MUT:
        set_password(acct, set(), "offline reset")
        acct.status = "pending_password_change"
        return True   # section 9: as today's reset, before records
    if "reset_keeps_tokens" not in MUT:
        acct.pat_floor += 1   # section 8: as the first enrolment does, in the reset's transaction
    _remove_factors(acct)
    if not after_commit_lost(crash_after, "offline_marking"):
        acct.reset_marker, acct.sticky, acct.flag_kept = True, False, False   # marked in the reset's transaction
    acct.reset_pw_version = None
    if "offline_reset_no_temp" not in MUT:
        set_password(acct, set(), "offline reset")
        acct.status = "pending_password_change"
        acct.reset_pw_version = acct.creds["P"].version   # the password the reset wrote
    return True


def _written_by_administration(acct):
    """Whether the stored password's last writer was the platform administration: an administrator's or the offline
    reset, or the bootstrap (its creation adds the password with no audit row)."""
    whys = [e[3] for e in acct.audit if e[0] == "write" and e[1] == "P"]
    return not whys or whys[-1] in ("administrator's reset", "offline reset", "bootstrap reconcile",
                                    "bootstrap re-issue")


def forced_rotation(w, acct, crash_after=None):
    """ChangePasswordPending, one transaction (D29): the new password records the anchors of the one it proves; it
    ends every lineage of the account in its commit and, made from no lineage (it takes an address and a password),
    opens the session it answers with. crash_after="commit" names the process dying right after it."""
    assert crash_after in (None, "commit")
    txn_commit(w, acct)   # D29: the act's transaction bumps the account's version
    if "mail_read_at_sign_in_only" not in MUT:
        read_password(acct, w)
    old = acct.creds["P"]
    replaced = presented_replaced(w, acct, "forced_rotation")   # ChangePasswordPending verifies the presented one
    by_administration = _written_by_administration(acct)
    if "forced_rotation_keeps_lineages" not in MUT and not after_commit_lost(crash_after, "rotation_raise"):
        acct.generation += 1   # section 8, ADR-190 (#4336): it ends every lineage, in its transaction
    set_password(acct, old.anchors, "forced rotation")
    if (getattr(acct, "reset_pw_version", None) == old.version and not replaced
            and (by_administration or "forced_rotation_designation_by_writer" not in MUT)):
        acct.reset_pw_version = acct.creds["P"].version   # the rotation of the reset's password
    acct.creds["P"].stands_for = getattr(old, "stands_for", None)
    if getattr(old, "acct_cap", None) is not None:
        acct.creds["P"].acct_cap = old.acct_cap   # what the password it proves counted for
    acct.status = "active"
    return True


def bootstrap_reconcile(w, acct, drift=None, crash_after=None, between=None):
    """bootstrapAdminDrift at every boot (bootstrap_admin). drift: the stored password does not verify the declared
    one, or carries an anchor; computed where a row names the declared password (w.declared_secret); a row that
    names none declares the same password at every boot and says whether it drifted. The reconcile keeps a verifier
    of the declared password it last installed: an Argon2id hash with its own salt and the deployment's parameters,
    sealed under the secrets key ring as ADR-190 (#4336) seals a password hash, written by every writing reconcile
    and by an aligned slice-1 boot that finds none it can open, or one that names another password, which then
    joins the verifiers it replaced. A boot is judged against the verifier it read, before it records one: a drift
    the verifier verifies is the same declared password, and a drift with none recorded, or no ring key opening it,
    or an aligned boot whose verifier names another password, is a rotation. A declared password a replaced
    verifier verifies is never installed, nor judged, again, whatever the current verifier says: the reconcile
    refuses it, drifted or aligned, logs at error, and the boot goes on; a replaced verifier no ring key opens
    refuses nothing. A rotation removes the factors, codes and passkeys, marks the account and moves
    the current verifier among the replaced ones, leaving none current; it writes the password, and records
    the new verifier, all in one transaction (D29); crash_after="commit" names the process dying right after its
    commit. The re-seal tool carries every verifier, current and replaced, across key rotations. w.current_key and
    w.live_keys model the key ring."""
    assert crash_after in (None, "commit")
    if between is not None:
        between()   # a request racing the act lands before its commit
    secret = getattr(w, "declared_secret", None)
    if drift is None:
        assert secret is not None, "a row that names no declared password says whether it drifted"
        stored = acct.creds.get("P")
        drift = (stored is None or getattr(stored, "secret", None) != secret
                 or (bool(stored.anchors) and "aligned_by_value_only" not in MUT))
    cur = getattr(w, "current_key", "k1")
    known = getattr(acct, "declared_verifier", None)
    if known is None and "no_verifier_reads_drift" in MUT:
        known = (cur, secret)
    if (known is not None and known[0] not in getattr(w, "live_keys", {cur})
            and "retired_key_reads_drift" not in MUT):
        known = None   # no ring key opens it: it tells nothing
    history = getattr(acct, "declared_history", set())
    live = getattr(w, "live_keys", {cur})
    replaced = dict(getattr(acct, "declared_replaced", {}))   # the verifiers it replaced, each under its key
    if (secret is not None and secret in {s for s, k in replaced.items() if k in live}
            and (drift or "aligned_rollback_unrefused" not in MUT)
            and (known is not None or "rollback_needs_current_verifier" not in MUT)
            and "rollback_reads_rotation" not in MUT):
        acct.audit.append(("error", "bootstrap", "a declared password installed before and replaced"))
        return "refused"   # never installed, nor judged, again, whatever the current verifier says; the boot goes on
    stale = not drift and secret is not None and known is not None and known[1] != secret
    rotated = bool(((drift and secret is not None and (known is None or known[1] != secret))
                    or (stale and "aligned_boot_records_before_judging" not in MUT))
                   and "rotation_read_as_drift" not in MUT)
    record = secret is not None and (drift or stale or (known is None and "verifier_unrecorded" not in MUT))
    if stale and "aligned_boot_keeps_stale_verifier" in MUT:
        record = False

    def record_verifier():
        if not record:
            return
        if known is not None and known[1] != secret:
            replaced[known[1]] = known[0]   # the verifier it replaces joins the replaced ones, under its own key
        acct.declared_verifier = (cur, secret)
        acct.declared_history = history | {secret}
        acct.declared_replaced = replaced

    if "bootstrap_reconcile_unwiped" in MUT:
        record_verifier()
        if drift:
            set_password(acct, set(), "bootstrap reconcile", secret=secret)
            if acct.reset_marker:
                acct.reset_pw_version = acct.creds["P"].version
        acct.status, acct.super_admin = "active", True
        return drift
    if "verifier_recorded_first" in MUT:
        record_verifier()

    def replace_first():
        """In the rotation's transaction, beside the removal and the marking, the verifier it replaces joins the
        replaced ones and none stays current until the new one is recorded: a boot that declares the replaced
        password again, a rollback of the deployment included, is refused, never re-designating it."""
        if known is not None and known[1] != secret:
            replaced[known[1]] = known[0]
            acct.declared_replaced = dict(replaced)
            acct.declared_verifier = None
    out = bootstrap_admin(w, acct, installs=drift, rotated=rotated,
                          verified=known is not None or ("aligned_noverifier_keeps" in MUT and not drift),
                          crash_after=crash_after, first_write=replace_first if rotated else None)
    if "verifier_recorded_first" not in MUT:
        record_verifier()   # in the same transaction, after the replaced verifier moved
    return out


def reseal_verifier(w, acct):
    """ADR-190 (#4336)'s re-seal tool carries every sealed record across a key rotation, the bootstrap's verifier
    included: it opens it under the ring and seals it again under the current key."""
    v = getattr(acct, "declared_verifier", None)
    cur = getattr(w, "current_key", "k1")
    live = getattr(w, "live_keys", {cur})
    if (v is not None and v[0] in live and "reseal_skips_verifier" not in MUT):
        acct.declared_verifier = (cur, v[1])
    if "reseal_skips_replaced_verifiers" not in MUT:   # the replaced verifiers too
        acct.declared_replaced = {s: (cur if k in live else k)
                                  for s, k in getattr(acct, "declared_replaced", {}).items()}
    if "reseal_skips_factor_seeds" not in MUT:   # TOTP seeds, WebAuthn and passkey records, sealed at rest
        for c in acct.creds.values():
            if (c.kind in SECOND_FACTOR_KINDS | {"passkey"} and getattr(c, "ring_key", None) in live
                    and not ("reseal_skips_credential_records" in MUT and c.kind in ("webauthn", "passkey"))):
                c.ring_key = cur


def key_retirable(w, key):
    """A key leaves the ring only once the re-seal tool reports nothing under it: no password hash, no
    verifier, current or replaced, no seed or credential record, and no unconsumed recovery-code batch, whose HMAC
    pepper cannot be re-derived without the codes: such a batch keeps its key in the ring until it is consumed or
    regenerated."""
    for a in w.accounts:
        v = getattr(a, "declared_verifier", None)
        if v is not None and v[0] == key and "retire_ignores_verifiers" not in MUT:
            return False
        if key in getattr(a, "declared_replaced", {}).values() and "retire_ignores_verifiers" not in MUT:
            return False
        for c in a.creds.values():
            if getattr(c, "ring_key", None) != key:
                continue
            if c.kind == "recovery" and (not c.codes or "retire_ignores_batches" in MUT):
                continue
            if c.kind in ("webauthn", "passkey") and "retire_ignores_credential_records" in MUT:
                continue
            return False
    return True


def status_flip(w, acct, status):
    """An administrator's status-only change writes no credential."""
    acct.status = status


def first_sign_in_creates(w, acct, cid, provider):
    """A first sign-in through a provider creates the account: its link's own anchor; the
    role a provisioning grants carries it too (section 3)."""
    c = Cred(cid, "link", provider=provider)
    c.anchors = own_anchor(w, c)
    acct.add(c)
    org = w.providers[provider].org
    if org is not None and "provisioning_grant_unanchored" not in MUT:
        acct.role_anchors[org] = acct.role_anchors.get(org, frozenset()) | c.anchors
    if acct not in w.accounts:
        w.accounts.append(acct)


def auto_link(w, acct, cid, provider):
    """Auto-link without its owner's session: mail, plus the provider's anchor for an org's. Like every link
    writer it owes, on an account flagged links protect, the first enrolment's proofs, which it never holds."""
    if (step_ups_armed(w) and "autolink_skips_rule_d" not in MUT
            and not first_enrolment_proof(w, acct, [], [])):
        return False
    c = Cred(cid, "link", provider=provider)
    c.anchors = (frozenset() if "autolink_no_mail" in MUT else frozenset({MAIL})) | own_anchor(w, c)
    acct.add(c)
    return True


def holding_orgs(w, acct):
    """Section 4: the orgs whose own requirement, or a team's of theirs, holds the account,
    binding or still in its grace."""
    out = {o for o in acct.orgs(w) if w.orgs[o].req is not None}
    out |= {w.teams[t].org for t in acct.teams if w.teams[t].req is not None}
    return out


def platform_holds(w, acct):
    """Section 4: the platform holds the account to a requirement it sets itself."""
    return ((acct.super_admin and w.super_admin_req is not None)
            or (w.platform_member_req is not None and bool(acct.orgs(w))))


def org_fields(w, org, req):
    """Section 4: the algorithms and transport a level accepts now; a narrowing's hold is read
    beside them (class_counts)."""
    o = w.orgs[org]
    return o.accepted_algs, o.pq_transport


def fields_refuse(fields, alg, transport):
    algs, pq = fields
    if alg is not None and algs is not None and alg not in algs:
        return True
    return bool(pq) and transport != "pq"


def narrow(w, org, algs=None, pq=None, hold=True):
    """Section 4: narrowing a level's algorithms or enrolment transport is a rise: new enrolments
    follow it at once; a factor it excludes keeps counting, at that level and at every level that
    inherits it, for every requirement it met before, until the rise's hold date."""
    o = w.orgs[org]
    o.pre_narrow_fields = (o.accepted_algs, o.pq_transport)
    if algs is not None:
        o.accepted_algs = set(algs)
    if pq is not None:
        o.pq_transport = pq
    o.narrowing_hold = hold
    o.narrow_reqs = ({slot_ident(o, "req", o.req)} if o.req is not None else set()) | {
        slot_ident(t, "req", t.req) for t in w.teams.values() if t.org == org and t.req is not None}


def platform_narrow(w, algs=None, pq=None, hold=True):
    """Section 4: the platform narrows its algorithms or enrolment transport: a rise at every level,
    its hold date global, armed or not."""
    w.pre_narrow_fields = (w.accepted_algs, w.pq_transport)
    if algs is not None:
        w.accepted_algs = set(algs)
    if pq is not None:
        w.pq_transport = pq
    w.narrowing_due = not hold
    w.narrow_reqs = {slot_ident(o, a, getattr(o, a)) for o, a in w.slots() if getattr(o, a) is not None}


def level_refuses_enrolment(org, cls, alg, transport, classes=True):
    """Section 4: what a level refuses of an enrolment: its class, an algorithm outside those
    it accepts, a classical transport where it requires a post-quantum one."""
    if classes and cls in org.refused_classes:
        return True
    if alg is not None and org.accepted_algs is not None and alg not in org.accepted_algs:
        return True
    return org.pq_transport and transport != "pq"


def enrol_levels(w, acct):
    """Section 4: the levels whose refusals enrolment intersects: those that hold the account to a
    requirement, binding or in its grace, and those that set a step-up category's minimum level."""
    out = holding_orgs(w, acct)
    if "enrol_ignores_category_minimum" not in MUT:
        out |= {o for o in acct.orgs(w) if w.orgs[o].cat_min_level}
    return out


def enrol_refused(w, acct, cls, alg=None, transport="pq"):
    """Section 4: enrolment refuses a class, an algorithm or a transport only where every level
    that holds the account to a requirement refuses it and no level that sets a step-up
    category's minimum accepts it: such a level adds what it accepts, never what it refuses.
    Where no level holds the account, the platform's policy alone decides. The factor then counts
    only where its level accepts it (Rule 7)."""
    if "account_level_enrol_any_class" in MUT:
        return False
    if "enrol_any_refusal" in MUT:
        return any(cls in w.orgs[o].refused_classes for o in acct.orgs(w))
    if "category_minimum_refuses" in MUT:
        levels = enrol_levels(w, acct)
        if platform_holds(w, acct) or w.cat_min_level or not levels:
            return False
        return all(level_refuses_enrolment(w.orgs[o], cls, alg, transport) for o in levels)
    holders = holding_orgs(w, acct)
    if platform_holds(w, acct) or w.cat_min_level or not holders:
        return False
    if not all(level_refuses_enrolment(w.orgs[o], cls, alg, transport) for o in holders):
        return False
    adders = enrol_levels(w, acct) - holders
    return not any(not level_refuses_enrolment(w.orgs[o], cls, alg, transport) for o in adders)


def flagged_link_protects(w, acct):
    """Rule 3: a link to a flagged provider that carries no mail is a source of protection."""
    if "rule_d_needs_usable_amr" in MUT:
        return [c for c in acct.creds.values() if c.kind == "link" and MAIL not in c.anchors
                and w.providers[c.provider].flagged and idp_amr_usable(w, w.providers[c.provider])]
    srcs = sources(w, acct)   # every Rule-3 flagged-link source, whatever its amr
    return [c for c in acct.creds.values() if ("flagged:" + c.cid) in srcs]


def rule_d_second_factor(p):
    """Section 4: the first enrolment's link proof asserts a second factor its issuer family documents, a push
    included, which required_amr's allow-list never counts for a requirement; never pwd alone, mfa, otp, nor a
    mailbox or phone method."""
    allowed = set(AMR_ALLOW.get(p.family, AMR_ALLOW["generic"]))
    if "rule_d_push_refused" not in MUT:
        allowed |= AMR_PUSH.get(p.family, set())
    allowed -= BARE_AMR | MAILBOX_AMR | {"pwd"}
    return bool(set(p.asserted_amr) & allowed)


def first_enrolment_proof(w, acct, session, fresh):
    """Section 4: an account flagged links protect owes, for its first enrolment, the fresh proof of every
    flagged link that protects it, beside a primary credential's proof that counts at the account level:
    multi-factor where the provider's amr is usable, otherwise the link's fresh primary proof. An account
    that cannot give one, and one a protection a flagged link gave kept by an act that did not end it, take
    the administrator's reset path."""
    if challenged(w, acct) or acct.reset_marker or "thief_enrols_on_password" in MUT:
        return True   # the administrator's reset path proves it by the reset's password
    vl = getattr(acct, "void_links", None)
    if (getattr(acct, "flag_kept", False) and vl and "void_reset_path_kept" not in MUT
            and vl <= {c.cid for c in flagged_link_protects(w, acct)}):
        acct.flag_kept, acct.void_links = False, None   # the flag a void took is on again over the same links
    if getattr(acct, "flag_kept", False) and "flag_kept_enrols" not in MUT:
        return False
    links = flagged_link_protects(w, acct)
    if not links:
        return True
    proofs = [Proof(acct.creds[cid]) for cid in fresh if cid in acct.creds] + list(session or [])

    def link_ok(c):
        return link_proof_ok(w, acct, c, fresh, session, first=True)
    every = (any if "rule_d_any_link" in MUT else all)(link_ok(c) for c in links)
    primary_ok = any(q.kind in PRIMARY_KINDS and counts(w, acct, q, ("account",), proofs) for q in proofs)
    return every and primary_ok


def link_proof_ok(w, acct, c, fresh, session=None, first=False):
    """Section 4: a protecting flagged link's own fresh proof, as rule D owes it: multi-factor where the
    provider's amr is usable, a second factor its issuer family documents; otherwise its fresh primary proof.
    Fresh by the category's maximum age (section 6): a proof that asserts no authentication time is fresh
    only as the opening proof of the session a first enrolment happens in."""
    opening = bool(session) and any(q.cid == c.cid and getattr(q, "opening", False) for q in session)
    timed = w.providers[c.provider].auth_time
    if "rule_d_freshness_unchecked" in MUT:
        if c.cid not in fresh:
            return False
    elif timed and c.cid not in fresh:
        return False
    elif not timed and not (first and opening):
        return False
    elif not timed and "rule_d_untimed_opening_unaged" not in MUT:
        # a proof that asserts no authentication time takes the callback's time for the first enrolment
        # inside the session it opened (section 6): an opening older than the category's maximum age is stale
        max_age = category_fields(w, acct, "account_security", ("account",))[0]
        if max_age is not None and all(q.age > max_age for q in session
                                       if q.cid == c.cid and getattr(q, "opening", False)):
            return False
    if getattr(c, "unmet_written", False) and "unmet_link_meets_own_factor" not in MUT:
        return False   # written by an act that met no step-up: it proves no first enrolment
    pr = w.providers[c.provider]
    if "rule_d_usable_by_token" in MUT:
        usable = idp_amr_usable(w, pr)
        short = getattr(c, "unconfirmed", False)
    else:
        sig_ok = pr.sig_class in ("pq", "interim") or (pr.sig_class, pr.issuer) in w.reopened_sig.get(pr.pid, set())
        usable = (pr.flagged and bool(pr.required_amr) and amr_names_methods(pr.required_amr, pr.family)
                  and sig_ok and not flag_void(pr))   # the provider's amr usable, by its signature class
        if "rule_d_usable_reads_required_amr" not in MUT:
            usable = sig_ok and not flag_void(pr)   # section 6's usable: the signature class alone
        short = getattr(c, "unconfirmed", False) or not rule_d_second_factor(pr)
    if usable and short and "rule_d_unconfirmed_counts" not in MUT:
        return False   # its amr usable, the proof owed is multi-factor
    return True


def protecting_removal_proven(w, acct, session, fresh, removed):
    """Section 4: an unlink, or a sign-out everywhere, that would remove a flagged link protecting an account
    neither enrolled nor holding a passwordless passkey owes that link's own fresh proof, which counts here
    despite section 3's exclusion; without it the act is refused. Before step-ups are armed the act met no
    step-up: Rule 3 keeps the protection, and the first enrolment takes the administrator's reset path."""
    if "unlink_skips_rule_d" in MUT or challenged(w, acct) or acct.reset_marker or not step_ups_armed(w):
        return True
    if "removal_guard_any_link_proof" in MUT:
        return all(c.cid in fresh for c in flagged_link_protects(w, acct) if c.cid in removed)
    if "removal_accepts_untimed_opening" in MUT:
        return all(link_proof_ok(w, acct, c, fresh, session, first=True)
                   for c in flagged_link_protects(w, acct) if c.cid in removed)
    return all(link_proof_ok(w, acct, c, fresh) for c in flagged_link_protects(w, acct) if c.cid in removed)


def with_unflagged(w, pids, fn, *args):
    """Rows whose point is not the first-enrolment rule enrol while the protecting provider is
    unflagged, so that rule does not stand in their way."""
    saved = {pid: w.providers[pid].flagged for pid in pids}
    for pid in pids:
        w.providers[pid].flagged = False
    try:
        return fn(*args)
    finally:
        for pid, f in saved.items():
            w.providers[pid].flagged = f


def enrol(w, acct, session, fresh, cid, kind="totp", cls="symmetric", alg=None, transport="pq", crash_after=None,
          between=None, between_admission=None):
    """Section 4: enrolment is reachable from the restricted credential. It is the second
    condition of an account_security step-up alone, at the account level; the factor
    records the anchors of the challenge that met it (Rule 4). One transaction (D29): the factor, and for the first
    enrolment the end of every lineage of the account with its caller's new root, the token floor and the older
    links left unproven, commit together, only on the account's version the enrolment read. between: a request or
    an act that lands between its read and its commit; an act there makes it conflict, and its retry reads again.
    crash_after="commit" names the process dying right after the commit."""
    assert crash_after in (None, "commit")
    txn_commit(w, acct)   # D29: the act's transaction bumps the account's version
    admitted_at = getattr(acct, "version", 0)   # D29: the read its admission judges on, before its checks
    if not w.records_armed and "records_unarmed_protects" not in MUT:
        return False   # section 9: no account is protected while a pre-slice-1 binary may write
    if kind == "webauthn" and not w.webauthn_armed and "webauthn_unarmed" not in MUT:
        return False   # section 9: slice 7's own step
    if kind == "passkey" and not w.passkey_armed and "passkey_unarmed" not in MUT:
        return False   # section 9: slice 8's own step
    if enrol_refused(w, acct, cls, alg, transport):
        return False
    if not first_enrolment_proof(w, acct, session, fresh):
        return False   # section 4: a flagged link protects the account
    if (cls not in PLATFORM_DEFAULT_CLASSES | w.reopened_factor and kind != "recovery"
            and "enrol_accepts_unaccepted_class" not in MUT):
        return False   # section 5: a class the platform does not accept, ES256's classical_256 included
    if "enrol_ignores_rise" not in MUT and (
            cls in w.withdrawn or fields_refuse((w.accepted_algs, w.pq_transport), alg, transport)):
        return False   # section 4: new enrolments follow a rise at once, inside its hold too
    ok, _, authorizing = step_up(w, acct, session, fresh, "account_security", ("account",),
                                 binding_too=False, enrolment=True,
                                 skip_count="first_factor_any_primary" in MUT)
    own_bumps = getattr(acct, "last_step_up_bumps", 0)   # its step-up's own request, committed before it
    if not ok:
        return False
    if (acct.reset_marker and "reset_any_primary_enrols" not in MUT
            and not any(q.cid == "P" and "P" in acct.creds
                        and acct.creds["P"].version == getattr(acct, "reset_pw_version", None)
                        and not presented_replaced(w, acct, "enrol")
                        for q in authorizing)):
        return False   # only the password the reset wrote, or its rotation, proves it
    cap = trust(w, acct, ("account",))
    first_enrolment = not challenged(w, acct)
    lineage = _
    if between_admission is not None:
        between_admission()   # what commits after its admission was judged and before its transaction
    read_version = getattr(acct, "version", 0)   # its reads, after its step-up's own request committed
    if not caller_stands(w, acct, session, "enrolment"):
        return "refused"   # D30: its transaction reads its caller's standing again
    if "act_reads_version_after_admission" not in MUT:
        read_version = admitted_at + own_bumps   # D29: it commits only on the version its admission judged on
    stamp_read = getattr(acct, "standing_stamp", 0)   # R32: its row, as its transaction reads it
    if between is not None:
        between()   # what lands between the enrolment's read and its commit
    if getattr(acct, "version", 0) != read_version:
        return "conflict"   # D29: another act committed since its read: the transaction aborts; its retry reads again
    if getattr(acct, "standing_stamp", 0) != stamp_read and "act_ignores_stamp" not in MUT:
        return "conflict"   # R32: a standing change during its transaction wrote its row: it retries from its reads
    if (first_enrolment and "enrol_keeps_other_lineages" not in MUT
            and not after_commit_lost(crash_after, "enrolment_raise")):
        acct.generation += 1   # section 4: the first enrolment ends every lineage of the account, its caller's too
        if "enrol_revokes_own_lineage" not in MUT:   # and opens its caller's new root, its step-up's lineage on
            open_caller_root(w, acct, lineage, spare="enrolment_spares_own_bearer" in MUT)
        if "enrol_keeps_tokens" not in MUT and "floor_is_disabled_at" in MUT:
            for t in acct.tokens:
                t.enabled = False   # the text's reading: disabled_at, which any binary's enable clears
        elif "enrol_keeps_tokens" not in MUT:
            acct.pat_floor += 1   # and disables the tokens minted before it

    def mark_links():
        """With the factor, in its transaction: a link another lineage wrote before it is no multi-factor proof
        until proven beside a held factor (Rule D)."""
        if not first_enrolment or "enrol_keeps_links" in MUT:
            return
        mine = ({q.lineage for q in (session or [])} | {q.lineage for q in (lineage or [])}
                | {q.lineage for q in (getattr(acct, "caller_root", None) or [])})   # D30: the links its new root took
        for c in acct.creds.values():
            if c.kind == "link" and c.lineage is not None and c.lineage not in mine:
                c.unconfirmed = True

    first = not any(c.kind == "recovery" for c in acct.creds.values())
    acct.add(Cred(cid, kind, union(authorizing), cls=cls, alg=alg, transport=transport))
    written = [cid] + (["RB"] if first and "enrol_issues_no_batch" not in MUT else [])
    if kind == "passkey":
        acct.creds[cid].acct_cap = cap   # written in a session: no more than the level trusted then
    if first and "enrol_issues_no_batch" not in MUT:
        acct.add(Cred("RB", "recovery", union(authorizing), cls="symmetric"))   # section 4: the first batch
    for x in written:
        acct.creds[x].writer_steps, acct.creds[x].written_seq = WRITER_STEPS[0], next_id()
        acct.creds[x].ring_key = getattr(w, "current_key", "k1")   # sealed, or peppered, under the current key
    if kind in SECOND_FACTOR_KINDS or kind == "passkey":
        acct.reset_marker = False
        if "sticky_cleared_by_any_untainted_act" in MUT:
            acct.sticky = False
    mark_links()   # in the factor's transaction
    return True


def rule4_anchors(session, authorizing):
    """Rule 4: a write records the proofs that authorized it: the latest challenge whose proof met
    its category, the lineage's latest challenge for an act made before its category is armed,
    and a token's frozen proofs for a write a token makes."""
    if "token_write_records_nothing" in MUT and any(getattr(q, "via_token", False) for q in (session or [])):
        return frozenset()
    if "unmet_write_records_nothing" in MUT and isinstance(authorizing, Unmet):
        return frozenset()
    if any(getattr(q, "via_token", False) for q in (session or [])) and "token_write_records_latest" not in MUT:
        return union(session)   # Rule 4: the token's frozen proofs, all of them
    return union(authorizing)


def audited_anchors(w, acct):
    """Slice 1's migration: the org providers the account's audited sign-ins name (ADR-157 rows)."""
    if "migration_ignores_audit" in MUT:
        return frozenset()
    return frozenset(org_anchor(w.providers[p].org, p) for p in getattr(acct, "audited", ())
                     if w.providers[p].org is not None)


def legacy_password_write(acct):
    """A binary from before slice 1, booted past mfa-records-armed by --skip-migration-floor, writes
    a password: a new hash, its anchor field left as it was."""
    acct.creds["P"].version += 1


def rehash(w, acct, rewriter=None):
    """ADR-190's rewrites of the same password's hash: the login rehash on cost, the re-seal under the
    current key, the password-hash-sealing step, iterion migrate password-hashes --apply, the
    bootstrap's re-seal at boot. A new hash, no new password: slice-1 code carries the anchor field,
    what the password stands for and its cap over, re-bound to the new hash in the same compare-and-set."""
    c = acct.creds.get("P")
    if c is None:
        return
    if "rebind_launders" not in MUT:
        read_password(acct, w)   # FIX-2: a field naming another hash, or none, is re-bound as its reading
    old = c.version
    c.version += 1
    if "rehash_unbound" in MUT:
        return   # the patch writes the hash only: the field names the old one
    c.anchor_for = c.version
    if "rebind_restamps" in MUT and rewriter is not None:
        c.writer_steps, c.written_seq = rewriter, next_id()   # the re-bind takes the rewriter's steps and time
    if getattr(acct, "reset_pw_version", None) == old:
        acct.reset_pw_version = c.version
    if getattr(acct, "bootstrap_pw_version", None) == old and "marking_designates_by_identity" not in MUT:
        acct.bootstrap_pw_version = c.version   # the bootstrap's write, bound again to the new hash


def read_password(acct, w=None):
    """Rule 4: slice-1 code reading a password whose anchor field names another hash, or none, takes
    its provenance as unknown: mail. The records apply binds every account's password field, one naming
    none for an account without a password: past it, a password with no field is a pre-slice-1 write."""
    c = acct.creds.get("P")
    if c is None or "password_hash_unbound" in MUT:
        return
    if (w is not None and getattr(c, "writer_steps", None) is not None and "writer_stamp_ignored" not in MUT
            and any(armed and tag not in c.writer_steps
                    and (written_after(c, claim) or "stamp_ignores_write_time" in MUT)
                    for tag, armed, claim in _claims(w))):
        # FIX-1: written after slice 6's claim by a binary that lacks it: as a binary that does not know it
        c.anchors, c.stands_for, c.writer_steps = frozenset({MAIL}), counted_for(c), None
        return
    if not hasattr(c, "anchor_for"):
        if w is None or not w.records_armed or "missing_field_untainted" in MUT:
            return   # before the apply: read as the migration reads it, none
        # the field the apply wrote names none: unknown provenance, a password that replaced none (Rule 6)
        c.anchors, c.anchor_for, c.stands_for = frozenset({MAIL}), c.version, None
        return
    if getattr(c, "anchor_for", c.version) != c.version:
        kept = None if "unknown_mail_left_out" in MUT else counted_for(c)
        c.anchors, c.anchor_for = frozenset({MAIL}), c.version
        c.stands_for = kept   # Rule 6: it stands for what the field recorded, as a mailed reset of that password


def lazy_migrate(w, acct):
    """Rule 4: a credential written before slice 1 carries no anchor field (slice-1 code always
    writes one, the empty set included); slice-1 code reads it as slice 1's migration records it,
    computed at its first read and stored. The migration does the same eagerly."""
    if "migration_reads_stale_password" not in MUT:
        read_password(acct, w)   # FIX-5: the primaries a link records, as slice-1 code reads them
    for c in list(acct.creds.values()):
        if not getattr(c, "no_field", False):
            continue
        c.no_field = False
        if "lazy_read_untainted" in MUT:
            continue
        if c.kind == "link" and c.lineage is not None:
            base = [x for x in acct.primaries() if x.lineage is None and x is not c]
            c.anchors = union([Proof(x) for x in base]) | own_anchor(w, c) | audited_anchors(w, acct)
            if "lazy_link_uncapped" not in MUT:   # the account-level cap the migration records
                counted = [k for k in (counted_for(x) for x in base) if k is not None]
                c.acct_cap = (frozenset.intersection(*counted) if counted else frozenset()) | own_anchor(w, c)
        elif c.kind == "link" and getattr(c, "after_account", False) and "lazy_autolink_signup" not in MUT:
            c.anchors = frozenset({MAIL}) | own_anchor(w, c)   # taken for an auto-link
        elif c.kind == "link":
            c.anchors = own_anchor(w, c)


def materialize(w, acct):
    """the first slice-1 touch of an account computes every record of it that carries no
    anchor field at once; a removal of a primary credential computes them before it removes."""
    if "removal_skips_materialize" in MUT:
        return
    lazy_migrate(w, acct)
    if getattr(acct, "legacy_records", False) and acct.legacy_anchors is None:
        acct.legacy_anchors = union([Proof(c) for c in acct.primaries()]) | audited_anchors(w, acct)


def legacy_session(w, acct, record=None, after_claim=False):
    """Section 2: a session opened, or a token minted, before slice 1 holds the stand-in proof slice
    1's migration gives it: a primary credential's, aal1, its auth_time unknown. What it writes carries the anchors of every primary credential its account
    holds, as slice 1's migration records them, and of the org providers its audited sign-ins
    name: any of them may have opened it."""
    lazy_migrate(w, acct)
    if acct.legacy_anchors is None or "legacy_read_at_write" in MUT:
        acct.legacy_anchors = union([Proof(c) for c in acct.primaries()]) | audited_anchors(w, acct)
    if "stand_in_frozen" not in MUT and "legacy_read_at_write" not in MUT:
        # the stored read, never shed, and what this record's own first read finds
        acct.legacy_anchors = (acct.legacy_anchors | union([Proof(c) for c in acct.primaries()])
                               | audited_anchors(w, acct))
    anchors = frozenset() if "legacy_session_untainted" in MUT else acct.legacy_anchors
    if record is not None and "per_record_first_read" in MUT:
        anchors = union([Proof(c) for c in acct.primaries()]) | audited_anchors(w, acct)
    p = Proof(Cred("~legacy", "password"), anchors, age=10 ** 6, lineage=next_id())
    p.asserted_time = False
    p.post_claim = after_claim   # section 9: only a pre-slice-1 binary past the floor writes one after the claim
    return [p]


def provider_tenant(w, pid):
    """OrgSSOProvider.TenantID: the team a provider belongs to, its org's primary team unless set."""
    p = w.providers[pid]
    return getattr(p, "tenant", None) or sorted(t for t, tm in w.teams.items() if tm.org == p.org)[0]


def migrate_org_grant(w, acct, org, team_sources, granters=()):
    """Rule 4, slice 1's migration. team_sources holds each grant's source: a team grant's
    Membership.Source, tagged with its team, and the org grant's own OrgMembership.Source, which
    MigrateTeamsToOrgs writes. A grant whose source names an SSO sign-in records the providers of
    its team (OrgSSOProvider.TenantID; an untagged one, every provider of the org), one the
    GitHub-team gate wrote org:<id>/github. Whatever its source, a team grant records each
    provider of its team the account links whose DefaultRole reaches the grant's role
    (grantMembership keeps the source of a grant it upgrades); the org grant records what the team
    grants record, the org's providers the account links, and org:<id>/github where the org runs
    the GitHub-team gate and the account links GitHub. The model holds one grant per org, the
    union: the DefaultRole clause is contained in the org grant's linked-providers clause here."""
    team = frozenset()
    for s in team_sources:
        tid, s = s if isinstance(s, tuple) else (None, s)
        if s == "oidc_sso":
            team |= frozenset(org_anchor(org, p) for p in w.orgs[org].providers
                              if tid is None or "team_grant_records_org_providers" in MUT
                              or provider_tenant(w, p) == tid)
        elif s == "github_sso":
            team |= {org_anchor(org, "github")}
    if "migration_reads_source_only" not in MUT:
        role = max([acct.team_roles.get(t, "member") for t in acct.teams if w.teams[t].org == org] or ["member"],
                   key=lambda r: ROLE_RANK.get(r, 0))
        for c in acct.creds.values():
            if c.kind != "link":
                continue
            p = w.providers[c.provider]
            if p.org == org and ROLE_RANK.get(p.default_role, 0) >= ROLE_RANK.get(role, 0):
                team |= {org_anchor(org, p.pid)}   # grantMembership keeps the Source of a grant it upgrades
            if p.org == org and "org_grant_ignores_links" not in MUT:
                team |= {org_anchor(org, p.pid)}   # the org grant: the org's providers the account links
            if c.provider == "github" and (w.orgs[org].github_gate or (
                    getattr(w.orgs[org], "ran_github_gate", False) and "gate_read_at_migration" not in MUT)):
                team |= {org_anchor(org, "github")}   # the gate's reconcile deletes the team grant only
    if "migration_ignores_granter" not in MUT:
        for g in granters:   # Membership.InvitedBy, or the actor an org audit row names
            team |= g.role_anchors.get(org, frozenset()) | audited_anchors(w, g)
    acct.role_anchors[org] = frozenset() if "org_grant_migrated_bare" in MUT else team


def migrate_grants(w, items):
    """the grant migration reads each granter's grant as migrated, to a fixpoint: it repeats
    over every (account, org, sources, granters) until no grant changes, whatever the order."""
    for _ in range(1 if "grant_migration_one_pass" in MUT else len(items) + 1):
        before = [a.role_anchors.get(o) for a, o, _s, _g in items]
        for a, o, sources, granters in items:
            migrate_org_grant(w, a, o, sources, granters)
        if [a.role_anchors.get(o) for a, o, _s, _g in items] == before:
            break


def migrate_session_link(w, acct, cid, provider, lineage):
    """Rule 4, slice 1's migration: a link a session wrote (its lineage recorded) records its
    provider's anchor and those of every primary credential of its account no session wrote: any
    of them may have opened that session."""
    c = Cred(cid, "link", provider=provider, lineage=lineage)
    base = [x for x in acct.primaries() if x.lineage is None]
    others = frozenset() if "migrated_link_own_anchor_only" in MUT else union([Proof(x) for x in base])
    c.anchors = others | own_anchor(w, c) | audited_anchors(w, acct)
    if "migrated_link_uncapped" not in MUT:
        counted = [k for k in (counted_for(x) for x in base) if k is not None]
        c.acct_cap = (frozenset.intersection(*counted) if counted else frozenset()) | own_anchor(w, c)
    acct.add(c)


def write_in_session(w, acct, session, fresh, category, landing, cid, kind,
                     provider=None, cls="symmetric", reproof=None, between=None, cas_lost=False,
                     crash_after=None):
    """Rule 4: the union of the anchors of the proofs of the challenge that met the write's
    category and of the re-proof the request carries; a link adds its provider's anchor and
    records the lineage that wrote it. A primary counts at the account level for no more than
    that level trusted when it was written, its own provider's anchor added (Rule 6). A
    recovery-code issue or a factor written here is an act on the account's own factors. One transaction (D29): a
    password change ends every session of the account, its caller's included, and opens its caller's new root in
    its commit. between: a request that lands before its commit; cas_lost: its commit's compare-and-set loses;
    crash_after="commit" names the process dying right after the commit."""
    assert crash_after in (None, "commit")
    txn_commit(w, acct)   # D29: the act's transaction bumps the account's version
    if between is not None:
        between()   # a request racing the act lands before its commit
    admitted_at = getattr(acct, "version", 0)   # D30: read at its request's standing check, before its checks
    if (kind in SECOND_FACTOR_KINDS | {"recovery", "passkey"} and not w.records_armed
            and "records_unarmed_codes" not in MUT):
        return False   # section 9: no enrolment, no recovery-code issue before mfa-records-armed
    if (kind == "password" and (reproof != "P" or "P" not in acct.creds)
            and "password_write_unproven" not in MUT):
        return False   # ChangePassword re-proves the current password (password_reset.go:384, :495)
    if (kind == "link" and step_ups_armed(w) and "link_skips_rule_d" not in MUT
            and not first_enrolment_proof(w, acct, session, fresh)):
        return False   # section 4: a link is a factor in all but name: the first enrolment's proofs
    if kind == "recovery" and not challenged(w, acct) and "codes_issue_unenrolled" not in MUT:
        return False   # a batch comes with an enrolment, which owes the first enrolment's proofs
    ok, lineage, authorizing = step_up(w, acct, session, fresh, category, landing,
                                       own_factor=kind in SECOND_FACTOR_KINDS | {"recovery", "passkey"})
    if not ok:
        return False
    if not caller_stands(w, acct, session, "factor_write"):
        return False   # D30: its transaction reads its caller's standing again
    if getattr(acct, "version", 0) != (getattr(acct, "version", 0) if "act_reads_version_after_admission" in MUT
                                       else admitted_at + getattr(acct, "last_step_up_bumps", 0)):
        return "conflict"   # D30: an act committed since its admission read the account
    if kind == "recovery" and "regeneration_keeps_batch" not in MUT:
        for old in [x.cid for x in acct.creds.values() if x.kind == "recovery"]:
            forget(acct, old)
            del acct.creds[old]   # a regeneration replaces the batch
    anchors = rule4_anchors(session, authorizing)
    if reproof is not None:
        anchors |= acct.creds[reproof].anchors
    c = Cred(cid, kind, provider=provider, cls=cls)
    c.anchors = anchors | own_anchor(w, c)
    if c.primary:
        c.acct_cap = trust(w, acct, ("account",)) | own_anchor(w, c)
    if kind == "link":
        c.lineage = lineage[-1].lineage if lineage else None
        c.unmet_written = isinstance(authorizing, Unmet)   # an act that met no step-up wrote it
    if kind == "password":
        if "password_unmet_by_act" in MUT:
            c.unmet_written = isinstance(authorizing, Unmet)
        else:
            proved = acct.creds.get(reproof) if reproof else None   # the password the re-proof proves
            c.unmet_written = (isinstance(authorizing, Unmet)
                               and (proved is None or getattr(proved, "unmet_written", False))
                               and "unmet_password_counts" not in MUT)
        if cas_lost:
            # its commit's compare-and-set lost (a hash a sign-in's rehash moved, a lockout, a status): the
            # transaction aborts, and nothing of the act stands
            return False
        if "change_keeps_sessions" not in MUT and not after_commit_lost(crash_after, "change_raise"):
            acct.generation += 1   # ChangePassword ends every session of the account, its caller's included
            open_caller_root(w, acct, lineage, spare="change_spares_own_lineage" in MUT)   # and opens its new root
        c.version = acct.creds["P"].version + 1 if "P" in acct.creds else 1
        c.anchor_for = c.version
        if "session_write_unstamped" not in MUT:
            c.writer_steps, c.written_seq = WRITER_STEPS[0], next_id()   # the in-session change too
        if MAIL in c.anchors:
            c.stands_for = stand_in(acct.creds.get("P"))
        if (acct.reset_marker and reproof == "P" and "P" in acct.creds
                and acct.creds["P"].version == getattr(acct, "reset_pw_version", None)
                and not presented_replaced(w, acct, "reproof")
                and "change_drops_reset_password" not in MUT):
            acct.reset_pw_version = c.version   # written on the proof of the reset's password
    acct.add(c)
    if kind in SECOND_FACTOR_KINDS | {"recovery", "passkey"}:
        c.writer_steps, c.written_seq = WRITER_STEPS[0], next_id()
        c.ring_key = getattr(w, "current_key", "k1")   # sealed, or peppered, under the current key
    if kind in SECOND_FACTOR_KINDS:
        acct.reset_marker = False
        if "sticky_cleared_by_any_untainted_act" in MUT:
            acct.sticky = False
    return True


def counted_for(c):
    """Rule 6: what a primary counts for at the account level; None when it is left out (a primary
    carrying mail that replaced none)."""
    cap = getattr(c, "acct_cap", None)
    if MAIL not in c.anchors or "mail_ghost_narrows" in MUT:
        return c.anchors & cap if cap is not None else c.anchors
    return getattr(c, "stands_for", None)


def ghost(acct, c):
    """Rule 6: what a primary a removal no proof authorized took counted for there keeps counting;
    a primary that was left out keeps nothing."""
    kept = counted_for(c)
    if kept is not None:
        acct.ghosts.append(kept)


def keep_one(acct, gone):
    """DeleteSessionOIDCLinks: an account with no password every link of which the removal matches
    keeps its oldest link."""
    links = [c.cid for c in acct.creds.values() if c.kind == "link"]
    if "P" not in acct.creds and gone and len(gone) == len(links) and "no_keep_one" not in MUT:
        return gone[1:]
    return gone


def unlink(w, acct, session, fresh, cid, between=None):
    """Unlinking a provider is account_security, judged before the removal, counting no proof
    made through that provider nor carrying its anchor (section 3). An account with no password keeps its
    sign-in method (ErrLastSignInMethod, oidc_service.go:505): every unlink is an act on the account's version, so
    two unlinks sent at once are decided one after the other. between: an act that commits between its read and
    its commit."""
    txn_commit(w, acct)   # D29: the act's transaction bumps the account's version
    read_version = getattr(acct, "version", 0)
    materialize(w, acct)   # Rule 4: the account's pre-slice-1 records, at once
    c = acct.creds[cid]
    if "P" not in acct.creds and sum(1 for x in acct.creds.values() if x.kind == "link") <= 1:
        return False   # ErrLastSignInMethod: the owner sets a password first
    if not protecting_removal_proven(w, acct, session, fresh, [cid]):
        return False
    prov = None if "unlink_no_exclusion" in MUT else c.provider
    ok, _, authorizing = step_up(w, acct, session, fresh, "account_security", ("account",), provider=prov)
    if ok and not caller_stands(w, acct, session, "unlink"):
        return False   # D30: its transaction reads its caller's standing again
    read_version += getattr(acct, "last_step_up_bumps", 0) if ok else 0   # its step-up's own request
    stamp_read = getattr(acct, "standing_stamp", 0)   # R32: its row, as its transaction reads it
    if ok and between is not None:
        between()   # what commits between the unlink's read and its commit
    if ok and getattr(acct, "standing_stamp", 0) != stamp_read and "act_ignores_stamp" not in MUT:
        return "conflict"   # R32: a standing change during its transaction wrote its row
    if ok and getattr(acct, "version", 0) != read_version and "unlink_unversioned" not in MUT:
        return "conflict"   # D29: another act committed since its read: its retry decides on what that act left
    if ok:
        was = snapshot(w, acct)
        before = [(k, r, lv, met_level(w, acct, r, lv)) for k, r, lv in held_to(w, acct)]
        if isinstance(authorizing, Unmet) and c.primary and "unmet_removal_leaves_no_ghost" not in MUT:
            ghost(acct, c)
        if isinstance(authorizing, Unmet):
            took(acct, [cid])
        forget(acct, cid)
        del acct.creds[cid]
        if "own_removal_unversioned" not in MUT:
            acct.source_version = getattr(acct, "source_version", 0) + 1   # section 3: in the removal's own write
        after_loss(w, acct, was, authorizing, "unlink " + cid)
        if not isinstance(authorizing, Unmet) and "unlink_not_own_act" not in MUT:
            own_act_loss(w, acct, before)   # section 4: a link it needed there, by its own act
        elif isinstance(authorizing, Unmet):
            no_proof_loss(w, acct, before)   # an act no proof authorized
    return ok


def remove_factor(w, acct, session, fresh, cid, crash_after=None):
    """Removing a factor or a passkey is account_security, an act on the account's own factors, one transaction
    (D29); Rule 3 judges a protection lost. An own removal that leaves the account holding no factor, code or
    passkey ends every lineage of the account, its caller's included, and opens its caller's new root in its
    commit. crash_after="commit" names the process dying right after the commit."""
    assert crash_after in (None, "commit")
    txn_commit(w, acct)   # D29: the act's transaction bumps the account's version
    admitted_at = getattr(acct, "version", 0)   # D30: read at its request's standing check, before its checks
    ok, lineage, authorizing = step_up(w, acct, session, fresh, "account_security", ("account",), own_factor=True)
    if ok and not caller_stands(w, acct, session, "removal"):
        return False   # D30: its transaction reads its caller's standing again
    if ok and getattr(acct, "version", 0) != (getattr(acct, "version", 0)
                                              if "act_reads_version_after_admission" in MUT
                                              else admitted_at + getattr(acct, "last_step_up_bumps", 0)):
        return "conflict"   # D30: an act committed since its admission read the account
    if ok:
        was = snapshot(w, acct)
        before = [(k, r, lv, met_level(w, acct, r, lv)) for k, r, lv in held_to(w, acct)]
        batch = acct.creds[cid].kind == "recovery"
        forget(acct, cid)
        del acct.creds[cid]
        if ("own_factor_removal_unversioned" not in MUT
                and not (batch and "own_batch_removal_unversioned" in MUT)):
            acct.source_version = getattr(acct, "source_version", 0) + 1   # section 3: in the removal's own write
        if not (batch and "own_batch_removal_unmarked" in MUT):
            _own_removal_marks(w, acct)   # the declared administrator left holding none, marked in this commit
        if (not challenged(w, acct) and "own_removal_keeps_lineages" not in MUT
                and not after_commit_lost(crash_after, "own_removal_raise")):
            acct.generation += 1   # section 8: it ends every lineage of the account, its caller's included
            open_caller_root(w, acct, lineage, spare="own_removal_spares_own_bearer" in MUT)
        after_loss(w, acct, was, authorizing, "remove " + cid)
        own_act_loss(w, acct, before)
    return ok


def sign_out_everywhere(w, acct, session, fresh, by_pat=False, between=None):
    """Section 3: a personal access token never signs out everywhere. Without a link a
    session wrote, it only removes access and carries no category; with one, it is an
    account_security step-up counting no proof made through the provider of a link it
    removes. It removes every link a session wrote (RemoveSessionSSOLinks)."""
    if by_pat and "signout_by_pat" not in MUT and step_ups_armed(w):
        return False
    pass_mark = next_id()   # where endMinted's token pass before the raise stands
    read_version = getattr(acct, "version", 0)   # what its transaction read
    if "signout_skips_materialize" not in MUT:
        materialize(w, acct)   # Rule 4: the account's pre-slice-1 records, at once
    links = [acct.creds[cid] for cid in keep_one(acct, [c.cid for c in acct.creds.values()
                                                         if c.kind == "link" and c.lineage is not None])]
    authorizing = []
    if links and not protecting_removal_proven(w, acct, session, fresh, [c.cid for c in links]):
        return False
    if links and "signout_no_category" not in MUT:
        ok, _, authorizing = step_up(w, acct, session, fresh, "account_security", ("account",),
                                     provider=sorted({c.provider for c in links}))
        if not ok:
            return False
    if between is not None:
        between()   # an act that commits between the sign-out's read and its commit
    if getattr(acct, "version", 0) != read_version and "raise_refused_on_moved_version" in MUT:
        return "conflict"   # the mutant: a raise judged on the version, which a looping act starves
    was = snapshot(w, acct)
    before = [(k, r, lv, met_level(w, acct, r, lv)) for k, r, lv in held_to(w, acct)]
    for c in links:
        if (isinstance(authorizing, Unmet) or by_pat) and "unmet_removal_leaves_no_ghost" not in MUT:
            ghost(acct, c)
        if isinstance(authorizing, Unmet) or by_pat:
            took(acct, [c.cid])
        forget(acct, c.cid)
        del acct.creds[c.cid]
    if links and "own_signout_removal_unversioned" not in MUT:
        acct.source_version = getattr(acct, "source_version", 0) + 1   # section 3: in the removal's own write
    after_loss(w, acct, was, authorizing, "sign out everywhere")
    if "signout_keeps_sessions" not in MUT:
        acct.generation += 1   # RevokeUserSessions, every session of the account, the caller's included
        if "signout_unstamped" not in MUT:
            bump_stamp(acct)   # R32: its standing stamp, never the credential version: an act it overlaps conflicts
    if getattr(acct, "pending_invites", None):
        acct.pending_invites = []   # section 8 Contents: the pending invitations a session created
    if "signout_keeps_tokens" not in MUT:
        # D30: its token revocation commits with its raise (EndSessionsAndWhatTheyMinted), on the version it read: a
        # mint that committed before the raise is revoked by it, one after it conflicts; a pass run before the raise
        # alone misses a token minted between them
        acct.revoked_before = pass_mark if "signout_token_pass_before_raise" in MUT else next_id()
    if links and not (isinstance(authorizing, Unmet) or by_pat) and "signout_not_own_act" not in MUT:
        own_act_loss(w, acct, before)   # section 4: a link it needed there, by its own act
    elif links and (isinstance(authorizing, Unmet) or by_pat):
        no_proof_loss(w, acct, before)   # an act no proof authorized
    return True


def reuse(w, acct, lineage, session=None):
    """removeReusedSSOLinks: a reuse revocation removes the links the revoked lineage wrote;
    a lineage a step-up retired removes nothing. R32: a presentation of a retired token whose lineage no longer
    stands -- revoked already, by its first reuse or a sign-out, or ended by its account's generation (session, the
    presented row's) -- and that wrote no link the account still holds revokes, removes and bumps nothing: the
    refusal and its security event alone, so a stale token presented in a loop moves nothing an act commits on
    (W2405); the first reuse of a lineage that stands, or that wrote a link still held, is the raise it was."""
    if lineage is not None and lineage in w.retired_by_step_up and "retired_reuse_removes" not in MUT:
        return 0
    if "repeat_reuse_bumps" not in MUT:
        ended = ((lineage is not None and lineage in getattr(acct, "revoked_lineages", set()))
                 or (session is not None and revoked(acct, session)))
        wrote = [cid for cid, x in acct.creds.items() if x.kind == "link" and x.lineage is not None
                 and (lineage is None or x.lineage == lineage)]
        removable = wrote if "repeat_reuse_counts_kept_link" in MUT else keep_one(acct, list(wrote))
        if ended and (not removable or "repeat_reuse_ignores_links" in MUT):
            return 0   # R33: the oldest link keep_one keeps is no link it would remove: it writes nothing
    materialize(w, acct)   # Rule 4: the account's pre-slice-1 records, at once
    if "reuse_unstamped" not in MUT:
        bump_stamp(acct)   # R32: one transaction that writes the stamp: an act it overlaps conflicts
    snap = snapshot(w, acct)
    before = met_before(w, acct)
    if lineage is None:   # a session row written before lineages: every session is revoked
        acct.generation += 1
        gone = [c.cid for c in acct.creds.values() if c.kind == "link" and c.lineage is not None]
    else:
        gone = [c.cid for c in acct.creds.values() if c.kind == "link" and c.lineage == lineage]
    gone = keep_one(acct, gone)
    took(acct, gone)
    for cid in gone:
        if "proofless_removal_widens" not in MUT:
            ghost(acct, acct.creds[cid])   # Rule 6: what it counted for at the account level keeps counting
        forget(acct, cid)
        del acct.creds[cid]
    if gone:
        no_proof_loss(w, acct, before)
    if gone and "reuse_unjudged" not in MUT:
        after_loss(w, acct, snap, [], "reuse revocation")
    if lineage is not None:
        acct.revoked_lineages = getattr(acct, "revoked_lineages", set()) | {lineage}   # the reused lineage
    return len(gone)


def legacy_role_write(w, grantee, org, role, actor):
    """A pre-slice-1 binary rewrites a role in place (UpsertOrgMembership, UpsertMembership: $set of its
    own struct, mongo.go:705 and :742): the role moves, the anchor field stays; the org's audit row names
    the actor (member.role_changed, org_member.role_changed)."""
    grantee.roles[org] = role
    grantee.role_actors.setdefault(org, []).append(actor)


def read_grant(w, acct, org):
    """Rule 4: a grant whose anchor field names another role is read as the migration reads a grant
    without a field (the granters its audit rows name, to their fixpoint, their audited sign-ins),
    unioned with what the field holds."""
    if org is None or "grant_role_unbound" in MUT:
        return
    bound = acct.role_for.get(org)
    if bound is None or bound == org_role(w, acct, org):
        return
    held = acct.role_anchors.get(org, frozenset())
    migrate_org_grant(w, acct, org, [], granters=list(acct.role_actors.get(org, [])))
    actors = frozenset()
    if "grant_reading_skips_primaries" not in MUT:
        for g in acct.role_actors.get(org, []):
            read_password(g, w)   # FIX-6: the actor's session is unknown: any of its primaries, as read
            actors |= union([Proof(x) for x in g.primaries()])
    unknown = frozenset() if "grant_reading_reads_actors_now" in MUT else frozenset({MAIL})
    acct.role_anchors[org] = held | acct.role_anchors.get(org, frozenset()) | actors | unknown
    acct.role_for[org] = org_role(w, acct, org)


def actor_grant(w, acct, provider):
    """Rule 3: the anchors of the actor's grant in the provider's org."""
    p = w.providers[provider]
    read_grant(w, acct, p.org)
    return acct.role_anchors.get(p.org, frozenset()) if p.org is not None else frozenset()


def org_role(w, acct, org):
    """Section 3: the account's role in an org: the one a grant set, else owner of an org one of
    its teams belongs to (the scenarios' accounts own the orgs they are built in)."""
    if org in acct.roles:
        return acct.roles[org]
    return "owner" if org in acct.orgs(w) else None


def manages(w, acct, org):
    """canManageOrg: an org role of admin or owner."""
    return "no_role_ladder" in MUT or ROLE_RANK.get(org_role(w, acct, org), 0) >= ROLE_RANK["admin"]


def super_admin_branch(w, acct, session, fresh, category, org, provider=None, widens=False):
    """Section 3: where the super-admin flag alone admits a request (no role in the org that
    permits the act, or an act only the flag permits), the request takes a super-admin branch:
    it lands on the platform and passes a platform step-up there."""
    if "flag_read_unbranched" in MUT:
        return step_up(w, acct, session, fresh, category, ("org", org), provider, widens)
    return step_up(w, acct, session, fresh, "platform", ("platform",), provider, widens,
                   own_factor=widens and "dormant_widening" not in MUT)


def _change_provider(w, acct, session, fresh, provider, widens=False):
    """An act on a provider's checks; its write reads its actor's standing again, at its own site (section 3)."""
    return _change_provider_checks(w, acct, session, fresh, provider, widens)


def _change_provider_checks(w, acct, session, fresh, provider, widens=False):
    """sign_in_config on an org's provider, platform on a deployment-level one. An actor
    whose role grant carries an anchor never widens, and one whose grant carries the
    provider's anchor never changes it; one with no role permitting it acts only through the
    super-admin branch."""
    p = w.providers[provider]
    if not widens and "config_act_skips_rule_d" not in MUT:
        mine = [c.cid for c in acct.creds.values() if c.kind == "link" and c.provider == provider]
        if mine and not protecting_removal_proven(w, acct, session, fresh, mine):
            return False, None   # the actor's own protecting link, as an unlink owes it
    if not widens and "config_act_strips_others" not in MUT:
        others = [a for a in _linked(w, provider) if a is not acct
                  and any(c.kind == "link" and c.provider == provider and ("flagged:" + c.cid) in sources(w, a)
                          for c in a.creds.values())]
        strong = challenged(w, acct) or any(multi(w, prove(w, acct.creds[f])) for f in fresh if f in acct.creds)
        if others and not strong:
            return False, None   # a source taken from another account owes more than a primary's proof
        acct._bare_others = [a for a in others if not a.sticky and not {s for s in sources(w, a) if not any(
            s == "flagged:" + c.cid for c in a.creds.values() if c.kind == "link" and c.provider == provider)}]
    read_grant(w, acct, p.org)
    acct._via_platform = p.org is None
    if p.org is not None and not manages(w, acct, p.org):
        if not role_read(w, acct):
            return False, None
        ok, _, auth = super_admin_branch(w, acct, session, fresh, "sign_in_config", p.org, provider, widens)
        acct._via_platform = True
        return ok, auth
    if p.org is not None and "role_anchors_ignored" not in MUT:
        ra = acct.role_anchors.get(p.org, frozenset())
        if (widens and ra) or org_anchor(p.org, p.pid) in ra:
            return False, None
    if p.org is not None:
        ok, _, auth = step_up(w, acct, session, fresh, "sign_in_config", ("org", p.org), provider, widens,
                              own_factor=widens and "dormant_widening" not in MUT)
        bare = getattr(acct, "_bare_others", [])
        acct._bare_others = []
        clean = (ok and bool(auth) and not isinstance(auth, Unmet) and all(not q.anchors for q in auth)
                 and not acct.role_anchors.get(p.org, frozenset()))
        if (ok and not widens and clean and bare and "others_guard_reads_actor" not in MUT):
            if not role_read(w, acct):
                return False, None   # an org admin's act never leaves another account unprotected
            ok, _, auth = super_admin_branch(w, acct, session, fresh, "sign_in_config", p.org, provider, widens)
            acct._via_platform = True
    else:
        ok, _, auth = step_up(w, acct, session, fresh, "platform", ("platform",), provider, widens,
                              own_factor=widens and "dormant_widening" not in MUT)
    return ok, auth


def org_flag_act(w, acct, session, fresh, org, category="org_settings", token=None):
    """An act on an org that only the super-admin flag permits: an exec price feed
    (pricefeed_routes.go), a GitHub-team grant marked verified without the forge's control
    proof (bypassControlProof, org_sso_routes.go). Always a super-admin branch: a platform act,
    which a personal access token never makes once step-ups are armed."""
    if not role_read(w, acct):
        return False
    if token is not None:
        return pat_use(w, acct, token, category if "flag_read_unbranched" in MUT else "platform") == "allowed"
    return super_admin_branch(w, acct, session, fresh, category, org)[0]


def set_family(w, acct, session, fresh, provider, family):
    """Section 6: a provider's issuer family decides what its amr values mean: setting it is a
    widening, the untainted-only step-up that sets idp_satisfies_mfa."""
    ok = _change_provider(w, acct, session, fresh, provider, widens="family_change_ordinary" not in MUT)[0]
    if ok and not standing_write(w, acct, session, "widening", role=getattr(acct, "_via_platform", False)):
        return False   # R31, R32: the helper
    if ok:
        w.providers[provider].family = family
    return ok


def change_provider(w, acct, session, fresh, provider, widens=False):
    return _change_provider(w, acct, session, fresh, provider, widens)[0]


def _linked(w, provider):
    return [a for a in w.accounts if any(c.kind == "link" and c.provider == provider
                                          for c in a.creds.values())]


def set_flag(w, acct, session, fresh, provider, on):
    if on and flag_void(w.providers[provider]) and "google_flag_allowed" not in MUT:
        return False   # decision 2: refused on Google's and GitHub's connectors and issuers
    return _set_flag(w, acct, session, fresh, provider, on)


def _set_flag(w, acct, session, fresh, provider, on):
    """Section 6: turning the flag on is the untainted-only widening; turning it off is an
    ordinary step-up, and Rule 3 judges what it takes from the accounts linked to it."""
    if on and not w.idp_trust_armed and "idp_flag_unarmed" not in MUT:
        return False   # section 9: slice 6's own step, until a pod reads its apply record
    if on and not w.records_armed and "flag_act_before_records" not in MUT:
        return False   # section 9: an act that creates a source of protection waits for mfa-records-armed
    if not on:
        return flag_off_commit(w, acct, flag_off_begin(w, acct, session, fresh, provider))
    ok, auth = _change_provider(w, acct, session, fresh, provider, widens=on)
    if not ok:
        return False
    if not standing_write(w, acct, session, "widening", role=getattr(acct, "_via_platform", False)):
        return False   # R31, R32: the helper
    w.providers[provider].flagged = on
    return True


def flag_off_begin(w, acct, session, fresh, provider):
    """The request's checks, on what it reads: the step-up and the guards."""
    ok, auth = _change_provider(w, acct, session, fresh, provider, widens=False)
    versions = {id(a): getattr(a, "source_version", 0) for a in _linked(w, provider)}
    return {"ok": ok, "auth": auth, "platform": getattr(acct, "_via_platform", False), "provider": provider,
            "versions": versions, "session": session}


def _versions_moved(w, ticket):
    """Section 3: the protection-source version of an account the act judged moved since its read."""
    return any(getattr(a, "source_version", 0) != ticket["versions"].get(id(a), 0)
               for a in _linked(w, ticket["provider"]))


def _bump_versions(w, provider):
    for a in _linked(w, provider):
        a.source_version = getattr(a, "source_version", 0) + 1   # in the same transaction as the provider write


def flag_off_commit(w, acct, ticket):
    """The write checks the protection-source version of every account the act judged, read at its start: a
    moved one refuses it; the write bumps them in the same transaction."""
    if not ticket["ok"]:
        return False
    if not standing_write(w, acct, ticket.get("session"), "provider_config", role=ticket["platform"]):
        return False   # R31, R32: the helper
    provider, auth = ticket["provider"], ticket["auth"]
    p = w.providers[provider]
    clean = (bool(auth) and not isinstance(auth, Unmet) and all(not q.anchors for q in auth)
             and not acct.role_anchors.get(p.org, frozenset()))
    if (not ticket["platform"] and clean and p.org is not None and _versions_moved(w, ticket)
            and "source_version_unchecked" not in MUT):
        return False
    before = {id(a): snapshot(w, a) for a in _linked(w, provider)}
    _bump_versions(w, provider)
    p.flagged = False
    for a in _linked(w, provider):
        after_loss(w, a, before[id(a)], auth, "flag off on " + provider, actor_grant(w, acct, provider))
    return True


def repoint_begin(w, acct, session, fresh, provider):
    """A re-point's read: its step-up, its guards, and the versions of the accounts it judges."""
    t = flag_off_begin(w, acct, session, fresh, provider)
    t["kind"] = "re-point"
    return t


def repoint_commit(w, acct, ticket, issuer=None):
    """A re-point's write checks the versions as the flag-off's does, and bumps them."""
    if not ticket["ok"]:
        return False
    if not standing_write(w, acct, ticket.get("session"), "provider_config", role=ticket["platform"]):
        return False   # R31, R32: the helper
    provider, auth = ticket["provider"], ticket["auth"]
    p = w.providers[provider]
    clean = (bool(auth) and not isinstance(auth, Unmet) and all(not q.anchors for q in auth)
             and not acct.role_anchors.get(p.org, frozenset()))
    if (not ticket["platform"] and clean and p.org is not None and _versions_moved(w, ticket)
            and "repoint_commit_unjudged" not in MUT):
        return False
    before = {id(a): snapshot(w, a) for a in _linked(w, provider)}
    _bump_versions(w, provider)
    if issuer is not None:
        p.issuer = issuer
    p.flagged, p.required_amr = False, ()
    w.reopened_sig.pop(provider, None)
    for a in _linked(w, provider):
        after_loss(w, a, before[id(a)], auth, "re-point " + provider, actor_grant(w, acct, provider))
    return True


def edit_provider(w, acct, session, fresh, provider, issuer=None):
    """Section 6: re-pointing a provider (its issuer, discovery or JWKS location, client or
    claim mapping) is an ordinary step-up; it turns idp_satisfies_mfa off and voids
    required_amr and the classes reopened for it. As every act that takes a source of
    protection, it bumps the protection-source versions in the same transaction as its write."""
    ok, auth = _change_provider(w, acct, session, fresh, provider, widens=False)
    if not ok:
        return False
    if not standing_write(w, acct, session, "provider_config", role=getattr(acct, "_via_platform", False)):
        return False   # R31, R32: the helper
    p = w.providers[provider]
    before = {id(a): snapshot(w, a) for a in _linked(w, provider)}
    if "edit_unversioned" not in MUT:
        _bump_versions(w, provider)
    if issuer is not None:
        p.issuer = issuer
    if "repoint_keeps_flag" not in MUT:
        p.flagged, p.required_amr = False, ()
        w.reopened_sig.pop(provider, None)
    for a in _linked(w, provider):
        after_loss(w, a, before[id(a)], auth, "re-point " + provider, actor_grant(w, acct, provider))
    return True


def delete_begin(w, acct, session, fresh, provider):
    """A deletion's read: its step-up, its guards, and the versions of the accounts it judges."""
    t = flag_off_begin(w, acct, session, fresh, provider)
    t["kind"] = "delete"
    return t


def delete_commit(w, acct, ticket):
    """A deletion's write checks the versions as the flag-off's does, and bumps them."""
    if not ticket["ok"]:
        return False
    if not standing_write(w, acct, ticket.get("session"), "provider_config", role=ticket["platform"]):
        return False   # R31, R32: the helper
    provider, auth = ticket["provider"], ticket["auth"]
    p = w.providers[provider]
    clean = (bool(auth) and not isinstance(auth, Unmet) and all(not q.anchors for q in auth)
             and not acct.role_anchors.get(p.org, frozenset()))
    if (not ticket["platform"] and clean and p.org is not None and _versions_moved(w, ticket)
            and "delete_unversioned" not in MUT):
        return False
    before = {id(a): snapshot(w, a) for a in _linked(w, provider)}
    if "delete_unversioned" not in MUT:
        _bump_versions(w, provider)
    p.flagged, p.required_amr = False, ()
    w.reopened_sig.pop(provider, None)
    if "delete_unjudged" not in MUT:
        for a in _linked(w, provider):
            after_loss(w, a, before[id(a)], auth, "delete " + provider, actor_grant(w, acct, provider))
    return True


def delete_provider(w, acct, session, fresh, provider):
    """Deleting a provider (handleDeleteOrgSSOProvider) is a sign_in_config act
    like a re-point; its links stay, and Rule 3 judges what it takes from them."""
    return delete_commit(w, acct, delete_begin(w, acct, session, fresh, provider))


def _delete_provider_unused(w, acct, session, fresh, provider):
    ok, auth = _change_provider(w, acct, session, fresh, provider, widens=False)
    if not ok:
        return False
    before = {id(a): snapshot(w, a) for a in _linked(w, provider)}
    p = w.providers[provider]
    p.flagged, p.required_amr = False, ()
    w.reopened_sig.pop(provider, None)
    if "delete_unjudged" not in MUT:
        for a in _linked(w, provider):
            after_loss(w, a, before[id(a)], auth, "delete " + provider, actor_grant(w, acct, provider))
    return True


def old_binary_provider_edit(w, provider, issuer=None):
    """A binary from before slice 6 (slices 1 to 5 included; slice 6 registers no step, so nothing floors
    them) edits an org provider's row: handleUpdateOrgSSOProvider builds the row from its own struct and
    orgsso.MongoStore.Update replaces the whole document (ReplaceOneChecked, orgsso/mongo.go:90)."""
    p = w.providers[provider]
    if "flag_on_provider_row" in MUT:
        p.flagged, p.required_amr = False, ()   # a field the older struct does not know is gone, unjudged
        if issuer is not None:
            p.issuer = issuer
        return
    if issuer is not None:
        p.issuer = issuer
    return _void_if_moved(w, p, "an older binary's edit of the provider")   # slice-6 code's next read


def _void_if_moved(w, p, why):
    """Section 6: a flag, required_amr and reopened classes stand under the configuration they
    were set under; a read of another voids them, audited, and Rule 3 judges it as an act no
    proof authorized."""
    now, was = p.configuration(), p.set_under
    if "boot_ignores_discovery_and_claims" in MUT:
        now, was = (now[0], now[2], now[3]), (was[0], was[2], was[3])
    if now == was or "boot_keeps_flag" in MUT:
        return "kept"
    before = {id(a): snapshot(w, a) for a in _linked(w, p.pid)}
    pre = {id(a): (getattr(a, "flag_kept", False), [c.cid for c in flagged_link_protects(w, a)])
           for a in _linked(w, p.pid)}
    p.flagged, p.required_amr = False, ()
    if "boot_unjudged" not in MUT:
        for a in _linked(w, p.pid):
            after_loss(w, a, before[id(a)], [], why)
            if getattr(a, "flag_kept", False) and not pre[id(a)][0]:
                a.void_links = set(pre[id(a)][1])   # kept by a void, over these links
    w.reopened_sig.pop(p.pid, None)
    p.set_under = p.configuration()
    return "voided"


def boot(w, provider, issuer=None, client=None, jwks=None, discovery=None, claims=None):
    """Section 6: a boot reads a deployment-level provider's configuration."""
    p = w.providers[provider]
    p.issuer, p.client, p.jwks = issuer or p.issuer, client or p.client, jwks or p.jwks
    p.discovery, p.claims = discovery or p.discovery, claims or p.claims
    return _void_if_moved(w, p, "boot under another configuration")


def discover(w, provider, jwks):
    """Section 6: every discovery (the generic connector's, at first use and then hourly) reads
    the JWKS location again, and compares it as a boot does."""
    p = w.providers[provider]
    p.jwks = jwks
    if "discovery_unchecked" in MUT:
        p.set_under = p.configuration()
        return "kept"
    return _void_if_moved(w, p, "discovery under another configuration")


def admin_disable(w, acct, admin_proofs):
    """PATCH /api/admin/users/{id} disabling an account (auth_admin.go): every SSO link a session
    wrote is removed. Rule 3: it never ends a protection."""
    materialize(w, acct)   # Rule 4: the account's pre-slice-1 records, at once
    snap = snapshot(w, acct)
    before = met_before(w, acct)
    gone = [c.cid for c in acct.creds.values() if c.kind == "link" and c.lineage is not None]
    links = [c.cid for c in acct.creds.values() if c.kind == "link"]
    if "P" not in acct.creds and gone and len(gone) == len(links):
        gone = gone[1:]   # keep-one: the oldest link stays (DeleteSessionOIDCLinks)
    took(acct, gone)
    for cid in gone:
        if "disable_leaves_no_ghost" not in MUT:
            ghost(acct, acct.creds[cid])   # Rule 6: what it counted for at the account level keeps counting
        forget(acct, cid)
        del acct.creds[cid]
    if gone:
        no_proof_loss(w, acct, before)
    after_loss(w, acct, snap, list(admin_proofs) if "disable_ends_protection" in MUT else [], "administrator's disable")


def remove_flow_link(w, acct, cid):
    """RemoveFlowSSOLink: the link flow's own undo, which no proof authorizes; Rule 3 judges
    it like any act no proof authorized."""
    if "flow_undo_skips_materialize" not in MUT:
        materialize(w, acct)   # Rule 4: the account's pre-slice-1 records, at once
    snap = snapshot(w, acct)
    before = met_before(w, acct)
    took(acct, [cid])
    forget(acct, cid)
    del acct.creds[cid]
    no_proof_loss(w, acct, before)
    if "flow_undo_unjudged" not in MUT:
        after_loss(w, acct, snap, [], "link flow undo")


def platform_branch(w, acct, session, fresh):
    """Section 3: a request that takes a super-admin branch inside a handler lands on the
    platform from the branch on and asks the gate there again before acting."""
    landing = ("team", acct.default_team) if "branch_keeps_org_landing" in MUT else ("platform",)
    return step_up(w, acct, session, fresh, "platform", landing)[0]


def github_team_grant(w, acct, org, team):
    """Section 3: the org's GitHub-team gate (applyGitHubGrants, applyNewAccountGrants) grants
    member at most (capGitHubRole); its grants record org:<id>/github, the gate's anchor."""
    if org not in acct.orgs(w) and org not in acct.roles:
        acct.roles[org] = "member"
    if team not in acct.teams:
        acct.teams.append(team)
    if acct.default_team is None:
        acct.default_team = team
    if "github_grant_unanchored" not in MUT:
        acct.role_anchors[org] = acct.role_anchors.get(org, frozenset()) | {org_anchor(org, "github")}


def sso_regrant(w, acct, cid, role):
    """grantMembership: a sign-in through an org's provider grants the role its mapping names;
    a grant it writes or upgrades records the provider's anchor beside those it carried."""
    c = acct.creds[cid]
    org = w.providers[c.provider].org
    team = sorted(t for t, tm in w.teams.items() if tm.org == org)[0]
    team_role = "member" if role == "owner" else role   # the provider's default role, owner capped
    cur_team = acct.team_roles.get(team) or ("member" if team in acct.teams else None)
    team_written = cur_team is None or ROLE_RANK[cur_team] < ROLE_RANK[team_role]
    cur = org_role(w, acct, org)
    org_written = cur is None   # OrgRoleForTeamRole: the org grant it mirrors is member at most
    if not (team_written or org_written):
        return False
    if team_written:
        acct.team_roles[team] = team_role
    if org_written:
        acct.roles[org] = "member"
    if team not in acct.teams:
        acct.teams.append(team)
    if "sso_upgrade_unanchored" not in MUT and (org_written or "team_grant_unanchored" not in MUT):
        acct.role_anchors[org] = acct.role_anchors.get(org, frozenset()) | own_anchor(w, c)
    return True


def delete_org(w, sa, session, fresh, org):
    """DELETE /api/admin/orgs/{id} (handleAdminDeleteOrg): a platform act that marks the org for
    deletion; its providers stay until the purge."""
    ok, _, _ = step_up(w, sa, session, fresh, "platform", ("platform",))
    if not ok:
        return False
    if not standing_write(w, sa, session, "org_deletion", role=True):
        return False   # R31, R32: the helper, its actor's standing and platform role read again at the write
    w.pending_deletion.add(org)
    return True


def purge_org(w, org, deleting_proofs=()):
    """PurgeOrg (orgsweep): the nightly purge of an org past its deletion grace removes its
    providers, its links kept with their users; no proof authorizes it, so Rule 3 judges it as
    such and it never ends a protection."""
    if org not in w.pending_deletion:
        return False
    for pid in list(w.orgs[org].providers):
        before = {id(a): snapshot(w, a) for a in _linked(w, pid)}
        p = w.providers[pid]
        p.flagged, p.required_amr = False, ()
        w.reopened_sig.pop(pid, None)
        auth = list(deleting_proofs) if "purge_authorized_by_deletion" in MUT else []
        for a in _linked(w, pid):
            after_loss(w, a, before[id(a)], auth, "purge of org " + org)
    return True


def edit_issuer(w, acct, session, fresh, provider, new_issuer):
    return edit_provider(w, acct, session, fresh, provider, issuer=new_issuer)


def invite(w, inviter, session, fresh, landing, invitee, accepting=None, role="member"):
    """Section 3: a members step-up; the role the invitation grants records the anchors of
    the proofs that authorized it (the inviter's, and an existing account's accepting
    session's) and those of the inviter's own grant."""
    ok, _, authorizing = step_up(w, inviter, session, fresh, "members", landing)
    if not ok:
        return False
    if not standing_write(w, inviter, session, "members_act"):
        return False   # R31, R32: the helper
    if "P" not in invitee.creds and not invitee.primaries():
        register(w, invitee)
    org = org_of(w, landing)
    invitee.roles[org] = role
    team = landing[1] if landing[0] == "team" else None
    if team:
        invitee.team_roles[team] = role
    if team and team not in invitee.teams:
        invitee.teams.append(team)
    if invitee.default_team is None:
        invitee.default_team = team
    if "role_anchors_ignored" not in MUT:
        kept = frozenset() if "invite_sheds_changed" in MUT else invitee.role_anchors.get(org, frozenset())
        read_grant(w, inviter, org)
        invitee.role_anchors[org] = (rule4_anchors(session, authorizing) | inviter.role_anchors.get(org, frozenset())
                                     | union(accepting or []) | kept)   # the changed grant's
        invitee.role_for[org] = role
    if invitee not in w.accounts:
        w.accounts.append(invitee)
    return True


def role_change(w, granter, session, fresh, landing, grantee, role="admin"):
    """Rule 4: a role change records the anchors of the proofs that authorized it, those of
    the granter's own grant, and those the changed grant already carried."""
    ok, _, authorizing = step_up(w, granter, session, fresh, "members", landing)
    if not ok:
        return False
    if not standing_write(w, granter, session, "members_act"):
        return False   # R31, R32: the helper
    org = org_of(w, landing)
    grantee.roles[org] = role
    if "role_change_unstamped" not in MUT:
        bump_grant(grantee, org)   # R35: its grant's version in that team and org, which a flow there compares
        if "role_write_moves_account_stamp" in MUT:
            bump_stamp(grantee)   # the mutant: round 34's text, every role write moving the account-wide stamp
        else:
            grantee.row_writes = getattr(grantee, "row_writes", 0) + 1   # R35: its row, by its touch counter
    kept = frozenset() if "role_change_sheds_anchors" in MUT else grantee.role_anchors.get(org, frozenset())
    read_grant(w, granter, org)
    grantee.role_anchors[org] = union(authorizing) | granter.role_anchors.get(org, frozenset()) | kept
    grantee.role_for[org] = role
    return True


def withdraw(w, cls, broken, hold=True):
    """Section 5 and section 4: a class withdrawal. Not named broken, it is a rise: one hold date,
    its time plus the platform's enrolment grace, armed or not; until then a factor of the class
    stays held and counts, at every level, for every requirement it met before. Named broken, no
    hold: the class counts nowhere at once."""
    w.withdrawn[cls] = broken
    w.rise_reqs[cls] = {slot_ident(o, a, getattr(o, a)) for o, a in w.slots() if getattr(o, a) is not None}
    w.enrol_grace[cls] = (not broken) and hold


def level_withdraw(w, org, cls, broken=False):
    """Section 4: naming a class broken is a field of the platform policy alone; a level below
    withdraws a class only as a rise there, never naming it broken."""
    if broken and "level_names_broken" not in MUT:
        return "refused"
    if broken:
        w.withdrawn[cls] = True
    return "applied"


def lower(w, owner, attr, new_min):
    """Section 4: a lowered requirement is the level's requirement in force now: the account's
    deadline at that level stands while the account fails it, and goes once it meets it."""
    r = getattr(owner, attr)
    new = Req(new_min, deadline_passed=r.deadline_passed, org=r.org, setter=r.setter)
    w.policy_clock = getattr(w, "policy_clock", 0) + 1
    if LEVEL_RANK[new_min] < LEVEL_RANK[r.min_level] or "resave_counts_as_lowering" in MUT:
        new.lowered = w.policy_clock   # the level's own policy edit lowering it, and when
    setattr(owner, attr, new)


# ---------------------------------------------------------------- section 4 deadlines, as a timeline

GRACE = 7  # the platform's enrolment grace, in days


class TReq:
    """A requirement of the timeline, the one in force now for a role: its setting level, its
    minimum level (None: enrolment optional), the classes that level refuses, and the level it
    inherits a rise from (a team's org)."""

    def __init__(self, name, min_level, refused=(), setter=None, parent=None):
        self.name, self.min_level, self.refused = name, min_level, frozenset(refused)
        self.setter = setter if setter is not None else name
        self.parent = parent

    def ident(self):
        return (self.setter, self.min_level)


class Timeline:
    """Section 4 for one account, in days. One deadline per setting level: set at the first
    evaluation that finds the account failing the level, the platform's enrolment grace from then,
    kept while it fails, cleared once it meets the level; it outlives a demotion and a departure,
    and each setting level has its own. One hold date per rise (a class withdrawn without being
    named broken, an algorithm or the enrolment transport narrowed): until the rise's day plus the
    grace, a factor it excludes counts, at the level that made it and every level that inherits it,
    for every requirement it met before. A class named broken holds nothing: a level the account met
    until the break, and fails only by it, gets its deadline at once."""

    def __init__(self, factors, armed_from=None):
        self.factors = list(factors)   # (level, class[, algorithm, transport[, method]])
        self.slot = {}                 # scope -> the requirement in force now for the account's role
        self.deadline = {}             # setting level -> day
        self.dmin = {}                 # setting level -> the strongest minimum it failed the account at
        self.rises = []
        self.broken = set()
        self.armed_from = armed_from   # the day requirements are armed (None: armed throughout)
        self.policy = None             # the setting level whose own policy edit lowers a failed requirement
        self.cleared = {}              # setting level -> (the day its deadline cleared, that date, its minimum)
        self.lost = {}                 # setting level -> the minimum a hold end took inside its grace
        self.started = None            # the dated start of a failure no request has evaluated yet
        self.taken = {}                # setting level -> (from that date, until it meets that rank again)

    def key(self, scope, r):
        if "levels_share_deadline" in MUT:
            return "account"
        if "deadline_per_requirement" in MUT:
            return (r.setter, scope)
        return r.setter

    def deadline_of(self, scope):
        """The deadline of the setting level the scope's requirement sits under."""
        return self.deadline.get(self.key(scope, self.slot[scope]))

    def counts(self, f, r, now):
        lv, cls = f[0], f[1]
        alg = f[2] if len(f) > 2 else None
        transport = f[3] if len(f) > 3 else "pq"
        if LEVEL_RANK[lv] < LEVEL_RANK[r.min_level] or cls in self.broken or cls in r.refused:
            return False
        for rise in self.rises:
            if rise["setter"] not in ("platform", r.setter, r.parent):
                continue
            method = f[4] if len(f) > 4 else "totp"
            hit = (cls == rise["cls"] or (rise["algs"] is not None and alg is not None and alg not in rise["algs"])
                   or (rise["pq"] and transport != "pq")
                   or (rise.get("methods") is not None and method not in rise["methods"]))
            if not hit:
                continue
            holds = now < rise["day"] + GRACE or "hold_never_ends" in MUT
            if rise.get("methods") is not None and method not in rise["methods"] and "method_narrowing_no_rise" in MUT:
                holds = False
            if "hold_at_setter_only" in MUT and rise["setter"] != r.setter:
                holds = False
            if not holds:
                return False
            if r.ident() not in rise["met"].get(f, ()) and "hold_counts_for_new_reqs" not in MUT:
                return False
        return True

    def meets(self, r, now):
        return r.min_level is None or any(self.counts(f, r, now) for f in self.factors)

    def groups(self):
        out = {}
        for scope, r in self.slot.items():
            if r.min_level is not None:
                out.setdefault(self.key(scope, r), []).append(r)
        return out

    def hold_end(self, reqs, now):
        """The latest hold date passed by now, when the account met these requirements until then and
        fails them only because of the rises whose holds ended: the hold was the grace. A hold date
        that passed before requirements were armed gives the grace from the first armed evaluation."""
        ended = [x["day"] + GRACE for x in self.rises if x["day"] + GRACE <= now]
        if not ended:
            return None
        hd = max(ended)
        if (self.armed_from is not None and hd < self.armed_from
                and "prearming_hold_cuts_grace" not in MUT):
            return None
        return hd if all(self.meets(r, hd - 1) for r in reqs) else None

    def met_min(self, key, reqs, now):
        """The strongest minimum level of the setting level the account meets at that day."""
        best = 0
        for r in reqs:
            for lvl in ("aal2", "phishing_resistant"):
                if LEVEL_RANK[lvl] <= LEVEL_RANK[r.min_level] and self.meets(
                        TReq("~", lvl, setter=r.setter, parent=r.parent), now):
                    best = max(best, LEVEL_RANK[lvl])
        return best

    def evaluate(self, now, at_once=()):
        if self.armed_from is not None and now < self.armed_from:
            return
        start = now if (self.started is None or "takeback_window_from_evaluation" in MUT) else self.started
        self.started = None
        for key, reqs in self.groups().items():
            failing = [r for r in reqs if not self.meets(r, now)]
            if not failing:
                self.lost.pop(key, None)
                self.taken.pop(key, None)
                if key in self.deadline and "deadline_kept_once_met" not in MUT:
                    strong = self.dmin.get(key)
                    probe = TReq("~", strong, refused=reqs[0].refused, setter=reqs[0].setter,
                                 parent=reqs[0].parent) if strong else None
                    policy = self.policy == key or (self.policy is not None and "policy_flag_global" in MUT)
                    if (policy or probe is None or self.meets(probe, now)
                            or "deadline_cleared_by_weaker" in MUT):
                        old = (now, self.deadline.pop(key), self.dmin.pop(key, None))
                        if not policy or "takeback_after_lowering" in MUT:
                            self.cleared[key] = old   # a lowering's clearing is never taken back
                continue
            top = max((r.min_level for r in failing), key=LEVEL_RANK.get)
            if key not in self.deadline:
                hd = None if "hold_then_fresh_deadline" in MUT else self.hold_end(reqs, now)
                self.deadline[key] = now if key in at_once else (hd if hd is not None else now + GRACE)
                back = self.cleared.get(key)
                if (back is not None and start - back[0] < GRACE and back[1] < self.deadline[key]
                        and "cycle_buys_grace" not in MUT):
                    stronger = back[2] is not None and LEVEL_RANK[top] > LEVEL_RANK[back[2]]
                    if stronger and "takeback_stronger_min" not in MUT:
                        if "meanwhile_at_once" in MUT:
                            if not self.meets(TReq("~", back[2], setter=reqs[0].setter, parent=reqs[0].parent), now):
                                self.lost[key] = max(self.lost.get(key, 0), LEVEL_RANK[back[2]])
                    else:
                        self.deadline[key] = back[1]   # meeting for a moment buys no grace
                    if "takeback_restores_min" in MUT and back[2]:
                        top = max(top, back[2], key=LEVEL_RANK.get)
            elif "hold_end_waits_other_grace" not in MUT:
                ended = [x["day"] + GRACE for x in self.rises if x["day"] + GRACE <= now]
                if ended:
                    hd = max(ended)
                    before = self.met_min(key, reqs, hd - 1)
                    if before > self.met_min(key, reqs, now):
                        if "lost_marks_deadline" in MUT:
                            self.deadline[key] = min(self.deadline[key], hd)
                        else:
                            self.lost[key] = max(self.lost.get(key, 0), before)
            back = self.cleared.get(key)
            if (back is not None and back[2] is not None and key in self.deadline and back[1] < self.deadline[key]
                    and start - back[0] < GRACE and self.met_min(key, reqs, now) < LEVEL_RANK[back[2]]
                    and "cycle_buys_grace" not in MUT and "taken_date_dropped" not in MUT
                    and "meanwhile_at_once" not in MUT):
                if "taken_moves_deadline" in MUT:
                    self.deadline[key] = back[1]
                else:   # restricted from the date taken back until it meets that minimum again; the date stays
                    self.taken[key] = (back[1], LEVEL_RANK[back[2]])
            tk = self.taken.get(key)
            if (tk is not None and self.met_min(key, reqs, now) >= tk[1]
                    and "taken_restriction_sticks" not in MUT):
                del self.taken[key]
            if key in self.lost and self.met_min(key, reqs, now) >= self.lost[key]:
                del self.lost[key]
            if LEVEL_RANK[top] > LEVEL_RANK.get(self.dmin.get(key), 0) and not (
                    "remember_while_running_only" in MUT and now >= self.deadline[key]):
                self.dmin[key] = top

    def join(self, scope, r, now):
        self.slot[scope] = r
        self.evaluate(now)

    def set(self, scope, r, now, policy=False):
        """A role promoted or demoted, or, with policy, the level's own policy edit raising or lowering
        its requirement: the one in force now."""
        old = self.slot.get(scope)
        lowers = (old is not None and old.min_level is not None
                  and (r.min_level is None or LEVEL_RANK[r.min_level] < LEVEL_RANK[old.min_level]))
        if policy and not lowers and "resave_counts_as_lowering" not in MUT:
            policy = False   # a policy edit that lowers nothing the account failed clears nothing
        self.slot[scope] = r
        if "raise_resets_deadline" in MUT and r.min_level is not None:
            self.deadline.pop(self.key(scope, r), None)
        if "deadline_cleared_on_departure" in MUT and r.min_level is None and old is not None:
            self.deadline.pop(self.key(scope, old), None)
        self.policy = self.key(scope, r) if policy else None
        try:
            self.evaluate(now)
        finally:
            self.policy = None

    def leave(self, scope):
        r = self.slot.pop(scope)
        if "deadline_cleared_on_departure" in MUT:
            self.deadline.pop(self.key(scope, r), None)

    def _rise(self, now, setter, cls=None, algs=None, pq=False):
        met = {f: {r.ident() for r in self.slot.values() if r.min_level is not None and self.counts(f, r, now)}
               for f in self.factors}
        self.rises.append(dict(day=now, setter=setter, cls=cls, algs=algs, pq=pq, met=met))
        self.evaluate(now)

    def withdraw(self, cls, now, broken=False):
        if not broken:
            if "withdrawal_cuts_grace" in MUT:
                for key, reqs in self.groups().items():
                    if key in self.deadline and not all(self.meets(r, now) for r in reqs):
                        self.deadline[key] = now
            self._rise(now, "platform", cls=cls)
            return
        met = {k for k, reqs in self.groups().items() if all(self.meets(r, now) for r in reqs)}
        self.broken.add(cls)
        groups = self.groups()
        by_break = {k for k in met if not all(self.meets(r, now) for r in groups[k])}
        self.evaluate(now, at_once=set() if "broken_met_gets_grace" in MUT else by_break)

    def reopen(self, cls, now):
        self.rises = [x for x in self.rises if x["cls"] != cls]
        self.evaluate(now)

    def drop(self, f, now, own=False, via="unlink", removal=True, quiet=False, dated=True):
        """The account loses factor f: by its own act (own), restricted at once where it met the
        level; by a removal no proof authorized (a reuse revocation), the grace from now, what the removed
        credential met there binding until the deadline; by no removal (removal=False: its flag voided),
        the grace from now. quiet: no request evaluates the account then, and the take-back window reads
        the failure's start, which the store dates (dated) for every cause but the hatch's unrecorded
        removal, whose binary marks nothing."""
        met = {k for k, reqs in self.groups().items() if all(self.meets(r, now) for r in reqs)}
        before = {k: self.met_min(k, reqs, now) for k, reqs in self.groups().items()}
        self.factors.remove(f)
        own = own and not (f[1] == "link" and "unlink_not_own_act" in MUT and via == "unlink")
        own = own and not (via == "signout" and "signout_not_own_act" in MUT)
        if quiet:
            if dated and self.started is None:
                self.started = now
        else:
            self.evaluate(now, at_once=met if own else ())
        if (not own and removal and (dated or "hatch_removal_unbinds" not in MUT)
                and "no_proof_removal_unbinds" not in MUT):
            for k, reqs in self.groups().items():
                if self.met_min(k, reqs, now) < before.get(k, 0):
                    self.lost[k] = max(self.lost.get(k, 0), before[k])   # what the removed credential met binds

    def regain(self, f, now):
        self.factors.append(f)
        self.evaluate(now)

    def narrow(self, setter, now, algs=None, pq=False, methods=None):
        self._rise(now, setter, algs=frozenset(algs) if algs else None, pq=pq)
        if methods is not None:
            self.rises[-1]["methods"] = frozenset(methods)
            self.evaluate(now)

    def outcome(self, scope, now):
        self.evaluate(now)
        r = self.slot[scope]
        if self.meets(r, now):
            return "full"
        key = self.key(scope, r)
        d = self.deadline.get(key)
        if self.lost.get(key):
            return "restricted"   # what its own act, a removal no proof authorized or a hold date took
        tk = self.taken.get(key)
        if (tk is not None and now >= tk[0]
                and self.met_min(key, self.groups().get(key, []), now) < tk[1]):
            return "restricted"   # at or below the remembered minimum: from the date taken back
        return "grace" if d is not None and now < d else "restricted"


# ---------------------------------------------------------------- section 7

class PAT:
    """The proofs of the lineage that minted it, frozen: no later proof joins them. They keep
    their real age, so a token used right after its mint holds young proofs: the explicit
    rule of pat_use, not their age, keeps it out of a category with a maximum age."""

    def __init__(self, proofs, pin):
        self.proofs = []
        for p in proofs:
            q = p.moved(p.lineage)
            q.via_token = True   # a token's proofs never make an act on the account's own factors
            q.token = self       # R33: the token they belong to, whose row and floors are its standing
            self.proofs.append(q)
        self.pin = pin
        self.enabled = True
        self.minted = next_id()


def token_revoked(acct, tok):
    """The bootstrap's revocation (endMinted, RevokeAllByUser) is final: a revoked token's re-enable and its
    regeneration answer 409 (pat_routes.go:618, :392)."""
    if getattr(tok, "revoked", False):
        return True   # its row's revocation (R32: revoke_token)
    return getattr(tok, "minted", 0) <= getattr(acct, "revoked_before", 0)


def _floor(acct, tok):
    """A token records the floor its mint's transaction read (section 7): a floor an act commits after it refuses
    it, whichever commits first, so a mint bumps no credential version (R31) and starves no act."""
    if tok is not None:
        tok.floor = acct.pat_floor
        acct.tokens.append(tok)
        if "mint_bumps_version" in MUT:
            txn_commit(None, acct)   # the mutant: section 8's current text, a mint bumping the account's version
    return tok


def pat_mint(w, acct, session, fresh, pin):
    return _floor(acct, _pat_mint(w, acct, session, fresh, pin))


def _pat_mint(w, acct, session, fresh, pin):
    """A credentials step-up landing on the team the token pins (the account level for a
    super-admin's unpinned token); the token keeps the new lineage's proofs, frozen."""
    if pin is None:
        if not role_read(w, acct):
            return None
        if "pinless_mint_account_level" in MUT:
            ok, lineage, _ = step_up(w, acct, session, fresh, "credentials", ("account",))
        else:
            ok, lineage, _ = step_up(w, acct, session, fresh, "platform", ("platform",))
        if ok and session and not caller_stands(w, acct, session, "mint"):
            return None   # section 8: a mint is judged as an act is, its caller's standing read in its transaction
        return PAT(lineage, None) if ok else None
    ok, lineage, _ = step_up(w, acct, session, fresh, "credentials", ("team", pin))
    if ok and session and not caller_stands(w, acct, session, "mint"):
        return None   # section 8: a mint is judged as an act is, its caller's standing read in its transaction
    return PAT(lineage, pin) if ok else None


def pat_regenerate(w, acct, session, fresh, pat, session_team=None):
    """Section 7: regenerating or re-enabling a token is a credentials step-up landing on the
    team the token already pins, whatever team the request's own token selects; the
    replacement keeps that pin."""
    if token_revoked(acct, pat):
        return None   # 409: a revoked token is regenerated never
    if getattr(pat, "floor", acct.pat_floor) < acct.pat_floor and "regenerate_revives_floored" not in MUT:
        return None   # section 7: a token the floor refuses is re-enabled before it regenerates
    pin = session_team if "regenerate_lands_on_session_team" in MUT else pat.pin
    landing = ("team", pin) if pin else ("account",)
    ok, lineage, _ = step_up(w, acct, session, fresh, "credentials", landing)
    if ok and session and not caller_stands(w, acct, session, "mint"):
        return None   # section 8: a regeneration is judged as an act is
    return _floor(acct, PAT(lineage, pat.pin)) if ok else None


def pat_enable(w, acct, session, fresh, pat, session_team=None):
    """Section 7: re-enabling lands where regenerating does; a token that pins none is re-enabled
    only by a super-admin, through the super-admin branch."""
    if token_revoked(acct, pat):
        return False   # 409: a revocation is final
    if pat.pin is None and "pinless_enable_allowed" not in MUT:
        if not role_read(w, acct):
            return False
        ok = step_up(w, acct, session, fresh, "platform", ("platform",))[0]
        if ok and session and not caller_stands(w, acct, session, "mint"):
            return False   # section 8: a re-enabling is judged as an act is
        if ok:
            pat.enabled = True
            if "pinless_enable_keeps_floor" not in MUT:
                pat.floor = acct.pat_floor
        return ok
    pin = session_team if "regenerate_lands_on_session_team" in MUT else pat.pin
    landing = ("team", pin) if pin else ("account",)
    ok = step_up(w, acct, session, fresh, "credentials", landing)[0]
    if ok and session and not caller_stands(w, acct, session, "mint"):
        return False   # section 8: a re-enabling is judged as an act is
    if ok:
        pat.enabled = True
        if "reenable_keeps_floor" not in MUT:
            pat.floor = acct.pat_floor   # section 4: re-enabled after the first enrolment
    return ok


def me_write(w, acct, session, fresh, selected_team):
    """Section 3: a personal key or secret created through /api/me/api-keys or /api/me/secrets
    is written in the team the request selects (its token's own, or the X-Iterion-Team header's),
    and lands there: a credentials step-up there."""
    landing = ("account",) if "me_routes_account_level" in MUT else ("team", selected_team)
    if evaluate(w, acct, session, landing) != "full":
        return False
    return step_up(w, acct, session, fresh, "credentials", landing)[0]


def me_edit(w, acct, session, fresh, record_team):
    """Section 3: a key or secret addressed by id through /api/me (PATCH or DELETE
    /api/me/api-keys/{id}, /api/me/secrets/{id}) lands on the team that owns the record."""
    landing = ("account",) if "me_byid_account_level" in MUT else ("team", record_team)
    if evaluate(w, acct, session, landing) != "full":
        return False
    return step_up(w, acct, session, fresh, "credentials", landing)[0]


def switch_in(w, acct, session, org):
    """Section 3: the account's role is its grant row in the store, never a claimed role. A
    super-admin's switch into an org where it holds no grant is the super-admin branch: it lands
    on the platform and signs no role; what it then does there reads the flag, a branch again."""
    if org_role(w, acct, org) is None and role_read(w, acct):
        if "step_in_signs_role" in MUT:
            acct.roles[org] = "admin"
        return evaluate(w, acct, session, ("platform",))
    return evaluate(w, acct, session, ("org", org))


# ---------------------------------------------------------------- section 9 arming

STALE_PERIODS = 3


def pod_reread_report(w):
    """Section 9: an armed server re-reads the registry every arm-poll period and reports, at error,
    any live record that lacks an armed step's capability."""
    if "armed_pod_no_reread" in MUT:
        return []
    out = []
    for step in sorted(w.apply_records):
        for e in post_claim_report(w, step):
            if e not in out:
                out.append(e)
    return out


def post_claim_report(w, step):
    """Section 9: after the claim the registry is read again, and every live record whose binary
    lacks the step's capability is reported: the boot race leaves that window."""
    if "no_post_claim_reread" in MUT:
        return []
    cap = STEP_CAPABILITY[step]
    fleet = getattr(w, "fleet", "healthy")
    if fleet in ("healthy", None):
        return []
    return [e for e in fleet if (e[1] if isinstance(e, tuple) else e) is None
            or cap not in (e[1] if isinstance(e, tuple) else e)]


def fleet_refuses(w, cap, watch=True):
    """Section 9: a step's PreApply refuses while the fleet registry cannot be read, lists no live
    server, or lists a live record (server or runner) whose binary lacks the capability or carries
    no capability field. A record is a set of capabilities, None when it has no capability field,
    or ("runner", capabilities). watch: the skew watch, which a resume of an acknowledged claim skips."""
    fleet = getattr(w, "fleet", "healthy")
    left = getattr(w, "lacking_left_minutes", None)
    bound = SKEW_MINUTES if "skew_wait_single_bound" in MUT else 2 * SKEW_MINUTES
    if watch and left is not None and left < bound and "skew_wait_ignored" not in MUT:
        return True   # section 9: no sooner than twice the clock-skew bound after the last lacking record left
    if fleet == "healthy":
        return False
    if "fleet_check_fails_open" in MUT:
        return any(isinstance(e, set) and cap not in e for e in (fleet or ()))
    if fleet is None:
        return True
    if not any(not (isinstance(e, tuple) and e[0] == "runner") for e in fleet):
        return True
    for e in fleet:
        caps = e[1] if isinstance(e, tuple) else e
        if caps is None or cap not in caps:
            return True
    return False
SKEW_MINUTES = 5   # section 9: the clock-skew bound


def stamped_after_claim(minutes_before, writer_fast=0):
    """Section 9: a row its writer's clock stamped counts as written after the claim unless it precedes the claim by
    more than the clock-skew bound: minutes_before on the store's clock, writer_fast its writer's clock's lead."""
    bound = 0 if "stamp_read_without_bound" in MUT else SKEW_MINUTES
    return minutes_before - writer_fast <= bound
STEP_CAPABILITY = {"records": "mfa-records-v1", "enforcement": "mfa-v1", "step_up": "mfa-step-up-v1",
                   "idp_trust": "mfa-idp-trust-v1", "webauthn": "mfa-webauthn-v1", "passkey": "mfa-passkey-v1"}
LATE_STEPS = ("idp_trust", "webauthn", "passkey")   # slices 6, 7 and 8


def _arm_slice(w, step):
    if step == "idp_trust" and not w.idp_trust_armed:
        for pid in list(w.providers):
            trust_record_write(w, pid)   # slice 6's apply writes a trust record for every provider
    if step in LATE_STEPS and not getattr(w, step + "_armed"):
        setattr(w, ("idp" if step == "idp_trust" else step) + "_claim_seq", next_id())   # the claim's time
    if step == "enforcement" and not w.armed:
        w.enforcement_claim_seq = next_id()   # every step's claim
    if step == "step_up" and not w.step_up_armed:
        w.step_up_claim_seq = next_id()
    if step == "records" and not w.records_armed:
        w.records_claim_seq = next_id()
        da = getattr(w, "declared_admin", None)
        if (da is not None and "declared_admin_marked_at_boot_only" not in MUT
                and not getattr(w, "pods_mark", False)   # rows with pods: their reads mark (Pod.poll)
                and _markable(w, da)):
            # the read of the records step marks the account at the declared address holding none, before the
            # pod arms from it
            da.reset_marker, da.sticky, da.flag_kept = True, False, False
            da.reset_pw_version = _designated(w, da)
    if step in LATE_STEPS:
        setattr(w, step + "_armed", True)
    elif step == "records":
        w.records_armed = True
    elif step == "enforcement":
        w.armed = True
    else:
        w.step_up_armed = True


def _markable(w, da):
    """The records step's read marks the account at the declared address that holds no factor, code or passkey."""
    return not (challenged(w, da) or da.reset_marker)


def _replaced_password(w, acct):
    """The stored password is one a verifier the bootstrap replaced verifies, while a ring key opens it: such a
    password, presented, proves no enrolment, declared or not. Only an act that holds the plaintext can tell: the act
    that verifies a presented password (presented_replaced), or a boot that declares it (_boot_sees_replaced)."""
    cur = acct.creds.get("P")
    live = getattr(w, "live_keys", {getattr(w, "current_key", "k1")})
    return (cur is not None and getattr(cur, "secret", None) is not None
            and cur.secret in {sec for sec, k in getattr(acct, "declared_replaced", {}).items() if k in live})


def _boot_sees_replaced(w, acct):
    """A boot or a pod's marking holds the plaintext of a declared password only: with none declared it cannot verify
    the stored hash against a replaced verifier, so it cannot tell (the record: 'the boot holding no plaintext to check
    it against when none is declared')."""
    if "replaced_password_designated" in MUT:
        return False
    if getattr(w, "declared_secret", None) is None:
        return False
    return _replaced_password(w, acct)


def presented_replaced(w, acct, site):
    """Every act that verifies a presented password, the sign-in, the enrolment's re-proof, the forced rotation and a
    password change's re-proof, checks it against the replaced verifiers: such a password proves no enrolment and a
    password written on its proof inherits no designation. site names the act, for its mutant."""
    if site + "_skips_replaced_check" in MUT:
        return False
    return _replaced_password(w, acct)


def _designated(w, da):
    """The password that proves the marked account's enrolment: the stored password when it verifies the declared
    plaintext the marking holds, or is the one a bootstrap wrote, a rehash or a re-seal of it included, and carries no
    anchor; or, with no password declared, the one the account holds when it is marked, if it carries no anchor; never
    one a verifier the bootstrap replaced verifies. The marking reads the password as slice-1 code reads it (Rule 4),
    and one that finds no password it may designate leaves the designation empty, which a boot fills."""
    if "marking_reads_raw_annotation" not in MUT:
        read_password(da, w)   # the binding, read wherever slice-1 code reads the record (Rule 4)
    cur = da.creds.get("P")
    if _boot_sees_replaced(w, da):
        return None
    declared = getattr(w, "declared_secret", None)
    if (declared is None and cur is not None and (not cur.anchors or "designation_ignores_anchor" in MUT)
            and "temp_admin_marked_on_bootstrap_only" not in MUT):
        return cur.version
    if "marking_designates_by_identity" in MUT or "temp_admin_marked_on_bootstrap_only" in MUT:
        return getattr(da, "bootstrap_pw_version", None)   # the write's identity alone, dangling or not
    if declared is not None and cur is not None and not cur.anchors and (
            getattr(cur, "secret", None) == declared or cur.version == getattr(da, "bootstrap_pw_version", None)):
        return cur.version   # verified against the declared plaintext, or the bootstrap's own write
    return None


def _mark_declared(w, between=None):
    """A pod's read of the records step that arms it, committed or fallback, marks the account at the declared
    address holding none in one transaction (D29) on the account's version it read, and the pod enforces the step
    only once the marking has committed. between: an act that commits between the marking's read and its commit,
    which then conflicts: the next read marks only what it finds."""
    da = getattr(w, "declared_admin", None)
    if da is None or not _markable(w, da):
        return False
    txn_commit(w, da)   # D29: the marking's transaction bumps the account's version
    read_version = getattr(da, "version", 0)
    if between is not None:
        between()
    if getattr(da, "version", 0) != read_version and "marking_without_claim" not in MUT:
        return False   # D29: an act committed since its read: the marking conflicts
    da.reset_marker, da.sticky, da.flag_kept = True, False, False
    da.reset_pw_version = _designated(w, da)
    return True


def _records_snapshot_at_claim(w, resuming, reclaim):
    """Section 2: the records step's pre-claim hook writes the role snapshot, a record of its own under its own id,
    only while the entry's history records no apply-start, and the claim's swap records the id the hook answers in
    the apply record. A --resume keeps the id the record holds (ADR-190 (#4336)'s runner). A re-claim after a
    re-census finds apply-start in the history: the hook writes nothing and answers the id the entry's apply record
    holds, which the new apply record records again."""
    if resuming:
        return
    if not w.records_armed:   # the first claim
        sid = "S%d" % next_id()
        w.snapshots = {sid} if "snapshot_slot_replaced" in MUT else set(w.snapshots) | {sid}
        w.records_snapshot_id = sid
        return
    if reclaim and "reclaim_names_no_snapshot" in MUT:
        w.records_snapshot_id = None   # the hook wrote nothing and answers none: the new apply record names none


def _racing_snapshot(w):
    """A racing --apply whose hook read the entry before this run's claim writes its snapshot after that claim, then
    loses its own claim's swap. A record of its own, named by no apply record, it is never read, and the claim's
    snapshot stays."""
    sid = "S%d" % next_id()
    w.snapshots = {sid} if "snapshot_slot_replaced" in MUT else set(w.snapshots) | {sid}


def arm(w, step, interrupted=False, racing=False):
    """Section 9: an arm step's checks run in its census and in the runner's pre-claim hook
    (PreApply), after --apply's live census and before the ledger swap: mfa-step-up-armed's
    refuses while mfa-enforcement-armed records no apply, and a refusal there leaves the step
    censused, records no apply and arms nothing. The claim writes the apply record: the boot
    floor rises and pods arm from it, the fact a later census never reverts; Apply refuses
    nothing. interrupted: True, the apply stops after its claim's acknowledgement; "before_ack", between
    the claim's swap and its acknowledgement. A step censused again after its apply is claimed again: the
    new apply record replaces the last one, its acknowledgement and FinishedAt unset until it records them,
    and the entry's history keeps the earlier apply-done event. A --resume of a claim a majority
    acknowledged runs the fleet check once, without the skew watch."""
    if step == "step_up" and "enforcement" not in w.apply_records and "step_order_unenforced" not in MUT:
        return "refused before the claim"
    if step in LATE_STEPS and "step_up" not in w.apply_records and "late_step_before_step_up" not in MUT:
        return "refused before the claim"   # section 9: each after mfa-step-up-armed
    if step == "enforcement" and not w.records_armed and "enforcement_before_records" not in MUT:
        return "refused before the claim"   # section 9: the slices arm in order, records first
    resuming = step in w.apply_records and step not in w.finished and step not in w.censused_again
    if resuming:
        watch = (step not in w.acked) if "resume_skips_watch_unacked" not in MUT else False
        watch = watch or "resume_rewatches" in MUT
    else:
        watch = True
    if fleet_refuses(w, STEP_CAPABILITY[step], watch=watch) and "fleet_unchecked" not in MUT:
        return "refused before the claim"   # section 9: the fleet registry, fail-closed
    if step == "records" and "records" not in w.apply_records and not getattr(w, "snapshot_acknowledged", True):
        if "snapshot_unacknowledged_claims" not in MUT:
            return "refused before the claim"   # the role snapshot, unacknowledged by a majority: no claim
        w.role_snapshot_lost = True   # a failover rolls the unacknowledged record back
    if step == "records":
        _records_snapshot_at_claim(w, resuming, step in w.censused_again)
    if step in w.censused_again:   # the re-claim's new apply record
        w.censused_again.discard(step)
        w.finished.discard(step)
        w.acked.discard(step)
    w.apply_records.add(step)
    if step == "records" and racing:
        _racing_snapshot(w)
    if "floor_at_applied" not in MUT:
        w.floor.add(step)
    if "arms_on_applied_state" not in MUT:
        _arm_slice(w, step)
    if interrupted == "before_ack":
        return "applying"
    w.acked.add(step)   # Runner.acknowledgeClaim, right after the claim's swap
    if interrupted:
        return "applying"
    w.floor.add(step)
    _arm_slice(w, step)
    w.finished.add(step)     # Apply.FinishedAt
    w.apply_done.add(step)   # and the apply-done event the history keeps
    if step == "records":
        w.records_apply_seq = next_id()
    return "applied"


def census_again(w, step):
    """A census after the step's apply, whose count never reaches zero, sets it censused again: the entry keeps its
    last apply record and its history until the next --apply claims it again."""
    w.censused_again.add(step)


def majority_held(w):
    """ADR-190 (#4336)'s claimHeldByAMajority (cmd/iterion/migrate_floor.go): from the primary's own entry, the steps
    whose claim no failover rolls back: the claim's acknowledgement (Apply.ClaimAcknowledgedAt), a finished apply
    (Apply.FinishedAt), or an apply-done event the entry's history keeps across a re-census and a re-claim."""
    out = set(w.finished)
    if "fallback_on_finished_only" not in MUT:
        if "fallback_ignores_ack" not in MUT:
            out |= w.acked
        if "fallback_ignores_history" not in MUT:
            out |= w.apply_done
    return out & w.apply_records


def records_counted(a, census_at):
    bound = 0 if "census_cutoff_unbounded" in MUT else SKEW_MINUTES
    return a["created_at"] < census_at - bound


def records_count(accounts, census_at):
    """mfa-records-armed's census and Apply count the accounts whose created_at, which their writer's clock stamps,
    precedes the census's time, read on the store's clock, by more than the clock-skew bound."""
    if "census_counts_every_id" in MUT:
        return len(accounts)
    return sum(1 for a in accounts if records_counted(a, census_at))


def records_fingerprint(accounts, census_at):
    """The census's fingerprint: the ids of the accounts it counts, those created before its recorded cutoff; the
    runner refuses an --apply whose live census fingerprints otherwise (ErrSnapshotMoved, pkg/migrate/runner.go:358)
    before it compares the counts."""
    if "census_fingerprint_all_ids" in MUT or "census_counts_every_id" in MUT:
        return frozenset(a["id"] for a in accounts)
    return frozenset(a["id"] for a in accounts if records_counted(a, census_at))


def records_apply(accounts, census_at, expected):
    """The step's Apply: a live count that differs from the census's is refused before any write; it migrates every
    record with no anchor field, whatever its account's age, and its verify counts every account still holding one."""
    if records_count(accounts, census_at) != expected:
        return "CountMismatchError"
    for a in accounts:
        if "apply_scoped_to_census" in MUT and not records_counted(a, census_at):
            continue
        a["fieldless"] = False
    return "applied" if not any(a["fieldless"] for a in accounts) else "incomplete"


def records_run(attempts=3, slow=4, latency=0):
    """mfa-records-armed's --census, then --apply and each --resume, under steady sign-ups, one a minute, written by a
    writer whose clock runs slow minutes late, every third by an older binary in the boot race, with no anchor field.
    The census records its cutoff in its census record; --apply's live census, which the runner compares with the
    recorded count before the claim, Apply and every resume count against that recorded cutoff; the pre-claim hook
    runs the skew watch, twice the bound, before the claim only, and a resume of the acknowledged claim runs the
    fleet check once. latency: the minutes between --census and --apply. Returns the outcome, the attempt, and
    whether every record was migrated."""
    state = {"now": 60, "signups": 0}
    accounts = [{"id": "u%d" % m, "created_at": m, "fieldless": True}
                for m in range(0, state["now"], 6)]   # written before slice 1

    def registrations(minutes):   # a registration each minute
        for m in range(1, minutes + 1):
            state["signups"] += 1
            accounts.append({"id": "n%d" % state["signups"], "created_at": state["now"] + m - slow,
                             "fieldless": state["signups"] % 3 == 0})
        state["now"] += minutes

    recorded_at = state["now"]   # --census: its cutoff, recorded in its census record
    recorded = records_count(accounts, recorded_at)
    recorded_fp = records_fingerprint(accounts, recorded_at)
    registrations(latency)
    out = None
    for attempt in range(1, attempts + 1):
        census_at = state["now"] if "census_cutoff_per_run" in MUT else recorded_at
        live = records_count(accounts, census_at)
        if attempt == 1 and records_fingerprint(accounts, census_at) != recorded_fp:
            return ("refused before the claim", attempt, False)   # ErrSnapshotMoved, before the count check
        if attempt == 1 and live != recorded:
            return ("refused before the claim", attempt, False)   # the runner's count check, before the claim
        watch = attempt == 1 or "resume_rewatches" in MUT
        registrations(2 * SKEW_MINUTES + 1 if watch else 1)   # the hook, then the swap
        out = records_apply(accounts, census_at, live)
        if out == "applied":
            return ("applied", attempt, True)
    return (out, attempts, not any(a["fieldless"] for a in accounts))


def census_check(w, step):
    """Section 9: a step's census runs its fleet check, fail-closed, without the skew watch, which the pre-claim hook
    alone runs, before the claim."""
    watch = "census_runs_skew_watch" in MUT
    return "refused" if fleet_refuses(w, STEP_CAPABILITY[step], watch=watch) else "censused"


class Pod:
    """Section 9: a serving pod observes arming through the one ledger poller of explicit-only
    arm steps, which reads the entries a majority acknowledged (CommittedEntry, ADR-190 (#4336)).
    It serves no authenticated request until such a read has succeeded since its boot, whatever
    --skip-migration-floor says, its floor read counting for nothing; a read that fails changes
    nothing; each slice arms from the first read that finds its step's apply record, for good."""

    def __init__(self, w, hatch=False):
        self.w, self.hatch, self.read_ok, self.armed = w, hatch, False, set()
        self.since_ok = None   # arm-poll periods since the last successful ledger read
        if not hatch and "floor_read_known" in MUT:
            self.read_ok, self.since_ok = True, 0

    def poll(self, ledger_ok, fallback=False):
        """fallback: the committed read failed and the primary's own entry answered (ADR-190 (#4336)): it arms a
        step only on a claim a majority acknowledged (majority_held) and makes no pod known."""
        if fallback:
            if "fallback_makes_known" in MUT:
                self.read_ok, self.since_ok = True, 0
            elif self.since_ok is not None:
                self.since_ok += 1
            done = self.w.apply_records if "fallback_arms_on_claim" in MUT else majority_held(self.w)
            newly = (set(done) & self.w.apply_records) - self.armed
            if ("records" in newly and getattr(self.w, "pods_mark", False)
                    and "fallback_arm_skips_marking" not in MUT):
                _mark_declared(self.w)   # a fallback read that arms marks too, before it enforces
            self.armed |= newly
            return
        if not ledger_ok:
            if self.since_ok is not None:
                self.since_ok += 1
            return
        self.read_ok, self.since_ok = True, 0
        uncommitted = set() if "arms_on_uncommitted" in MUT else getattr(self.w, "uncommitted", set())
        newly = (self.w.apply_records - uncommitted) - self.armed
        if "records" in newly and getattr(self.w, "pods_mark", False):
            _mark_declared(self.w)   # the committed read that arms marks, before the pod enforces
        self.armed |= newly   # the entries a majority acknowledged

    def known(self):
        """The seam reports unknown a pod that has read nothing since its boot, or whose last
        successful read is older than three arm-poll periods, which three failed polls make it; an
        armed pod stays armed."""
        return self.read_ok and (self.since_ok < STALE_PERIODS or "stale_read_stands" in MUT)

    def serves(self):
        """From slice 3 on, second-factor enforcement serves no authenticated request while the pod
        is unknown, armed or not, since it cannot tell; before slice 3, nothing reads unknown."""
        if self.w.slice < 3 and "unknown_refuses_before_arming" not in MUT:
            return True
        if "unknown_serves_unarmed" in MUT and "enforcement" not in self.w.apply_records:
            return True
        return self.known() or ("serve_before_ledger_read" in MUT and self.hatch)


def boot_binary(w, knows, hatch=False):
    """Section 9: the boot floor refuses a binary that does not know a claimed step; one that
    --skip-migration-floor boots past it serves dormant for the steps it does not know, each
    override logged."""
    missing = w.floor - set(knows)
    if not missing:
        return "booted"
    return "booted dormant, override logged" if hatch else "refused"


def seal_apply(w, knows, caps=None):
    """ADR-190 (#4336): the sealing step's PreApply, iterion migrate password-hashes --apply and the re-seal report
    refuse while the ledger records an entry of a step their binary does not know (Runner.Unknown), or while a live
    server's secrets_key_checks record, which carries its binary's compiled capability set, names a capability their
    binary lacks: slice P ships both refusals, which hold through slice 1's dormant window."""
    knows = set(knows)
    caps = {STEP_CAPABILITY[s] for s in knows if s in STEP_CAPABILITY} if caps is None else set(caps)
    entries = set(w.apply_records) | (set() if "seal_reads_applies_only" in MUT else set(w.ledger_entries))
    if (entries - knows) and "seal_ignores_unknown_step" not in MUT:
        return "refused"
    if (any(cap not in caps for check in w.key_checks for cap in check)
            and "seal_ignores_key_checks" not in MUT):
        return "refused"
    return "applied"


def reseal_report(w, key, knows=None, caps=None):
    """ADR-190 (#4336)'s re-seal report, which a key's retirement reads: refused as --apply is; otherwise whether
    nothing remains under the key of any kind its binary knows: password hashes, and, for a binary that knows
    mfa-records-armed, the TOTP seeds, the WebAuthn and passkey records, the verifiers and the unconsumed batches."""
    knows = set(STEP_CAPABILITY) if knows is None else set(knows)
    if seal_apply(w, knows, caps) == "refused":
        return "refused"
    if "records" not in knows:
        return True   # it counts the password hashes, none of which this model seals under the key
    return key_retirable(w, key)


def bootstrap_admin(w, acct, installs=True, reactivates=None, rotated=False, verified=False, crash_after=None,
                    first_write=None):
    """ADR-190 (#4336) and this record: every reconcile of the declared administrator that installs its password,
    grants the platform role or re-activates the account is one transaction (D29) that ends every session and SSO
    link of the account and revokes every personal access token with its credential writes; its link removal is a
    removal no proof authorized (Rules 3 and 6). It removes the account's factors, recovery codes
    and passkeys only on a rotation, or on an account with no verifier it can open: one whose verifier verifies the
    declared password keeps them, whether it installs it again over a drift, re-activates the account or grants the
    role. It removes them and marks the account protected until it enrols, the caller's first_write moving the
    replaced verifier, and writes the password, which it designates; the caller records the new verifier, all in
    its transaction; crash_after="commit" names the process dying right after the commit. Once mfa-records-armed
    is read, an
    account it leaves holding none is protected until it enrols, as after the administrator's reset, the declared
    password proving that enrolment, and a boot that finds it so marks it. It reads the role through its
    annotation, an unset read being a grant; an aligned restart its verifier confirms writes no credential."""
    txn_commit(w, acct)   # D29: the act's transaction bumps the account's version
    grants = not (acct.super_admin if "bootstrap_reads_raw_role" in MUT else platform_role_read(w, acct))
    w.declared_admin = acct
    if "P" in acct.creds and not installs and "designation_by_writer" not in MUT:
        acct.bootstrap_pw_version = acct.creds["P"].version   # aligned: the stored password is the declared one
    if reactivates is None:
        reactivates = acct.status != "active"
    if getattr(acct, "grant_revocation_pending", False) and "pending_marker_ignored" not in MUT:
        # section 8: a slice-P grant died between its write and its pass after: this boot ends again, in one
        # transaction that clears the marker, what a writing reconcile ends, whether or not it writes a credential
        acct.generation += 1
        acct.revoked_before = next_id()
        for cid in [c.cid for c in acct.creds.values() if c.kind == "link"]:
            ghost(acct, acct.creds[cid])
            forget(acct, cid)
            del acct.creds[cid]
        acct.grant_revocation_pending = False
    if not (installs or grants or reactivates or rotated):
        declared = getattr(w, "declared_secret", None) is not None
        if (w.records_armed and not challenged(w, acct)
                and (not acct.reset_marker or (getattr(acct, "reset_pw_version", None) is None and declared
                                              and "boot_never_fills_empty_designation" not in MUT))
                and "declared_admin_unmarked" not in MUT and "P" in acct.creds):
            # a bare declared administrator: the declared password it finds aligned, or, none declared, the password
            # it holds as this boot marks an unmarked account, if it carries no anchor; over a marking that
            # designates none (the pod's, blind), only with a password declared; never one a replaced verifier
            # verifies
            if "boot_designates_anchored" in MUT:
                acct.reset_pw_version = None if _boot_sees_replaced(w, acct) else acct.creds["P"].version
            else:
                acct.reset_pw_version = _designated(w, acct)
            acct.reset_marker = True
        return False
    snap = snapshot(w, acct)
    wipe = rotated or not verified
    if verified and (grants or reactivates) and "regrant_wipes_matched" in MUT:
        wipe = True
    if verified and installs and "bootstrap_drift_wipes" in MUT:
        wipe = True
    if "bootstrap_keeps_access" not in MUT:
        if not after_commit_lost(crash_after, "bootstrap_revocation"):
            acct.generation += 1
            if "bootstrap_disables_tokens" in MUT:
                acct.pat_floor += 1
            else:
                acct.revoked_before = next_id()   # endMinted: RevokeAllByUser, a revocation being final
        before = met_before(w, acct)   # what the links met, kept binding as any removal no proof authorized
        links = [c.cid for c in acct.creds.values() if c.kind == "link"]
        for cid in links:
            ghost(acct, acct.creds[cid])   # Rule 6: what it counted for keeps counting at the account level
            forget(acct, cid)
            del acct.creds[cid]
        if links:
            after_loss(w, acct, snap, [], "bootstrap reconcile")   # Rule 3: no proof of the account authorized it
            if "bootstrap_link_removal_unbinds" not in MUT:
                no_proof_loss(w, acct, before)
    marks = ((w.records_armed or "bootstrap_marks_before_records" in MUT)
             and "bootstrap_drift_unjudged" not in MUT)
    if first_write is not None:
        first_write()   # the replaced verifier, in the same transaction as the removal and the marking
    if "bootstrap_keeps_factors" not in MUT and wipe:
        _remove_factors(acct)
    if wipe and marks:
        acct.reset_marker, acct.sticky, acct.flag_kept = True, False, False   # protected until it enrols
        acct.reset_pw_version = None
    set_password(acct, set(), "bootstrap reconcile", secret=getattr(w, "declared_secret", None))
    acct.bootstrap_pw_version = acct.creds["P"].version
    bare = not challenged(w, acct)   # left holding no factor, code or passkey
    if (wipe or bare) and "bootstrap_drops_reset_password" not in MUT:
        acct.reset_pw_version = acct.creds["P"].version   # the declared password proves the next enrolment
    if (wipe or bare) and marks:
        acct.reset_marker, acct.sticky, acct.flag_kept = True, False, False   # protected until it enrols
    acct.super_admin, acct.role_annotated, acct.status = True, True, "active"
    return True


def slice_p_grant(w, acct, write, between=None, dies=True):
    """ADR-190 (#4336)'s GrantUnderRevocation on a slice-P pod, no transaction: its pass before ends the account's
    sessions and tokens, between: a sign-in racing its write; write: the grant (an install, a re-activation, the
    role); the grant's write sets the grant-revocation-pending marker; dies: the pod dies before its pass after."""
    acct.generation += 1
    acct.revoked_before = next_id()
    if between is not None:
        between()
    write()
    acct.grant_revocation_pending = True
    if not dies:
        acct.generation += 1
        acct.revoked_before = next_id()
        acct.grant_revocation_pending = False


def bootstrap_reissue(w, acct, read="committed"):
    """A boot with no declared password re-issues the temporary password of an administrator still
    pending_password_change (cmd/iterion/server.go:1989-2031; ADR-190 (#4336)'s grantUnderRevocation ends its sessions), and logs
    it, only when a committed read finds no apply record of mfa-records-armed: from that step on it re-issues and
    logs nothing, so the offline reset's temporary password stands. read: "committed", or "fallback" for a boot
    whose committed read failed and the primary's own entry answered, or the hatch's; such a boot re-issues nothing
    once it sees a claim a majority acknowledged there (majority_held), a re-claim's included."""
    if acct.status != "pending_password_change" or getattr(w, "declared_secret", None) is not None:
        return False
    if read == "committed":
        seen = w.records_armed
    else:
        seen = "records" in majority_held(w) and "fallback_boot_reissues" not in MUT
    if seen and "reissue_after_records" not in MUT:
        return False
    acct.generation += 1
    set_password(acct, set(), "bootstrap re-issue")
    acct.bootstrap_pw_version = acct.creds["P"].version
    w.declared_admin = acct
    acct.reissue_logged = True
    return True


def bootstrap_create(w, acct):
    """CreateUserAndPersonalTeam at first boot: the declared password, its verifier kept, the role annotated; from
    mfa-records-armed the account is born protected until it enrols, the declared password proving it."""
    acct.add(Cred("P", "password"))
    acct.creds["P"].secret = getattr(w, "declared_secret", None)
    acct.bootstrap_pw_version = acct.creds["P"].version
    w.declared_admin = acct
    if getattr(w, "declared_secret", None) is not None:
        acct.declared_verifier = (getattr(w, "current_key", "k1"), w.declared_secret)
        acct.declared_history = {w.declared_secret}
    acct.super_admin, acct.role_annotated = True, True
    if w.records_armed and "declared_admin_unmarked" not in MUT:
        acct.reset_pw_version, acct.reset_marker = acct.creds["P"].version, True
    w.accounts.append(acct)
    return acct


def claim_address(w, address):
    """ADR-190 (#4336): every creation path reserves the declared bootstrap address: registration, an
    invitation's acceptance and a first sign-in refuse it."""
    return not (address == getattr(w, "bootstrap_address", None) and "declared_address_claimable" not in MUT)


def set_platform_requirement(w, attr, min_level):
    """Section 4: a super_admin requirement that nothing armed can meet is refused, wherever the edit is
    applied."""
    if (attr == "super_admin_req" and min_level is not None and not level_can_meet(w, None, min_level)
            and "unmeetable_super_admin_accepted" not in MUT):
        return False
    old = getattr(w, attr)
    setattr(w, attr, Req(min_level, deadline_passed=old.deadline_passed if old is not None else True)
            if min_level is not None else None)
    return True


def platform_withdraw(w, cls, broken=False):
    """Section 4: the platform policy refuses an edit, a withdrawal or a narrowing included, that leaves a
    super_admin requirement nothing armed can meet; naming a class broken stays open, iterion admin mfa policy
    answering it."""
    if not broken and w.super_admin_req is not None and "withdrawal_unguarded" not in MUT:
        saved = dict(w.withdrawn)
        w.withdrawn[cls] = False
        ok = level_can_meet(w, None, w.super_admin_req.min_level)
        w.withdrawn = saved
        if not ok:
            return False
    withdraw(w, cls, broken)
    return True


def platform_narrow_guarded(w, algs):
    """Section 4: a narrowing of the platform's algorithms under the same refusal."""
    if w.super_admin_req is not None and "withdrawal_unguarded" not in MUT:
        saved = w.accepted_algs
        w.accepted_algs = set(algs)
        ok = level_can_meet(w, None, w.super_admin_req.min_level)
        w.accepted_algs = saved
        if not ok:
            return False
    platform_narrow(w, algs=algs)
    return True


def admin_stranded(w, prims):
    """Section 4: an account holding the platform role holds no primary credential of an allowed kind, armed, that
    counts at the platform."""
    for a in w.accounts:
        if not role_read(w, a):
            continue
        held = [x for x in a.primaries() if x.kind in prims and (x.kind != "passkey" or w.passkey_armed)]
        if "primary_guard_any_held" in MUT:
            if not held:
                return True
        elif not any(counts(w, a, Proof(x), ("platform",), [Proof(x)]) for x in held):
            return True
    return False


def offline_policy_primaries(w, prims, knows=None, ledger_ok=True, assume_applied=None):
    """Section 8: iterion admin mfa policy widens the platform's allowed primary credentials offline, never narrowing
    them, under the offline tools' refusals."""
    if "no_offline_primaries" in MUT or offline_ledger_refuses(w, knows, ledger_ok, assume_applied):
        return False
    old = getattr(w, "allowed_primaries", None)
    if not set(PRIMARY_KINDS if old is None else old) <= set(prims) and "offline_policy_narrows_primaries" not in MUT:
        return False   # it only widens
    w.allowed_primaries = set(prims)
    return True


def platform_narrow_primaries_guarded(w, prims):
    """Section 4: narrowing the platform's primary credentials under the same refusal, and refused when it leaves an
    account holding the platform role with no allowed primary it holds that counts at the platform."""
    if admin_stranded(w, prims) and "primary_guard_ignores_accounts" not in MUT:
        return False
    if w.super_admin_req is not None and "withdrawal_unguarded" not in MUT:
        saved = getattr(w, "allowed_primaries", None)
        w.allowed_primaries = set(prims)
        ok = level_can_meet(w, None, w.super_admin_req.min_level)
        w.allowed_primaries = saved
        if not ok:
            return False
    w.allowed_primaries = set(prims)
    return True


def platform_policy_edit(w, acct, session, fresh, attr, min_level):
    """Section 4: the platform policy's edit of a role's requirement, a platform act; one that relaxes the policy,
    a requirement lowered or removed, is one of the acts that ask their category armed or not (section 3), from
    slice 3, which ships the policy."""
    old = getattr(w, attr)
    relaxes = old is not None and (min_level is None or LEVEL_RANK[min_level] < LEVEL_RANK[old.min_level])
    asked = relaxes and w.slice >= 3 and "policy_relaxation_dormant" not in MUT
    if not role_read(w, acct) or not step_up(w, acct, session, fresh, "platform", ("platform",),
                                             own_factor=asked)[0]:
        return False
    if not standing_write(w, acct, session, "policy_edit", role=True):
        return False   # R31, R32: the helper, its actor's standing and platform role read again at the write
    return set_platform_requirement(w, attr, min_level)


def requirements_meetable(w):
    """Every requirement and category minimum a level sets can be met by something armed (section 4's guards)."""
    for o in w.orgs.values():
        if o.req is not None and not level_can_meet(w, o.oid, o.req.min_level):
            return False
    if w.super_admin_req is not None and not level_can_meet(w, None, w.super_admin_req.min_level):
        return False
    return True


def policy_relaxes(w, field, value):
    """Section 3: an edit of mfa_policies relaxes it unless it only tightens it in section 4's sense, and a narrowing
    that leaves a requirement or a category minimum nothing armed can meet relaxes it too. field: "max_age", value
    (category, minutes or None); "accepted_algs", value a set."""
    if field == "max_age":
        cat, minutes = value
        old = w.max_age[cat]
        return minutes is None or (old is not None and minutes > old)
    old = w.accepted_algs
    widens = old is not None and not set(value) <= set(old)
    if widens and "relaxation_by_list" not in MUT:
        return True
    saved = w.accepted_algs
    w.accepted_algs = set(value)
    meetable = requirements_meetable(w)
    w.accepted_algs = saved
    return not meetable and "unmeetable_narrowing_tightens" not in MUT


def platform_policy_set(w, acct, session, fresh, field, value):
    """Section 4: an edit of the platform policy's maximum ages or algorithms, a platform act; one that relaxes the
    policy asks its category armed or not from slice 3 (section 3)."""
    relaxes = policy_relaxes(w, field, value)
    if field == "max_age" and "relaxation_by_list" in MUT:
        relaxes = False
    asked = relaxes and w.slice >= 3 and "policy_relaxation_dormant" not in MUT
    if not role_read(w, acct) or not step_up(w, acct, session, list(fresh), "platform", ("platform",),
                                             own_factor=asked)[0]:
        return False
    if not standing_write(w, acct, session, "policy_edit", role=True):
        return False   # R31, R32: the helper, its actor's standing and platform role read again at the write
    if field == "max_age":
        w.max_age[value[0]] = value[1]
    else:
        platform_narrow(w, algs=value)
    return True


def name_broken(w, acct, session, fresh, cls):
    """Section 4: naming a class broken is a full platform step-up from slice 3, armed or not (section 3)."""
    asked = w.slice >= 3 and "broken_naming_dormant" not in MUT
    if not role_read(w, acct) or not step_up(w, acct, session, list(fresh), "platform", ("platform",),
                                             own_factor=asked)[0]:
        return False
    if not standing_write(w, acct, session, "policy_edit", role=True):
        return False   # R31, R32: the helper, its actor's standing and platform role read again at the write
    withdraw(w, cls, True)
    return True


def offline_reopen(w, cls, knows=None, ledger_ok=True, assume_applied=None):
    """Section 8: iterion admin mfa policy reopens, offline, a class named broken."""
    if "no_offline_reopen" in MUT or offline_ledger_refuses(w, knows, ledger_ok, assume_applied):
        return False
    if w.withdrawn.get(cls) is not True:
        return False
    del w.withdrawn[cls]
    return True


def grant_exemption(w, admin, session, fresh, target):
    """Section 4: a time-bounded per-user exemption, set by a super-admin, never for itself, and audited: one of the
    acts that ask their category armed or not (section 3), from slice 3."""
    if not role_read(w, admin) or admin is target:
        return False
    asked = w.slice >= 3 and "exemption_dormant" not in MUT
    if not step_up(w, admin, session, list(fresh), "platform", ("platform",), own_factor=asked)[0]:
        return False
    if not standing_write(w, admin, session, "exemption", role=True):
        return False   # R31, R32: the helper, its actor's standing and platform role read again at the write
    target.exempt = True
    return True


def offline_policy(w, attr, min_level, knows=None, ledger_ok=True, assume_applied=None):
    """Section 8: iterion admin mfa policy, the offline tool that sets the platform policy's requirement for
    a role without a session, under the same refusal; it refuses as the offline reset does, and under
    --assume-applied it only relaxes a requirement."""
    if "no_offline_policy" in MUT or offline_ledger_refuses(w, knows, ledger_ok, assume_applied):
        return False
    old = getattr(w, attr)
    if (assume_applied is not None and min_level is not None and "assume_applied_policy_raises" not in MUT
            and (old is None or LEVEL_RANK[min_level] > LEVEL_RANK[old.min_level])):
        return False
    return set_platform_requirement(w, attr, min_level)


def pat_use(w, acct, pat, category=None):
    """Use: the pin, or the owner's default team at that moment; once armed, a token never
    meets a category that has a maximum age, and a binding requirement it does not meet
    refuses it."""
    if ("token_refused_without_held" in MUT
            and not any(held_answer(w, acct, c) for c in acct.creds.values())):
        return "refused"
    if getattr(pat, "floor", acct.pat_floor) < acct.pat_floor:
        return "refused"   # section 4: minted before the first enrolment
    if token_revoked(acct, pat):
        return "refused"
    if not getattr(pat, "enabled", True) and "disabled_token_used" not in MUT:
        return "refused"   # section 3: disabling a token removes its access
    landing = ("team", pat.pin or acct.default_team)
    if category is not None and w.max_age[category] is not None and "pat_max_age_ignored" not in MUT:
        if step_ups_armed(w):
            return "refused"
    if evaluate(w, acct, pat.proofs, landing) != "full":
        return "refused"
    if category is not None and not step_up(w, acct, pat.proofs, [], category, landing)[0]:
        return "refused"
    return "allowed"


# ---------------------------------------------------------------- scenarios

def world():
    """Org X: two providers p (flagged, its required_amr naming a method its tokens assert) and
    q; requires aal2. Org Y: no provider, requires aal2. Org L: requires nothing. Google and
    GitHub: deployment-level, neither asserting auth_time. Super-admins: required. Armed."""
    w = World()
    w.add(Provider("p", org="X", flagged=True, required_amr=("fido",), asserted_amr=("fido", "mfa"),
                   family="entra"),
          Provider("q", org="X", family="entra"),
          Provider("google", auth_time=False, sig_class="legacy", issuer="https://accounts.google.com"),
          Provider("github", auth_time=False),
          Org("X", providers=["p", "q"], req=Req(org="X")), Team("TX", "X"),
          Org("Y", req=Req(org="Y")), Team("TY", "Y"),
          Org("L"), Team("TL", "L"))
    w.super_admin_req = Req()
    w.add(Provider("oidc", issuer="https://idp.example/oidc", sig_class="legacy", family="generic",
                   jwks="https://idp.example/oidc/jwks", discovery="https://idp.example/oidc/.well-known/openid-configuration"))
    return w


SCENARIOS = []


def scenario(sid):
    def deco(fn):
        SCENARIOS.append((sid, fn))
        return fn
    return deco


class Check:
    def __init__(self):
        self.rows = []

    def __call__(self, label, actual, expected):
        self.rows.append((label, actual, expected, actual == expected))


def A(*a):
    return frozenset(a)


def outcome(res):
    return res[0]


@scenario("W01")
def w01(c):
    """C1: password and email OTP where the org allows it at aal1."""
    w = world()
    w.orgs["Y"].email_otp, w.orgs["Y"].req = True, Req("aal1", org="Y")
    a = Account(["TY"]).add(Cred("P", "password"), Cred("E", "email_otp", [MAIL], cls="symmetric"))
    c("first sign-in", sign_in(w, a, "P", "E")[0], "full")
    c("second sign-in", sign_in(w, a, "P", "E")[0], "full")
    c("password keeps no anchor", a.creds["P"].anchors, A())
    _, s = sign_in(w, a, "P", "E")
    c("account level: mail never counts there", use(w, a, s, ("account",)), "restricted")


@scenario("W02")
def w02(c):
    """C2: own password with a factor anchored on org X's provider, in org X."""
    w = world()
    a = Account(["TX"], super_admin=True).add(Cred("P", "password"),
                                              Cred("T", "totp", [org_anchor("X", "p")], cls="symmetric"))
    c("sign-in in org X", sign_in(w, a, "P", "T")[0], "full")
    c("factor re-anchored", a.creds["T"].anchors, A())
    c("password never gains an anchor", a.creds["P"].anchors, A())
    c("platform action", sign_in(w, a, "P", "T", landing=("platform",))[0], "full")


@scenario("W03")
def w03(c):
    """C3: Google-only account in a strict org and as a super-admin, Google's auth_time not
    enabled: it enrols inside the session its sign-in opened."""
    w = world()
    a = Account(["TY"], super_admin=True)
    first_sign_in_creates(w, a, "G", "google")
    c("Google link untainted", a.creds["G"].anchors, A())
    out, s = sign_in(w, a, "G", landing=("account",))
    c("first sign-in, before enrolment", out, "restricted")
    c("first enrolment inside that session", enrol(w, a, s, [], "T"), True)
    c("org Y", sign_in(w, a, "G", "T")[0], "full")
    c("platform", sign_in(w, a, "G", "T", landing=("platform",))[0], "full")


@scenario("W04")
def w04(c):
    """C4: SSO-only member of org X, provider q (flag off)."""
    w = world()
    a = Account(["TX"])
    first_sign_in_creates(w, a, "L", "q")
    c("first factor through the provider", enrol(w, a, None, ["L"], "T"), True)
    c("factor anchored", a.creds["T"].anchors, A(org_anchor("X", "q")))
    c("link and factor in org X", sign_in(w, a, "L", "T")[0], "full")
    c("link alone", sign_in(w, a, "L")[0], "challenge")


@scenario("W05")
def w05(c):
    """C5: mailbox-only attacker on an SSO-only account whose provider p is flagged."""
    w = world()
    a = Account(["TX", "TL"])
    first_sign_in_creates(w, a, "L", "p")
    email_reset(w, a)
    c("reset password anchored mail", a.creds["P"].anchors, A(MAIL))
    c("recovery_pending", recovery_pending(w, a), True)
    c("account trust unchanged", trust(w, a, ("account",)), A(org_anchor("X", "p")))
    c("sign-in in org X", sign_in(w, a, "P", landing=("team", "TX"))[0], "challenge")
    c("sign-in in org L, which requires nothing", sign_in(w, a, "P", landing=("team", "TL"))[0], "challenge")
    c("sign-in at the account level", sign_in(w, a, "P", landing=("account",))[0], "challenge")
    c("first factor on the mailed password", enrol(w, a, None, ["P"], "Tm"), False)


@scenario("W06")
def w06(c):
    """C5 with the flag off and no factor: the mailbox already held the account."""
    w = world()
    a = Account(["TX"])
    first_sign_in_creates(w, a, "L", "q")
    email_reset(w, a)
    c("reset password untainted", a.creds["P"].anchors, A())
    c("first factor", enrol(w, a, None, ["P"], "T"), True)
    c("org X", sign_in(w, a, "P", "T")[0], "full")


@scenario("W07")
def w07(c):
    """C6: a link to org X's provider keeps that provider's anchor."""
    w = world()
    a = Account(["TX"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    first_sign_in_creates(w, a, "L", "p")
    c("link and own factor in org X: the super-admin requirement asks for more",
      sign_in(w, a, "L", "T")[0], "challenge")
    c("link keeps its provider's anchor", a.creds["L"].anchors, A(org_anchor("X", "p")))
    c("provider alone, platform action", sign_in(w, a, "L", landing=("platform",))[0], "challenge")
    c("password and factor, platform action", sign_in(w, a, "P", "T", landing=("platform",))[0], "full")


@scenario("W08")
def w08(c):
    """C7: email reset before any enrolment, then enrolment."""
    w = world()
    a = Account(["TY"], super_admin=True)
    register(w, a)
    email_reset(w, a)
    c("reset password untainted", a.creds["P"].anchors, A())
    c("first factor", enrol(w, a, None, ["P"], "T"), True)
    c("org Y", sign_in(w, a, "P", "T")[0], "full")
    c("platform", sign_in(w, a, "P", "T", landing=("platform",))[0], "full")


@scenario("W09")
def w09(c):
    """SSO-only with p flagged: the provider alone meets org X, never the platform."""
    w = world()
    a = Account(["TX"])
    first_sign_in_creates(w, a, "L", "p")
    c("provider alone in org X", sign_in(w, a, "L")[0], "full")
    sa = Account(["TX"], super_admin=True)
    first_sign_in_creates(w, sa, "L", "p")
    c("super-admin, provider alone", sign_in(w, sa, "L")[0], "restricted")
    admin_reset(w, sa)
    forced_rotation(w, sa)
    c("first factor on the rotated password", enrol(w, sa, None, ["P"], "T"), True)
    c("super-admin after the reset", sign_in(w, sa, "P", "T")[0], "full")


@scenario("W10")
def w10(c):
    """Flag on without required_amr: never a second factor."""
    w = world()
    w.providers["p"].required_amr = ()
    a = Account(["TX"])
    first_sign_in_creates(w, a, "L", "p")
    c("provider alone in org X", sign_in(w, a, "L")[0], "restricted")


@scenario("W11")
def w11(c):
    """A legacy ID-token signature, reopened for that provider; re-pointing its issuer turns
    the flag off and voids required_amr and the reopen."""
    w = world()
    w.providers["p"].sig_class = "legacy"
    a = Account(["TX"])
    first_sign_in_creates(w, a, "L", "p")
    c("legacy signature", sign_in(w, a, "L")[0], "restricted")
    w.reopened_sig["p"] = {("legacy", w.providers["p"].issuer)}
    c("reopened for p", sign_in(w, a, "L")[0], "full")
    u = Account(["TX"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    u.role_annotated = True   # ending another account's only protection is a super-admin's act
    _, su = sign_in(w, u, "P", "T")
    c("issuer re-pointed", edit_issuer(w, u, su, ["T"], "p", "https://idp.example/b"), True)
    c("flag off, required_amr and reopen void",
      (w.providers["p"].flagged, w.providers["p"].required_amr, "p" in w.reopened_sig), (False, (), False))
    c("provider alone after the edit", sign_in(w, a, "L")[0], "restricted")


@scenario("W12")
def w12(c):
    """Email reset after enrolment: recovery_pending until a cleaner proof."""
    w = world()
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    email_reset(w, a)
    c("reset password anchored mail", a.creds["P"].anchors, A(MAIL))
    c("recovery_pending", recovery_pending(w, a), True)
    c("password alone", sign_in(w, a, "P")[0], "challenge")
    c("password and held factor", sign_in(w, a, "P", "T")[0], "full")
    c("password re-anchored", a.creds["P"].anchors, A())
    c("recovery_pending ended", recovery_pending(w, a), False)


@scenario("W13")
def w13(c):
    """Registration by an emailed invitation."""
    w = world()
    a = Account(["TY"], super_admin=True)
    register(w, a)
    c("password untainted", a.creds["P"].anchors, A())
    c("first factor", enrol(w, a, None, ["P"], "T"), True)
    c("platform", sign_in(w, a, "P", "T", landing=("platform",))[0], "full")


@scenario("W14")
def w14(c):
    """An administrator's reset; an email reset before the next enrolment fails closed."""
    w = world()
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    email_reset(w, a)
    admin_reset(w, a)
    c("factors removed", enrolled(a), False)
    c("recovery_pending ended", recovery_pending(w, a), False)
    c("still protected", protected(w, a), True)
    forced_rotation(w, a)
    c("rotated password untainted", a.creds["P"].anchors, A())
    b = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    admin_reset(w, b)
    forced_rotation(w, b)
    email_reset(w, b)
    c("email reset before enrolment", b.creds["P"].anchors, A(MAIL))
    c("first factor on it", enrol(w, b, None, ["P"], "T2"), False)
    c("its sign-in", sign_in(w, b, "P")[0], "restricted")
    c("first factor after the rotation", enrol(w, a, None, ["P"], "T2"), True)
    c("org X", sign_in(w, a, "P", "T2")[0], "full")


@scenario("W15")
def w15(c):
    """Auto-link of a deployment-level provider onto an enrolled account."""
    w = world()
    a = Account(["TY"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    auto_link(w, a, "G", "google")
    c("auto-link anchored mail", a.creds["G"].anchors, A(MAIL))
    c("the link alone", sign_in(w, a, "G")[0], "challenge")
    c("the link and the held factor", sign_in(w, a, "G", "T")[0], "full")
    c("re-anchored", a.creds["G"].anchors, A())


@scenario("W16")
def w16(c):
    """Auto-link of an org's provider: mail goes, the provider's anchor stays."""
    w = world()
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    auto_link(w, a, "L", "q")
    c("auto-link anchors", a.creds["L"].anchors, A(MAIL, org_anchor("X", "q")))
    c("the link and the held factor", sign_in(w, a, "L", "T")[0], "full")
    c("mail removed", a.creds["L"].anchors, A(org_anchor("X", "q")))


@scenario("W17")
def w17(c):
    """A recovery-code batch issued untainted ends recovery_pending."""
    w = world()
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T", landing=("account",))
    c("batch issued", write_in_session(w, a, s, ["T"], "account_security", ("account",), "R",
                                       "recovery"), True)
    c("batch untainted", a.creds["R"].anchors, A())
    email_reset(w, a)
    c("mailed password and a code", sign_in(w, a, "P", "R")[0], "full")
    c("recovery_pending ended", recovery_pending(w, a), False)


@scenario("W18")
def w18(c):
    """A batch issued through org X's provider does not end recovery_pending."""
    w = world()
    a = Account(["TX"])
    first_sign_in_creates(w, a, "L", "q")
    enrol(w, a, None, ["L"], "T")
    _, s = sign_in(w, a, "L", "T", landing=("account",))
    write_in_session(w, a, s, ["T"], "account_security", ("account",), "R", "recovery")
    c("batch anchored", a.creds["R"].anchors, A(org_anchor("X", "q")))
    email_reset(w, a)
    c("mailed password and a code", sign_in(w, a, "P", "R")[0], "challenge")
    c("password keeps mail", a.creds["P"].anchors, A(MAIL))
    c("recovery_pending stays", recovery_pending(w, a), True)


@scenario("W19")
def w19(c):
    """Re-anchoring attempts that must fail."""
    w = world()
    w.orgs["Y"].email_otp = True
    a = Account(["TY"]).add(Cred("PK", "passkey", cls="interim"), Cred("P", "password"),
                            Cred("E", "email_otp", [MAIL], cls="symmetric"))
    email_reset(w, a)
    c("mailed password and an email OTP", sign_in(w, a, "P", "E")[0], "challenge")
    c("password keeps mail", a.creds["P"].anchors, A(MAIL))
    b = Account(["TY"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric_legacy"))
    email_reset(w, b)
    withdraw(w, "symmetric_legacy", broken=True)
    c("a factor of a class withdrawn as broken", sign_in(w, b, "P", "T")[0], "restricted")
    c("password keeps mail", b.creds["P"].anchors, A(MAIL))


@scenario("W20")
def w20(c):
    """Several qualifying proofs: the least set, or nothing; never the order."""
    for order in (("A", "B"), ("B", "A")):
        w = world()
        a = Account(["TX"]).add(Cred("F", "totp", [org_anchor("X", "p"), org_anchor("X", "q")],
                                     cls="symmetric"),
                                Cred("A", "webauthn", [org_anchor("X", "p")], cls="interim"),
                                Cred("B", "webauthn", [org_anchor("X", "q")], cls="interim"),
                                Cred("Z", "webauthn", cls="interim"))
        plan = reanchor_plan(w, a, [a.creds["F"]] + [a.creds[x] for x in order], ("team", "TX"))
        c("incomparable %s%s" % order, plan.get("F", (None,))[0], None)
        plan = reanchor_plan(w, a, [a.creds["F"], a.creds[order[0]], a.creds["Z"]], ("team", "TX"))
        c("nested %s,Z" % order[0], plan["F"][0], A())


@scenario("W21")
def w21(c):
    """A re-anchoring loses to a writer that replaced the credential meanwhile."""
    w = world()
    a = Account(["TX"]).add(Cred("P", "password", [MAIL]), Cred("T", "totp", cls="symmetric"))
    plan = reanchor_plan(w, a, [a.creds["P"], a.creds["T"]], ("team", "TX"))
    email_reset(w, a)
    apply_plan(a, plan, "sign-in")
    c("the replaced password keeps the writer's anchors", a.creds["P"].anchors, A(MAIL))


@scenario("W22")
def w22(c):
    """Personal access tokens pinned to a team of a strict org."""
    w = world()
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    old = PAT([Proof(a.creds["P"])], "TX")
    c("minted without a second factor", pat_use(w, a, old), "refused")
    _, s = sign_in(w, a, "P", "T")
    tok = pat_mint(w, a, s, ["T"], "TX")
    c("minted with one", pat_use(w, a, tok), "allowed")
    for cat in ("platform", "sign_in_config", "account_security", "credentials"):
        c("never reaches " + cat, pat_use(w, a, tok, cat), "refused")
    c("reaches members", pat_use(w, a, tok, "members"), "allowed")


@scenario("W23")
def w23(c):
    """SSO-only tokens; a super-admin's unpinned token follows the default team."""
    w = world()
    a = Account(["TX", "TY"])
    first_sign_in_creates(w, a, "L", "q")
    enrol(w, a, None, ["L"], "T")
    _, s = sign_in(w, a, "L", "T", landing=("team", "TX"))
    c("pinned to org X", pat_use(w, a, pat_mint(w, a, s, ["T"], "TX")), "allowed")
    c("mint pinned to org Y", pat_mint(w, a, s, ["T"], "TY"), None)
    w.orgs["Y"].refused_classes = {"symmetric_legacy"}
    sa = Account(["TL", "TY"], super_admin=True).add(Cred("P", "password"),
                                                     Cred("T", "totp", cls="symmetric_legacy"))
    _, ss = sign_in(w, sa, "P", "T", landing=("account",))
    tok = pat_mint(w, sa, ss, ["T"], None)
    c("super-admin's unpinned token minted", tok is not None, True)
    c("default team in org L", pat_use(w, sa, tok), "allowed")
    sa.default_team = "TY"
    c("default team moved to org Y, which refuses SHA-1", pat_use(w, sa, tok), "refused")


@scenario("W24")
def w24(c):
    """sign_in_config on the provider itself."""
    w = world()
    o = Account(["TX"])
    first_sign_in_creates(w, o, "L", "p")
    enrol(w, o, None, ["L"], "T")
    _, s = sign_in(w, o, "L", "T")
    c("change p through p", change_provider(w, o, s, ["T"], "p"), False)
    c("change q through p", change_provider(w, o, s, ["T"], "q"), True)
    c("flag q through p", change_provider(w, o, s, ["T"], "q", widens=True), False)
    u = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s2 = sign_in(w, u, "P", "T")
    c("change p untainted", change_provider(w, u, s2, ["T"], "p"), True)
    c("flag p untainted", change_provider(w, u, s2, ["T"], "p", widens=True), True)


@scenario("W25")
def w25(c):
    """A platform change of a deployment-level provider counts none of its proofs."""
    w = world()
    g = Account(["TL"], super_admin=True)
    first_sign_in_creates(w, g, "G", "google")
    _, s0 = sign_in(w, g, "G", landing=("account",))
    enrol(w, g, s0, [], "T")
    _, s = sign_in(w, g, "G", "T", landing=("platform",))
    c("change Google through Google", change_provider(w, g, s, ["T"], "google"), False)
    p = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s2 = sign_in(w, p, "P", "T", landing=("platform",))
    c("change Google with a password", change_provider(w, p, s2, ["T"], "google"), True)


@scenario("W26")
def w26(c):
    """A mailed primary credential neither counts nor shrinks the account level's trust."""
    w = world()
    a = Account(["TX"])
    first_sign_in_creates(w, a, "L", "p")
    email_reset(w, a)
    out, s = sign_in(w, a, "L", landing=("account",))
    c("provider at the account level", out, "full")
    c("account_security step-up through the provider",
      step_up(w, a, s, ["L"], "account_security", ("account",))[0], True)
    c("the mailed password still counts nowhere",
      any(counts(w, a, Proof(a.creds["P"]), lv, []) for lv in
          (("platform",), ("account",), ("org", "X"))), False)


@scenario("W27")
def w27(c):
    """An org's provider cannot widen the account level by removing the untainted primary;
    the sign-in lands on team TX of org X, which requires nothing here."""
    w = world()
    a = Account(["TX"])
    first_sign_in_creates(w, a, "G", "google")
    first_sign_in_creates(w, a, "L", "q")
    w.orgs["X"].req = None
    out, s = sign_in(w, a, "L", landing=("team", "TX"))
    c("sign-in through q", out, "full")
    c("first factor through q", enrol(w, a, None, ["L"], "T"), False)
    c("unlink Google through q", unlink(w, a, s, ["L"], "G"), False)


@scenario("W28")
def w28(c):
    """The bootstrap reconcile writes the declared secret untainted; a drift, the same declared password installed
    again over its mailbox's reset, the verifier an aligned boot recorded verifying it, keeps the factors, which
    protect the account; an aligned restart writes no credential."""
    w = world()
    w.declared_secret = "declared-1"
    a = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    a.creds["P"].secret = "declared-1"
    bootstrap_reconcile(w, a)
    email_reset(w, a)
    c("recovery_pending", recovery_pending(w, a), True)
    bootstrap_reconcile(w, a)
    c("declared password untainted", a.creds["P"].anchors, A())
    c("recovery_pending ended", recovery_pending(w, a), False)
    c("factor kept; protected", ("T" in a.creds, protected(w, a)), (True, True))
    v = a.creds["P"].version
    bootstrap_reconcile(w, a)
    c("aligned restart writes nothing", a.creds["P"].version, v)


@scenario("W29")
def w29(c):
    """A status-only change moves no anchor; the rotation keeps the proven password's."""
    w = world()
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    email_reset(w, a)
    status_flip(w, a, "pending_password_change")
    c("anchors unchanged", a.creds["P"].anchors, A(MAIL))
    forced_rotation(w, a)
    c("rotated password keeps mail", a.creds["P"].anchors, A(MAIL))
    c("recovery_pending stays", recovery_pending(w, a), True)


@scenario("W30")
def w30(c):
    """A held factor is always asked; on_risk skips it only for a primary that counts at
    the account level and no risk signal."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    c("password alone", sign_in(w, a, "P")[0], "challenge")
    c("password and factor", sign_in(w, a, "P", "T")[0], "full")
    c("on_risk, no signal", sign_in(w, a, "P", on_risk=True)[0], "full")
    c("on_risk, a signal", sign_in(w, a, "P", on_risk=True, risk=True)[0], "challenge")
    first_sign_in_creates(w, a, "L", "q")
    c("on_risk, a provider that does not hold the account", sign_in(w, a, "L", on_risk=True)[0],
      "challenge")


@scenario("W31")
def w31(c):
    """SSO-only account in an org that requires nothing."""
    w = world()
    a = Account(["TL"])
    first_sign_in_creates(w, a, "L", "q")
    enrol(w, a, None, ["L"], "T")
    out, s = sign_in(w, a, "L", "T", landing=("team", "TL"))
    c("org L", out, "full")
    c("credentials step-up in org L", step_up(w, a, s, ["T"], "credentials", ("team", "TL"))[0], True)


@scenario("W32")
def w32(c):
    """SSO-only account of org X in strict org Y."""
    w = world()
    a = Account(["TY", "TX"])
    first_sign_in_creates(w, a, "L", "q")
    enrol(w, a, None, ["L"], "T")
    c("org Y", sign_in(w, a, "L", "T", landing=("team", "TY"))[0], "restricted")
    out, s = sign_in(w, a, "L", "T", landing=("account",))
    c("account level", out, "full")
    c("org X", use(w, a, s, ("team", "TX")), "full")


@scenario("W33")
def w33(c):
    """A flagged provider that does not hold the account does not answer the held-factor
    challenge."""
    w = world()
    a = Account(["TL", "TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    first_sign_in_creates(w, a, "L", "p")
    c("provider alone", sign_in(w, a, "L", landing=("team", "TL"))[0], "challenge")
    c("provider and factor", sign_in(w, a, "L", "T", landing=("team", "TL"))[0], "full")
    b = Account(["TL", "TX"])
    first_sign_in_creates(w, b, "L", "p")
    enrol(w, b, None, ["L"], "T")
    c("provider that holds the account, alone", sign_in(w, b, "L", landing=("team", "TL"))[0], "full")


@scenario("W34")
def w34(c):
    """A requirement before its deadline restricts nothing."""
    w = world()
    w.orgs["Y"].req = Req(deadline_passed=False, org="Y")
    a = Account(["TY"]).add(Cred("P", "password"))
    c("org Y in its grace", sign_in(w, a, "P")[0], "full")


@scenario("W35")
def w35(c):
    """Renewal lands on the default team another lineage moved."""
    w = world()
    a = Account(["TL", "TY"]).add(Cred("P", "password"))
    out, s = sign_in(w, a, "P", landing=("team", "TL"))
    c("opened in org L", out, "full")
    a.default_team = "TY"
    c("refresh lands in org Y", refresh(w, a, s, ("team", "TL")), "restricted")


@scenario("W36")
def w36(c):
    """The email OTP never pairs with a mail proof, and never counts for the platform."""
    w = world()
    w.orgs["Y"].email_otp, w.orgs["Y"].req = True, Req("aal1", org="Y")
    a = Account(["TY"]).add(Cred("P", "password", [MAIL]), Cred("E", "email_otp", [MAIL], cls="symmetric"))
    first_sign_in_creates(w, a, "G", "google")
    lineage = [Proof(a.creds["P"]), Proof(a.creds["E"]), Proof(a.creds["G"])]
    c("Google and email OTP beside a mailed password",
      meets(w, a, w.orgs["Y"].req, ("org", "Y"), lineage), False)
    c("Google and email OTP alone", meets(w, a, w.orgs["Y"].req, ("org", "Y"), lineage[1:]), True)
    sa = Account(["TY"], super_admin=True).add(Cred("P", "password"),
                                               Cred("E", "email_otp", [MAIL], cls="symmetric"))
    w.super_admin_req = Req("aal1")
    c("password and email OTP, platform action", sign_in(w, sa, "P", "E", landing=("platform",))[0],
      "restricted")


@scenario("W37")
def w37(c):
    """An account that holds only recovery codes still has to enrol a second factor."""
    w = world()
    a = Account(["TX"]).add(Cred("P", "password"), Cred("R", "recovery", cls="symmetric"))
    c("password and a code in org X", sign_in(w, a, "P", "R")[0], "restricted")
    c("enrolment proven by a code", enrol(w, a, None, ["R"], "T"), True)
    c("password and the new factor", sign_in(w, a, "P", "T")[0], "full")


@scenario("W38")
def w38(c):
    """A class withdrawn without being named broken: inside the withdrawal's hold its factor is
    asked, counts for the requirements it met before, and proves its replacement; after the hold
    date it proves nothing and the account reaches the restricted credential."""
    w = world()
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric_legacy"))
    b = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric_legacy"))
    withdraw(w, "symmetric_legacy", broken=False)
    c("password alone", sign_in(w, a, "P")[0], "challenge")
    c("password and the withdrawn factor, in its hold", sign_in(w, a, "P", "T")[0], "full")
    c("enrolment proven by it", enrol(w, a, None, ["T"], "T2"), True)
    c("the replacement untainted", a.creds["T2"].anchors, A())
    w.enrol_grace["symmetric_legacy"] = False
    c("after its hold, password and it", sign_in(w, b, "P", "T")[0], "restricted")
    c("enrolment proven by it after its hold", enrol(w, b, None, ["T"], "T2"), False)
    c("the account that replaced it", sign_in(w, a, "P", "T2")[0], "full")


@scenario("W39")
def w39(c):
    """A requirement the platform sets for an org role is judged under the platform's trust
    where the account holds that role, and under the account level's at the account level."""
    w = world()
    w.orgs["X"].req = None
    w.platform_member_req = Req()
    a = Account(["TX"])
    first_sign_in_creates(w, a, "L", "q")
    enrol(w, a, None, ["L"], "T")
    c("SSO-only through q in org X", sign_in(w, a, "L", "T")[0], "restricted")
    out, s = sign_in(w, a, "L", "T", landing=("account",))
    c("the same at the account level", out, "full")
    w.platform_member_req, w.orgs["X"].req = None, Req(org="X")
    c("the same requirement set by org X", sign_in(w, a, "L", "T")[0], "full")


@scenario("W40")
def w40(c):
    """The mailbox and flagged p cannot launder an SSO-only member: p's controller
    cannot unlink p through p, the account stays protected, the mailbox gets nothing."""
    w = world()
    v = Account(["TX", "TY"])
    first_sign_in_creates(w, v, "L", "p")
    email_reset(w, v)
    out, s = sign_in(w, v, "L", landing=("account",))
    c("p alone at the account level", out, "full")
    c("unlink p through p", unlink(w, v, s, ["L"], "L"), False)
    c("still protected", protected(w, v), True)
    email_reset(w, v)
    c("second reset anchored mail", v.creds["P"].anchors, A(MAIL))
    c("account level after it", trust(w, v, ("account",)), A(org_anchor("X", "p")))
    c("p alone at the account level after it", sign_in(w, v, "L", landing=("account",))[0], "full")
    c("first factor on it", enrol(w, v, None, ["P"], "T"), False)
    c("org Y through the mailed password", sign_in(w, v, "P", landing=("team", "TY"))[0], "challenge")
    w2 = world()
    w2.super_admin_req = Req(deadline_passed=False)
    sa = Account(["TX"], super_admin=True)
    first_sign_in_creates(w2, sa, "L", "p")
    email_reset(w2, sa)
    _, s2 = sign_in(w2, sa, "L", landing=("account",))
    unlink(w2, sa, s2, ["L"], "L")
    email_reset(w2, sa)
    enrol(w2, sa, None, ["P"], "T")
    w2.super_admin_req = Req()
    c("super-admin variant, platform action", sign_in(w2, sa, "P", landing=("platform",))[0], "challenge")


@scenario("W41")
def w41(c):
    """A Google link written in p's session carries p's anchor, so it cannot unlink p."""
    w = world()
    v = Account(["TX", "TY"])
    first_sign_in_creates(w, v, "L", "p")
    out, s = sign_in(w, v, "L", landing=("account",))
    c("link Google in p's session", write_in_session(w, v, s, ["L"], "account_security", ("account",),
                                                     "G", "link", provider="google"), True)
    c("Google link anchors", v.creds["G"].anchors, A(org_anchor("X", "p")))
    _, sg = sign_in(w, v, "G", landing=("account",))
    c("unlink p through the Google link", unlink(w, v, sg, ["G"], "L"), False)
    email_reset(w, v)
    c("email reset", v.creds["P"].anchors, A(MAIL))


@scenario("W42")
def w42(c):
    """Sticky protection: p's flag turned off by an owner signing in through q leaves the
    accounts it protected protected; turned off by a super-admin's untainted proofs, it ends their
    protection."""
    w = world()
    v = Account(["TX"])
    first_sign_in_creates(w, v, "L", "p")
    oq = Account(["TX"])
    first_sign_in_creates(w, oq, "L", "q")
    enrol(w, oq, None, ["L"], "T")
    _, so = sign_in(w, oq, "L", "T")
    c("flag p off through q", set_flag(w, oq, so, ["T"], "p", on=False), True)
    c("v still protected", protected(w, v), True)
    email_reset(w, v)
    c("v's reset anchored mail", v.creds["P"].anchors, A(MAIL))
    w2 = world()
    v2 = Account(["TX"])
    first_sign_in_creates(w2, v2, "L", "p")
    u = Account(["TX"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    u.role_annotated = True   # ending another account's only protection is a super-admin's act
    _, su = sign_in(w2, u, "P", "T")
    c("flag p off with untainted proofs", set_flag(w2, u, su, ["T"], "p", on=False), True)
    c("v2 no longer protected", protected(w2, v2), False)
    email_reset(w2, v2)
    c("v2's reset untainted", v2.creds["P"].anchors, A())


@scenario("W43")
def w43(c):
    """Sticky protection: the last recovery code consumed by a sign-in through q leaves the
    account protected; an untainted account_security act ends it."""
    w = world()
    a = Account(["TX"])
    first_sign_in_creates(w, a, "L", "q")
    a.add(Cred("R", "recovery", [org_anchor("X", "q")], cls="symmetric", codes=1))
    out, _ = sign_in(w, a, "L", "R")
    c("the last code consumed", "R" in a.creds, False)
    c("still protected", protected(w, a), True)
    email_reset(w, a)
    c("reset anchored mail", a.creds["P"].anchors, A(MAIL))
    b = Account(["TL"]).add(Cred("P", "password"), Cred("R", "recovery", cls="symmetric", codes=1))
    b.sticky = True
    b.creds.pop("R")
    _, sb = sign_in(w, b, "P", landing=("account",))
    c("untainted account_security act", step_up(w, b, sb, ["P"], "account_security", ("account",))[0], True)
    c("protection ended", protected(w, b), False)


@scenario("W44")
def w44(c):
    """Re-pointing q is an ordinary step-up that turns its flag off and voids
    required_amr; the new issuer's token alone no longer passes the held-factor challenge."""
    w = world()
    w.providers["q"].flag()
    o1 = Account(["TX"])
    first_sign_in_creates(w, o1, "L", "p")
    enrol(w, o1, None, ["L"], "T")
    _, s1 = sign_in(w, o1, "L", "T")
    o2 = Account(["TX", "TL"])
    first_sign_in_creates(w, o2, "L", "q")
    enrol(w, o2, None, ["L"], "T2")
    c("o1 re-points q", edit_issuer(w, o1, s1, ["T"], "q", "https://idp.attacker.example"), True)
    c("q unflagged, required_amr void", (w.providers["q"].flagged, w.providers["q"].required_amr), (False, ()))
    c("o2 through the new issuer alone", sign_in(w, o2, "L", landing=("account",))[0], "challenge")
    c("o1 flags q back", change_provider(w, o1, s1, ["T"], "q", widens=True), False)


@scenario("W45")
def w45(c):
    """A role grant carries the anchors that authorized it, so an untainted invitee of
    a p-only owner neither widens a provider nor changes p."""
    w = world()
    o1 = Account(["TX"])
    first_sign_in_creates(w, o1, "L", "p")
    enrol(w, o1, None, ["L"], "T")
    _, s1 = sign_in(w, o1, "L", "T")
    n = Account([])
    c("o1 invites n as an admin", invite(w, o1, s1, [], ("team", "TX"), n, role="admin"), True)
    c("n's grant anchors", n.role_anchors.get("X"), A(org_anchor("X", "p")))
    enrol(w, n, None, ["P"], "T")
    _, sn = sign_in(w, n, "P", "T")
    c("n flags q", change_provider(w, n, sn, ["T"], "q", widens=True), False)
    c("n changes p", change_provider(w, n, sn, ["T"], "p"), False)
    c("n changes q", change_provider(w, n, sn, ["T"], "q"), True)
    m = Account([])
    invite(w, n, sn, [], ("team", "TX"), m)
    c("m, invited by n with untainted proofs, inherits n's grant", m.role_anchors.get("X"),
      A(org_anchor("X", "p")))


@scenario("W46")
def w46(c):
    """A platform step-up counts proofs at the platform only."""
    for label, req in (("in the grace", Req(deadline_passed=False)), ("optional", None)):
        w = world()
        w.super_admin_req = req
        sa = Account(["TX"], super_admin=True)
        first_sign_in_creates(w, sa, "L", "q")
        enrol(w, sa, None, ["L"], "T")
        out, s = sign_in(w, sa, "L", "T", landing=("platform",))
        c("[%s] platform landing" % label, out, "full")
        c("[%s] platform step-up through q" % label, step_up(w, sa, s, ["T"], "platform", ("platform",))[0], False)


@scenario("W47")
def w47(c):
    """On a protected account, a mailed primary completes only beside a held factor, a
    code or another primary that counts at the account level."""
    w = world()
    a = Account(["TL"]).add(Cred("PK", "passkey", cls="interim"))
    email_reset(w, a)
    c("mailed password alone, account level", sign_in(w, a, "P", landing=("account",))[0], "challenge")
    c("mailed password alone, org L", sign_in(w, a, "P", landing=("team", "TL"))[0], "challenge")
    c("mailed password and the passkey", sign_in(w, a, "P", "PK", landing=("team", "TL"))[0], "full")
    b = Account(["TL"])
    first_sign_in_creates(w, b, "L", "p")
    w.providers["p"].flagged = True
    b.creds.pop("L")
    b.sticky = True
    email_reset(w, b)
    out, sb = sign_in(w, b, "P", landing=("team", "TL"))
    c("nothing cleaner held", out, "restricted")
    c("its next request", use(w, b, sb, ("team", "TL")), "restricted")


@scenario("W48")
def w48(c):
    """An enrolled account with no held factor and no code is restricted at every
    request: its open session, its refresh, its token."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric_legacy"))
    out, s = sign_in(w, a, "P", "T", landing=("team", "TL"))
    c("full session opened in org L", out, "full")
    tok = PAT(s, "TL")
    withdraw(w, "symmetric_legacy", broken=True)
    c("a new sign-in", sign_in(w, a, "P", "T", landing=("team", "TL"))[0], "restricted")
    c("the open session", use(w, a, s, ("team", "TL")), "restricted")
    c("its refresh", refresh(w, a, s, ("team", "TL")), "restricted")
    c("its token", pat_use(w, a, tok), "refused")


@scenario("W49")
def w49(c):
    """The offline reset writes a temporary password with no anchor, so a super-admin
    whose password the mailbox reset enrols again."""
    w = world()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    email_reset(w, sa)
    c("mailed password", sa.creds["P"].anchors, A(MAIL))
    offline_reset(w, sa)
    c("temporary password untainted", (sa.creds["P"].anchors, sa.status), (A(), "pending_password_change"))
    forced_rotation(w, sa)
    c("enrolment", enrol(w, sa, None, ["P"], "T2"), True)
    c("platform action", sign_in(w, sa, "P", "T2", landing=("platform",))[0], "full")


@scenario("W50")
def w50(c):
    """A passkey whose class is withdrawn without being named broken proves its
    replacement while held."""
    w = world()
    a = Account(["TX"]).add(Cred("PK", "passkey", cls="interim"))
    withdraw(w, "interim", broken=False)
    out, s = sign_in(w, a, "PK")
    c("sign-in in the hold", out, "full")
    c("replacement proven by the passkey", enrol(w, a, None, ["PK"], "PK2", kind="passkey", cls="pq"), True)
    email_reset(w, a)
    c("the mailed password proves none", enrol(w, a, None, ["P"], "PK3", kind="passkey", cls="pq"), False)


@scenario("W51")
def w51(c):
    """Where the org allows the email OTP, the mailbox is held: the gate asks for it."""
    w = world()
    w.orgs["Y"].email_otp, w.orgs["Y"].req = True, Req("aal1", org="Y")
    a = Account(["TY"]).add(Cred("P", "password"))
    c("password alone in org Y", sign_in(w, a, "P")[0], "challenge")


@scenario("W52")
def w52(c):
    """Inside a withdrawal's hold the account still meets the level with its held factor, so the
    level binds: a token without proof stays refused and the held factor still counts."""
    w = world()
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric_legacy"))
    old = PAT([Proof(a.creds["P"])], "TX")
    c("token without proof, before", pat_use(w, a, old), "refused")
    withdraw(w, "symmetric_legacy", broken=False)
    c("token without proof, in the hold", pat_use(w, a, old), "refused")
    c("password and the withdrawn factor, in the hold", sign_in(w, a, "P", "T")[0], "full")
    w.enrol_grace["symmetric_legacy"] = False
    c("token without proof, after", pat_use(w, a, old), "refused")
    c("password and the withdrawn factor, after", sign_in(w, a, "P", "T")[0], "restricted")


@scenario("W53")
def w53(c):
    """A lowered requirement, the level's own policy edit, is the one in force now, and the account
    meeting it is bound by it at once."""
    w = world()
    w.orgs["X"].req = Req("phishing_resistant", org="X")
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    c("TOTP under a phishing-resistant requirement", sign_in(w, a, "P", "T")[0], "restricted")
    lower(w, w.orgs["X"], "req", "aal2")
    c("after lowering to aal2", sign_in(w, a, "P", "T")[0], "full")


@scenario("W54")
def w54(c):
    """The hold of a withdrawal not named broken runs until its hold date, armed or not: before
    arming the withdrawn factor is held; armed, inside the hold it is held and proves an enrolment;
    after the hold date it is neither."""
    w = world()
    w.armed, w.step_up_armed = False, False
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric_legacy"))
    withdraw(w, "symmetric_legacy", broken=False)
    c("before arming, the withdrawn factor is held", sign_in(w, a, "P", "T")[0], "full")
    w2 = world()
    b = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric_legacy"))
    withdraw(w2, "symmetric_legacy", broken=False)
    c("armed, inside the hold: held; an enrolment proven by it",
      (held(w2, b, b.creds["T"]), enrol(w2, b, None, ["T"], "T2")), (True, True))
    d = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric_legacy"))
    w2.enrol_grace["symmetric_legacy"] = False
    c("after the hold date: held; an enrolment proven by it",
      (held(w2, d, d.creds["T"]), enrol(w2, d, None, ["T"], "T2")), (False, False))


@scenario("W55")
def w55(c):
    """A factor of a class withdrawn as broken, and codes: no held second factor, so the codes
    stand for nothing (Rule 8) and the sign-in is restricted, as section 4 says."""
    w = world()
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "webauthn", cls="interim"),
                            Cred("R", "recovery", cls="symmetric"))
    withdraw(w, "interim", broken=True)
    c("password and a code in org X", sign_in(w, a, "P", "R")[0], "restricted")
    c("enrolment proven by a code", enrol(w, a, None, ["R"], "T2"), True)
    c("password and the replacement", sign_in(w, a, "P", "T2")[0], "full")


@scenario("W56")
def w56(c):
    """A provider proof with no asserted authentication time serves the sign-in it opens and
    the first enrolment in that session only; with Google's auth_time enabled it is fresh."""
    w = world()
    a = Account(["TL"])
    first_sign_in_creates(w, a, "G", "google")
    out, s = sign_in(w, a, "G", landing=("team", "TL"))
    c("Google sign-in in org L", out, "full")
    c("credentials step-up through Google", step_up(w, a, s, ["G"], "credentials", ("team", "TL"))[0], False)
    c("members, no maximum age", step_up(w, a, s, [], "members", ("team", "TL"))[0], True)
    gh = Account(["TL"])
    first_sign_in_creates(w, gh, "H", "github")
    _, sh = sign_in(w, gh, "H", landing=("account",))
    c("GitHub: first enrolment in its session", enrol(w, gh, sh, [], "T"), True)
    w.providers["google"].auth_time = True
    _, s2 = sign_in(w, a, "G", landing=("team", "TL"))
    c("auth_time enabled: credentials step-up", step_up(w, a, s2, ["G"], "credentials", ("team", "TL"))[0], True)


@scenario("W57")
def w57(c):
    """Sign out everywhere: never through a token; an account_security act when it would
    remove a link a session wrote, counting no proof made through that link's provider."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T", landing=("account",))
    write_in_session(w, a, s, ["T"], "account_security", ("account",), "G", "link", provider="google")
    c("through a token", sign_out_everywhere(w, a, s, [], by_pat=True), False)
    c("the link stays", "G" in a.creds, True)
    _, sg = sign_in(w, a, "G", "T", landing=("account",))
    c("through Google and a stale factor proof", sign_out_everywhere(w, a, [q for q in sg if q.kind == "link"], ["G"]), False)
    _, s3 = sign_in(w, a, "P", "T", landing=("account",))
    c("with the held factor", sign_out_everywhere(w, a, s3, ["T"]), True)
    c("the session-written link removed", "G" in a.creds, False)
    b = Account(["TL"]).add(Cred("P", "password"))
    _, sb = sign_in(w, b, "P", landing=("account",))
    c("no session-written link: access only", sign_out_everywhere(w, b, sb, []), True)


@scenario("W58")
def w58(c):
    """A step-up moves the links its lineage wrote to the new lineage; a lineage a step-up
    retired removes nothing when reused; a reused lineage still removes its own links."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T", landing=("account",))
    write_in_session(w, a, s, [], "account_security", ("account",), "G", "link", provider="google")
    old = a.creds["G"].lineage
    ok, s2, _ = step_up(w, a, s, ["T"], "credentials", ("team", "TL"))
    c("the link moved to the new lineage", a.creds["G"].lineage != old and a.creds["G"].lineage == s2[-1].lineage, True)
    a.add(Cred("G2", "link", provider="google", lineage=old))
    c("reuse of the retired lineage removes nothing", reuse(w, a, old), 0)
    c("both links stay", ("G" in a.creds, "G2" in a.creds), (True, True))
    c("reuse of the live lineage removes its links", reuse(w, a, a.creds["G"].lineage), 1)


@scenario("W59")
def w59(c):
    """A step-up checks the category's minimum level."""
    w = world()
    w.cat_min_level["credentials"] = "phishing_resistant"
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                            Cred("K", "webauthn", cls="interim"))
    _, s = sign_in(w, a, "P", "T", landing=("team", "TL"))
    c("TOTP under a phishing-resistant category", step_up(w, a, s, ["T"], "credentials", ("team", "TL"))[0], False)
    c("WebAuthn", step_up(w, a, s, ["K"], "credentials", ("team", "TL"))[0], True)


@scenario("W60")
def w60(c):
    """The account level resolves the platform policy: a requirement it imports brings its
    minimum level only, not the org's classes."""
    w = world()
    w.orgs["Y"].refused_classes = {"symmetric_legacy"}
    a = Account(["TY"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric_legacy"))
    c("org Y", sign_in(w, a, "P", "T", landing=("team", "TY"))[0], "restricted")
    _, s = sign_in(w, a, "P", "T", landing=("account",))
    c("account level", s is not None, True)
    c("an account_security step-up there on the SHA-1 TOTP",
      step_up(w, a, s, ["T"], "account_security", ("account",))[0], True)


@scenario("W61")
def w61(c):
    """Before arming: no step-up category asks anything, so a token reaches what it reaches
    today; idp_satisfies_mfa stands for nothing."""
    w = world()
    w.armed, w.step_up_armed = False, False
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T")
    tok = PAT(s, "TX")
    c("token, credentials category", pat_use(w, a, tok, "credentials"), "allowed")
    b = Account(["TX"])
    first_sign_in_creates(w, b, "L", "p")
    enrol(w, b, None, ["L"], "T")
    c("flagged provider alone, enrolled account", sign_in(w, b, "L")[0], "challenge")


@scenario("W62")
def w62(c):
    """Editing an org's mfa_policies is a sign_in_config act: a token never reaches it."""
    w = world()
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T")
    tok = PAT(s, "TX")
    c("token edits org X's policy", pat_use(w, a, tok, policy_edit_category()), "refused")


@scenario("W63")
def w63(c):
    """Only the proofs a step-up itself verifies re-anchor: a proof the session already holds
    re-anchors nothing."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T", landing=("account",))
    auto_link(w, a, "G", "google")
    step_up(w, a, s, ["G"], "members", ("account",))
    c("the auto-link keeps mail", a.creds["G"].anchors, A(MAIL))


@scenario("W64")
def w64(c):
    """A mailed reset never widens the account level: the mailed password stands there for
    the password it replaced, so an org's provider gains nothing from the mailbox."""
    w = world()
    a = Account(["TX", "TL"])
    register(w, a)
    enrol(w, a, None, ["P"], "T")
    _, s = sign_in(w, a, "P", "T", landing=("account",))
    write_in_session(w, a, s, ["T"], "account_security", ("account",), "L", "link", provider="p")
    email_reset(w, a)
    c("account-level trust after the reset", trust(w, a, ("account",)), A())
    c("flagged p alone, org L", sign_in(w, a, "L", landing=("team", "TL"))[0], "challenge")
    b = Account(["TL"])
    register(w, b)
    enrol(w, b, None, ["P"], "T")
    _, sb = sign_in(w, b, "P", "T", landing=("account",))
    write_in_session(w, b, sb, ["T"], "account_security", ("account",), "L", "link", provider="q")
    email_reset(w, b)
    c("q alone under on_risk, no signal", sign_in(w, b, "L", landing=("team", "TL"), on_risk=True)[0],
      "challenge")
    d = Account(["TL"])
    register(w, d)
    _, sd = sign_in(w, d, "P", landing=("account",))
    write_in_session(w, d, sd, ["P"], "account_security", ("account",), "L", "link", provider="p")
    email_reset(w, d)
    _, sl = sign_in(w, d, "L", landing=("team", "TL"))
    c("unenrolled, flagged p: enrolment through p", enrol(w, d, sl, ["L"], "T"), False)


@scenario("W65")
def w65(c):
    """A sticky protection ends only by the account's own untainted account_security
    step-up or an administrator's reset, not by an org owner's untainted act that took nothing."""
    for how in ("re-point", "flag off"):
        w = world()
        v = Account(["TX", "TY"])
        first_sign_in_creates(w, v, "L", "q")
        v.add(Cred("R", "recovery", [org_anchor("X", "q")], cls="symmetric", codes=1))
        sign_in(w, v, "L", "R", landing=("team", "TX"))
        u = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
        _, su = sign_in(w, u, "P", "T")
        if how == "re-point":
            edit_provider(w, u, su, ["T"], "q")
        else:
            set_flag(w, u, su, ["T"], "q", on=False)
        c("[%s] still protected" % how, protected(w, v), True)
        email_reset(w, v)
        c("[%s] the reset" % how, v.creds["P"].anchors, A(MAIL))


@scenario("W66")
def w66(c):
    """A tainted act that takes a source of protection marks the account even while another
    source remains, so the untainted act that later takes the last one, a super-admin's, does not
    end it."""
    w = world()
    v = Account(["TX", "TY"])
    first_sign_in_creates(w, v, "L", "p")
    enrol(w, v, None, ["L"], "T")
    del v.creds["RB"]   # its codes all consumed
    _, s = sign_in(w, v, "L", landing=("account",))
    c("the factor removed through p", remove_factor(w, v, s, ["L"], "T"), True)
    u = Account(["TX"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    u.role_annotated = True   # the re-point would end v's only remaining source: a super-admin's act
    _, su = sign_in(w, u, "P", "T")
    edit_provider(w, u, su, ["T"], "p")
    c("still protected after an untainted re-point", protected(w, v), True)
    email_reset(w, v)
    c("the reset", v.creds["P"].anchors, A(MAIL))


@scenario("W67")
def w67(c):
    """A reuse revocation, which no proof authorizes, never ends a protection."""
    w = world()
    a = Account(["TL"])
    register(w, a)
    _, s = sign_in(w, a, "P", landing=("account",))
    write_in_session(w, a, s, ["P"], "account_security", ("account",), "L", "link", provider="p")
    c("the link removed by a reuse of its lineage", reuse(w, a, a.creds["L"].lineage), 1)
    c("still protected", protected(w, a), True)
    email_reset(w, a)
    c("the reset", a.creds["P"].anchors, A(MAIL))
    b = Account(["TL"])
    register(w, b)
    _, sb = sign_in(w, b, "P", landing=("account",))
    write_in_session(w, b, sb, ["P"], "account_security", ("account",), "L", "link", provider="p")
    c("a reuse of a session row written before lineages: links removed", reuse(w, b, None), 1)
    c("then: protected, its sessions", (protected(w, b), revoked(b, sb)), (True, True))


@scenario("W68")
def w68(c):
    """A link that carries mail protects nothing; re-anchored beside the password, it does."""
    w = world()
    a = Account(["TX"])
    register(w, a)
    auto_link(w, a, "L", "p")
    w.accounts.append(a)
    c("protected by the auto-link", protected(w, a), False)
    email_reset(w, a)
    c("the owner's reset", a.creds["P"].anchors, A())
    c("enrolment on it", enrol(w, a, None, ["P"], "T"), True)
    c("org X", sign_in(w, a, "P", "T")[0], "full")
    b = Account(["TX"])
    register(w, b)
    auto_link(w, b, "L", "p")
    sign_in(w, b, "P", "L")
    c("re-anchored beside the password, the link protects", (b.creds["L"].anchors, protected(w, b)),
      (A(org_anchor("X", "p")), True))


@scenario("W69")
def w69(c):
    """A role change never sheds the changed grant's anchors, and a provisioned grant
    carries its provider's: an untainted owner's role change cleans neither."""
    w = world()
    o1 = Account(["TX"])
    first_sign_in_creates(w, o1, "L", "p")
    enrol(w, o1, None, ["L"], "T")
    _, s1 = sign_in(w, o1, "L", "T")
    n = Account([])
    invite(w, o1, s1, [], ("team", "TX"), n)
    enrol(w, n, None, ["P"], "T")
    _, sn = sign_in(w, n, "P", "T")
    u = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, su = sign_in(w, u, "P", "T")
    c("an untainted owner changes n's role", role_change(w, u, su, [], ("team", "TX"), n), True)
    c("n then flags q", change_provider(w, n, sn, ["T"], "q", widens=True), False)
    c("n then re-points p", change_provider(w, n, sn, ["T"], "p"), False)
    k = Account(["TX"])
    first_sign_in_creates(w, k, "L", "q")
    email_reset(w, k)
    enrol(w, k, None, ["P"], "T")
    _, sk = sign_in(w, k, "P", "T")
    role_change(w, u, su, [], ("team", "TX"), k)
    c("an account q provisioned, promoted: flags q", change_provider(w, k, sk, ["T"], "q", widens=True), False)


@scenario("W70")
def w70(c):
    """Deleting flagged p through q leaves the accounts p alone protected, as a flag-off
    through q does (W42)."""
    w = world()
    v = Account(["TX", "TY"])
    first_sign_in_creates(w, v, "L", "p")
    oq = Account(["TX"])
    first_sign_in_creates(w, oq, "L", "q")
    enrol(w, oq, None, ["L"], "T")
    _, so = sign_in(w, oq, "L", "T")
    c("delete p through q", delete_provider(w, oq, so, ["T"], "p"), True)
    c("v still protected", protected(w, v), True)
    email_reset(w, v)
    c("v's reset", v.creds["P"].anchors, A(MAIL))


@scenario("W71")
def w71(c):
    """A request that takes a super-admin branch inside a handler lands on the platform and asks
    the gate there again: an SSO-only super-admin's proofs through q never act for it."""
    w = world()
    w.super_admin_req = Req(deadline_passed=False)
    sa = Account(["TX"], super_admin=True)
    first_sign_in_creates(w, sa, "L", "q")
    enrol(w, sa, None, ["L"], "T")
    out, s = sign_in(w, sa, "L", "T", landing=("team", "TX"))
    c("its session in org X", out, "full")
    c("the super-admin branch, through q", platform_branch(w, sa, s, ["T"]), False)
    u = Account(["TX"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, su = sign_in(w, u, "P", "T", landing=("team", "TX"))
    c("the same branch, untainted", platform_branch(w, u, su, ["T"]), True)


@scenario("W72")
def w72(c):
    """A withdrawal never cuts a running grace: org Z's deadline, set on day 100 when the account
    joined it failing it, stays day 107 through a withdrawal on day 101."""
    t = Timeline([("aal2", "symmetric")])
    t.join("org Y", TReq("Y", "aal2", setter="org Y"), 0)
    t.join("org Z", TReq("Z", "phishing_resistant", setter="org Z"), 100)
    c("org Z's deadline, joined on day 100", t.deadline_of("org Z"), 107)
    t.withdraw("symmetric_legacy", 101)
    c("after the withdrawal: org Z's deadline", t.deadline_of("org Z"), 107)
    c("org Z on days 101, 106, 107", [t.outcome("org Z", d) for d in (101, 106, 107)],
      ["grace", "grace", "restricted"])


@scenario("W73")
def w73(c):
    """A raise during a withdrawal's hold, the account holding codes beside its SHA-1 TOTP: it met
    org X until the raise, its withdrawn factor held, so the raise gives it the grace from then,
    day 59; the hold date, day 57, takes what it still met and restricts it at once, the level's
    deadline staying."""
    t = Timeline([("aal2", "symmetric_legacy")])
    t.join("org X", TReq("X", "aal2", setter="org X"), 0)
    t.withdraw("symmetric_legacy", 50)
    c("day 51, inside the hold", t.outcome("org X", 51), "full")
    t.set("org X", TReq("X'", "phishing_resistant", setter="org X"), 52)
    c("days 52 and 56", [t.outcome("org X", d) for d in (52, 56)], ["grace", "grace"])
    c("day 57, the hold date: the outcome; the level's deadline", (t.outcome("org X", 57), t.deadline_of("org X")),
      ("restricted", 59))


@scenario("W74")
def w74(c):
    """A raise while two new members are in their grace keeps each member's deadline: a level's
    deadline stands while the account fails the level."""
    a = Timeline([("phishing_resistant", "interim")])
    a.join("org Y", TReq("Y", "aal2", setter="org Y"), 0)
    a.join("org Z", TReq("Z", "aal2", refused={"interim"}, setter="org Z"), 100)
    a.set("org Z", TReq("Z'", "phishing_resistant", refused={"interim"}, setter="org Z"), 101)
    b = Timeline([])
    b.join("org Z", TReq("Z", "aal2", refused={"interim"}, setter="org Z"), 100)
    b.set("org Z", TReq("Z'", "phishing_resistant", refused={"interim"}, setter="org Z"), 101)
    c("member also in org Y: days 101, 106, 107", [a.outcome("org Z", d) for d in (101, 106, 107)],
      ["grace", "grace", "restricted"])
    c("member of org Z only: days 101, 106, 107", [b.outcome("org Z", d) for d in (101, 106, 107)],
      ["grace", "grace", "restricted"])


@scenario("W75")
def w75(c):
    """Each setting level has its own deadline: an account failing org Y since day 0 joins org Z on
    day 10 and gets org Z's own, day 17; a team under its own policy gets its own too, while a team
    whose requirement org Y sets shares org Y's. Within a setting level a promotion keeps the
    level's deadline: promoted owner on day 20 without having met the member requirement,
    restricted on day 21; having met it, the grace from the promotion."""
    t = Timeline([])
    t.join("org Y", TReq("Y", "aal2", setter="org Y"), 0)
    t.join("org Z", TReq("Z", "aal2", setter="org Z"), 10)
    c("org Z joined on day 10: its deadline; day 10", (t.deadline_of("org Z"), t.outcome("org Z", 10)), (17, "grace"))
    t.join("team T2", TReq("T2", "aal2", setter="team T2"), 10)
    t.join("team T3", TReq("T3", "aal2", setter="org Y"), 10)
    c("day 10: a team under its own policy; one whose requirement org Y sets",
      (t.outcome("team T2", 10), t.outcome("team T3", 10)), ("grace", "restricted"))
    m = Timeline([("aal2", "symmetric")])
    m.join("org X", TReq("X member", "aal2", setter="org X"), 0)
    m.set("org X", TReq("X owner", "phishing_resistant", setter="org X"), 20)
    c("an owner promoted after meeting the member requirement: day 21", m.outcome("org X", 21), "grace")
    n = Timeline([])
    n.join("org X", TReq("X member", "aal2", setter="org X"), 0)
    n.set("org X", TReq("X owner", "phishing_resistant", setter="org X"), 20)
    c("one promoted without having met it: day 21", n.outcome("org X", 21), "restricted")


@scenario("W76")
def w76(c):
    """Each slice arms by its own step: requirements armed, step-ups not, a token reaches a
    category with a maximum age, a token without proof is refused, the flag stands for nothing."""
    w = world()
    w.step_up_armed = False
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T")
    c("token with proof, credentials category", pat_use(w, a, PAT(s, "TX"), "credentials"), "allowed")
    c("token without proof", pat_use(w, a, PAT([Proof(a.creds["P"])], "TX")), "refused")
    b = Account(["TX"])
    first_sign_in_creates(w, b, "L", "p")
    enrol(w, b, None, ["L"], "T")
    c("flagged p alone, enrolled account", sign_in(w, b, "L")[0], "challenge")
    c("a token signs out everywhere", sign_out_everywhere(w, a, s, [], by_pat=True), True)


@scenario("W77")
def w77(c):
    """A deployment-level provider's flag, required_amr and reopened classes stand under the
    issuer, client and JWKS location they were set under: a boot that reads another voids them."""
    w = world()
    g = w.providers["oidc"]
    g.flagged, g.required_amr, g.asserted_amr = True, ("hwk", "pin"), ("hwk", "pin")
    g.set_under = g.configuration()
    w.reopened_sig["oidc"] = {("legacy", g.issuer)}
    c("a boot that reads the same", boot(w, "oidc"), "kept")
    c("a boot with another client", boot(w, "oidc", client="client-2"), "voided")
    c("flag, required_amr, reopen", (g.flagged, g.required_amr, "oidc" in w.reopened_sig), (False, (), False))


@scenario("W78")
def w78(c):
    """Google asserts amr only when asked and its setting is on, and signs RS256 on 2048 bits:
    its amr stands for the second factor only once the platform reopens legacy for it, and its swk,
    which Google documents without user verification, only beside pwd."""
    w = world()
    g = w.providers["oidc"]
    g.flagged, g.required_amr, g.asserted_amr = True, ("hwk", "pin"), ("hwk", "pin")
    a = Account(["TY"])
    first_sign_in_creates(w, a, "G", "oidc")
    c("Google alone in org Y, its required_amr pwd beside swk", sign_in(w, a, "G")[0], "restricted")
    w.reopened_sig["oidc"] = {("legacy", g.issuer)}
    c("after the platform reopens legacy for Google", sign_in(w, a, "G")[0], "full")
    g.required_amr = ("hwk",)
    c("its required_amr swk alone", sign_in(w, a, "G")[0], "restricted")


@scenario("W79")
def w79(c):
    """Enrolment keeps the category's maximum age, not its minimum level."""
    w = world()
    w.cat_min_level["account_security"] = "aal2"
    a = Account(["TY"])
    register(w, a)
    c("first enrolment proven by the password", enrol(w, a, None, ["P"], "T"), True)
    b = Account(["TY"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    admin_reset(w, b)
    forced_rotation(w, b)
    c("after an administrator's reset and the rotation", enrol(w, b, None, ["P"], "T2"), True)
    w.cat_min_level["account_security"] = "phishing_resistant"
    d = Account(["TY"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                            Cred("R", "recovery", cls="symmetric"))
    c("a WebAuthn proven by the TOTP", enrol(w, d, None, ["T"], "K", kind="webauthn", cls="interim"), True)
    c("one proven by a code", enrol(w, d, None, ["R"], "K2", kind="webauthn", cls="interim"), True)


@scenario("W80")
def w80(c):
    """A held passkey keeps the sign-in challenge armed, and answers it."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("PK", "passkey", cls="interim"))
    c("password alone, passkey held", sign_in(w, a, "P")[0], "challenge")
    c("password and the passkey", sign_in(w, a, "P", "PK")[0], "full")
    b = Account(["TL"]).add(Cred("PK", "passkey", cls="interim"), Cred("T", "totp", cls="symmetric_legacy"))
    withdraw(w, "symmetric_legacy", broken=True)
    c("passkey sign-in beside a factor withdrawn as broken", sign_in(w, b, "PK")[0], "full")


@scenario("W81")
def w81(c):
    """A code stands for the second factor only while a held second factor's class is accepted
    where the requirement is judged."""
    w = world()
    w.orgs["Y"].refused_classes = {"symmetric_legacy"}
    a = Account(["TY"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric_legacy"),
                            Cred("R", "recovery", cls="symmetric"))
    c("password and a code in org Y, which refuses SHA-1", sign_in(w, a, "P", "R")[0], "restricted")
    c("the same at the account level", sign_in(w, a, "P", "R", landing=("account",))[0], "full")


@scenario("W82")
def w82(c):
    """At the account level, category and enrolment fields are the strongest any of the
    account's orgs sets."""
    w = world()
    w.orgs["Y"].max_age["account_security"] = 5
    w.orgs["Y"].refused_classes = {"symmetric_legacy"}
    a = Account(["TY", "TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T", landing=("account",))
    for p in s:
        p.age = 10
    c("account_security with a 10-minute-old proof", step_up(w, a, s, [], "account_security", ("account",))[0], False)
    c("an SHA-1 TOTP enrolled at the account level", enrol(w, a, s, ["T"], "T1", cls="symmetric_legacy"), False)
    c("an SHA-512 TOTP", enrol(w, a, s, ["T"], "T2"), True)


@scenario("W83")
def w83(c):
    """The link flow's own undo, which no proof authorizes, never ends a protection."""
    w = world()
    a = Account(["TL"])
    register(w, a)
    _, s = sign_in(w, a, "P", landing=("account",))
    write_in_session(w, a, s, ["P"], "account_security", ("account",), "L", "link", provider="p")
    remove_flow_link(w, a, "L")
    c("still protected", protected(w, a), True)
    email_reset(w, a)
    c("the reset", a.creds["P"].anchors, A(MAIL))


@scenario("W84")
def w84(c):
    """An email reset revokes every session of the account."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T")
    email_reset(w, a)
    c("the open session", use(w, a, s, ("team", "TL")), "revoked")
    c("its refresh", refresh(w, a, s, ("team", "TL")), "revoked")


@scenario("W85")
def w85(c):
    """The GitHub-team gate grants member at most and records org:<id>/github: its grantee
    changes no provider of that org, since changing one asks an org admin."""
    w = world()
    a = Account([])
    first_sign_in_creates(w, a, "H", "github")
    github_team_grant(w, a, "X", "TX")
    _, s0 = sign_in(w, a, "H", landing=("account",))
    enrol(w, a, s0, [], "T")
    _, s = sign_in(w, a, "H", "T", landing=("team", "TX"))
    c("grant anchors", a.role_anchors.get("X"), A(org_anchor("X", "github")))
    c("its role", org_role(w, a, "X"), "member")
    c("it flags q", change_provider(w, a, s, ["T"], "q", widens=True), False)
    c("it changes q", change_provider(w, a, s, ["T"], "q"), False)


@scenario("W86")
def w86(c):
    """An SSO-only super-admin never enrolled is unprotected: its mailbox already held it, and the
    email reset gives it a factor that counts for the platform (W08's case)."""
    w = world()
    sa = Account(["TX"], super_admin=True)
    first_sign_in_creates(w, sa, "L", "q")
    c("its platform landing through q", sign_in(w, sa, "L", landing=("platform",))[0], "restricted")
    c("protected", protected(w, sa), False)
    email_reset(w, sa)
    c("the mailbox's reset", sa.creds["P"].anchors, A())
    c("enrolment proven by it", enrol(w, sa, None, ["P"], "T"), True)
    c("a platform action", sign_in(w, sa, "P", "T", landing=("platform",))[0], "full")


@scenario("W87")
def w87(c):
    """Deleting org X is a platform act that marks it for deletion; the nightly purge that removes
    its providers is an act no proof authorized: an account flagged p alone protected stays
    protected."""
    w = world()
    v = Account(["TX", "TY"])
    first_sign_in_creates(w, v, "L", "p")
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, sa, "P", "T", landing=("platform",))
    c("org X marked for deletion", delete_org(w, sa, s, ["T"], "X"), True)
    c("v while the deletion is pending", protected(w, v), True)
    c("the purge", purge_org(w, "X", s), True)
    c("v after the purge", protected(w, v), True)
    email_reset(w, v)
    c("v's reset", v.creds["P"].anchors, A(MAIL))


@scenario("W88")
def w88(c):
    """A provider's proof is aal1 unless its amr stands for the second factor (aal2): under a
    credentials minimum level of aal2, q's proof does not meet it, flagged p's does."""
    w = world()
    w.cat_min_level["credentials"] = "aal2"
    a = Account(["TX"])
    first_sign_in_creates(w, a, "L", "q")
    w.orgs["X"].req = None
    _, s = sign_in(w, a, "L", landing=("team", "TX"))
    c("q's proof", step_up(w, a, s, ["L"], "credentials", ("team", "TX"))[0], False)
    b = Account(["TX"])
    first_sign_in_creates(w, b, "L", "p")
    _, sb = sign_in(w, b, "L", landing=("team", "TX"))
    c("flagged p's proof", step_up(w, b, sb, ["L"], "credentials", ("team", "TX"))[0], True)


@scenario("W89")
def w89(c):
    """A p-only owner's untainted invitee, made an admin, carries org:X/p on its grant: turning
    flagged q off, re-pointing it or deleting it is a tainted act, and an account q alone
    protected stays protected."""
    for act in ("off", "repoint", "delete"):
        w = world()
        w.providers["q"].flag()
        o1 = Account(["TX"])
        first_sign_in_creates(w, o1, "L", "p")
        enrol(w, o1, None, ["L"], "T")
        _, s1 = sign_in(w, o1, "L")
        v = Account(["TX", "TY"])
        first_sign_in_creates(w, v, "Lq", "q")
        n = Account([])
        invite(w, o1, s1, [], ("team", "TX"), n, role="admin")
        enrol(w, n, None, ["P"], "T")
        _, sn = sign_in(w, n, "P", "T")
        if act == "off":
            ok = set_flag(w, n, sn, ["T"], "q", on=False)
        elif act == "repoint":
            ok = edit_issuer(w, n, sn, ["T"], "q", "https://idp.example/b")
        else:
            ok = delete_provider(w, n, sn, ["T"], "q")
        c(act + ": allowed", ok, True)
        c(act + ": v still protected", protected(w, v), True)
        email_reset(w, v)
        c(act + ": v's reset", v.creds["P"].anchors, A(MAIL))


@scenario("W90")
def w90(c):
    """A reuse revocation that removes the account's only untainted primary leaves the account
    level as it was, whatever step-up follows: flagged p alone is still challenged on the
    enrolled account."""
    w = world()
    a = Account(["TX", "TY"])
    first_sign_in_creates(w, a, "G0", "google")
    _, s0 = sign_in(w, a, "G0", landing=("account",))
    enrol(w, a, s0, [], "T")
    _, s = sign_in(w, a, "G0", "T", landing=("team", "TY"))
    write_in_session(w, a, s, ["T"], "account_security", ("account",), "Lp", "link", provider="p")
    _, s2 = sign_in(w, a, "G0", "T", landing=("team", "TY"))
    write_in_session(w, a, s2, ["T"], "account_security", ("account",), "GH", "link", provider="github")
    _, s3 = sign_in(w, a, "GH", "T", landing=("team", "TY"))
    unlink(w, a, s3, ["T"], "G0")
    c("p alone before", sign_in(w, a, "Lp", landing=("account",))[0], "challenge")
    reuse(w, a, a.creds["GH"].lineage)
    c("account level after the reuse", trust(w, a, ("account",)), A())
    c("p alone after the reuse", sign_in(w, a, "Lp", landing=("account",))[0], "challenge")
    _, so = sign_in(w, a, "Lp", "T", landing=("team", "TX"))
    c("the owner's step-up in org X on its held factor alone",
      step_up(w, a, so, ["T"], "credentials", ("team", "TX"))[0], True)
    c("p alone after it", sign_in(w, a, "Lp", landing=("account",))[0], "challenge")


@scenario("W91")
def w91(c):
    """A password changed, or a passwordless passkey enrolled, in a session opened through flagged
    p and the held factor records org:X/p (Rule 4) but counts at the account level for no more
    than that level trusted when it was written: p alone stays challenged, and a mailed reset
    after it stands for no more."""
    w = world()
    w.orgs["X"].req = None
    a = Account(["TX", "TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s0 = sign_in(w, a, "P", "T")
    write_in_session(w, a, s0, ["T"], "account_security", ("account",), "Lp", "link", provider="p")
    _, s1 = sign_in(w, a, "Lp", "T")
    c("password change in that session", write_in_session(w, a, s1, [], "account_security", ("account",),
                                                          "P", "password", reproof="P"), True)
    c("the new password's anchors (Rule 4)", a.creds["P"].anchors, A(org_anchor("X", "p")))
    c("account level unchanged", trust(w, a, ("account",)), A())
    c("p alone, enrolled account", sign_in(w, a, "Lp", landing=("account",))[0], "challenge")
    w2 = world()
    w2.orgs["X"].req = None
    b = Account(["TX", "TL"])
    first_sign_in_creates(w2, b, "G", "google")
    _, t0 = sign_in(w2, b, "G", landing=("account",))
    enrol(w2, b, t0, [], "T")
    _, t1 = sign_in(w2, b, "G", "T", landing=("team", "TL"))
    write_in_session(w2, b, t1, ["T"], "account_security", ("account",), "Lp", "link", provider="p")
    _, t2 = sign_in(w2, b, "Lp", "T", landing=("team", "TL"))
    enrol(w2, b, t2, [], "PK", kind="passkey", cls="interim")
    _, t3 = sign_in(w2, b, "G", "T", landing=("team", "TL"))
    unlink(w2, b, t3, ["T"], "G")
    email_reset(w, a)
    c("then a mailed reset: account level unchanged", trust(w, a, ("account",)), A())
    c("passkey variant: account level after Google's unlink", trust(w2, b, ("account",)), A())
    c("passkey variant: p alone", sign_in(w2, b, "Lp", landing=("account",))[0], "challenge")


@scenario("W92")
def w92(c):
    """A boot that voids a deployment-level provider's flag is an act no proof authorized: the
    accounts the flag alone protected stay protected."""
    w = world()
    w.accounts = []
    w.providers["oidc"].flag()
    a = Account(["TY"])
    first_sign_in_creates(w, a, "G", "oidc")
    c("boot under another client", boot(w, "oidc", client="client-2"), "voided")
    c("still protected", protected(w, a), True)
    email_reset(w, a)
    c("the mailbox's reset", a.creds["P"].anchors, A(MAIL))


@scenario("W93")
def w93(c):
    """A GitHub-team grantee an untainted owner promoted to admin keeps org:X/github on its grant:
    it widens no provider, and turning p's flag off leaves an account p alone protected
    protected."""
    w = world()
    w.accounts = []
    v = Account(["TX", "TY"])
    first_sign_in_creates(w, v, "Lp", "p")
    g = Account([])
    first_sign_in_creates(w, g, "G", "github")
    github_team_grant(w, g, "X", "TX")
    _, sg0 = sign_in(w, g, "G", landing=("account",))
    enrol(w, g, sg0, [], "T")
    _, sg = sign_in(w, g, "G", "T")
    u = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, su = sign_in(w, u, "P", "T")
    c("an untainted owner promotes it", role_change(w, u, su, ["T"], ("team", "TX"), g), True)
    c("its grant", g.role_anchors.get("X"), A(org_anchor("X", "github")))
    c("it flags q", change_provider(w, g, sg, ["T"], "q", widens=True), False)
    c("it turns p's flag off", set_flag(w, g, sg, ["T"], "p", on=False), True)
    c("an account p alone protected", protected(w, v), True)
    email_reset(w, v)
    c("its mailed reset", v.creds["P"].anchors, A(MAIL))


@scenario("W94")
def w94(c):
    """An account that holds a passkey, with no factor and no code, owes the passkey's proof, or
    another held factor's or a multi-factor proof, to every step-up and to an enrolment."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("PK", "passkey", cls="interim"))
    _, s = sign_in(w, a, "P", "PK", landing=("team", "TL"))
    for p in s:
        p.age = 30
    c("an account_security step-up on a fresh password",
      step_up(w, a, s, ["P"], "account_security", ("account",))[0], False)
    c("the passkey removed on a fresh password", remove_factor(w, a, s, ["P"], "PK"), False)
    c("a TOTP enrolled on a fresh password", enrol(w, a, s, ["P"], "EVIL"), False)
    c("the step-up on a fresh passkey proof",
      step_up(w, a, s, ["PK"], "account_security", ("account",))[0], True)
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("PK", "passkey", cls="interim"))
    _, ss = sign_in(w, sa, "P", "PK", landing=("platform",))
    for p in ss:
        p.age = 30
    c("a super-admin's platform step-up on a fresh password",
      step_up(w, sa, ss, ["P"], "platform", ("platform",))[0], False)


@scenario("W95")
def w95(c):
    """A level's deadline outlives a demotion and a departure: a role demoted and promoted again, or
    a scope left and joined again, on day 6 keeps the day-7 deadline, not a fresh one."""
    t = Timeline([])
    t.join("org Z", TReq("Z owner", "aal2", setter="org Z"), 0)
    t.set("org Z", TReq("Z member", None, setter="org Z"), 3)
    t.set("org Z", TReq("Z owner", "aal2", setter="org Z"), 6)
    c("demoted and promoted again on day 6: day 7", t.outcome("org Z", 7), "restricted")
    u = Timeline([])
    u.join("org Z", TReq("Z owner", "aal2", setter="org Z"), 0)
    u.leave("org Z")
    u.join("org Z", TReq("Z owner", "aal2", setter="org Z"), 6)
    c("removed and joined again on day 6: day 7", u.outcome("org Z", 7), "restricted")


@scenario("W96")
def w96(c):
    """Before either step, the account's acts on its own factors are account_security step-ups:
    a three-day-old bearer neither removes the factor nor enrols another, and a personal access
    token never removes a factor nor issues recovery codes."""
    w = world()
    w.armed, w.step_up_armed = False, False
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T", landing=("team", "TL"))
    tok = pat_mint(w, a, s, [], "TL")
    for p in s:
        p.age = 3 * 24 * 60
    c("the factor removed through the old bearer", remove_factor(w, a, s, [], "T"), False)
    c("a factor enrolled through it", enrol(w, a, s, [], "EVIL"), False)
    c("the factor removed through the token", remove_factor(w, a, tok.proofs, [], "T"), False)
    c("recovery codes issued through the token",
      write_in_session(w, a, tok.proofs, [], "account_security", ("account",), "R2", "recovery"), False)
    c("the factor removed on a fresh proof of it", remove_factor(w, a, s, ["T"], "T"), True)


@scenario("W97")
def w97(c):
    """Enrolment refuses a class only where every level holding the account to a requirement
    refuses it: a member of org Y, which refuses WebAuthn, and of org Z, which requires
    phishing_resistant, enrols a WebAuthn key, which counts in org Z and not in org Y."""
    w = world()
    w.orgs["Y"].refused_classes = {"interim", "pq"}
    w.add(Org("Z", req=Req("phishing_resistant", org="Z")), Team("TZ", "Z"))
    a = Account(["TY", "TZ"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    a.default_team = "TZ"
    c("org Z, password and TOTP", sign_in(w, a, "P", "T", landing=("team", "TZ"))[0], "restricted")
    c("a WebAuthn key enrolled", enrol(w, a, None, ["T"], "K", kind="webauthn", cls="interim"), True)
    c("org Z with it", sign_in(w, a, "P", "K", landing=("team", "TZ"))[0], "full")
    c("org Y, password and TOTP", sign_in(w, a, "P", "T", landing=("team", "TY"))[0], "full")
    c("org Y, password and the key", sign_in(w, a, "P", "K", landing=("team", "TY"))[0], "challenge")


@scenario("W98")
def w98(c):
    """Rule 11 holds armed or not: before either step, once a withdrawal's hold has ended, an
    account whose only factor it withdrew is restricted, its open session and its token
    included; named broken, at once."""
    for broken in (False, True):
        w = world()
        w.armed, w.step_up_armed = False, False
        a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric_legacy"))
        _, s = sign_in(w, a, "P", "T", landing=("team", "TL"))
        tok = pat_mint(w, a, s, [], "TL")
        withdraw(w, "symmetric_legacy", broken=broken)
        tag = "named broken, " if broken else ""
        if not broken:
            c("inside the hold: session, token", (use(w, a, s, ("team", "TL")), pat_use(w, a, tok)),
              ("full", "allowed"))
            w.enrol_grace["symmetric_legacy"] = False
        c(tag + "after: session, token, a new sign-in",
          (use(w, a, s, ("team", "TL")), pat_use(w, a, tok), sign_in(w, a, "P", "T", landing=("team", "TL"))[0]),
          ("restricted", "refused", "restricted"))


@scenario("W99")
def w99(c):
    """The account level takes, per category, the strongest of the platform's value and every
    org's: org Y sets account_security to 15 minutes, the platform shortens it to 10."""
    w = world()
    w.orgs["Y"].max_age["account_security"] = 15
    w.max_age["account_security"] = 10
    a = Account(["TY"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T", landing=("account",))
    for p in s:
        p.age = 12
    c("account level, a 12-minute-old proof", step_up(w, a, s, [], "account_security", ("account",))[0], False)
    _, sy = sign_in(w, a, "P", "T", landing=("team", "TY"))
    for p in sy:
        p.age = 12
    c("org Y's landing, the same", step_up(w, a, sy, [], "account_security", ("team", "TY"))[0], False)


@scenario("W100")
def w100(c):
    """The first enrolment issues the first recovery-code batch, with its anchors. An enrolled
    account none of whose factors is held, its codes all consumed, is restricted even through a
    multi-factor primary; that primary's proof, counting at the account level, proves the next
    enrolment."""
    w = world()
    a = Account(["TX"])
    first_sign_in_creates(w, a, "L", "p")
    enrol(w, a, None, ["L"], "T", cls="symmetric_legacy")
    c("the first code batch, issued with the enrolment", a.creds["RB"].anchors if "RB" in a.creds else None,
      A(org_anchor("X", "p")))
    del a.creds["RB"]   # its codes all consumed
    c("p alone before the withdrawal", sign_in(w, a, "L")[0], "full")
    withdraw(w, "symmetric_legacy", broken=True)
    out, s = sign_in(w, a, "L")
    c("p alone after it", out, "restricted")
    c("an enrolment proven by p", enrol(w, a, s, ["L"], "T2"), True)
    c("p alone after that enrolment", sign_in(w, a, "L")[0], "full")


@scenario("W101")
def w101(c):
    """recovery_pending ends only when no primary credential carries mail: an administrator's
    reset leaves it while an auto-linked link still does. An SSO-only super-admin is held to the
    platform's requirement at its account level too."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    auto_link(w, a, "G", "google")
    email_reset(w, a)
    admin_reset(w, a)
    c("after the administrator's reset: password, recovery_pending",
      (sorted(a.creds["P"].anchors), recovery_pending(w, a)), ([], True))
    sa = Account(["TX"], super_admin=True)
    first_sign_in_creates(w, sa, "L", "q")
    enrol(w, sa, None, ["L"], "T")
    c("SSO-only super-admin through q with its factor: account level, org X",
      (sign_in(w, sa, "L", "T", landing=("account",))[0], sign_in(w, sa, "L", "T", landing=("team", "TX"))[0]),
      ("restricted", "restricted"))


@scenario("W102")
def w102(c):
    """A read of the super-admin flag that admits what the account's roles do not is a
    super-admin branch: an exec price feed on org X, a GitHub-team grant marked verified without
    the forge's proof, a provider of org X deleted by a super-admin with no role there, each land
    on the platform; through q, refused; through a token, refused."""
    w = world()
    w.super_admin_req = Req(deadline_passed=False)
    sq = Account(["TL"], super_admin=True)
    first_sign_in_creates(w, sq, "L", "q")
    _, s = sign_in(w, sq, "L", landing=("team", "TL"))
    c("through q: an exec price feed on org X", org_flag_act(w, sq, s, ["L"], "X"), False)
    c("through q: a GitHub grant marked verified", org_flag_act(w, sq, s, ["L"], "X", "sign_in_config"), False)
    c("through q: p deleted", delete_provider(w, sq, s, ["L"], "p"), False)
    su = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s2 = sign_in(w, su, "P", "T", landing=("team", "TL"))
    c("untainted: the exec price feed", org_flag_act(w, su, s2, ["T"], "X"), True)
    tok = pat_mint(w, su, s2, [], "TL")
    c("untainted, through its token: the exec price feed", org_flag_act(w, su, None, [], "X", token=tok), False)


@scenario("W103")
def w103(c):
    """mfa-step-up-armed is refused in the runner's pre-claim hook while mfa-enforcement-armed
    records no apply, the floor where it was; a step's claim writes its apply record: the floor
    rises and pods arm from it, so a binary that does not know a step an interrupted apply
    claimed refuses to boot, and requirements are armed while it applies."""
    w = world()
    w.armed, w.step_up_armed = False, False
    c("mfa-step-up-armed first", arm(w, "step_up"), "refused before the claim")
    c("the floor, step-ups", (sorted(w.floor), w.step_up_armed), ([], False))
    c("mfa-enforcement-armed, interrupted after its claim", arm(w, "enforcement", interrupted=True), "applying")
    c("a binary without the step", boot_binary(w, []), "refused")
    c("the same, with --skip-migration-floor", boot_binary(w, [], hatch=True), "booted dormant, override logged")
    c("requirements while it applies", w.armed, True)
    w.fleet = [{"mfa-records-v1", "mfa-v1", "mfa-step-up-v1"}, {"mfa-records-v1"}]
    c("the apply resumed while the pod the hatch booted lives", arm(w, "enforcement"), "refused before the claim")
    w.fleet = [{"mfa-records-v1", "mfa-v1", "mfa-step-up-v1"}]
    c("the apply resumed once it stops", arm(w, "enforcement"), "applied")
    c("mfa-step-up-armed then", arm(w, "step_up"), "applied")


@scenario("W104")
def w104(c):
    """A personal key or secret written through /api/me lands on the team of the request's own
    token: an SSO-only account through q, whose factor counts at its account level, writes none
    into org Y."""
    w = world()
    a = Account(["TX", "TY"])
    first_sign_in_creates(w, a, "L", "q")
    enrol(w, a, None, ["L"], "T")
    _, s = sign_in(w, a, "L", "T", landing=("account",))
    c("the token's team in org Y", me_write(w, a, s, ["T"], "TY"), False)
    c("the token's team in org X", me_write(w, a, s, ["T"], "TX"), True)


@scenario("W105")
def w105(c):
    """Regenerating or re-enabling a token is a credentials step-up on the team the token pins:
    org X asks phishing_resistant for credentials, so a request whose own token is in org L
    regenerates the X-pinned token only with WebAuthn, and the replacement keeps its pin."""
    w = world()
    a = Account(["TX", "TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                                  Cred("K", "webauthn", cls="interim"))
    _, s = sign_in(w, a, "P", "K", landing=("team", "TX"))
    tok = pat_mint(w, a, s, [], "TX")
    w.orgs["X"].cat_min_level["credentials"] = "phishing_resistant"
    _, sl = sign_in(w, a, "P", "T", landing=("team", "TL"))
    c("regenerated from org L with the TOTP", pat_regenerate(w, a, sl, ["T"], tok, session_team="TL"), None)
    tok.enabled = False
    c("re-enabled the same way", pat_enable(w, a, sl, ["T"], tok, session_team="TL"), False)
    new = pat_regenerate(w, a, sl, ["K"], tok, session_team="TL")
    c("regenerated with WebAuthn: its pin", new.pin if new else None, "TX")


@scenario("W106")
def w106(c):
    """required_amr's sets hold a method from the issuer family's closed allow-list, and beside it
    only a knowledge factor or a biometric; a lone possession value stands only where its family
    documents user verification. At Entra ID: fido alone stands; mfa, pwd beside a mailbox method,
    pwd beside mfa and pwd alone stand for nothing; hwk alone stands, and so does pwd beside it."""
    w = world()
    p = w.providers["p"]
    a = Account(["TX"])
    first_sign_in_creates(w, a, "L", "p")
    c("p, an Entra ID provider naming fido: p alone in org X", sign_in(w, a, "L")[0], "full")
    p.flag(("mfa",))
    c("required_amr mfa alone", sign_in(w, a, "L")[0], "restricted")
    p.flag(("pwd", "emailotp"))
    c("pwd beside a mailbox method", sign_in(w, a, "L")[0], "restricted")
    p.flag(("pwd", "mfa"))
    c("required_amr pwd and mfa", sign_in(w, a, "L")[0], "restricted")
    p.flag(("pwd",))
    c("pwd alone", sign_in(w, a, "L")[0], "restricted")
    p.flag(("hwk",))
    c("hwk alone", sign_in(w, a, "L")[0], "full")
    p.flag(("pwd", "hwk"))
    c("pwd beside hwk", sign_in(w, a, "L")[0], "full")

@scenario("W107")
def w107(c):
    """A flag stands under the issuer, the discovery and JWKS locations, the client and the
    claim mapping it was set under: a discovery that reads another JWKS location voids it, and so
    does a boot under another claim mapping or discovery location."""
    w = world()
    g = w.providers["oidc"]
    g.flag()
    c("a discovery under another JWKS location", discover(w, "oidc", "https://idp.example/b/jwks"), "voided")
    g.flag()
    c("a boot under another claim mapping", boot(w, "oidc", claims="email-as-subject"), "voided")
    g.flag()
    c("a boot under another discovery location",
      boot(w, "oidc", discovery="https://idp.example/b/.well-known/openid-configuration"), "voided")
    c("the flag after it", g.flagged, False)


@scenario("W108")
def w108(c):
    """A sign-in through an org's provider grants member at most in the org (grantMembership) and
    records that provider's anchor on the grant: promoted admin by an untainted owner, the account
    never changes that provider nor widens another."""
    w = world()
    o = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, so = sign_in(w, o, "P", "T")
    n = Account([])
    register(w, n)
    enrol(w, n, None, ["P"], "T")
    _, sn = sign_in(w, n, "P", "T", landing=("account",))
    write_in_session(w, n, sn, ["T"], "account_security", ("account",), "Lq", "link", provider="q")
    sign_in(w, n, "Lq", "T", landing=("account",))
    c("its sign-in through q grants it org X", sso_regrant(w, n, "Lq", "admin"), True)
    c("its role and grant there", (org_role(w, n, "X"), n.role_anchors.get("X")), ("member", A(org_anchor("X", "q"))))
    c("an untainted owner promotes it", role_change(w, o, so, ["T"], ("team", "TX"), n), True)
    _, sp = sign_in(w, n, "P", "T", landing=("team", "TX"))
    c("it changes q", change_provider(w, n, sp, ["T"], "q"), False)
    c("it flags p", change_provider(w, n, sp, ["T"], "p", widens=True), False)


@scenario("W109")
def w109(c):
    """Before mfa-step-up-armed, unflagged q's controller signs in through q as an untainted, unenrolled
    owner of org X and asks for q's flag: refused, so after arming q alone is still challenged on an
    SSO-only account whose owner enrolled a TOTP."""
    w = world()
    q = w.providers["q"]
    q.flagged, q.required_amr, q.asserted_amr = False, (), ("pwd",)
    w.orgs["X"].req = None
    w.step_up_armed = False
    v = Account(["TX"])
    first_sign_in_creates(w, v, "Lv", "q")
    enrol(w, v, None, ["Lv"], "Tv")
    o = Account(["TX"])
    register(w, o)
    _, so = sign_in(w, o, "P", landing=("account",))
    write_in_session(w, o, so, ["P"], "account_security", ("account",), "Lq", "link", provider="q")
    _, sq = sign_in(w, o, "Lq", landing=("team", "TX"))
    ok = change_provider(w, o, sq, [], "q", widens=True)
    c("q widens itself before arming", ok, False)
    if ok:
        q.flag(("hwk",))
    w.step_up_armed, w.orgs["X"].req = True, Req(org="X")
    c("after arming, q alone on the enrolled SSO-only account", sign_in(w, v, "Lv", landing=("account",))[0],
      "challenge")


@scenario("W110")
def w110(c):
    """Before mfa-step-up-armed, a token unlinks the account's only protection source, a flagged link,
    and an owner's token turns flagged p off: acts no step-up met, so neither ends a protection and
    each mailbox's reset records mail."""
    w = world()
    w.step_up_armed = False
    a = Account(["TL"])
    register(w, a)
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", landing=("account",))
    write_in_session(w, a, s, ["P"], "account_security", ("account",), "Lp", "link", provider="p")
    _, s2 = sign_in(w, a, "P", landing=("team", "TL"))
    tok = pat_mint(w, a, s2, [], "TL")
    c("the token unlinks the flagged link", unlink(w, a, tok.proofs, [], "Lp"), True)
    c("still protected", protected(w, a), True)
    email_reset(w, a)
    c("the mailbox's reset", a.creds["P"].anchors, A(MAIL))
    v = Account(["TX", "TY"])
    first_sign_in_creates(w, v, "Lv", "p")
    o = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, so = sign_in(w, o, "P", "T", landing=("team", "TX"))
    otok = pat_mint(w, o, so, [], "TX")
    c("an owner's token turns p off", set_flag(w, o, otok.proofs, [], "p", on=False), True)
    c("v still protected", protected(w, v), True)
    email_reset(w, v)
    c("v's reset", v.creds["P"].anchors, A(MAIL))
    w.step_up_armed = True
    _, s3 = sign_in(w, a, "P", "Lp", landing=("team", "TL")) if "Lp" in a.creds else (None, None)
    b = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, sb = sign_in(w, b, "P", "T", landing=("team", "TL"))
    btok = pat_mint(w, b, sb, ["T"], "TL")
    c("armed: a token links a provider", write_in_session(w, b, btok.proofs, [], "account_security", ("account",),
                                                         "G", "link", provider="google"), False)


@scenario("W111")
def w111(c):
    """An administrator's disable removes the links a session wrote; it never ends the protection a
    flagged one gave, so the re-enabled account's mailbox reset records mail."""
    w = world()
    a = Account(["TL"])
    register(w, a)
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", landing=("account",))
    write_in_session(w, a, s, ["P"], "account_security", ("account",), "Lp", "link", provider="p")
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, ss = sign_in(w, sa, "P", "T", landing=("platform",))
    _, _, auth = step_up(w, sa, ss, ["T"], "platform", ("platform",))
    admin_disable(w, a, auth)
    c("still protected after the disable", protected(w, a), True)
    email_reset(w, a)
    c("the mailbox's reset", a.creds["P"].anchors, A(MAIL))


@scenario("W112")
def w112(c):
    """An account whose only protection is a passwordless passkey, once the passkey's class is
    withdrawn (named broken, or after the hold), is restricted as an enrolled account that holds
    no factor is: the password alone opens nothing and enrols nothing; its open session and its
    token are refused."""
    for broken in (True, False):
        w = world()
        a = Account(["TL"]).add(Cred("P", "password"), Cred("PK", "passkey", cls="interim"))
        _, s = sign_in(w, a, "P", "PK", landing=("team", "TL"))
        tok = PAT(s, "TL")
        withdraw(w, "interim", broken=broken)
        if not broken:
            w.enrol_grace["interim"] = False
        tag = "named broken: " if broken else "after the hold: "
        out, s2 = sign_in(w, a, "P", landing=("team", "TL"))
        c(tag + "the password alone", out, "restricted")
        c(tag + "a TOTP enrolled on it", enrol(w, a, s2, ["P"], "EVIL"), False)
        c(tag + "the open session, the token", (use(w, a, s, ("team", "TL")), pat_use(w, a, tok)),
          ("restricted", "refused"))


@scenario("W113")
def w113(c):
    """A held passkey is a held factor beside a mailed primary, whatever its anchors: the owner's
    passkey, enrolled in a challenge of its password and p, completes the mailed password in org
    L."""
    w = world()
    w.orgs["X"].req = None
    a = Account(["TX", "TL"])
    register(w, a)
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", landing=("account",))
    write_in_session(w, a, s, ["P"], "account_security", ("account",), "Lp", "link", provider="p")
    c("a passkey enrolled in a challenge of P and p", enrol(w, a, s, ["P", "Lp"], "PK", kind="passkey",
                                                              cls="interim"), True)
    c("its anchors", a.creds["PK"].anchors, A(org_anchor("X", "p")))
    email_reset(w, a)
    c("the mailed password beside the passkey, org L", sign_in(w, a, "P", "PK", landing=("team", "TL"))[0], "full")


@scenario("W114")
def w114(c):
    """A recovery code proven in a step-up is consumed: codes are single use."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                            Cred("R", "recovery", cls="symmetric", codes=1))
    _, s = sign_in(w, a, "P", "T", landing=("account",))
    c("an account_security step-up on the last code",
      step_up(w, a, s, ["R"], "account_security", ("account",))[0], True)
    c("the code after it", "R" in a.creds, False)


@scenario("W115")
def w115(c):
    """on_risk applies only where every level of the landing scope leaves the role's enrolment
    optional: in org Y, which requires enrolment, the held factor is asked."""
    w = world()
    w.orgs["Y"].req = Req(deadline_passed=False, org="Y")
    a = Account(["TY", "TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    c("org Y, on_risk, no signal, the password alone",
      sign_in(w, a, "P", landing=("team", "TY"), on_risk=True)[0], "challenge")
    c("org L, the same", sign_in(w, a, "P", landing=("team", "TL"), on_risk=True)[0], "full")


@scenario("W116")
def w116(c):
    """A level that sets a step-up category's minimum level counts among those whose refusals
    enrolment intersects: org Z, which holds no one to a requirement but asks phishing_resistant
    for account_security, lets a member of org Y, which refuses WebAuthn, enrol a key."""
    w = world()
    w.orgs["Y"].refused_classes = {"interim", "pq"}
    w.add(Org("Z"), Team("TZ", "Z"))
    w.orgs["Z"].cat_min_level["account_security"] = "phishing_resistant"
    a = Account(["TY", "TZ"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T", landing=("team", "TY"))
    c("an account-level account_security step-up on the TOTP",
      step_up(w, a, s, ["T"], "account_security", ("account",))[0], False)
    c("a WebAuthn key enrolled", enrol(w, a, s, ["T"], "K", kind="webauthn", cls="interim"), True)
    c("the step-up on it", step_up(w, a, s, ["K"], "account_security", ("account",))[0], True)


@scenario("W117")
def w117(c):
    """A level counts a factor only where it accepts its class, its algorithm and the transport its
    enrolment crossed: org Z accepts ML-DSA-87 alone, over a post-quantum transport; a member of
    orgs Z and W enrols an ML-DSA-44 key over a classical transport, which counts in org W and not
    in org Z; a member of org Z alone cannot enrol it."""
    w = world()
    w.add(Org("Z", req=Req("phishing_resistant", org="Z")), Team("TZ", "Z"),
          Org("W", req=Req("aal2", org="W")), Team("TW", "W"))
    w.orgs["Z"].accepted_algs, w.orgs["Z"].pq_transport = {"ML-DSA-87"}, True
    a = Account(["TZ", "TW"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    c("an ML-DSA-44 key enrolled over a classical transport",
      enrol(w, a, None, ["T"], "K", kind="webauthn", cls="pq", alg="ML-DSA-44", transport="classical"), True)
    c("org Z with it", sign_in(w, a, "P", "K", landing=("team", "TZ"))[0], "restricted")
    c("org W with it", sign_in(w, a, "P", "K", landing=("team", "TW"))[0], "full")
    b = Account(["TZ"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    c("a member of org Z alone enrols it",
      enrol(w, b, None, ["T"], "K", kind="webauthn", cls="pq", alg="ML-DSA-44", transport="classical"), False)


@scenario("W118")
def w118(c):
    """No role, team or membership change within a setting level buys a grace: an admin demoted and
    promoted owner of the same org, and an admin of another team six days later, keep the deadline
    first given. Another setting level has its own: a member failing org Y since day 0, who joins
    org Z on day 10 and is promoted owner under the platform's requirement on day 11, gets the
    platform's deadline, day 18."""
    t = Timeline([])
    t.join("org Z", TReq("Z member", None, setter="platform"), 0)
    t.set("org Z", TReq("Z admin", "aal2", setter="platform"), 0)
    t.set("org Z", TReq("Z member", None, setter="platform"), 3)
    t.set("org Z", TReq("Z owner", "aal2", setter="platform"), 6)
    c("admin, then member, then owner on day 6: day 7", t.outcome("org Z", 7), "restricted")
    u = Timeline([])
    u.join("team T0", TReq("T0 admin", "aal2", setter="platform"), 0)
    u.leave("team T0")
    u.join("team T1", TReq("T1 admin", "aal2", setter="platform"), 6)
    c("admin of another team on day 6: day 7", u.outcome("team T1", 7), "restricted")
    v = Timeline([])
    v.join("org Y", TReq("Y", "aal2", setter="org Y"), 0)
    v.join("org Z", TReq("Z member", None, setter="platform"), 10)
    v.set("org Z", TReq("Z owner", "aal2", setter="platform"), 11)
    c("joined org Z optional on day 10, promoted owner on day 11: its deadline; day 11",
      (v.deadline_of("org Z"), v.outcome("org Z", 11)), (18, "grace"))


@scenario("W119")
def w119(c):
    """Each level's requirement binds under that level's own trust, never merged into a strongest
    field: the platform asks aal2 of org members and org X asks phishing_resistant; an SSO-only
    member through q with a WebAuthn key anchored org:X/q meets org X's, not the platform's."""
    w = world()
    w.platform_member_req = Req()
    w.orgs["X"].req = Req("phishing_resistant", org="X")
    a = Account(["TX"])
    first_sign_in_creates(w, a, "L", "q")
    enrol(w, a, None, ["L"], "K", kind="webauthn", cls="interim")
    c("org X, q and the key", sign_in(w, a, "L", "K", landing=("team", "TX"))[0], "restricted")


@scenario("W120")
def w120(c):
    """A pod serves no authenticated request until a ledger read has succeeded since its boot,
    whatever --skip-migration-floor says, and arms each slice from the first read that finds its
    step's apply record."""
    w = world()
    w.armed, w.step_up_armed = False, False
    arm(w, "enforcement")
    a = Account(["TY"]).add(Cred("P", "password"))
    pod = Pod(w, hatch=True)
    pod.poll(False)
    c("booted past the floor during a ledger outage: it serves", pod.serves(), False)
    pod.poll(True)
    w.armed = "enforcement" in pod.armed
    c("after its first read: it serves; org Y on the password alone",
      (pod.serves(), sign_in(w, a, "P", landing=("team", "TY"))[0]), (True, "restricted"))


@scenario("W121")
def w121(c):
    """The administrator's factor reset ships with slice 1, beside the first factor: in slice 1,
    before either step, an account that lost its voluntary factor and its codes is reset and
    signs in again."""
    w = world()
    w.slice, w.armed, w.step_up_armed = 1, False, False
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    c("the password alone, the factor lost", sign_in(w, a, "P", landing=("team", "TL"))[0], "challenge")
    c("the administrator's reset in slice 1", admin_reset(w, a), True)
    forced_rotation(w, a)
    c("the rotated password alone", sign_in(w, a, "P", landing=("team", "TL"))[0], "full")


@scenario("W122")
def w122(c):
    """A key or secret addressed by id through /api/me lands on the team that owns it, and one
    created there lands on the team the request selects: an SSO-only account through q, whose
    factor counts at its account level, edits or creates none of org Y's."""
    w = world()
    a = Account(["TX", "TY"])
    first_sign_in_creates(w, a, "L", "q")
    enrol(w, a, None, ["L"], "T")
    _, s = sign_in(w, a, "L", "T", landing=("account",))
    c("a team TY secret edited by id", me_edit(w, a, s, ["T"], "TY"), False)
    c("a team TX secret edited by id", me_edit(w, a, s, ["T"], "TX"), True)
    c("a key created with X-Iterion-Team naming team TY", me_write(w, a, s, ["T"], "TY"), False)


@scenario("W123")
def w123(c):
    """A super-admin's switch into an org where it holds no grant signs no role: it lands on the
    platform, and what it then does there is a super-admin branch, so through q it changes no
    provider of org X."""
    w = world()
    w.super_admin_req = Req(deadline_passed=False)
    sq = Account(["TL"], super_admin=True)
    first_sign_in_creates(w, sq, "L", "q")
    _, s = sign_in(w, sq, "L", landing=("team", "TL"))
    c("its switch into org X, judged at the platform", switch_in(w, sq, s, "X"), "full")
    c("its role there", org_role(w, sq, "X"), None)
    c("then it changes p through q", change_provider(w, sq, s, ["L"], "p"), False)


@scenario("W124")
def w124(c):
    """A token that pins none is a super-admin branch: its mint is a platform step-up, refused
    through q to an SSO-only super-admin whose account level trusts q; re-enabling one is refused
    to an account that is no super-admin."""
    w = world()
    w.super_admin_req = Req(deadline_passed=False)
    w.orgs["X"].req = None
    sq = Account(["TX"], super_admin=True)
    first_sign_in_creates(w, sq, "L", "q")
    _, s = sign_in(w, sq, "L", landing=("account",))
    c("an unpinned token minted through q", pat_mint(w, sq, s, ["L"], None), None)
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, sa = sign_in(w, a, "P", "T", landing=("team", "TL"))
    legacy = PAT(sa, None)
    legacy.enabled = False
    c("a legacy token that pins none, re-enabled by its owner", pat_enable(w, a, sa, ["T"], legacy), False)


@scenario("W130")
def w130(c):
    """A token is refused for want of a held factor only while its owner is enrolled or has a
    passwordless passkey: an unenrolled account's token, before either step, is allowed."""
    w = world()
    w.armed, w.step_up_armed = False, False
    a = Account(["TL"]).add(Cred("P", "password"))
    _, s = sign_in(w, a, "P", landing=("team", "TL"))
    tok = pat_mint(w, a, s, [], "TL")
    c("its token", pat_use(w, a, tok), "allowed")


@scenario("W131")
def w131(c):
    """A code stands for the second factor only beside a held second factor whose method, class,
    algorithm and enrolment transport the level accepts: org Z requires a post-quantum transport,
    the TOTP crossed a classical one."""
    w = world()
    w.add(Org("Z", req=Req("aal2", org="Z")), Team("TZ", "Z"))
    w.orgs["Z"].pq_transport = True
    a = Account(["TZ"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric", transport="classical"),
                            Cred("R", "recovery", cls="symmetric"))
    c("org Z, password and a code", sign_in(w, a, "P", "R", landing=("team", "TZ"))[0], "restricted")


@scenario("W132")
def w132(c):
    """A hop within a setting level keeps the level's deadline, whatever the minimum: an admin since
    day 0 demoted, or removed, then made owner on day 8, and an owner since day 0 removed, then
    re-added as admin of the same org or made admin of org B on day 8, are restricted at once."""
    t = Timeline([])
    t.join("org A", TReq("member", None, setter="platform"), 0)
    t.set("org A", TReq("admin", "aal2", setter="platform"), 0)
    t.set("org A", TReq("member", None, setter="platform"), 4)
    t.set("org A", TReq("owner", "phishing_resistant", setter="platform"), 8)
    c("demoted, then promoted owner on day 8: day 8", t.outcome("org A", 8), "restricted")
    u = Timeline([])
    u.join("org A", TReq("admin", "aal2", setter="platform"), 0)
    u.leave("org A")
    u.join("org B", TReq("owner", "phishing_resistant", setter="platform"), 8)
    c("removed, then owner of org B on day 8: day 8", u.outcome("org B", 8), "restricted")
    for where in ("org A", "org B"):
        v = Timeline([])
        v.join("org A", TReq("owner", "phishing_resistant", setter="platform"), 0)
        v.leave("org A")
        v.join(where, TReq("admin", "aal2", setter="platform"), 8)
        c("an owner removed, then admin of %s on day 8: day 8" % where, v.outcome(where, 8), "restricted")


@scenario("W133")
def w133(c):
    """A deadline goes once the account meets its level, or once the level's own policy edit lowers
    the requirement, so a policy edit given again starts the grace again for an account that met the
    level: org Y raised, lowered and raised again on day
    100 sets day 107, the raise warning meanwhile; a class withdrawn, reopened and withdrawn again
    on day 100 holds the factor again."""
    t = Timeline([("aal2", "symmetric")])
    t.join("org Y", TReq("Y", "aal2", setter="org Y"), -30)
    t.set("org Y", TReq("Y'", "phishing_resistant", setter="org Y"), 0, policy=True)
    t.set("org Y", TReq("Y", "aal2", setter="org Y"), 3, policy=True)
    t.set("org Y", TReq("Y'", "phishing_resistant", setter="org Y"), 100, policy=True)
    c("raised again on day 100: its deadline; day 101", (t.deadline_of("org Y"), t.outcome("org Y", 101)),
      (107, "grace"))
    u = Timeline([("aal2", "symmetric_legacy")])
    u.join("org Y", TReq("Y", "aal2", setter="org Y"), -30)
    u.withdraw("symmetric_legacy", 0)
    u.reopen("symmetric_legacy", 3)
    u.withdraw("symmetric_legacy", 100)
    c("SHA-1 withdrawn again on day 100: day 100", u.outcome("org Y", 100), "full")


@scenario("W134")
def w134(c):
    """A level that sets a step-up category's minimum adds what it accepts to enrolment, never what
    it refuses: org Z, which holds no one to a requirement, asks phishing_resistant for
    account_security and members and refuses interim; its member enrols an interim key and meets
    both."""
    w = world()
    w.add(Org("Z"), Team("TZ", "Z"))
    w.orgs["Z"].cat_min_level["account_security"] = "phishing_resistant"
    w.orgs["Z"].cat_min_level["members"] = "phishing_resistant"
    w.orgs["Z"].refused_classes = {"interim"}
    a = Account(["TZ"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T", landing=("team", "TZ"))
    c("an interim WebAuthn key enrolled", enrol(w, a, s, ["T"], "K", kind="webauthn", cls="interim"), True)
    _, s2 = sign_in(w, a, "P", "K", landing=("team", "TZ"))
    c("account_security on it", step_up(w, a, s2, ["K"], "account_security", ("account",))[0], True)
    c("a members step-up at org Z on it", step_up(w, a, s2, ["K"], "members", ("org", "Z"))[0], True)


@scenario("W135")
def w135(c):
    """An exemption never lifts the platform's super_admin requirement: an exempted super-admin's
    password alone stays restricted at the platform, while an exempted member's password alone
    is full in org Y."""
    w = world()
    s2 = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    s2.exempt = True
    out, s = sign_in(w, s2, "P", landing=("platform",))
    c("the exempted super-admin, its password alone at the platform", out, "restricted")
    m = Account(["TY"]).add(Cred("P", "password"))
    m.exempt = True
    c("an exempted member, its password alone in org Y", sign_in(w, m, "P", landing=("team", "TY"))[0], "full")


@scenario("W136")
def w136(c):
    """Only the platform sets on_risk: an org's own setting is ignored. A session that skipped the
    held factor under the platform's on_risk in org L is asked for it before landing in org M,
    whose requirement leaves enrolment required though the account, which org M's refused class
    leaves meeting nothing there, is in its grace, until a challenge of its lineage proves it."""
    w = world()
    w.add(Org("M", req=Req(deadline_passed=False, org="M"), refused_classes={"symmetric"}), Team("TM", "M"))
    a = Account(["TL", "TM"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.orgs["L"].on_risk = True
    c("org L's own on_risk, the password alone in org L", sign_in(w, a, "P", landing=("team", "TL"))[0], "challenge")
    out, s = sign_in(w, a, "P", landing=("team", "TL"), on_risk=True)
    c("the platform's on_risk, no signal, the password alone in org L", out, "full")
    c("that session landing in org M", use(w, a, s, ("team", "TM")), "step_up_required")
    _, s2, _ = step_up(w, a, s, ["T"], "account_security", ("account",))
    c("after a step-up of its lineage on the held TOTP, landing in org M", use(w, a, s2, ("team", "TM")), "full")

@scenario("W137")
def w137(c):
    """The first enrolment revokes the account's other lineages and disables the tokens minted
    before it: a thief's lineage and its token end when the owner enrols; the owner re-enables its
    own token by a credentials step-up."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    _, thief = sign_in(w, a, "P", landing=("team", "TL"))
    tok = pat_mint(w, a, thief, ["P"], "TL")
    _, own = sign_in(w, a, "P", landing=("team", "TL"))
    mine = pat_mint(w, a, own, ["P"], "TL")
    c("the owner enrols a TOTP", enrol(w, a, None, ["P"], "T"), True)
    c("the thief's lineage, its next request and its refresh",
      (use(w, a, thief, ("team", "TL")), refresh(w, a, thief, ("team", "TL"))), ("revoked", "revoked"))
    c("the thief's token", pat_use(w, a, tok), "refused")
    _, s = sign_in(w, a, "P", "T", landing=("team", "TL"))
    c("the owner re-enables its own token by a credentials step-up", pat_enable(w, a, s, ["T"], mine), True)
    c("its token then", pat_use(w, a, mine), "allowed")

@scenario("W138")
def w138(c):
    """required_amr is a list of alternative method sets drawn from a closed allow-list per issuer
    family: at Entra ID, otp (an email or a text code) even beside pwd, ngcmfa and totp alone stand
    for nothing, pwd beside totp does, and so does pwd beside hwk or fido alone when the token
    asserts fido; at Google, totp does not, nor swk alone, while pwd beside swk does."""
    w = world()
    e = Provider("e", org="X", family="entra")
    w.add(e)
    w.orgs["X"].providers.append("e")
    a = Account(["TX"])
    first_sign_in_creates(w, a, "L", "e")
    e.flag(("pwd", "otp"))
    c("Entra, pwd beside otp", sign_in(w, a, "L")[0], "restricted")
    e.flag(("ngcmfa",))
    c("Entra, ngcmfa", sign_in(w, a, "L")[0], "restricted")
    e.flag(("totp",))
    c("Entra, totp alone", sign_in(w, a, "L")[0], "restricted")
    e.flag(("pwd", "totp"))
    c("Entra, pwd beside totp", sign_in(w, a, "L")[0], "full")
    e.flag([("pwd", "hwk"), ("fido",)], asserted=("fido", "mfa"))
    c("Entra, pwd beside hwk or fido, the token asserting fido", sign_in(w, a, "L")[0], "full")


@scenario("W139")
def w139(c):
    """A sign-in through q that upgrades a team grant records q's anchor on the account's grants in
    org X, though the org grant stays member: an account that team admin invites, promoted by an
    untainted owner, never flags q."""
    w = world()
    o = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, so = sign_in(w, o, "P", "T")
    k = Account([])
    invite(w, o, so, [], ("team", "TX"), k, role="member")
    enrol(w, k, None, ["P"], "T")
    _, sk = sign_in(w, k, "P", "T", landing=("account",))
    write_in_session(w, k, sk, ["T"], "account_security", ("account",), "Lq", "link", provider="q")
    sign_in(w, k, "Lq", "T", landing=("account",))
    c("q's sign-in upgrades its team grant", sso_regrant(w, k, "Lq", "admin"), True)
    c("its grants in org X", k.role_anchors.get("X"), A(org_anchor("X", "q")))
    _, sk2 = sign_in(w, k, "P", "T", landing=("team", "TX"))
    mm = Account([])
    invite(w, k, sk2, [], ("team", "TX"), mm, role="member")
    role_change(w, o, so, ["T"], ("team", "TX"), mm)
    enrol(w, mm, None, ["P"], "T")
    _, sm = sign_in(w, mm, "P", "T", landing=("team", "TX"))
    c("the invitee, promoted admin, flags q", change_provider(w, mm, sm, ["T"], "q", widens=True), False)


@scenario("W140")
def w140(c):
    """Narrowing a level's algorithms or enrolment transport is a rise: until its hold date the
    factor it excludes still counts there for the requirement it met, and a recovery code beside it
    too; after the hold date it counts there no more."""
    for kind in ("transport", "algorithms"):
        w = world()
        a = Account(["TY"]).add(Cred("P", "password"),
                                Cred("T", "totp", cls="symmetric_legacy", alg="SHA-1", transport="classical"),
                                Cred("R", "recovery", cls="symmetric"))
        if kind == "transport":
            narrow(w, "Y", pq=True)
        else:
            narrow(w, "Y", algs={"SHA-512"})
        c(kind + " narrowed, inside the hold: org Y with the TOTP; with a code",
          (sign_in(w, a, "P", "T", landing=("team", "TY"))[0], sign_in(w, a, "P", "R", landing=("team", "TY"))[0]),
          ("full", "full"))
        w.orgs["Y"].narrowing_hold = False
        c(kind + " narrowed, after the hold date: org Y with the TOTP",
          sign_in(w, a, "P", "T", landing=("team", "TY"))[0], "restricted")


MUTANTS = {
    "token_refused_without_held": "a token is refused whenever its owner holds no held factor",
    "category_minimum_refuses": "a level that sets a category minimum refuses what it refuses",
    "exemption_lifts_super_admin": "an exemption lifts the platform's super_admin requirement",
    "org_sets_on_risk": "an org's own on_risk setting applies",
    "on_risk_spills": "a session that skipped the held factor under on_risk lands anywhere",
    "enrol_keeps_other_lineages": "the first enrolment leaves the account's other lineages open",
    "otp_counts": "otp stands for a second factor",
    "amr_sets_conjunctive": "required_amr's sets are all required together",
    "amr_family_ignored": "an issuer family's own amr values count for every issuer",
    "amr_open_list": "an amr value outside the allow-list counts",
    "team_grant_unanchored": "a sign-in that upgrades only a team grant records no anchor",
    "narrowing_binds_at_once": "a narrowed algorithm or transport stops counting at once",
    "enrol_ignores_category_minimum": "enrolment ignores the levels that set a step-up category's minimum",
    "counts_ignore_alg_transport": "a level counts a factor whatever its algorithm and enrolment transport",
    "strongest_field_merged": "the levels' requirements merge into the strongest, judged under the org's trust",
    "first_factor_amr_accepted": "a required_amr naming first-factor methods alone stands for the second factor",
    "arms_on_applied_state": "pods arm a slice only once its step is applied, not from its apply record",
    "serve_before_ledger_read": "a pod booted with --skip-migration-floor serves before a ledger read succeeds",
    "recovery_tools_in_slice_3": "the administrator's factor reset ships with slice 3",
    "me_byid_account_level": "a key or secret edited by id through /api/me lands on the account level",
    "step_in_signs_role": "a super-admin's step-in switch signs an admin role",
    "pinless_mint_account_level": "a token that pins none is minted at the account level",
    "pinless_enable_allowed": "any owner re-enables a token that pins none",
    "enrol_issues_no_batch": "the first enrolment issues no recovery-code batch",
    "stepup_keeps_code": "a recovery code proven in a step-up stays usable",
    "mail_gate_refuses_passkey": "a held passkey is no held factor beside a mailed primary",
    "passkey_challenge_needs_held": "an account whose only protection is a passkey no longer held signs in on its password alone",
    "dormant_widening": "a flag turned on before mfa-step-up-armed asks only the chokepoint",
    "unmet_step_up_authorizes": "an act no step-up met ends a protection on its session's proofs",
    "disable_ends_protection": "an administrator's disable ends the protection its removed links gave",
    "no_role_ladder": "a member of an org changes its providers",
    "purge_authorized_by_deletion": "the purge of a deleted org ends a protection on the deletion's proofs",
    "ghost_cleared_by_any_act": "a later step-up restores what a removal no proof authorized took from the account level",
    "owed_ignores_passkey": "an account that holds a passkey and no factor owes a primary credential's proof",
    "own_factor_dormant": "the account's acts on its own factors ask nothing before step-ups are armed",
    "token_manages_factors": "a token removes a factor or issues recovery codes",
    "enrol_any_refusal": "enrolment refuses a class any org of the account refuses",
    "no_held_needs_arming": "Rule 11's restriction waits for requirements to be armed",
    "account_level_platform_when_unset": "the account level takes the platform's maximum age only where no org sets one",
    "account_stepup_imports_refusals": "an account-level step-up counts classes by its orgs' refusals",
    "mailed_chain_broken": "a mailed password that replaced a mailed one counts for that one's anchors",
    "multi_skips_no_held": "a multi-factor primary completes on an account none of whose factors is held",
    "recovery_pending_reads_password": "recovery_pending reads the password only",
    "account_level_skips_super_admin": "the super-admin requirement does not bind at the account level",
    "flag_read_unbranched": "a read of the super-admin flag keeps the request's org landing",
    "step_order_unenforced": "mfa-step-up-armed applies before mfa-enforcement-armed",
    "floor_at_applied": "the boot floor rises when a step is applied, not when it is claimed",
    "me_routes_account_level": "a personal key written through /api/me lands on the account level",
    "regenerate_lands_on_session_team": "a token's regeneration lands on the request's own team",
    "bare_mfa_accepted": "a required_amr of mfa alone stands for the second factor",
    "mailbox_amr_accepted": "a required_amr naming a mailbox method stands for the second factor",
    "discovery_unchecked": "a discovery that reads another JWKS location keeps the flag",
    "boot_ignores_discovery_and_claims": "a boot compares the issuer, client and JWKS location only",
    "sso_upgrade_unanchored": "a role a provider's sign-in upgrades carries no anchor",
    "rule3_ignores_grant": "Rule 3 judges an org act by its proofs, not the actor's grant",
    "proofless_removal_widens": "a removal no proof authorized widens the account level",
    "primary_write_widens": "a primary written in a session widens the account level",
    "boot_unjudged": "a boot that voids a flag ends the protection it gave unjudged",
    "branch_keeps_org_landing": "a super-admin branch inside a handler keeps the request's org landing",
    "one_step_arms_all": "arming requirements also arms step-ups",
    "boot_keeps_flag": "a boot under another issuer or client keeps the flag",
    "amr_ignores_signature_class": "an amr counts whatever the signature class",
    "enrolment_checks_min_level": "enrolment checks the category's minimum level",
    "passkey_disarms_challenge": "a held passkey neither arms nor answers the challenge",
    "codes_ignore_level_classes": "a code stands beside a second factor the level refuses",
    "account_level_platform_categories": "the account level takes the platform's category fields only",
    "account_level_enrol_any_class": "enrolment ignores the account's orgs' class refusals",
    "flow_undo_unjudged": "the link flow's undo ends a protection unjudged",
    "reset_keeps_sessions": "an email reset keeps the open sessions",
    "github_grant_unanchored": "the GitHub-team gate's grants carry no anchor",
    "idp_level_always_aal2": "a provider's proof is aal2 whatever its amr",
    "delete_unjudged": "a provider's deletion ends the protection it gave unjudged",
    "role_change_sheds_anchors": "a role change sheds the changed grant's anchors",
    "provisioning_grant_unanchored": "a grant provisioned through an org's provider carries no anchor",
    "reset_widens_account_level": "a mailed reset drops the password it replaced from the account level",
    "sticky_cleared_by_any_untainted_act": "any untainted act on a linked account ends a sticky protection",
    "split_removal_unmarked": "a tainted act that leaves another source of protection marks nothing",
    "reuse_unjudged": "a reuse revocation's removal ends a protection unjudged",
    "mail_link_protects": "a link that carries mail protects the account",
    "reanchor_replaces": "re-anchoring replaces anchors instead of removing",
    "provider_sheds_own_anchor": "a link sheds its own provider's anchor",
    "account_trusts_mail": "the account level trusts mail and mailed primaries",
    "reset_always_mail": "an email reset always records mail",
    "reset_never_mail": "an email reset never records mail",
    "trust_by_flag": "an org trusts its provider only under the flag",
    "challenge_ignores_account_count": "a multi-factor primary skips the held factor anywhere",
    "stepup_any_trust": "a step-up proof need not count anywhere",
    "no_exclusion": "a step-up counts proofs of the provider it changes",
    "autolink_no_mail": "an auto-link records no mail",
    "first_factor_any_primary": "a first factor on any primary credential",
    "pat_max_age_ignored": "a token meets a category with a maximum age",
    "renewal_keeps_scope": "a refresh judges the scope the lineage last held",
    "incomparable_pick_first": "incomparable candidates: the first wins",
    "cas_ignored": "a re-anchoring lands on a replaced credential",
    "no_pairing_ban": "an email OTP pairs with a mail proof",
    "codes_are_a_factor": "recovery codes alone stand for the second factor",
    "no_held_locks_out": "an account holding no held factor is locked out",
    "withdrawn_counts_nothing_held": "a held credential's withdrawn class counts nowhere",
    "platform_req_under_org_trust": "a platform-set org-role requirement judged under the org's trust",
    "sticky_ignored": "protection ends however it is lost",
    "unlink_no_exclusion": "an unlink counts proofs of the provider it removes",
    "repoint_keeps_flag": "re-pointing a provider keeps its flag",
    "role_anchors_ignored": "a role grant carries no anchor",
    "platform_stepup_account_level": "a platform step-up counts proofs at the account level",
    "mail_primary_completes": "a mailed primary completes alone on a protected account",
    "evaluate_ignores_no_held": "an account with no held factor keeps its open sessions",
    "couldmeet_no_mailbox": "the mailbox is not held where the org allows the email OTP",
    "offline_reset_no_temp": "the offline reset writes no temporary password",
    "policy_edit_uncategorized": "editing mfa_policies carries no category",
    "held_means_record": "a recovery code stands beside any recorded second factor",
    "stepup_ignores_min_level": "a step-up ignores the category's minimum level",
    "account_imports_classes": "the account level imports an org's class refusals",
    "dormant_ignored": "requirements and step-ups apply before their steps are armed",
    "no_auth_time_fresh": "a provider proof without auth_time meets any maximum age",
    "signout_by_pat": "a token signs out everywhere",
    "signout_no_category": "sign out everywhere removes session-written links with no step-up",
    "rekey_ignored": "a step-up leaves the links on the replaced lineage",
    "retired_reuse_removes": "a reuse of a lineage a step-up retired removes its links",
    "passkey_grace_ignored": "a withdrawn passkey is never held",
    "reanchor_session_proofs": "a proof the session already holds re-anchors",
    "mail_lineage_heals": "a lineage a mailed primary opened turns full at its next request",
    "legacy_session_untainted": "a session opened before slice 1 writes untainted",
    "org_grant_migrated_bare": "the migration records no anchor on an org grant",
    "unmet_write_records_nothing": "a write made before its category is armed records no proof",
    "token_write_records_nothing": "a write made through a token records no proof",
    "migrated_link_own_anchor_only": "a link a session wrote before slice 1 records its own provider only",
    "disable_leaves_no_ghost": "an administrator disable widens the account level",
}


@scenario("W125")
def w125(c):
    """A lineage opened through p before slice 1 links Google before either step: the link carries
    p's anchor and, written by an act that met no step-up, proves no enrolment until a sign-in proves it
    beside p, so the factor its sign-in then enrols counts in no other org."""
    w = world()
    w.armed, w.step_up_armed = False, False
    v = Account(["TX", "TY"], super_admin=True)
    first_sign_in_creates(w, v, "L", "p")
    write_in_session(w, v, legacy_session(w, v), [], "account_security", ("account",), "G", "link",
                     provider="google")
    c("the Google link", v.creds["G"].anchors, A(org_anchor("X", "p")))
    _, sg = sign_in(w, v, "G", landing=("account",))
    c("an enrolment on Google's sign-in alone", with_unflagged(w, ("p",), enrol, w, v, sg, ["G"], "T"), False)
    _, sg = sign_in(w, v, "G", "L", landing=("account",))
    with_unflagged(w, ("p",), enrol, w, v, sg, ["G"], "T")
    c("the factor a sign-in through Google beside p enrols", v.creds["T"].anchors, A(org_anchor("X", "p")))
    w.armed, w.step_up_armed = True, True
    c("org Y once armed", sign_in(w, v, "G", "T", landing=("team", "TY"))[0], "restricted")


@scenario("W126")
def w126(c):
    """Before either step, org X requiring nothing: a lineage opened through p links Google, and a
    token minted through p invites an admin; each write records p's anchor."""
    w = world()
    w.orgs["X"].req = None
    w.armed, w.step_up_armed = False, False
    v = Account(["TX", "TY"])
    first_sign_in_creates(w, v, "L", "p")
    _, s = sign_in(w, v, "L", landing=("account",))
    write_in_session(w, v, s, [], "account_security", ("account",), "G", "link", provider="google")
    c("the Google link", v.creds["G"].anchors, A(org_anchor("X", "p")))
    o = Account(["TX"]).add(Cred("P", "password"), Cred("L", "link", anchors=[org_anchor("X", "p")], provider="p"))
    _, so = sign_in(w, o, "L")
    tok = pat_mint(w, o, so, [], "TX")
    n = Account([])
    invite(w, o, tok.proofs, [], ("team", "TX"), n, role="admin")
    c("the token's invitee's grant", n.role_anchors.get("X"), A(org_anchor("X", "p")))
    enrol(w, n, None, ["P"], "T")
    _, sn = sign_in(w, n, "P", "T")
    w.providers["p"].flagged, w.providers["p"].required_amr = False, ()
    c("the invitee flags p", set_flag(w, n, sn, ["T"], "p", on=True), False)


@scenario("W127")
def w127(c):
    """The GitHub-team gate made g a member of org X before slice 1: its org grant carries
    org:X/github after the migration, so promoted by an untainted owner it ends no protection."""
    w = world()
    w.accounts = []
    v = Account(["TX", "TY"])
    first_sign_in_creates(w, v, "Lp", "p")
    g = Account([])
    first_sign_in_creates(w, g, "G", "github")
    g.roles["X"], g.default_team = "member", "TX"
    g.teams.append("TX")
    migrate_org_grant(w, g, "X", ["github_sso"])
    _, sg0 = sign_in(w, g, "G", landing=("account",))
    enrol(w, g, sg0, [], "T")
    _, sg = sign_in(w, g, "G", "T")
    u = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, su = sign_in(w, u, "P", "T")
    role_change(w, u, su, ["T"], ("team", "TX"), g)
    c("its org grant", g.role_anchors.get("X"), A(org_anchor("X", "github")))
    c("it turns p's flag off", set_flag(w, g, sg, ["T"], "p", on=False), True)
    c("an account p alone protected", protected(w, v), True)
    email_reset(w, v)
    c("its mailed reset", v.creds["P"].anchors, A(MAIL))


@scenario("W128")
def w128(c):
    """Links a session wrote before slice 1, migrated: q linked in the settings of an SSO-only
    account through flagged p leaves its account level on p, so it enrols; Google linked in p's
    session carries p's anchor, so the factor its sign-in enrols counts in no other org."""
    w = world()
    v = Account(["TX", "TY"])
    first_sign_in_creates(w, v, "Lp", "p")
    migrate_session_link(w, v, "Lq", "q", 4242)
    c("q's link", v.creds["Lq"].anchors, A(org_anchor("X", "p"), org_anchor("X", "q")))
    _, s = sign_in(w, v, "Lp", landing=("account",))
    c("enrolment on p", enrol(w, v, s, ["Lp"], "T"), True)
    w2 = world()
    w2.providers["p"].flagged, w2.providers["p"].required_amr = False, ()
    a = Account(["TX", "TY"])
    first_sign_in_creates(w2, a, "Lp", "p")
    migrate_session_link(w2, a, "G", "google", 4343)
    c("Google's link", a.creds["G"].anchors, A(org_anchor("X", "p")))
    _, sg = sign_in(w2, a, "G", landing=("account",))
    enrol(w2, a, sg, ["G"], "T")
    c("org Y with the factor Google's sign-in enrolled", sign_in(w2, a, "G", "T", landing=("team", "TY"))[0],
      "restricted")


@scenario("W129")
def w129(c):
    """W90's account, every link session-written and no password, disabled by an administrator
    then re-enabled: keep-one leaves p, and what GitHub counted for keeps counting, so flagged p
    alone is still challenged."""
    w = world()
    a = Account(["TX", "TY"])
    first_sign_in_creates(w, a, "G0", "google")
    _, s0 = sign_in(w, a, "G0", landing=("account",))
    enrol(w, a, s0, [], "T")
    _, s = sign_in(w, a, "G0", "T", landing=("team", "TY"))
    write_in_session(w, a, s, ["T"], "account_security", ("account",), "Lp", "link", provider="p")
    _, s2 = sign_in(w, a, "G0", "T", landing=("team", "TY"))
    write_in_session(w, a, s2, ["T"], "account_security", ("account",), "GH", "link", provider="github")
    _, s3 = sign_in(w, a, "GH", "T", landing=("team", "TY"))
    unlink(w, a, s3, ["T"], "G0")
    admin_disable(w, a, [])
    c("the links left", sorted(x.cid for x in a.creds.values() if x.kind == "link"), ["Lp"])
    c("account level", trust(w, a, ("account",)), A())
    c("p alone", sign_in(w, a, "Lp", landing=("account",))[0], "challenge")


@scenario("W141")
def w141(c):
    """A lineage and a token opened through p before slice 1 keep p's anchor after p's link is gone:
    what slice 1's migration gave them is never read again at a write."""
    w = world()
    w.armed, w.step_up_armed = False, False
    w.providers["p"].flagged, w.providers["p"].required_amr = False, ()
    v = Account(["TX", "TY"], super_admin=True).add(Cred("P", "password"))
    w.accounts.append(v)
    migrate_session_link(w, v, "Lp", "p", 4242)
    s = legacy_session(w, v)
    unlink(w, v, s, [], "Lp")
    write_in_session(w, v, legacy_session(w, v), [], "account_security", ("account",), "G", "link",
                     provider="google")
    c("the Google link the legacy lineage writes after unlinking p", v.creds["G"].anchors, A(org_anchor("X", "p")))
    _, sg = sign_in(w, v, "G", landing=("account",))
    c("enrolment on Google's proof", enrol(w, v, sg, ["G"], "T"), False)
    o = Account(["TX"]).add(Cred("P", "password"))
    w.orgs["X"].req = None
    migrate_session_link(w, o, "Lp", "p", 4343)
    tok = PAT(legacy_session(w, o), "TX")
    unlink(w, o, tok.proofs, [], "Lp")
    n = Account([])
    invite(w, o, PAT(legacy_session(w, o), "TX").proofs, [], ("team", "TX"), n, role="admin")
    c("the legacy token's invitee's grant after it unlinks p", n.role_anchors.get("X"), A(org_anchor("X", "p")))


@scenario("W142")
def w142(c):
    """An invited member's team grant a sign-in through q upgraded before slice 1 keeps Source ''
    (grantMembership keeps it): the migration records q's anchor from the role q's DefaultRole sets."""
    w = world()
    w.providers["q"].flagged, w.providers["q"].required_amr = False, ()
    w.providers["q"].default_role = "admin"
    o = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, so = sign_in(w, o, "P", "T")
    k = Account(["TX"]).add(Cred("P", "password"))
    k.roles["X"], k.team_roles["TX"] = "member", "admin"
    migrate_session_link(w, k, "Lq", "q", 5151)
    migrate_org_grant(w, k, "X", [""])
    c("its grant", org_anchor("X", "q") in k.role_anchors.get("X", frozenset()), True)
    enrol(w, k, None, ["P"], "T")
    _, sk = sign_in(w, k, "P", "T", landing=("team", "TX"))
    mm = Account([])
    invite(w, k, sk, [], ("team", "TX"), mm, role="member")
    role_change(w, o, so, ["T"], ("team", "TX"), mm)
    enrol(w, mm, None, ["P"], "T")
    _, sm = sign_in(w, mm, "P", "T", landing=("team", "TX"))
    c("its invitee, promoted admin, flags q", change_provider(w, mm, sm, ["T"], "q", widens=True), False)


@scenario("W143")
def w143(c):
    """The GitHub-team gate's member whose team grant the gate's reconcile deleted before slice 1:
    its org grant carries org:X/github, so promoted by an untainted owner it ends no protection."""
    w = world()
    w.accounts = []
    w.orgs["X"].github_gate = True
    v = Account(["TX", "TY"])
    first_sign_in_creates(w, v, "Lp", "p")
    g = Account([])
    first_sign_in_creates(w, g, "G", "github")
    g.roles["X"] = "member"
    migrate_org_grant(w, g, "X", [])
    _, sg0 = sign_in(w, g, "G", landing=("account",))
    enrol(w, g, sg0, [], "T")
    _, sg = sign_in(w, g, "G", "T", landing=("account",))
    u = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, su = sign_in(w, u, "P", "T")
    role_change(w, u, su, ["T"], ("team", "TX"), g)
    c("its org grant", g.role_anchors.get("X"), A(org_anchor("X", "github")))
    set_flag(w, g, sg, ["T"], "p", on=False)
    c("an account p alone protected", protected(w, v), True)
    email_reset(w, v)
    c("its mailed reset", v.creds["P"].anchors, A(MAIL))


@scenario("W144")
def w144(c):
    """An unlink or a sign-out everywhere that met no step-up is a removal no proof authorized: what
    the removed link counted for at the account level keeps counting, so flagged p alone stays
    challenged on W90's account."""
    for act in ("unlink", "sign out everywhere"):
        w = world()
        w.armed, w.step_up_armed = False, False
        a = Account(["TX", "TY"])
        w.accounts.append(a)
        first_sign_in_creates(w, a, "G0", "google")
        _, s0 = sign_in(w, a, "G0", landing=("account",))
        write_in_session(w, a, s0, ["G0"], "account_security", ("account",), "Lp", "link", provider="p")
        _, s2 = sign_in(w, a, "G0", landing=("team", "TY"))
        write_in_session(w, a, s2, ["G0"], "account_security", ("account",), "GH", "link", provider="github")
        _, so = sign_in(w, a, "G0", landing=("account",))
        with_unflagged(w, ("p",), enrol, w, a, so, ["G0"], "T")
        _, s3 = sign_in(w, a, "GH", "T", landing=("team", "TY"))
        unlink(w, a, s3, ["GH"], "G0")
        _, sp = sign_in(w, a, "Lp", "T", landing=("team", "TX"))
        tok = pat_mint(w, a, sp, [], "TX")
        if act == "unlink":
            unlink(w, a, tok.proofs, [], "GH")
        else:
            sign_out_everywhere(w, a, tok.proofs, [], by_pat=True)
        w.armed, w.step_up_armed = True, True
        c(act + ": the account level", trust(w, a, ("account",)), A())
        c(act + ": flagged p alone", sign_in(w, a, "Lp", landing=("account",))[0], "challenge")


@scenario("W145")
def w145(c):
    """A link another lineage wrote before the first enrolment stands for the second factor only once
    proven beside a held factor, and is a risk signal at every sign-in until then (Google flagged,
    legacy reopened)."""
    w = world()
    g = w.providers["oidc"]
    g.flag()
    w.reopened_sig["oidc"] = {("legacy", g.issuer)}
    a = Account(["TL"]).add(Cred("P", "password"))
    _, thief = sign_in(w, a, "P", landing=("team", "TL"))
    write_in_session(w, a, thief, ["P"], "account_security", ("account",), "Gt", "link", provider="oidc")
    c("the owner's enrolment on the password alone, the thief's link protecting", enrol(w, a, None, ["P"], "T"), False)
    admin_reset(w, a)
    forced_rotation(w, a)
    enrol(w, a, None, ["P"], "T")
    c("the thief's Google alone", sign_in(w, a, "Gt", landing=("team", "TL"))[0], "challenge")
    b = Account(["TL"]).add(Cred("P", "password"))
    _, sb = sign_in(w, b, "P", landing=("team", "TL"))
    write_in_session(w, b, sb, ["P"], "account_security", ("account",), "Gb", "link", provider="oidc")
    admin_reset(w, b)
    forced_rotation(w, b)
    enrol(w, b, None, ["P"], "T")
    sign_in(w, b, "Gb", "T", landing=("team", "TL"))
    c("the owner's own Google, once proven beside its factor, alone", sign_in(w, b, "Gb", landing=("team", "TL"))[0], "full")
    c("the platform's on_risk, no signal: the thief's Google alone", sign_in(w, a, "Gt", landing=("team", "TL"), on_risk=True)[0],
      "challenge")
    c("the same for the owner's own Google, proven", sign_in(w, b, "Gb", landing=("team", "TL"), on_risk=True)[0], "full")

@scenario("W146")
def w146(c):
    """A write a personal access token makes records the token's frozen proofs, every one of them."""
    w = world()
    w.armed, w.step_up_armed = False, False
    w.providers["p"].flagged, w.providers["p"].required_amr = False, ()
    w.orgs["X"].req = None
    o = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                            Cred("L", "link", anchors=[org_anchor("X", "p")], provider="p"))
    _, so = sign_in(w, o, "L", "T", landing=("team", "TX"))
    _, lin, _ = step_up(w, o, so, ["T"], "credentials", ("team", "TX"))
    tok = PAT(lin, "TX")
    n = Account([])
    invite(w, o, tok.proofs, [], ("team", "TX"), n, role="admin")
    c("the token's invitee's grant", n.role_anchors.get("X"), A(org_anchor("X", "p")))


@scenario("W147")
def w147(c):
    """The migration reads the account's audited sign-ins: a Google link p's controller wrote in a
    session opened through p, p's own sign-up link gone before slice 1, still records p's anchor."""
    w = world()
    w.providers["p"].flagged, w.providers["p"].required_amr = False, ()
    v = Account(["TX", "TY"], super_admin=True)
    w.accounts.append(v)
    v.audited = ("p",)
    migrate_session_link(w, v, "G", "google", 6161)
    migrate_session_link(w, v, "Lp1", "p", 6262)
    c("the migrated Google link", v.creds["G"].anchors, A(org_anchor("X", "p")))
    _, sg = sign_in(w, v, "G", landing=("account",))
    c("an enrolment on Google's proof (the account level trusts untainted proofs only)",
      enrol(w, v, sg, ["G"], "T"), False)


@scenario("W148")
def w148(c):
    """A team grant an SSO sign-in wrote before slice 1 records the providers of its team
    (OrgSSOProvider.TenantID), not of its org: the owner whose grant in q's team a sign-in through q
    wrote changes p, which belongs to another team of org X."""
    w = world()
    w.providers["p"].flagged, w.providers["p"].required_amr = False, ()
    w.add(Team("TX2", "X"))
    w.providers["q"].tenant = "TX2"
    o = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                            Cred("Lq", "link", anchors=[org_anchor("X", "q")], provider="q"))
    o.roles["X"] = "owner"
    o.teams.append("TX2")
    migrate_org_grant(w, o, "X", [("TX", ""), ("TX2", "oidc_sso")])
    c("the owner's grant", o.role_anchors.get("X"), A(org_anchor("X", "q")))
    _, so = sign_in(w, o, "P", "T", landing=("team", "TX"))
    c("the untainted owner changes p", change_provider(w, o, so, ["T"], "p"), True)


@scenario("W149")
def w149(c):
    """A reuse revocation of the lineage that wrote every link of an account without a password keeps
    the oldest link (DeleteSessionOIDCLinks)."""
    w = world()
    a = Account(["TL"]).add(Cred("Lp", "link", anchors=[org_anchor("X", "p")], provider="p", lineage=77),
                            Cred("GH", "link", provider="github", lineage=77))
    reuse(w, a, 77)
    c("the links left", sorted(x.cid for x in a.creds.values() if x.kind == "link"), ["Lp"])

@scenario("W150")
def w150(c):
    """A class named broken gives no hold: a level the account met until the break, and fails only by
    it, gets its deadline now, while an account that already failed it keeps its deadline. An
    unenrolled member in org Y's grace, and its token, stay full and allowed, the withdrawal made
    armed or before arming; a member that met org Y with a SHA-1 TOTP is restricted at once."""
    for armed_first in (True, False):
        w = world()
        w.armed = armed_first
        w.orgs["Y"].req = Req(deadline_passed=False, org="Y")
        a = Account(["TY"]).add(Cred("P", "password"))
        _, s = sign_in(w, a, "P", landing=("team", "TY"))
        tok = PAT(s, "TY")
        withdraw(w, "symmetric_legacy", broken=True)
        w.armed = True
        tag = "armed: " if armed_first else "at arming: "
        c(tag + "its session in org Y, its token", (use(w, a, s, ("team", "TY")), pat_use(w, a, tok)),
          ("full", "allowed"))
    w = world()
    w.orgs["Y"].req = Req(deadline_passed=False, org="Y")
    m = Account(["TY"]).add(Cred("P", "password"), Cred("S", "totp", cls="symmetric_legacy"),
                            Cred("R", "recovery", cls="symmetric"))
    c("a member that met org Y with a SHA-1 TOTP, before the break", sign_in(w, m, "P", "S", landing=("team", "TY"))[0],
      "full")
    withdraw(w, "symmetric_legacy", broken=True)
    c("named broken: its password and a code in org Y, whose deadline is now",
      sign_in(w, m, "P", "R", landing=("team", "TY"))[0], "restricted")


@scenario("W151")
def w151(c):
    """A category minimum binds the account level only while its setting level accepts a class that
    can meet it: org Z asks phishing_resistant for account_security and refuses every WebAuthn class,
    so a member of org Y and org Z steps up on its TOTP."""
    w = world()
    w.orgs["Y"].refused_classes = {"interim", "pq"}
    w.add(Org("Z"), Team("TZ", "Z"))
    w.orgs["Z"].cat_min_level["account_security"] = "phishing_resistant"
    w.orgs["Z"].refused_classes = {"interim", "pq"}
    a = Account(["TY", "TZ"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T", landing=("team", "TY"))
    c("an account-level account_security step-up on a fresh TOTP",
      step_up(w, a, s, ["T"], "account_security", ("account",))[0], True)


@scenario("W152")
def w152(c):
    """A platform narrowing's hold date is per rise, global: a TOTP enrolled over a classical
    transport is held and counts, at every level, until the platform's narrowing to post-quantum
    reaches its hold date; then the account is restricted."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric", transport="classical"))
    y = Account(["TY"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric", transport="classical"))
    platform_narrow(w, pq=True)
    c("before the hold date: password and TOTP in org L", sign_in(w, a, "P", "T", landing=("team", "TL"))[0],
      "full")
    c("before it: password and TOTP in org Y, which inherits the narrowing",
      sign_in(w, y, "P", "T", landing=("team", "TY"))[0], "full")
    w.narrowing_due = True
    c("after it: password and TOTP in org L", sign_in(w, a, "P", "T", landing=("team", "TL"))[0], "restricted")


@scenario("W153")
def w153(c):
    """Per family: a push never stands for the second factor (Entra ID's phone sign-in, swk; an Okta
    push, swk), its value being on no family's list; Okta's pop and phr count only beside pwd, as
    Okta signs either in without user verification; Google's hwk and a generic issuer's stand only
    beside a knowledge factor; a generic issuer's swk never counts. Setting a provider's family is the untainted-only widening."""
    w = world()
    rows = [("entra", ("swk",), ("swk", "rsa", "mfa"), "Entra phone sign-in (swk)", "restricted"),
            ("okta", ("swk",), ("okta_verify", "swk"), "an Okta push (swk)", "restricted"),
            ("okta", ("pop",), ("pop",), "Okta pop alone (a YubiKey, Touch ID)", "restricted"),
            ("okta", ("phr",), ("okta_verify", "phr"), "Okta phr alone (FastPass)", "restricted"),
            ("okta", ("pwd", "pop"), ("pwd", "pop"), "Okta pwd beside pop", "full"),
            ("generic", ("hwk", "pin"), ("hwk", "pin"), "a generic issuer's hwk beside a PIN", "full"),
            ("generic", ("hwk",), ("hwk", "pin"), "a generic issuer's hwk alone", "restricted"),
            ("generic", ("swk", "pin"), ("swk", "pin"), "a generic issuer's swk beside a PIN", "restricted"),
            ("generic", ("sc", "hwk"), ("sc", "hwk"), "a generic issuer's sc beside hwk", "restricted"),
            ("generic", ("sc", "hwk", "pin"), ("sc", "hwk", "pin"), "its sc and hwk beside a PIN", "restricted")]
    for i, (fam, need, asserted, label, want) in enumerate(rows):
        pr = Provider("f%d" % i, org="X", family=fam)
        w.add(pr)
        w.orgs["X"].providers.append(pr.pid)
        pr.flag(need, asserted=asserted)
        a = Account(["TX"])
        first_sign_in_creates(w, a, "L", pr.pid)
        c(label, sign_in(w, a, "L")[0], want)
    w.orgs["X"].req = None
    o = Account(["TX"])
    first_sign_in_creates(w, o, "Lq", "q")
    _, so = sign_in(w, o, "Lq", landing=("team", "TX"))
    c("an owner signing in through q sets p's family", set_family(w, o, so, ["Lq"], "p", "okta"), False)


@scenario("W154")
def w154(c):
    """A hold and a deadline never stack: a member who met org Y's aal2 over a classical transport,
    org Y narrowing its enrolment transport to post-quantum on day 100, removed and re-added on day
    102, counts its factor there until day 107, the hold date, which is its deadline at org Y: the
    hold was the grace."""
    t = Timeline([("aal2", "symmetric", None, "classical")])
    t.join("org Y", TReq("Y", "aal2", setter="org Y"), -30)
    t.narrow("org Y", 100, pq=True)
    t.leave("org Y")
    t.join("org Y", TReq("Y", "aal2", setter="org Y"), 102)
    c("re-added on day 102: days 102 and 106", [t.outcome("org Y", d) for d in (102, 106)], ["full", "full"])
    c("day 107: the outcome; the deadline", (t.outcome("org Y", 107), t.deadline_of("org Y")), ("restricted", 107))


@scenario("W155")
def w155(c):
    """An org grant written before slice 1 records the org's providers the account links, whatever
    their DefaultRole: an admin an invitation made, linking q (DefaultRole member), holds org:X/q
    on its org grant and never changes q."""
    w = world()
    w.providers["q"].flagged, w.providers["q"].required_amr = False, ()
    k = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    k.roles["X"], k.team_roles["TX"] = "admin", "admin"
    migrate_session_link(w, k, "Lq", "q", 7171)
    migrate_org_grant(w, k, "X", [("TX", "")])
    c("its org grant", k.role_anchors.get("X"), A(org_anchor("X", "q")))
    _, sk = sign_in(w, k, "P", "T", landing=("team", "TX"))
    c("it changes q on an untainted step-up", change_provider(w, k, sk, ["T"], "q"), False)


@scenario("W156")
def w156(c):
    """At Entra ID, hwk stands alone: Entra asserts it only for Windows Hello for Business and
    multi-factor certificate authentication, both phishing-resistant. ngcmfa and rsa, asserted
    beside it, never count by themselves."""
    w = world()
    e = Provider("e", org="X", family="entra")
    w.add(e)
    w.orgs["X"].providers.append("e")
    a = Account(["TX"])
    first_sign_in_creates(w, a, "L", "e")
    e.flag([("hwk",)], asserted=("hwk", "mfa", "ngcmfa"))
    c("a Windows Hello for Business token, required_amr [[hwk]]", sign_in(w, a, "L")[0], "full")
    e.flag(("ngcmfa",), asserted=("hwk", "mfa", "ngcmfa"))
    c("the same token, required_amr ngcmfa", sign_in(w, a, "L")[0], "restricted")
    e.flag(("hwk",), asserted=("hwk", "mfa", "rsa"))
    c("a multi-factor certificate token, required_amr hwk", sign_in(w, a, "L")[0], "full")
    e.flag(("rsa",), asserted=("hwk", "mfa", "rsa"))
    c("the same token, required_amr rsa", sign_in(w, a, "L")[0], "restricted")


@scenario("W157")
def w157(c):
    """A grant written before slice 1 records its granter's grant, as migrated: the admin an owner
    p's controller held invited, or promoted, never widens p, and an account q alone protects stays
    protected when it turns q off."""
    for how in ("invited", "promoted"):
        w = world()
        w.accounts = []
        w.providers["p"].flagged, w.providers["p"].required_amr = False, ()
        o = Account(["TX"])
        first_sign_in_creates(w, o, "Lp", "p")
        v = Account(["TX"])
        first_sign_in_creates(w, v, "Lp", "p")
        _, sv = sign_in(w, v, "Lp", landing=("account",))
        enrol(w, v, sv, ["Lp"], "T")
        migrate_org_grant(w, o, "X", [("TX", "")])
        s = Account([]).add(Cred("P", "password"))
        s.roles["X"], s.team_roles["TX"], s.teams, s.default_team = "admin", "admin", ["TX"], "TX"
        migrate_org_grant(w, s, "X", [("TX", "")], granters=[o])
        c(how + ": its grant", s.role_anchors.get("X"), A(org_anchor("X", "p")))
        enrol(w, s, None, ["P"], "T")
        _, ss = sign_in(w, s, "P", "T", landing=("team", "TX"))
        c(how + ": it turns p's flag on", change_provider(w, s, ss, ["T"], "p", widens=True), False)
        w.providers["q"].flag()
        v2 = Account(["TX"])
        first_sign_in_creates(w, v2, "Lq", "q")
        c(how + ": it turns flagged q off", set_flag(w, s, ss, ["T"], "q", on=False), True)
        c(how + ": an account q alone protected", protected(w, v2), True)


@scenario("W158")
def w158(c):
    """An unconfirmed link is no multi-factor proof for a step-up either: under on_risk, a stolen
    password's session never removes the owner's factor on the thief's own Google; the owner's
    Google, once proven beside its factor, does."""
    for confirmed in (False, True):
        w = world()
        g = w.providers["oidc"]
        g.flag()
        g.auth_time = True
        w.reopened_sig["oidc"] = {("legacy", g.issuer)}
        a = Account(["TL"]).add(Cred("P", "password"))
        _, lin = sign_in(w, a, "P", landing=("team", "TL"))
        write_in_session(w, a, lin, ["P"], "account_security", ("account",), "G", "link", provider="oidc")
        c("the owner's enrolment on the password alone, the thief's link protecting",
          enrol(w, a, None, ["P"], "T"), False)
        with_unflagged(w, ("oidc",), enrol, w, a, None, ["P"], "T")
        if confirmed:
            sign_in(w, a, "G", "T", landing=("team", "TL"))
        _, st = sign_in(w, a, "P", landing=("team", "TL"), on_risk=True, risk=False)
        c(("confirmed" if confirmed else "unconfirmed") + ": the factor removed on a fresh proof of G",
          remove_factor(w, a, st, ["G"], "T"), confirmed)


@scenario("W159")
def w159(c):
    """A removal no proof authorized keeps what the removed primary counted for at the account level:
    an auto-linked (mail) link counted for nothing, so its unlink before arming leaves an SSO-only
    account through flagged q its account level and its enrolment on q."""
    w = world()
    w.orgs["X"].req = w.orgs["Y"].req = None
    w.providers["q"].flag()
    w.step_up_armed = False
    a = Account(["TX", "TY"])
    w.accounts.append(a)
    first_sign_in_creates(w, a, "Lq", "q")
    auto_link(w, a, "GH", "github")
    _, s = sign_in(w, a, "Lq", landing=("account",))
    unlink(w, a, s, ["Lq"], "GH")
    w.step_up_armed = True
    c("the account level", trust(w, a, ("account",)), A(org_anchor("X", "q")))
    _, s2 = sign_in(w, a, "Lq", landing=("account",))
    c("enrolment on q's fresh proof", enrol(w, a, s2, ["Lq"], "T"), True)


@scenario("W160")
def w160(c):
    """Re-enabling a token lifts the first enrolment's disabling, a super-admin's pinless one
    included; a token its owner disabled is refused."""
    w = world()
    w.orgs["X"].req = None
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    w.super_admin_req = None
    _, s = sign_in(w, sa, "P", landing=("team", "TL"))
    tok = pat_mint(w, sa, s, ["P"], None)
    enrol(w, sa, None, ["P"], "T")
    _, s2 = sign_in(w, sa, "P", "T", landing=("team", "TL"))
    pat_enable(w, sa, s2, ["T"], tok)
    c("the pinless token re-enabled", pat_use(w, sa, tok), "allowed")
    a = Account(["TL"]).add(Cred("P", "password"))
    _, sa2 = sign_in(w, a, "P", landing=("team", "TL"))
    t2 = pat_mint(w, a, sa2, ["P"], "TL")
    t2.enabled = False
    c("a disabled token", pat_use(w, a, t2), "refused")


@scenario("W161")
def w161(c):
    """The first enrolment ends every lineage of the account, its caller's bearer included, and opens its caller's new
    root: another lineage; the enrolling bearer; the caller's new root."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    _, s = sign_in(w, a, "P", landing=("team", "TL"))
    _, other = sign_in(w, a, "P", landing=("team", "TL"))
    enrol(w, a, s, [], "T")
    root = getattr(a, "caller_root", None)
    c("another lineage", use(w, a, other, ("team", "TL")), "revoked")
    c("the enrolling bearer; the caller's new root",
      (use(w, a, s, ("team", "TL")), use(w, a, root, ("team", "TL")) if root else None), ("revoked", "full"))


@scenario("W162")
def w162(c):
    """W90's account built before slice 1, its sign-ins through p audited: the migrated GitHub link
    carries org:X/p yet counts at the account level for nothing, so once Google is unlinked flagged p
    alone is still challenged."""
    w = world()
    w.orgs["X"].req = w.orgs["Y"].req = None   # nothing binds while the account is built
    a = Account(["TX", "TY"])
    w.accounts.append(a)
    first_sign_in_creates(w, a, "G0", "google")
    a.audited = ("p",)
    migrate_session_link(w, a, "Lp", "p", 1001)
    migrate_session_link(w, a, "GH", "github", 1002)
    _, s0 = sign_in(w, a, "G0", landing=("account",))
    c("an enrolment on Google's proof alone, flagged p protecting", enrol(w, a, s0, ["G0"], "T"), False)
    with_unflagged(w, ("p",), enrol, w, a, s0, ["G0"], "T")
    _, s1 = sign_in(w, a, "Lp", "T", landing=("account",))
    c("Google unlinked on p and the factor", unlink(w, a, s1, ["T"], "G0"), True)
    w.orgs["X"].req, w.orgs["Y"].req = Req(org="X"), Req(org="Y")
    c("the account level", trust(w, a, ("account",)), A())
    c("flagged p alone at the account level", sign_in(w, a, "Lp", landing=("account",))[0], "challenge")


MUTANTS.update({
    "migration_ignores_granter": "the migration ignores the granter of a grant written before slice 1",
    "unconfirmed_multi_elsewhere": "an unconfirmed link is multi-factor outside Rule 11's skip",
    "mail_ghost_narrows": "a removal no proof authorized keeps what a left-out mail primary carries",
    "pinless_enable_keeps_floor": "a pinless token the first enrolment disabled stays refused once re-enabled",
    "disabled_token_used": "a disabled token passes Use",
    "enrol_revokes_own_lineage": "the first enrolment revokes the lineage that enrols",
    "migrated_link_uncapped": "a link a session wrote before slice 1 counts at the account level for every anchor it records",
})


@scenario("W163")
def w163(c):
    """A rise's hold counts a factor only for the requirements it met before the rise: SHA-1
    withdrawn on day 100, a member of org Y joins org Z on day 102: org Y full, org Z in its own
    grace from day 102, restricted on day 109."""
    t = Timeline([("aal2", "symmetric_legacy")])
    t.join("org Y", TReq("Y", "aal2", setter="org Y"), 0)
    t.withdraw("symmetric_legacy", 100)
    t.join("org Z", TReq("Z", "aal2", setter="org Z"), 102)
    c("day 102: org Y, org Z", (t.outcome("org Y", 102), t.outcome("org Z", 102)), ("full", "grace"))
    c("org Z's deadline; day 109", (t.deadline_of("org Z"), t.outcome("org Z", 109)), (109, "restricted"))


@scenario("W164")
def w164(c):
    """A failure the account's own act causes gets no grace: an account that meets org X removes its
    only factor on an account_security step-up, and org X's deadline is now, where a failure from
    elsewhere would get the grace."""
    w = world()
    w.orgs["X"].req.deadline_passed = False
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    out, s = sign_in(w, a, "P", "T")
    c("password and TOTP in org X", out, "full")
    c("it removes the TOTP", remove_factor(w, a, s, ["T"], "T"), True)
    c("then the password alone in org X", sign_in(w, a, "P")[0], "restricted")
    b = Account(["TX"]).add(Cred("P", "password"))
    c("an account that never met org X, the password alone", sign_in(w, b, "P")[0], "full")


@scenario("W165")
def w165(c):
    """A platform narrowing made before arming has the same hold date: its factor stays held, an open
    session and its token stay full and allowed, the factor and a code sign in, and the factor
    proves an enrolment until the hold date; after it, an account whose only factor the narrowing
    excludes is restricted, armed or not."""
    w = world()
    w.armed, w.step_up_armed = False, False
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric", transport="classical"),
                            Cred("R", "recovery", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T", landing=("team", "TL"))
    tok = pat_mint(w, a, s, [], "TL")
    platform_narrow(w, pq=True)
    c("held: the TOTP, the codes", (held(w, a, a.creds["T"]), held(w, a, a.creds["R"])), (True, True))
    c("the open session, its token", (use(w, a, s, ("team", "TL")), pat_use(w, a, tok)), ("full", "allowed"))
    c("a new sign-in with the TOTP; with a code",
      (sign_in(w, a, "P", "T", landing=("team", "TL"))[0], sign_in(w, a, "P", "R", landing=("team", "TL"))[0]),
      ("full", "full"))
    c("a post-quantum TOTP enrolled on the TOTP", enrol(w, a, None, ["T"], "T2"), True)
    b = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric", transport="classical"))
    w.narrowing_due = True
    c("after the hold date: an account with no other factor, the TOTP",
      sign_in(w, b, "P", "T", landing=("team", "TL"))[0], "restricted")


@scenario("W166")
def w166(c):
    """The platform refuses on_risk until the adaptive signals ship (slice 5): with slice 4 deployed,
    the password alone in org L is challenged as under every_login; with slice 5, no signal skips
    the held factor."""
    for slice_, want in ((4, "challenge"), (5, "full")):
        w = world()
        w.slice = slice_
        a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
        c("slice %d, the platform's on_risk, no signal: the password alone in org L" % slice_,
          sign_in(w, a, "P", landing=("team", "TL"), on_risk=True)[0], want)


@scenario("W167")
def w167(c):
    """A record written before slice 1 that the migration has not reached carries no anchor field,
    and slice-1 code reads it as the migration records it, at its first read: a lineage opened
    through p before slice 1 links Google after slice 1 ships and before the migration runs."""
    w = world()
    w.armed, w.step_up_armed = False, False
    w.providers["p"].flagged, w.providers["p"].required_amr = False, ()
    v = Account(["TX", "TY"])
    lp = Cred("Lp", "link", provider="p")
    lp.no_field = True
    v.add(lp)
    w.accounts.append(v)
    s = legacy_session(w, v)
    write_in_session(w, v, s, [], "account_security", ("account",), "G", "link", provider="google")
    c("the Google link it writes", v.creds["G"].anchors, A(org_anchor("X", "p")))
    c("p's link, read once and stored", v.creds["Lp"].anchors, A(org_anchor("X", "p")))


@scenario("W168")
def w168(c):
    """The seam reports a pod unknown again once its last successful ledger read is older than three
    arm-poll periods, three failed polls, and second-factor enforcement then serves no authenticated
    request from slice 3 on, armed or not; the next successful read serves again, the pod armed as
    before. A pod is unknown until its first committed read, booted with the hatch or not, and arms only
    from the entries a majority acknowledged; a read that falls back to the primary's own entry arms a step
    only on a claim a majority acknowledged and makes no pod known."""
    w = world()
    w.apply_records.add("enforcement")
    pod = Pod(w)
    pod.poll(True)
    for _ in range(STALE_PERIODS - 1):
        pod.poll(False)
    c("two failed polls after a read: serves", pod.serves(), True)
    pod.poll(False)
    c("a third, its last read now older than three periods: serves", pod.serves(), False)
    pod.poll(True)
    c("a successful read: serves; armed", (pod.serves(), "enforcement" in pod.armed), (True, True))
    c("a pod booted without the hatch, before any poll: serves", Pod(w).serves(), False)
    w3 = world()
    w3.apply_records = {"records", "enforcement"}
    pod3 = Pod(w3)
    pod3.poll(True)
    w3.apply_records.add("step_up")
    w3.uncommitted = {"step_up"}
    pod3.poll(True)
    unacked = "step_up" in pod3.armed
    w3.uncommitted = set()
    pod3.poll(True)
    c("an apply record a majority has not acknowledged: a read arms it; once acknowledged",
      (unacked, "step_up" in pod3.armed), (False, True))
    w4 = world()
    w4.apply_records = {"records", "enforcement", "step_up"}
    w4.finished, w4.apply_done, w4.acked = {"records"}, {"records"}, {"records", "step_up"}
    pod4 = Pod(w4)
    pod4.poll(False, fallback=True)
    c("the committed read failing, the primary's own entry answering: a claim not acknowledged, armed",
      "enforcement" in pod4.armed, False)
    c("the same read: an acknowledged claim, its apply not finished, armed; a finished apply, armed; the pod known",
      ("step_up" in pod4.armed, "records" in pod4.armed, pod4.known()), (True, True, False))
    w2 = world()
    w2.apply_records, w2.slice = set(), 2
    c("slice 2 deployed, a pod booted with the hatch that has read nothing: serves", Pod(w2, hatch=True).serves(), True)
    w2.slice = 3
    c("slice 3 deployed, its step not applied, the same pod: serves", Pod(w2, hatch=True).serves(), False)


@scenario("W169")
def w169(c):
    """An arm step's pre-claim check (PreApply) is fail-closed: it refuses while the fleet registry
    lists a live server or runner whose binary lacks the step's capability or carries no capability
    field, cannot be read, or lists no live server; once every live record carries it, the step
    claims."""
    w = world()
    w.apply_records, w.floor, w.armed, w.step_up_armed = set(), set(), False, False
    w.fleet = [{"mfa-v1", "mfa-step-up-v1"}, set()]
    c("a live server without mfa-v1: mfa-enforcement-armed", arm(w, "enforcement"), "refused before the claim")
    c("nothing claimed, nothing armed", ("enforcement" in w.apply_records, w.armed), (False, False))
    w.fleet = None
    c("the registry unreadable", arm(w, "enforcement"), "refused before the claim")
    w.fleet = [{"mfa-v1", "mfa-step-up-v1"}, None]
    c("a live server with no capability field", arm(w, "enforcement"), "refused before the claim")
    w.fleet = [("runner", {"mfa-v1", "mfa-step-up-v1"})]
    c("no live server, a runner only", arm(w, "enforcement"), "refused before the claim")
    w.fleet = [{"mfa-v1", "mfa-step-up-v1"}, ("runner", set())]
    c("a live runner without mfa-v1", arm(w, "enforcement"), "refused before the claim")
    w.fleet = [{"mfa-v1", "mfa-step-up-v1"}, ("runner", {"mfa-v1"})]
    c("every live server and runner with it: mfa-enforcement-armed", arm(w, "enforcement"), "applied")


@scenario("W170")
def w170(c):
    """A token's act is authorized by every one of its frozen proofs (Rule 3), as its write records
    them all (Rule 4): the platform lifts sign_in_config's maximum age; an owner's token minted in a
    lineage opened through p and stepped up on its TOTP turns flagged q off, which ends no
    protection."""
    w = world()
    w.accounts = []
    w.providers["q"].flag()
    w.max_age["sign_in_config"] = None
    v = Account(["TX", "TY"])
    first_sign_in_creates(w, v, "Lq", "q")
    o = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                            Cred("L", "link", anchors=[org_anchor("X", "p")], provider="p"))
    _, so = sign_in(w, o, "L", "T", landing=("team", "TX"))
    _, lin, _ = step_up(w, o, so, ["T"], "credentials", ("team", "TX"))
    tok = PAT(lin, "TX")
    c("the token turns flagged q off", set_flag(w, o, tok.proofs, [], "q", on=False), True)
    c("an account q alone protected", protected(w, v), True)


@scenario("W171")
def w171(c):
    """During a level's grace the level still binds the account at the strongest requirement its held
    factors meet there: org Y raised to phishing_resistant, an account that met its aal2 with a TOTP,
    in its grace there, keeps a token without proof refused, its password and TOTP full."""
    w = world()
    a = Account(["TY"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    tok = PAT([Proof(a.creds["P"])], "TY")
    c("before the raise: the token without proof", pat_use(w, a, tok), "refused")
    w.orgs["Y"].req = Req("phishing_resistant", deadline_passed=False, org="Y")
    c("raised, in the account's grace: the token without proof", pat_use(w, a, tok), "refused")
    c("its password and TOTP in org Y", sign_in(w, a, "P", "T", landing=("team", "TY"))[0], "full")
    w2 = world()
    w2.orgs["Y"].req = Req("aal2", deadline_passed=False, org="Y")
    b = Account(["TY"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    c("org Y's grace running for others, an account that meets it: a token without proof",
      pat_use(w2, b, PAT([Proof(b.creds["P"])], "TY")), "refused")


@scenario("W179")
def w179(c):
    """A deadline remembers the strongest minimum level the level failed the account at: a TOTP
    owner under the platform's phishing_resistant, demoted to member on day 3 and promoted owner
    again on day 12, or removed on day 3 and re-added owner on day 12, more than a grace past
    either, is restricted on day 12."""
    owner = lambda: TReq("org:owner", "phishing_resistant", setter="platform")
    member = lambda: TReq("org:member", "aal2", setter="platform")
    t = Timeline([("aal2", "symmetric")])
    t.join("org A", owner(), 0)
    t.set("org A", member(), 3)
    t.set("org A", owner(), 12)
    c("demoted on day 3, promoted again on day 12: day 12", t.outcome("org A", 12), "restricted")
    v = Timeline([("aal2", "symmetric")])
    v.join("org A", owner(), 0)
    v.join("org B", TReq("B", "phishing_resistant", setter="org B"), 0)
    v.set("org A", member(), 3)
    v.set("org B", TReq("B", "aal2", setter="org B"), 4, policy=True)
    v.set("org A", owner(), 12)
    c("org B's own policy edit between the demotion and the promotion: day 12", v.outcome("org A", 12), "restricted")
    u = Timeline([("aal2", "symmetric")])
    u.join("org A", owner(), 0)
    u.join("org B", member(), 0)
    u.leave("org A")
    u.evaluate(3)
    u.join("org A", owner(), 12)
    c("removed on day 3, re-added owner on day 12: day 12", u.outcome("org A", 12), "restricted")


@scenario("W180")
def w180(c):
    """What the account still meets keeps binding during a grace, and losing it by its own act or by
    a class named broken restricts at once, inside a running grace too: org Y raised to
    phishing_resistant, its grace running."""
    w = world()
    w.orgs["Y"].req = Req("phishing_resistant", deadline_passed=False, org="Y")
    a = Account(["TY"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    out, s = sign_in(w, a, "P", "T", landing=("team", "TY"))
    c("in the grace, password and TOTP", out, "full")
    c("it removes its TOTP", remove_factor(w, a, s, ["T"], "T"), True)
    c("then the password alone", sign_in(w, a, "P", landing=("team", "TY"))[0], "restricted")
    b = Account(["TY"]).add(Cred("P", "password"), Cred("S", "totp", cls="symmetric_legacy"),
                            Cred("R", "recovery", cls="symmetric"))
    c("an account in the same grace on a SHA-1 TOTP", sign_in(w, b, "P", "S", landing=("team", "TY"))[0], "full")
    withdraw(w, "symmetric_legacy", broken=True)
    c("SHA-1 named broken: its password and a code", sign_in(w, b, "P", "R", landing=("team", "TY"))[0],
      "restricted")


@scenario("W181")
def w181(c):
    """A hold date that passed before requirements were armed gives the grace from the first armed
    evaluation: org Y narrows its enrolment transport on day 0, requirements arm on day 20."""
    t = Timeline([("aal2", "symmetric", None, "classical")], armed_from=20)
    t.join("org Y", TReq("Y", "aal2", setter="org Y"), -30)
    t.narrow("org Y", 0, pq=True)
    c("day 20, the first armed evaluation: the outcome; the deadline",
      (t.outcome("org Y", 20), t.deadline_of("org Y")), ("grace", 27))
    c("day 27", t.outcome("org Y", 27), "restricted")


@scenario("W182")
def w182(c):
    """Under a hold, the account holding codes beside its SHA-1 TOTP, a requirement the factor met
    before the rise is a minimum level of that setting level: a promotion inside the hold keeps the level bound at what the held factor meets until the
    hold date, which restricts it inside the promotion's grace; a no-op re-save of the level's policy
    inside the hold changes nothing."""
    t = Timeline([("aal2", "symmetric_legacy")])
    t.join("org Y", TReq("Y member", "aal2", setter="org Y"), 0)
    t.withdraw("symmetric_legacy", 100)
    t.set("org Y", TReq("Y owner", "phishing_resistant", setter="org Y"), 102)
    c("promoted on day 102: days 103 and 107", [t.outcome("org Y", d) for d in (103, 107)], ["grace", "restricted"])
    w = world()
    w.orgs["Y"].req = Req("aal2", org="Y")
    a = Account(["TY"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric_legacy"))
    withdraw(w, "symmetric_legacy", broken=False)
    w.orgs["Y"].req = Req("aal2", org="Y")
    c("inside the hold, org Y's policy saved again unchanged: password and TOTP",
      sign_in(w, a, "P", "T", landing=("team", "TY"))[0], "full")


@scenario("W183")
def w183(c):
    """A method no longer allowed is a rise: org Y stops allowing TOTP on day 100; a TOTP member stays
    full until the hold date, day 107, then is restricted."""
    t = Timeline([("aal2", "symmetric", None, "pq", "totp")])
    t.join("org Y", TReq("Y", "aal2", setter="org Y"), 0)
    t.narrow("org Y", 100, methods={"webauthn"})
    c("days 102 and 107", [t.outcome("org Y", d) for d in (102, 107)], ["full", "restricted"])


@scenario("W184")
def w184(c):
    """New enrolments follow a rise at once, inside its hold too: a SHA-1 TOTP while SHA-1's
    withdrawal holds; a TOTP over a classical transport while the platform's post-quantum narrowing
    holds; a post-quantum one."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    withdraw(w, "symmetric_legacy", broken=False)
    c("a SHA-1 TOTP enrolled", enrol(w, a, None, ["T"], "T2", cls="symmetric_legacy"), False)
    platform_narrow(w, pq=True)
    c("a TOTP over a classical transport", enrol(w, a, None, ["T"], "T3", transport="classical"), False)
    c("a post-quantum TOTP", enrol(w, a, None, ["T"], "T4"), True)
    c("an ES256 key (classical_256)", enrol(w, a, None, ["T"], "K", kind="webauthn", cls="classical_256"), False)


@scenario("W185")
def w185(c):
    """A super-admin whose WebAuthn key met the platform's phishing_resistant member requirement
    removes it, its TOTP still meeting super_admin: what its own act took restricts it at once, and
    the platform level's deadline, which remembers the stronger minimum, does not clear."""
    w = world()
    w.platform_member_req = Req("phishing_resistant", deadline_passed=False)
    s = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                                             Cred("K", "webauthn", cls="interim"))
    out, ss = sign_in(w, s, "P", "K", landing=("team", "TL"))
    c("password and key in org L", out, "full")
    c("it removes the key", remove_factor(w, s, ss, ["K"], "K"), True)
    c("then password and TOTP in org L", sign_in(w, s, "P", "T", landing=("team", "TL"))[0], "restricted")


@scenario("W194")
def w194(c):
    """Only the platform policy names a class broken: org Y's attempt to name SHA-1 broken is
    refused, and its member's SHA-1 TOTP still counts there."""
    w = world()
    a = Account(["TY"]).add(Cred("P", "password"), Cred("S", "totp", cls="symmetric_legacy"))
    c("org Y names SHA-1 broken", level_withdraw(w, "Y", "symmetric_legacy", broken=True), "refused")
    c("its member, password and SHA-1 TOTP in org Y", sign_in(w, a, "P", "S", landing=("team", "TY"))[0], "full")


@scenario("W195")
def w195(c):
    """A hold date that passed before requirements were armed gives the grace from the first armed
    evaluation: org Y narrows its enrolment transport before arming, the hold ends, then
    requirements arm: a member's session and its token stay full and allowed in the grace, and are
    restricted and refused once its deadline passes."""
    w = world()
    w.armed, w.step_up_armed = False, False
    w.orgs["Y"].req = Req("aal2", deadline_passed=False, org="Y")
    a = Account(["TY"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric", transport="classical"))
    _, s = sign_in(w, a, "P", "T", landing=("team", "TY"))
    tok = PAT(s, "TY")
    narrow(w, "Y", pq=True)
    w.orgs["Y"].narrowing_hold = False
    w.holds_ended_unarmed = {"Y"}
    w.armed = True
    c("armed: the session, the token", (use(w, a, s, ("team", "TY")), pat_use(w, a, tok)), ("full", "allowed"))
    w.orgs["Y"].req.deadline_passed = True
    c("its deadline passed: the session, the token", (use(w, a, s, ("team", "TY")), pat_use(w, a, tok)),
      ("restricted", "refused"))


@scenario("W196")
def w196(c):
    """After the claim, the registry is read again and every live record whose binary lacks the
    step's capability is reported: a server from before slice 1 that read the floor before the claim
    joins after it."""
    w = world()
    w.apply_records, w.floor = set(), set()
    w.fleet = [{"mfa-records-v1", "mfa-v1", "mfa-step-up-v1"}]
    c("mfa-records-armed on a healthy registry", arm(w, "records"), "applied")
    late = set()
    w.fleet.append(late)
    c("re-read after the claim: the late server reported", post_claim_report(w, "records"), [late])
    c("an armed server's periodic re-read: it reports it", pod_reread_report(w), [late])


@scenario("W197")
def w197(c):
    """The at-once restriction ends once the account meets again what it lost; the level's deadline
    stays: W180's account, its TOTP removed inside org Y's grace, enrols a TOTP again and is back in
    the grace."""
    w = world()
    w.orgs["Y"].req = Req("phishing_resistant", deadline_passed=False, org="Y")
    a = Account(["TY"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T", landing=("team", "TY"))
    remove_factor(w, a, s, ["T"], "T")
    c("its TOTP removed: the password alone", sign_in(w, a, "P", landing=("team", "TY"))[0], "restricted")
    c("it enrols a TOTP again on its password", enrol(w, a, None, ["P"], "T2"), True)
    c("then password and the new TOTP", sign_in(w, a, "P", "T2", landing=("team", "TY"))[0], "full")


@scenario("W208")
def w208(c):
    """Every later slice that adds a protection source, a factor kind or a primary kind registers
    its own explicit-only step, after mfa-step-up-armed, with the fleet check and the floor at its
    claim: until a pod reads its apply record the new act is refused; a binary reads a factor of a
    kind it does not know as enrolled, never held."""
    w = world()
    w.apply_records, w.floor = {"records", "enforcement"}, {"records", "enforcement"}
    c("slice 6's step before mfa-step-up-armed", arm(w, "idp_trust"), "refused before the claim")
    arm(w, "step_up")
    w.idp_trust_armed = w.webauthn_armed = w.passkey_armed = False
    o = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, so = sign_in(w, o, "P", "T")
    c("unread: p's flag turned on; a WebAuthn key; a passkey",
      (set_flag(w, o, so, ["T"], "p", on=True), enrol(w, o, None, ["T"], "K", kind="webauthn", cls="interim"),
       enrol(w, o, None, ["T"], "PK", kind="passkey", cls="interim")), (False, False, False))
    for step in LATE_STEPS:
        arm(w, step)
    c("claimed: the floor holds the three steps", {"idp_trust", "webauthn", "passkey"} <= w.floor, True)
    c("a slice-5 binary boots", boot_binary(w, knows=("records", "enforcement", "step_up")), "refused")
    w2 = world()
    w2.known_kinds = {"totp", "recovery", "passkey"}
    KNOWN_KINDS_OVERRIDE[0] = w2.known_kinds
    a = Account(["TL"]).add(Cred("P", "password"), Cred("K", "webauthn", cls="interim"))
    try:
        c("a slice-6 binary, an account with only a WebAuthn key: the password alone",
          sign_in(w2, a, "P", landing=("team", "TL"))[0], "restricted")
    finally:
        KNOWN_KINDS_OVERRIDE[0] = None


@scenario("W209")
def w209(c):
    """Meeting a level for a moment buys no grace: a deadline set again within one enrolment grace of
    its clearing takes back the date it had. A link that met the level, lost to a reuse revocation
    the account's replayed refresh token triggers, re-linked and lost again, under the platform's
    requirement; the same for a super-admin."""
    for who, setter in (("an account", "org X"), ("a super-admin", "platform")):
        t = Timeline([("aal2", "link")])
        t.join("scope", TReq("R", "aal2", setter=setter), 0)
        t.drop(("aal2", "link"), 1)
        t.regain(("aal2", "link"), 2)
        t.drop(("aal2", "link"), 3)
        c(who + ": the deadline; day 8", (t.deadline_of("scope"), t.outcome("scope", 8)), (8, "restricted"))


@scenario("W210")
def w210(c):
    """The account's own act removing a link it needed there restricts it at once, its deadline from
    now; a removal no proof authorized, a reuse revocation's, gets the grace from now, what the removed
    link met there binding until that deadline: a link that met org X, its only credential meeting it
    there, removed on day 5."""
    t = Timeline([("aal2", "link")])
    t.join("org X", TReq("X", "aal2", setter="org X"), 0)
    t.drop(("aal2", "link"), 5, own=True)
    c("unlinked by its own act on day 5: day 5; the deadline", (t.outcome("org X", 5), t.deadline_of("org X")),
      ("restricted", 5))
    u = Timeline([("aal2", "link")])
    u.join("org X", TReq("X", "aal2", setter="org X"), 0)
    u.drop(("aal2", "link"), 5)
    c("removed by a reuse revocation on day 5: day 5; the deadline", (u.outcome("org X", 5), u.deadline_of("org X")),
      ("restricted", 12))
    s = Timeline([("aal2", "link")])
    s.join("org X", TReq("X", "aal2", setter="org X"), 0)
    s.drop(("aal2", "link"), 5, own=True, via="signout")
    c("removed by its own sign-out everywhere on day 5: day 5; the deadline",
      (s.outcome("org X", 5), s.deadline_of("org X")), ("restricted", 5))


@scenario("W211")
def w211(c):
    """The own act's deadline is from now, with the minimum it remembers: an account that met org Y
    removes its TOTP, org Y raises, and a TOTP enrolled again meets the minimum it lost but not the
    level: restricted."""
    w = world()
    w.orgs["Y"].req = Req("aal2", deadline_passed=False, org="Y")
    a = Account(["TY"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T", landing=("team", "TY"))
    remove_factor(w, a, s, ["T"], "T")
    w.orgs["Y"].req = Req("phishing_resistant", deadline_passed=False, org="Y")
    enrol(w, a, None, ["P"], "T2")
    c("password and the new TOTP in org Y", sign_in(w, a, "P", "T2", landing=("team", "TY"))[0], "restricted")


@scenario("W212")
def w212(c):
    """A level's own policy edit clears a deadline only when it lowers a requirement the account failed
    there and the account then meets every requirement of that level in force: a same-level re-save
    between a demotion and a promotion more than a grace later; a super-admin whose own act failed
    both platform requirements, one of them then lowered."""
    owner = lambda: TReq("org:owner", "phishing_resistant", setter="platform")
    member = lambda: TReq("org:member", "aal2", setter="platform")
    t = Timeline([("aal2", "symmetric")])
    t.join("org A", owner(), 0)
    t.set("org A", member(), 3)
    t.set("org A", member(), 4, policy=True)
    t.set("org A", owner(), 12)
    c("re-saved on day 4, promoted on day 12: day 12", t.outcome("org A", 12), "restricted")
    w = world()
    w.super_admin_req = Req("phishing_resistant", deadline_passed=False)
    w.platform_member_req = Req("phishing_resistant", deadline_passed=False)
    s = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                                             Cred("K", "webauthn", cls="interim"))
    _, ss = sign_in(w, s, "P", "K", landing=("team", "TL"))
    remove_factor(w, s, ss, ["K"], "K")
    lower(w, w, "platform_member_req", "aal2")
    sign_in(w, s, "P", "T", landing=("team", "TL"))
    c("the member requirement lowered, super_admin still failed: password and TOTP in org L, twice",
      sign_in(w, s, "P", "T", landing=("team", "TL"))[0], "restricted")


@scenario("W219")
def w219(c):
    """Decision 2: the deployment-level Google and GitHub connectors always get the local factor:
    turning their flag on is refused, and an operator's flag on Google stands for nothing."""
    w = world()
    o = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, so = sign_in(w, o, "P", "T")
    c("turning Google's flag on; GitHub's", (set_flag(w, o, so, ["T"], "google", on=True),
                                            set_flag(w, o, so, ["T"], "github", on=True)), (False, False))
    g = w.providers["google"]
    g.flag(("hwk", "pin"), asserted=("hwk", "pin"))
    w.reopened_sig["google"] = {("legacy", g.issuer)}
    a = Account(["TL"])
    first_sign_in_creates(w, a, "G", "google")
    _, sg = sign_in(w, a, "G", landing=("team", "TL"))
    enrol(w, a, sg, ["G"], "T")
    c("Google alone, the operator having flagged it", sign_in(w, a, "G", landing=("team", "TL"))[0], "challenge")


@scenario("W220")
def w220(c):
    """A password thief's first enrolment: an account flagged links protect owes the fresh proof of every
    one of them beside a primary credential's proof that counts at the account level; the thief's
    password alone enrols nothing, and the owner, who cannot give the link's proof, takes the
    administrator's reset path. The accepted residual: a thief that links an identity it controls to an
    account otherwise unprotected enrols through that link."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    first = Account(["TX"])
    first_sign_in_creates(w, first, "Lp", "p")
    c("an account SSO-only through flagged p enrols on p's fresh proof", enrol(w, first, None, ["Lp"], "T"), True)
    o = w.providers["oidc"]
    o.flag(("hwk", "pin"), asserted=("hwk", "pin"))
    w.reopened_sig["oidc"] = {("legacy", o.issuer)}
    _, thief = sign_in(w, a, "P", landing=("team", "TL"))
    write_in_session(w, a, thief, ["P"], "account_security", ("account",), "Lo", "link", provider="oidc")
    c("the thief's enrolment on the password alone", enrol(w, a, thief, ["P"], "T"), False)
    c("the owner's enrolment on the password alone", enrol(w, a, None, ["P"], "T"), False)
    admin_reset(w, a)
    forced_rotation(w, a)
    c("after the administrator's reset, on the password it wrote", enrol(w, a, None, ["P"], "T"), True)
    b = Account(["TL"]).add(Cred("P", "password"))
    _, tb = sign_in(w, b, "P", landing=("team", "TL"))
    write_in_session(w, b, tb, ["P"], "account_security", ("account",), "Lo", "link", provider="oidc")
    c("the residual: the thief's enrolment on the password and its own link's fresh proof",
      enrol(w, b, tb, ["P", "Lo"], "T"), True)


@scenario("W221")
def w221(c):
    """A date taken back is the date only, when earlier, for no more than the minimum remembered: an
    owner failing phishing_resistant meets it, is demoted to member and loses its factors to a reuse
    within one grace, then meets the member requirement again: full. Promoted within one grace of a
    clearing, a stronger minimum gets the grace from then. A lowering's clearing is not taken back."""
    t = Timeline([("phishing_resistant", "interim")])
    t.join("org A", TReq("owner", "phishing_resistant", setter="platform"), 0)
    t.drop(("phishing_resistant", "interim"), 1)
    t.regain(("phishing_resistant", "interim"), 2)
    t.set("org A", TReq("member", "aal2", setter="platform"), 3)
    t.drop(("phishing_resistant", "interim"), 3)
    t.regain(("aal2", "symmetric"), 4)
    c("demoted, its factors lost and an aal2 one regained: day 9", t.outcome("org A", 9), "full")
    t.set("org A", TReq("owner", "phishing_resistant", setter="platform"), 12)
    c("promoted owner again on day 12, past one grace: day 12", t.outcome("org A", 12), "grace")
    u = Timeline([("aal2", "symmetric")])
    u.join("org A", TReq("member", "aal2", setter="platform"), 0)
    u.drop(("aal2", "symmetric"), 0)
    u.regain(("aal2", "symmetric"), 2)
    u.set("org A", TReq("owner", "phishing_resistant", setter="platform"), 3)
    c("promoted within one grace of the clearing: the deadline; day 8", (u.deadline_of("org A"), u.outcome("org A", 8)),
      (10, "grace"))
    v = Timeline([("aal2", "symmetric")])
    v.join("org Y", TReq("Y", "phishing_resistant", setter="org Y"), 0)
    v.set("org Y", TReq("Y", "aal2", setter="org Y"), 2, policy=True)
    v.set("org Y", TReq("Y", "phishing_resistant", setter="org Y"), 3, policy=True)
    c("cleared by the level's own lowering, raised again: the deadline", v.deadline_of("org Y"), 10)


@scenario("W222")
def w222(c):
    """From slice 1, armed or not, the platform role's acts are full platform step-ups: granting it,
    the administrator's reset of an account that holds it, enrolled or not, and the administrator's
    address change or erasure of such an account, and its status, decided from the request; a role set
    after the claim with no matching annotation reads as unset."""
    w = world()
    w.armed, w.step_up_armed = False, False
    s = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, ss = sign_in(w, s, "P", "T", landing=("platform",))
    stolen = [q.moved(q.lineage) for q in ss]
    for q in stolen:
        q.age = 3 * 24 * 60
    x = Account(["TL"]).add(Cred("P", "password"))
    v = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    c("through a stolen three-day-old bearer: the grant; the reset of an unenrolled super-admin; its address "
      "change; its erasure",
      (grant_platform_role(w, s, stolen, [], x), admin_reset(w, v, admin=s, session=stolen, fresh=()),
       admin_change_address(w, s, stolen, [], v, "evil@example.com"), erase_account(w, s, stolen, [], v)),
      (False, False, False, False))
    c("on a fresh proof of the held factor: the grant", grant_platform_role(w, s, ss, ["T"], x), True)
    y = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    y.role_annotated = False   # set after the claim by a binary that lacked the annotation
    c("a role an older binary set after the claim, read", platform_role_read(w, y), False)
    w2 = world()
    w2.records_armed, w2.armed, w2.step_up_armed = False, False, False
    s2 = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    _, ss2 = sign_in(w2, s2, "P", landing=("platform",))
    stolen2 = [q.moved(q.lineage) for q in ss2]
    for q in stolen2:
        q.age = 3 * 24 * 60
    v2 = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    c("records not armed either, through such a bearer: the reset of an unenrolled super-admin; its address "
      "change; revoking its role; disabling it",
      (admin_reset(w2, v2, admin=s2, session=stolen2, fresh=()),
       admin_change_address(w2, s2, stolen2, [], v2, "evil@example.com"),
       revoke_platform_role(w2, s2, stolen2, [], v2), disable_super_admin(w2, s2, stolen2, [], v2)),
      (False, False, False, False))
    e2 = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    c("re-enabling it; setting it pending; erasing another",
      (admin_set_status(w2, s2, stolen2, [], v2, "active"),
       admin_set_status(w2, s2, stolen2, [], v2, "pending_password_change"),
       erase_account(w2, s2, stolen2, [], e2)), (False, False, False))
    v2.status = "disabled"
    c("re-enabling it, its handler having read it active before a disable landed: the request; its status",
      (admin_set_status(w2, s2, stolen2, [], v2, "active", read="active"), v2.status), (False, "disabled"))


@scenario("W223")
def w223(c):
    """The administrator's and the offline reset disable every token of the account, as the first
    enrolment does; a remembered minimum stays while the deadline exists, past its date too; a passkey
    the platform no longer allows, a primary and a method, is a rise with its hold."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T", landing=("team", "TL"))
    tok = PAT(s, "TL")
    tok.floor = a.pat_floor   # as a mint records it
    admin_reset(w, a)
    c("a token minted before the administrator's reset", pat_use(w, a, tok), "refused")
    t = Timeline([("aal2", "symmetric")])
    t.join("org A", TReq("member", "aal2", setter="platform"), 0)
    t.drop(("aal2", "symmetric"), 0)
    t.set("org A", TReq("owner", "phishing_resistant", setter="platform"), 9)
    t.regain(("aal2", "symmetric"), 10)
    c("past its date, promoted owner, an aal2 factor regained: day 10", t.outcome("org A", 10), "restricted")
    t.set("org A", TReq("member", "aal2", setter="platform"), 10)
    t.set("org A", TReq("owner", "phishing_resistant", setter="platform"), 20)
    c("demoted on day 10, promoted again on day 20: day 20", t.outcome("org A", 20), "restricted")
    u = Timeline([("phishing_resistant", "interim", None, "pq", "passkey")])
    u.join("org Y", TReq("Y", "phishing_resistant", setter="org Y"), 0)
    u.narrow("platform", 100, methods={"totp", "webauthn"})
    c("the platform no longer allows passkeys on day 100: days 103 and 107", [u.outcome("org Y", d) for d in (103, 107)],
      ["full", "restricted"])


MUTANTS.update({
    "broken_cuts_grace": "a class named broken binds at once for every account",
    "google_flag_allowed": "the deployment-level Google or GitHub connector is flagged",
    "thief_enrols_on_password": "a first enrolment on an account a flagged link protects needs no proof of that link",
    "takeback_after_lowering": "a deadline the level's own lowering cleared is taken back",
    "takeback_stronger_min": "a stronger minimum set within one grace of a clearing takes back the old date",
    "takeback_restores_min": "a date taken back restores the minimum remembered with it",
    "signout_not_own_act": "a sign-out everywhere that removes a needed link is no own act",
    "reset_unenrolled_sa_dormant": "the administrator's reset of an unenrolled super-admin asks no platform step-up",
    "role_grant_dormant": "granting the platform role asks no platform step-up before arming",
    "address_change_dormant": "the administrator's address change of a super-admin asks no platform step-up",
    "role_flag_unbound": "a platform role set without its annotation reads as set",
    "remember_while_running_only": "a deadline stops remembering minimums once its date has passed",
    "cycle_buys_grace": "a deadline set again within one grace of its clearing takes a fresh date",
    "own_act_lost_only": "the own act from a level the account met only marks what it lost",
    "unlink_not_own_act": "unlinking a link the account needed is no own act",
    "resave_counts_as_lowering": "a policy edit that lowers nothing clears a deadline",
    "lowering_clears_any": "a lowering clears the deadline while another requirement of the level still fails",
    "late_step_before_step_up": "a later slice's step claims before mfa-step-up-armed",
    "idp_flag_unarmed": "a flag is turned on before slice 6's step is read",
    "webauthn_unarmed": "a WebAuthn key enrols before slice 7's step is read",
    "passkey_unarmed": "a passkey registers before slice 8's step is read",
    "unknown_kind_absent": "a binary reads a factor of a kind it does not know as absent",
    "armed_pod_no_reread": "an armed server never re-reads the registry",
    "unarmed_reset_protects": "the administrator's reset before mfa-records-armed removes factors and protects",
    "floor_read_known": "a pod booted without the hatch is known from its floor read",
    "unknown_serves_unarmed": "from slice 3 on, an unknown pod serves while slice 3's step is not applied",
    "level_names_broken": "a level below the platform names a class broken",
    "lost_marks_deadline": "the at-once restriction sets the level's deadline to now",
    "policy_flag_global": "a level's own policy edit clears another level's deadline",
    "enrol_accepts_unaccepted_class": "an enrolment accepts a class the platform does not accept",
    "no_post_claim_reread": "after the claim, the registry is not read again",
    "met_level_waits_deadline": "a level binds an account that meets it only from its deadline",
    "grace_restricts": "a level restricts an account failing it before its deadline",
    "withdrawal_cuts_grace": "a withdrawal cuts a running grace",
    "raise_resets_deadline": "a raise gives an account already failing its level a fresh deadline",
    "email_otp_never_counts": "an email OTP never counts, even where the org allows it",
    "no_auth_time_never_enrols": "a provider proof without auth_time proves no first enrolment",
    "org_provider_counts_for_platform": "an org's provider counts for the platform",
    "flag_alone_counts": "a flagged provider without required_amr stands for the second factor",
    "risk_skip_sticks": "a lineage that skipped the held factor under on_risk owes it after proving it",
    "unmeetable_minimum_binds": "a category minimum its setting level cannot meet binds the account level",
    "held_ignores_platform_narrowing": "a factor stays held past the platform narrowing's hold date",
    "reenable_keeps_floor": "a token the first enrolment disabled stays refused once re-enabled",
    "migration_ignores_audit": "the migration ignores the account's audited sign-ins",
    "team_grant_records_org_providers": "a team grant an SSO sign-in wrote records every provider of its org",
    "push_counts": "a push stands for the second factor",
    "lone_possession_stands": "a lone possession value stands where no user verification is documented",
    "companion_refused": "a set may not add pwd, pin or a biometric beside its method",
    "family_change_ordinary": "setting a provider's issuer family is an ordinary step-up",
    "legacy_read_at_write": "a legacy lineage's anchors are read again at each write",
    "migration_reads_source_only": "the migration reads Membership.Source alone",
    "unmet_removal_leaves_no_ghost": "an unlink or sign-out that met no step-up widens the account level",
    "enrol_keeps_tokens": "a token minted before the first enrolment stands",
    "enrol_keeps_links": "a link another lineage wrote before the first enrolment skips the new factor",
    "token_write_records_latest": "a token's write records its latest challenge only",
    "no_keep_one": "a removal of every link of an account without a password keeps none",
    "org_grant_ignores_links": "the migration's org grant records no provider the account links",
    "deadline_per_requirement": "a deadline is kept per requirement or scope, not per setting level",
    "levels_share_deadline": "one deadline per account, across setting levels",
    "deadline_kept_once_met": "a deadline outlives the account meeting its level",
    "deadline_cleared_on_departure": "a departure or a demotion clears the level's deadline",
    "own_act_gets_grace": "a failure the account's own act causes gets the grace",
    "broken_met_gets_grace": "an account that loses to a class named broken what it met at its level gets the grace",
    "hold_needs_arming": "a rise's hold runs only once requirements are armed",
    "hold_counts_for_new_reqs": "a held factor counts for a requirement given after the rise",
    "hold_at_setter_only": "a rise's hold counts only at the level that made it",
    "codes_ignore_hold": "a recovery code stands for nothing beside a factor under a hold",
    "hold_never_ends": "a rise's hold never ends",
    "entra_hwk_not_lone": "Entra ID's hwk stands only beside a knowledge factor",
    "okta_lone_stands": "Okta's pop or phr stands alone",
    "unconfirmed_no_risk": "a link not yet proven beside a held factor is no risk signal",
    "uncounted_primary_no_risk": "a primary that does not count at the account level is no risk signal under on_risk",
    "on_risk_before_signals": "the platform sets on_risk before the adaptive signals ship",
    "lazy_read_untainted": "a record written before slice 1 and not yet migrated reads as untainted",
    "stale_read_stands": "a pod whose last successful ledger read is older than three periods still serves",
    "fleet_unchecked": "an arm step claims while a live server lacks its capability",
    "token_act_latest_only": "a token's act is authorized by its latest challenge only",
    "grace_binds_nothing": "during a level's grace the level binds nothing, not even what the account meets",
    "hold_then_fresh_deadline": "a rise's hold date is followed by a fresh grace",
    "deadline_cleared_by_weaker": "a deadline clears once the account meets a weaker requirement of its level",
    "grace_loss_waits": "losing by its own act, inside a grace, what the account met there waits for the deadline",
    "prearming_hold_cuts_grace": "a hold date that passed before arming is the deadline",
    "hold_identity_by_object": "a requirement met before a rise is the requirement object in force then",
    "hold_end_waits_other_grace": "a failure a hold date ends waits for another running grace",
    "method_narrowing_no_rise": "a method no longer allowed excludes it at once, with no hold",
    "enrol_ignores_rise": "an enrolment ignores a rise inside its hold",
    "fleet_check_fails_open": "a step claims when the fleet registry is unreadable, empty, or a record lacks a capability field",
    "set_names_two_methods": "a required_amr set names two methods of the allow-list",
    "unknown_refuses_before_arming": "an unknown pod refuses authenticated requests before slice 3 is deployed",
})


@scenario("W172")
def w172(c):
    """Slice 1 registers its own explicit-only step, mfa-records-armed (mfa-records-v1); until
    a pod reads its apply record no account is made protected (no enrolment, no code issue, no
    offline reset), so a binary from before slice 1 writes only while nothing is protected; the
    administrator's reset works as today and protects nothing; the step claims only once the fleet
    registry lists no live server without it, and its claim raises the floor."""
    w = world()
    w.records_armed = False
    a = Account(["TL"]).add(Cred("P", "password"))
    c("rolling out, an enrolment", enrol(w, a, None, ["P"], "T"), False)
    c("the administrator's reset, as today: done; the account then protected",
      (admin_reset(w, a), protected(w, a)), (True, False))
    w.apply_records, w.floor = set(), set()
    w.fleet = [{"mfa-records-v1"}, set()]
    c("a live server without mfa-records-v1: the step", arm(w, "records"), "refused before the claim")
    w.fleet = [{"mfa-records-v1"}]
    arm(w, "records")
    w.records_armed = "records" in w.apply_records
    c("then a pre-slice-1 binary boots", boot_binary(w, knows=()), "refused")
    c("an enrolment", enrol(w, a, None, ["P"], "T"), True)


@scenario("W173")
def w173(c):
    """the records of an account that carry no anchor field are computed at once, at the first
    slice-1 touch of the account, and a removal computes them before it removes: a lineage and a token
    p's controller opened through p before slice 1, no login row naming p."""
    for order in ("the lineage unlinks p, then the token is read", "the owner unlinks p first"):
        w = world()
        w.armed, w.step_up_armed = False, False
        w.providers["p"].flagged, w.providers["p"].required_amr = False, ()
        w.orgs["X"].req = None
        v = Account(["TX"]).add(Cred("P", "password"))
        lp = Cred("Lp", "link", provider="p")
        lp.no_field = True
        v.add(lp)
        v.legacy_records = True
        w.accounts.append(v)
        if order.startswith("the lineage"):
            s = legacy_session(w, v, record="lineage")
            unlink(w, v, s, [], "Lp")
        else:
            _, so = sign_in(w, v, "P", landing=("team", "TX"))
            unlink(w, v, so, ["P"], "Lp")
        tok = PAT(legacy_session(w, v, record="token"), "TX")
        c(order + ": the token's stand-in", tok.proofs[0].anchors, A(org_anchor("X", "p")))
        s2 = Account([]).add(Cred("P", "password"))
        invite(w, v, tok.proofs, [], ("team", "TX"), s2, role="admin")
        enrol(w, s2, None, ["P"], "T")
        _, ss = sign_in(w, s2, "P", "T", landing=("team", "TX"))
        w.step_up_armed = True
        c(order + ": the admin it invites turns p on", change_provider(w, s2, ss, ["T"], "p", widens=True), False)


@scenario("W174")
def w174(c):
    """W147 through the lazy first read: the links a session wrote before slice 1, read before
    the migration reaches them, carry its cap, so an enrolment on Google's proof is refused."""
    w = world()
    w.providers["p"].flagged, w.providers["p"].required_amr = False, ()
    v = Account(["TX", "TY"], super_admin=True)
    w.accounts.append(v)
    v.audited = ("p",)
    for cid, prov, lin in (("G", "google", 6161), ("Lp1", "p", 6262)):
        x = Cred(cid, "link", provider=prov, lineage=lin)
        x.no_field = True
        v.add(x)
    _, sg = sign_in(w, v, "G", landing=("account",))
    c("the Google link", v.creds["G"].anchors, A(org_anchor("X", "p")))
    c("an enrolment on Google's proof", enrol(w, v, sg, ["G"], "T"), False)


@scenario("W175")
def w175(c):
    """a link written before slice 1 with no session lineage, after its account, read before
    the migration reaches it, is taken for an auto-link: mail. The mailbox's Google on an account an
    administrator reset neither signs in alone nor enrols."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    ga = Cred("GA", "link", provider="google")
    ga.no_field, ga.after_account = True, True
    a.add(ga)
    w.accounts.append(a)
    admin_reset(w, a)
    out, s = sign_in(w, a, "GA", landing=("account",))
    c("the auto-link", a.creds["GA"].anchors, A(MAIL))
    c("Google alone", out, "challenge")
    c("recovery_pending", recovery_pending(w, a), True)


@scenario("W176")
def w176(c):
    """after an administrator's reset, only the password it wrote, or its forced rotation,
    proves the next enrolment: a Google link the mailbox wrote while the account was unprotected,
    which the owner's first enrolment left unproven, proves none."""
    w = world()
    w.armed, w.step_up_armed = False, False
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    email_reset(w, a)
    _, sm = sign_in(w, a, "P", landing=("team", "TL"))
    write_in_session(w, a, sm, ["P"], "account_security", ("account",), "GM", "link", provider="google")
    email_reset(w, a)
    _, so = sign_in(w, a, "P", landing=("team", "TL"))
    enrol(w, a, so, [], "T")
    admin_reset(w, a)
    w.providers["google"].auth_time = True   # its auth_time setting enabled: a fresh proof meets a maximum age
    out, _ = sign_in(w, a, "GM", landing=("account",))
    c("the mailbox's Google alone", out, "challenge")
    sign_in(w, a, "GM", "P", landing=("account",))   # proven beside the reset's password
    c("an enrolment proven by a fresh proof of the mailbox's Google, once a sign-in proved it beside the "
      "reset's password", enrol(w, a, None, ["GM"], "Tatt"), False)
    forced_rotation(w, a)
    c("an enrolment on the rotated password", enrol(w, a, None, ["P"], "T2"), True)


@scenario("W177")
def w177(c):
    """an invitation an existing account accepts keeps what its changed grant carried: W93's
    member of the GitHub-team gate, made admin by an untainted owner's invitation, flags q."""
    w = world()
    w.accounts = []
    g = Account([])
    first_sign_in_creates(w, g, "G", "github")
    github_team_grant(w, g, "X", "TX")
    _, sg0 = sign_in(w, g, "G", landing=("account",))
    enrol(w, g, sg0, [], "T")
    _, sg = sign_in(w, g, "G", "T", landing=("account",))
    u = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, su = sign_in(w, u, "P", "T")
    invite(w, u, su, ["T"], ("team", "TX"), g, accepting=sg, role="admin")
    c("its grant", g.role_anchors.get("X"), A(org_anchor("X", "github")))
    w.providers["q"].flagged, w.providers["q"].required_amr = False, ()
    c("it flags q", change_provider(w, g, sg, ["T"], "q", widens=True), False)


@scenario("W178")
def w178(c):
    """the grant migration reads granters to a fixpoint, whatever the order it reaches them
    in: O through p invited O2 as admin, O2 invited S as admin, before slice 1."""
    for order in ("S first", "O2 first"):
        w = world()
        w.accounts = []
        w.providers["p"].flagged, w.providers["p"].required_amr = False, ()
        o = Account(["TX"])
        first_sign_in_creates(w, o, "Lp", "p")
        o2 = Account([]).add(Cred("P", "password"))
        o2.roles["X"], o2.team_roles["TX"], o2.teams, o2.default_team = "admin", "admin", ["TX"], "TX"
        s = Account([]).add(Cred("P", "password"))
        s.roles["X"], s.team_roles["TX"], s.teams, s.default_team = "admin", "admin", ["TX"], "TX"
        items = [(o, "X", [("TX", "")], [])]
        pair = [(s, "X", [("TX", "")], [o2]), (o2, "X", [("TX", "")], [o])]
        migrate_grants(w, items + (pair if order == "S first" else pair[::-1]))
        c(order + ": S's grant", s.role_anchors.get("X"), A(org_anchor("X", "p")))
        enrol(w, s, None, ["P"], "T")
        _, ss = sign_in(w, s, "P", "T", landing=("team", "TX"))
        c(order + ": S flags p", change_provider(w, s, ss, ["T"], "p", widens=True), False)


MUTANTS.update({
    "records_unarmed_protects": "slice 1 protects an account before its step mfa-records-armed",
    "per_record_first_read": "each record carrying no anchor field is computed at its own first read",
    "removal_skips_materialize": "a removal leaves the records that read what it removes uncomputed",
    "lazy_link_uncapped": "the lazy first read of a link a session wrote records no account-level cap",
    "lazy_autolink_signup": "a link written before slice 1 after its account, outside a session, reads as a sign-up link",
    "reset_any_primary_enrols": "after an administrator's reset any primary proves the next enrolment",
    "reset_any_primary_signs_in": "after an administrator's reset any primary signs in alone",
    "invite_sheds_changed": "an invitation an existing account accepts sheds its changed grant's anchors",
    "grant_migration_one_pass": "the grant migration makes one pass over the granters",
})


@scenario("W186")
def w186(c):
    """No source of protection before mfa-records-armed: slice 6 delivered, the step not applied, an
    untainted owner turns p's flag on and the operator flags Google; neither protects an account
    until a pod reads the step's apply record, so what a pre-slice-1 binary writes meanwhile lands on
    unprotected accounts, as section 9 promises."""
    w = world()
    w.slice, w.armed, w.step_up_armed, w.records_armed = 6, False, False, False
    w.providers["p"].flagged, w.providers["p"].required_amr = False, ()
    o = Account(["TX"]).add(Cred("P", "password"))
    v = Account(["TX"])
    first_sign_in_creates(w, v, "Lp", "p")
    g = Account(["TL"])
    first_sign_in_creates(w, g, "G", "oidc")
    _, so = sign_in(w, o, "P", landing=("team", "TX"))
    c("the owner flags p before mfa-records-armed", set_flag(w, o, so, ["P"], "p", on=True), False)
    w.providers["p"].flag()      # a flag set before slice 1's step by a path the record names nowhere (or a
    w.providers["oidc"].flag()  # deployment-level provider's configuration): it protects no account
    c("V, SSO-only through p; a Google-only account: protected", (protected(w, v), protected(w, g)), (False, False))
    w.records_armed = True
    c("once a pod reads the apply record", (protected(w, v), protected(w, g)), (True, True))


@scenario("W187")
def w187(c):
    """The slices arm in order, slice 1's own step first: mfa-enforcement-armed is refused before
    its claim while mfa-records-armed records no apply."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records, w.floor = set(), set()
    c("mfa-enforcement-armed before mfa-records-armed", arm(w, "enforcement"), "refused before the claim")
    c("mfa-records-armed", arm(w, "records"), "applied")
    c("its apply arms the records only", (w.records_armed, w.armed, w.step_up_armed), (True, False, False))
    c("mfa-enforcement-armed then", arm(w, "enforcement"), "applied")


@scenario("W188")
def w188(c):
    """A password the administration writes after the reset (the bootstrap reconcile), or the
    account writes on the reset's password's proof (a password change), signs in and proves the
    enrolment as the reset's own does."""
    w = world()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    offline_reset(w, sa)
    bootstrap_reconcile(w, sa, drift=True)
    out, s = sign_in(w, sa, "P", landing=("platform",))
    c("the bootstrap admin after a reboot: its declared password enrols", enrol(w, sa, s, ["P"], "T2"), True)
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    admin_reset(w, a)
    forced_rotation(w, a)
    _, s = sign_in(w, a, "P", landing=("account",))
    write_in_session(w, a, s, ["P"], "account_security", ("account",), "P", "password", reproof="P")
    out, s2 = sign_in(w, a, "P", landing=("account",))
    c("the password it changed before enrolling: signs in", out, "full")
    c("and enrols", enrol(w, a, s2, ["P"], "T2"), True)


@scenario("W189")
def w189(c):
    """Before mfa-records-armed, the offline reset works as today's reset does, protecting nothing, and a
    recovery-code issue is refused."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    a = Account(["TL"]).add(Cred("P", "password"))
    c("the offline reset; the account's status", (offline_reset(w, a), a.status), (True, "pending_password_change"))
    c("protected", protected(w, a), False)
    _, s = sign_in(w, a, "P", landing=("team", "TL"))
    c("a recovery-code batch", write_in_session(w, a, s, ["P"], "account_security", ("account",), "RB",
                                                "recovery"), False)


@scenario("W190")
def w190(c):
    """W173 through the other removers: the owner signs out everywhere, or the link flow undoes its
    link, first; the token p's controller minted before slice 1 keeps p's anchor."""
    for how in ("sign out everywhere", "the flow undo"):
        w = world()
        w.armed, w.step_up_armed = False, False
        w.providers["p"].flagged, w.providers["p"].required_amr = False, ()
        w.orgs["X"].req = None
        v = Account(["TX"]).add(Cred("P", "password"))
        lp = Cred("Lp", "link", provider="p", lineage=4242 if how.startswith("sign") else None)
        lp.no_field = True
        v.add(lp)
        v.legacy_records = True
        w.accounts.append(v)
        if how.startswith("sign"):
            _, so = sign_in(w, v, "P", landing=("team", "TX"))
            sign_out_everywhere(w, v, so, ["P"])
        else:
            remove_flow_link(w, v, "Lp")
        tok = PAT(legacy_session(w, v, record="token"), "TX")
        c(how + ": the token's stand-in", tok.proofs[0].anchors, A(org_anchor("X", "p")))


@scenario("W191")
def w191(c):
    """W143 with the GitHub-team gate turned off before slice 1: the migration reads that the org ran
    it, so the gate-made admin's org grant still carries org:X/github and ends no protection."""
    w = world()
    w.accounts = []
    v = Account(["TX", "TY"])
    first_sign_in_creates(w, v, "Lp", "p")
    g = Account([])
    first_sign_in_creates(w, g, "G", "github")
    g.roles["X"] = "admin"
    u = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.orgs["X"].github_gate, w.orgs["X"].ran_github_gate = False, True
    migrate_org_grant(w, g, "X", [], granters=[u])
    c("its org grant", g.role_anchors.get("X"), A(org_anchor("X", "github")))
    _, sg0 = sign_in(w, g, "G", landing=("account",))
    enrol(w, g, sg0, [], "T")
    _, sg = sign_in(w, g, "G", "T", landing=("account",))
    set_flag(w, g, sg, ["T"], "p", on=False)
    c("an account p alone protected", protected(w, v), True)


@scenario("W192")
def w192(c):
    """A link to a provider deleted before slice 1 (its row gone, its slug naming no org) records an
    anchor naming it, which no level trusts: the admin a lineage p's controller opened through it
    invites never widens p's successor."""
    w = world()
    w.accounts = []
    w.providers["p"].flagged, w.providers["p"].required_amr = False, ()
    w.orgs["X"].req = None
    v = Account(["TX"]).add(Cred("P", "password"))
    lp = Cred("Lp", "link", provider="p")
    lp.no_field = True
    v.add(lp)
    v.legacy_records = True
    w.accounts.append(v)
    w.add(Provider("p2", org="X", family="entra"))
    w.orgs["X"].providers = ["p2", "q"]
    w.providers["p"].org, w.providers["p"].row_deleted = None, True
    s0 = legacy_session(w, v)
    migrate_org_grant(w, v, "X", [("TX", "")])
    s = Account([]).add(Cred("P", "password"))
    invite(w, v, s0, [], ("team", "TX"), s, role="admin")
    enrol(w, s, None, ["P"], "T")
    _, ss = sign_in(w, s, "P", "T", landing=("team", "TX"))
    c("it turns p2's flag on", change_provider(w, s, ss, ["T"], "p2", widens=True), False)


@scenario("W193")
def w193(c):
    """The hatch keeps working past mfa-records-armed: a binary from before slice 1 boots with
    --skip-migration-floor, dormant; a password it writes leaves an anchor field naming another hash,
    so slice-1 code takes its provenance as unknown and records mail."""
    w = world()
    w.apply_records, w.floor = set(), set()
    arm(w, "records")
    c("a binary from before slice 1, with the hatch; without it",
      (boot_binary(w, knows=(), hatch=True), boot_binary(w, knows=())), ("booted dormant, override logged", "refused"))
    a = Account(["TL"]).add(Cred("P", "password"))
    legacy_password_write(a)
    sign_in(w, a, "P", landing=("team", "TL"))
    c("the password it wrote, read by slice-1 code", a.creds["P"].anchors, A(MAIL))


MUTANTS.update({
    "flag_before_records": "a flagged link protects an account before mfa-records-armed",
    "flag_act_before_records": "an owner turns a provider's flag on before mfa-records-armed",
    "enforcement_before_records": "mfa-enforcement-armed claims before mfa-records-armed",
    "password_hash_unbound": "a password whose anchor field names another hash keeps those anchors",
    "records_unarmed_offline_reset": "the offline reset protects an account before mfa-records-armed",
    "records_unarmed_codes": "a recovery-code batch is issued before mfa-records-armed",
    "bootstrap_drops_reset_password": "the bootstrap reconcile's password is not the reset's",
    "change_drops_reset_password": "a password changed on the reset's password's proof is not the reset's",
    "signout_skips_materialize": "sign out everywhere removes a primary before computing the account's records",
    "flow_undo_skips_materialize": "the link flow's undo removes a primary before computing the account's records",
    "gate_read_at_migration": "the migration reads only whether the org runs the GitHub-team gate now",
    "deleted_provider_untainted": "a link to a provider no row holds records no anchor",
})



@scenario("W198")
def w198(c):
    """A password a pre-slice-1 binary rewrote (the hatch, a rollback below slice 1) reads as mail
    standing for what its field recorded, never left out of the account level: an account with a
    password and q linked in a password session; W64's account."""
    w = world()
    w.orgs["X"].req = None
    a = Account(["TX"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", landing=("account",))
    write_in_session(w, a, s, ["P"], "account_security", ("account",), "Lq", "link", provider="q")
    legacy_password_write(a)
    level = trust(w, a, ("account",))   # a slice-1 read of the password, no sign-in
    c("its password, read by slice-1 code", a.creds["P"].anchors, A(MAIL))
    c("the account level", level, A())
    _, sq = sign_in(w, a, "Lq", landing=("account",))
    c("q's controller enrols the first factor through q", enrol(w, a, sq, ["Lq"], "Tq"), False)
    w = world()
    b = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(b)
    _, s = sign_in(w, b, "P", "T", landing=("team", "TL"))
    write_in_session(w, b, s, ["T"], "account_security", ("account",), "Lp", "link", provider="p")
    legacy_password_write(b)
    c("W64's account so rewritten: the account level", trust(w, b, ("account",)), A())
    c("flagged p alone at the account level", sign_in(w, b, "Lp", landing=("account",))[0], "challenge")


@scenario("W199")
def w199(c):
    """A rehash or a re-seal of the same password (ADR-190) keeps its provenance: a key rotation's
    re-seal; a re-seal at the first login after an administrator's reset; a mailed password re-sealed."""
    w = world()
    w.orgs["X"].req = None
    a = Account(["TX"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", landing=("account",))
    write_in_session(w, a, s, ["P"], "account_security", ("account",), "Lq", "link", provider="q")
    rehash(w, a)
    c("after a key rotation's re-seal: the password; the account level", (a.creds["P"].anchors, trust(w, a, ("account",))),
      (A(), A()))
    _, sq = sign_in(w, a, "Lq", landing=("account",))
    c("q's controller enrols through q", enrol(w, a, sq, ["Lq"], "Tq"), False)
    w = world()
    b = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(b)
    admin_reset(w, b)
    rehash(w, b)
    forced_rotation(w, b)
    _, s = sign_in(w, b, "P", landing=("account",))
    c("after an administrator's reset and a re-seal at its first login: the rotated password enrols",
      enrol(w, b, s, ["P"], "T2"), True)
    d = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(d)
    email_reset(w, d)
    rehash(w, d)
    c("a mailed password re-sealed: recovery_pending", recovery_pending(w, d), True)


@scenario("W200")
def w200(c):
    """A stand-in is the stored read and what the record's own first read finds: a token a
    pre-slice-1 binary minted through p, a primary V added after its stand-in was first read; a slice-1
    lineage through p that a pre-slice-1 binary refreshed."""
    for how in ("signed in through p", "a p lineage refreshed"):
        w = world()
        w.armed, w.step_up_armed = False, False
        w.providers["p"].flagged, w.providers["p"].required_amr = False, ()
        w.orgs["X"].req = None
        v = Account(["TX"]).add(Cred("P", "password"))
        v.legacy_records = True
        w.accounts.append(v)
        legacy_session(w, v)
        _, s = sign_in(w, v, "P", landing=("team", "TX"))
        write_in_session(w, v, s, ["P"], "account_security", ("account",), "Lp", "link", provider="p")
        tok = PAT(legacy_session(w, v, record="token"), "TX")
        c(how + ": the token's stand-in", tok.proofs[0].anchors, A(org_anchor("X", "p")))
        s2 = Account([]).add(Cred("P", "password"))
        invite(w, v, tok.proofs, [], ("team", "TX"), s2, role="admin")
        enrol(w, s2, None, ["P"], "T")
        _, ss = sign_in(w, s2, "P", "T", landing=("team", "TX"))
        w.armed, w.step_up_armed = True, True
        c(how + ": the admin it invites turns p's flag on", set_flag(w, s2, ss, ["T"], "p", on=True), False)


@scenario("W201")
def w201(c):
    """A grant's anchors name the role they anchor: a member O invited from a password session, promoted
    admin in place by a pre-slice-1 binary on O's session through p (its login row names p)."""
    w = world()
    w.armed, w.step_up_armed = False, False
    w.providers["p"].flagged, w.providers["p"].required_amr = False, ()
    w.orgs["X"].req = None
    o = Account(["TX"]).add(Cred("P", "password"))
    w.accounts.append(o)
    _, so = sign_in(w, o, "P", landing=("team", "TX"))
    write_in_session(w, o, so, ["P"], "account_security", ("account",), "Lp", "link", provider="p")
    s = Account([]).add(Cred("P", "password"))
    _, so = sign_in(w, o, "P", landing=("team", "TX"))
    invite(w, o, so, ["P"], ("team", "TX"), s, role="member")
    o.audited = ("p",)
    legacy_role_write(w, s, "X", "admin", o)
    s.team_roles["TX"] = "admin"
    enrol(w, s, None, ["P"], "T")
    _, ss = sign_in(w, s, "P", "T", landing=("team", "TX"))
    w.armed, w.step_up_armed = True, True
    c("it turns p's flag on", set_flag(w, s, ss, ["T"], "p", on=True), False)
    c("its grant, read", s.role_anchors.get("X"), A(org_anchor("X", "p"), MAIL))


@scenario("W202")
def w202(c):
    """mfa-records-armed claimed: a session the hatch pod opens on the password alone of an enrolled
    account, and a token it mints, hold no proof the fleet honours; a session opened before slice 1
    keeps its stand-in."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    a.legacy_records = True
    w.accounts.append(a)
    old = legacy_session(w, a)
    hatch = legacy_session(w, a, after_claim=True)
    tok = PAT(legacy_session(w, a, record="token", after_claim=True), "TL")
    c("the hatch's session on a slice-1 pod; its token; a session from before slice 1",
      (use(w, a, hatch, ("team", "TL")), pat_use(w, a, tok), use(w, a, old, ("team", "TL"))),
      ("restricted", "refused", "full"))


@scenario("W203")
def w203(c):
    """Before mfa-step-up-armed, the administrator's reset of an enrolled account asks the platform step-up:
    a stolen three-day-old bearer of an enrolled super-admin; a fresh proof of its held factor."""
    w = world()
    w.armed, w.step_up_armed = False, False
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    v = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts += [sa, v]
    _, s = sign_in(w, sa, "P", "T", landing=("platform",))
    stolen = [q.moved(q.lineage) for q in s]
    for q in stolen:
        q.age = 3 * 24 * 60
    c("through the stolen bearer: the reset; the victim's factor", (admin_reset(w, v, sa, stolen), "T" in v.creds), (False, True))
    c("on a fresh proof of its held factor", admin_reset(w, v, sa, s, ["T"]), True)


@scenario("W204")
def w204(c):
    """An anchor naming a provider no row holds is trusted at no level, the account level included."""
    w = world()
    w.add(Provider("p9", org="X", family="entra"))
    w.orgs["X"].providers.append("p9")
    a = Account(["TX"])
    first_sign_in_creates(w, a, "L9", "p9")
    w.providers["p9"].org, w.providers["p9"].row_deleted = None, True
    w.orgs["X"].providers.remove("p9")
    a.creds["L9"].anchors = own_anchor(w, a.creds["L9"])
    c("the account level", trust(w, a, ("account",)), A())


@scenario("W205")
def w205(c):
    """The administrator's and the offline reset revoke every session of the account."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    b = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts += [a, b]
    _, sa_ = sign_in(w, a, "P", "T", landing=("team", "TL"))
    _, sb_ = sign_in(w, b, "P", "T", landing=("team", "TL"))
    admin_reset(w, a)
    offline_reset(w, b)
    c("a session opened before the administrator's reset; before the offline reset",
      (use(w, a, sa_, ("team", "TL")), use(w, b, sb_, ("team", "TL"))), ("revoked", "revoked"))


@scenario("W207")
def w207(c):
    """A provider's flag lives in a record no binary before slice 6 writes: an older binary's edit of the
    provider row (orgsso Update, a ReplaceOne of its own struct) leaves it, and slice-6 code reads an edit
    of the configuration as a re-point it voids, judged as an act no proof authorized."""
    w = world()
    v = Account(["TX"])
    first_sign_in_creates(w, v, "Lp", "p")
    w.accounts.append(v)
    old_binary_provider_edit(w, "p")
    c("an older binary renames p: the flag; V protected", (w.providers["p"].flagged, protected(w, v)), (True, True))
    old_binary_provider_edit(w, "p", issuer="https://idp.example/moved")
    c("an older binary edits p's issuer: the flag; V protected", (w.providers["p"].flagged, protected(w, v)), (False, True))
    email_reset(w, v)
    c("V's mailed reset", v.creds["P"].anchors, A(MAIL))


@scenario("W206")
def w206(c):
    """Past the records apply, a password with no anchor field is a pre-slice-1 write: the hatch's email
    reset of an account SSO-only through flagged p sets one."""
    w = world()
    v = Account(["TX"])
    first_sign_in_creates(w, v, "Lp", "p")
    w.accounts.append(v)
    pw = Cred("P", "password")
    del pw.anchor_for
    v.add(pw)
    out, _ = sign_in(w, v, "P", landing=("account",))
    c("the password alone; its anchors", (out, v.creds["P"].anchors), ("challenge", A(MAIL)))
    c("an enrolment on it", enrol(w, v, None, ["P"], "Tm"), False)


MUTANTS.update({
    "flag_on_provider_row": "a provider's flag lives on the row an older binary replaces whole",
    "missing_field_untainted": "past the records apply, a password with no anchor field reads untainted",
    "unknown_mail_left_out": "a password the hash binding reads as mail is left out of the account level",
    "mail_read_at_sign_in_only": "the hash binding applies only to a sign-in's read of the password",
    "rehash_unbound": "a rehash or a re-seal leaves the anchor field naming the old hash",
    "stand_in_frozen": "a stand-in is the account's first read only",
    "grant_role_unbound": "a role a pre-slice-1 binary rewrote in place keeps the anchors of the role it replaced",
    "post_claim_standin_counts": "a field-less session or token written after mfa-records-armed's claim holds the stand-in",
    "admin_reset_dormant": "the administrator's reset asks nothing before mfa-step-up-armed",
    "reset_keeps_sessions_admin": "the administrator's and the offline reset leave the account's sessions open",
    "dangling_trusted": "the account level trusts an anchor naming a provider no row holds",
})


def _r17_old_signout(acct):
    """RemoveSessionSSOLinks on a binary from before slice 1 (identity/mongo.go:875): no Rule 3, no ghost,
    no manifest."""
    gone = [c.cid for c in acct.creds.values() if c.kind == "link" and c.lineage is not None]
    links = [c.cid for c in acct.creds.values() if c.kind == "link"]
    if "P" not in acct.creds and gone and len(gone) == len(links):
        gone = gone[1:]
    for cid in gone:
        del acct.creds[cid]


def _r17_pre_idp(w, fn, *args):
    """A binary of slices 1 to 5: it knows Rules 1 to 11, never reads slice 6's trust record."""
    saved = ({pid: (p.flagged, p.required_amr) for pid, p in w.providers.items()}, w.step_up_armed)
    for p in w.providers.values():
        p.flagged, p.required_amr = False, ()
    WRITER_STEPS[0] = frozenset({"records", "enforcement"})
    try:
        return fn(*args)
    finally:
        WRITER_STEPS[0] = None
        for pid, (f, r) in saved[0].items():
            w.providers[pid].flagged, w.providers[pid].required_amr = f, r
        w.step_up_armed = saved[1]


def _r17_sticky():
    b = Account(["TL"]).add(Cred("P", "password"), Cred("R", "recovery", cls="symmetric", codes=1))
    b.sticky = True
    b.creds.pop("R")
    return b


@scenario("W213")
def w213(c):
    """What a binary of slices 1 to 5 writes or removes after mfa-idp-trust-armed's claim reads as written by a
    binary that does not know the annotation: its email reset of an account a flagged p protects, a super-admin
    included; its sign out everywhere, through p, of a flagged link a session wrote."""
    w = world()
    v = Account(["TX", "TL"])
    first_sign_in_creates(w, v, "L", "p")
    _r17_pre_idp(w, email_reset, w, v)
    out = sign_in(w, v, "P", landing=("team", "TL"))[0]
    c("its reset, read by slice-6 code; the password alone in org L; an enrolment on it",
      (v.creds["P"].anchors, out, enrol(w, v, None, ["P"], "Tm")), (A(MAIL), "restricted", False))
    sa = Account(["TX"], super_admin=True)
    first_sign_in_creates(w, sa, "L", "p")
    _r17_pre_idp(w, email_reset, w, sa)
    c("the same for a super-admin p protects: an enrolment on it", enrol(w, sa, None, ["P"], "T"), False)
    sb = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    legacy_password_write(sb)
    c("an account no flagged link protects, its password so rewritten: an enrolment on it",
      enrol(w, sb, None, ["P"], "T"), False)
    u = Account(["TL"])
    register(w, u)
    _, s = sign_in(w, u, "P", landing=("account",))
    write_in_session(w, u, s, ["P"], "account_security", ("account",), "L", "link", provider="p")
    w.accounts.append(u)
    protected(w, u)
    _, sp = sign_in(w, u, "L", landing=("team", "TL"))
    w.step_up_armed = False
    _r17_pre_idp(w, sign_out_everywhere, w, u, sp, [])
    w.step_up_armed = True
    c("its sign out everywhere through p: still protected; the mailbox's reset", (protected(w, u),
      (email_reset(w, u), u.creds["P"].anchors)[1]), (True, A(MAIL)))


@scenario("W214")
def w214(c):
    """A re-bind binds only a field that names the hash it replaces: the sealing tool re-seals the hatch's
    password on a sticky account (its field naming the old hash), and one with no field past the apply."""
    w = world()
    b = _r17_sticky()
    w.accounts.append(b)
    legacy_password_write(b)
    rehash(w, b)
    out = sign_in(w, b, "P", landing=("account",))[0]
    c("a field naming the old hash, re-sealed: anchors; the password alone; an enrolment on it",
      (b.creds["P"].anchors, out, enrol(w, b, None, ["P"], "Tm")), (A(MAIL), "restricted", False))
    d = Account(["TX"])
    first_sign_in_creates(w, d, "L", "q")
    d.add(Cred("R", "recovery", [org_anchor("X", "q")], cls="symmetric", codes=1))
    sign_in(w, d, "L", "R")
    pw = Cred("P", "password")
    del pw.anchor_for
    d.add(pw)
    rehash(w, d)
    c("no field past the apply, re-sealed: anchors; an enrolment on it",
      (d.creds["P"].anchors, enrol(w, d, None, ["P"], "Tm")), (A(MAIL), False))


@scenario("W215")
def w215(c):
    """The first enrolment's disable is a floor an older binary's enable does not lift: a token a stolen
    password minted, its disabled_at cleared by an older binary (pat/mongo.go:120)."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, st = sign_in(w, a, "P", landing=("team", "TL"))
    tok = pat_mint(w, a, st, ["P"], "TL")
    _, sv = sign_in(w, a, "P", landing=("team", "TL"))
    enrol(w, a, sv, ["P"], "T")
    tok.enabled = True
    c("the thief's token, enabled by an older binary", pat_use(w, a, tok), "refused")


@scenario("W216")
def w216(c):
    """A removal no slice-1 remover recorded is an act no proof authorized: a binary from before slice 1 signs
    out everywhere: W67's account; W90's account."""
    w = world()
    v = Account(["TL"])
    register(w, v)
    _, s = sign_in(w, v, "P", landing=("account",))
    write_in_session(w, v, s, ["P"], "account_security", ("account",), "L", "link", provider="p")
    w.accounts.append(v)
    protected(w, v)
    legacy_password_write(v)
    _r17_old_signout(v)
    c("W67's account: protected; the mailbox's reset", (protected(w, v), (email_reset(w, v), v.creds["P"].anchors)[1]),
      (True, A(MAIL)))
    a = Account(["TX", "TY"])
    first_sign_in_creates(w, a, "G0", "google")
    _, s0 = sign_in(w, a, "G0", landing=("account",))
    enrol(w, a, s0, [], "T")
    _, s1 = sign_in(w, a, "G0", "T", landing=("team", "TY"))
    write_in_session(w, a, s1, ["T"], "account_security", ("account",), "Lp", "link", provider="p")
    _, s2 = sign_in(w, a, "G0", "T", landing=("team", "TY"))
    write_in_session(w, a, s2, ["T"], "account_security", ("account",), "GH", "link", provider="github")
    _, s3 = sign_in(w, a, "GH", "T", landing=("team", "TY"))
    unlink(w, a, s3, ["T"], "G0")
    trust(w, a, ("account",))
    _r17_old_signout(a)
    c("W90's account: the account level; p alone", (trust(w, a, ("account",)), sign_in(w, a, "Lp", landing=("account",))[0]),
      (A(), "challenge"))


@scenario("W217")
def w217(c):
    """Slice-1 code reads the password through its binding wherever it reads it: a link the hatch's session
    wrote, migrated; an enrolment proven by the password from the hatch's restricted session."""
    w = world()
    b = _r17_sticky()
    w.accounts.append(b)
    legacy_password_write(b)
    lg = Cred("Lg", "link", provider="google", lineage=99001)
    lg.no_field = True
    b.add(lg)
    out = sign_in(w, b, "Lg", landing=("account",))[0]
    c("the hatch session's link, migrated: its anchors; it alone", (b.creds["Lg"].anchors, out), (A(MAIL), "restricted"))
    d = _r17_sticky()
    w.accounts.append(d)
    legacy_password_write(d)
    hatch = legacy_session(w, d, after_claim=True)
    c("an enrolment from the hatch's session on the mailbox's password", enrol(w, d, hatch, ["P"], "Tm"), False)


@scenario("W218")
def w218(c):
    """A grant read conservatively records its actors' primaries as read: a member promoted in place by an older
    binary on the owner's mailbox-opened session turns p's flag off; the member p protected."""
    w = world()
    wv = Account(["TX"])
    first_sign_in_creates(w, wv, "L", "p")
    o = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    a.roles["X"], a.role_for["X"], a.role_anchors["X"] = "member", "member", frozenset()
    w.accounts += [wv, o, a]
    legacy_password_write(o)
    legacy_role_write(w, a, "X", "admin", o)
    _, sa = sign_in(w, a, "P", "T", landing=("team", "TX"))
    set_flag(w, a, sa, ["T"], "p", on=False)
    c("its grant; the member still protected; the member's mailbox reset",
      (MAIL in a.role_anchors.get("X", frozenset()), protected(w, wv), (email_reset(w, wv), wv.creds["P"].anchors)[1]),
      (True, True, A(MAIL)))


MUTANTS.update({
    "writer_stamp_ignored": "a record a binary lacking slice 6's step wrote or removed reads as genuine",
    "rebind_launders": "a re-bind binds a field that names another hash, or none",
    "floor_is_disabled_at": "the first enrolment's disable is the token's disabled_at, which any enable clears",
    "manifest_ignored": "a removal no slice-1 remover recorded ends what it removed unjudged",
    "migration_reads_stale_password": "the migration reads a password's field without its binding",
    "stepup_proof_unbound": "a step-up proves the password from its field without its binding",
    "grant_reading_skips_primaries": "a grant read conservatively ignores its actors' primaries",
})



def _r18_slice5(w, fn, *args):
    """A binary of slices 1 to 5 (the boot race past mfa-idp-trust-armed's claim): it knows step-ups, never
    reads slice 6's trust record nor its step."""
    saved = ({pid: (p.flagged, p.required_amr) for pid, p in w.providers.items()}, w.idp_trust_armed)
    for p in w.providers.values():
        p.flagged, p.required_amr = False, ()
    WRITER_STEPS[0] = frozenset({"records", "enforcement", "step_up"})
    w.idp_trust_armed = False
    try:
        return fn(*args)
    finally:
        WRITER_STEPS[0] = None
        for pid, (f, r) in saved[0].items():
            w.providers[pid].flagged, w.providers[pid].required_amr = f, r
        w.idp_trust_armed = saved[1]


@scenario("W224")
def w224(c):
    """Taking a protecting flagged link away owes that link's own fresh proof: the password thief's unlink and its sign
    out everywhere; the owner's unlink on the link's fresh proof and its password."""
    w = world()
    w.orgs["X"].req = None
    a = Account(["TX"]).add(Cred("P", "password"), Cred("Lp", "link", [org_anchor("X", "p")], provider="p"))
    u = Account(["TL"])
    register(w, u)
    w.accounts += [a, u]
    _, su = sign_in(w, u, "P", landing=("account",))
    write_in_session(w, u, su, ["P"], "account_security", ("account",), "L", "link", provider="p")
    _, st = sign_in(w, a, "P", landing=("account",))
    _, sut = sign_in(w, u, "P", landing=("account",))
    c("the password thief unlinks the protecting link; signs out everywhere",
      (unlink(w, a, st, ["P"], "Lp"), sign_out_everywhere(w, u, sut, ["P"])), (False, False))
    _, so = sign_in(w, a, "Lp", landing=("team", "TX"))
    c("the owner unlinks it on its fresh proof and the password", unlink(w, a, so, ["Lp", "P"], "Lp"), True)
    v = Account(["TX"])
    first_sign_in_creates(w, v, "L", "p")
    w.accounts.append(v)
    _, s0 = sign_in(w, v, "L", landing=("account",))
    enrol(w, v, s0, ["L"], "T")
    email_reset(w, v)
    _, sp = sign_in(w, v, "L", landing=("account",))
    c("enrolled SSO-only through p, a mailed password beside: p's controller unlinks p through p alone",
      unlink(w, v, sp, ["L"], "L"), False)


def _r18_flag_after_record(w):
    w.providers["p"].flagged, w.providers["p"].required_amr = False, ()
    v = Account(["TL"])
    register(w, v)
    _, s = sign_in(w, v, "P", landing=("account",))
    write_in_session(w, v, s, ["P"], "account_security", ("account",), "L", "link", provider="p")
    w.accounts.append(v)
    protected(w, v)
    o = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, so = sign_in(w, o, "P", "T", landing=("team", "TX"))
    set_flag(w, o, so, ["T"], "p", on=True)
    w.providers["p"].flag(("fido",), asserted=("fido", "mfa"))
    return v


@scenario("W225")
def w225(c):
    """A link whose record entry predates its provider's flag, removed with no slice-6 read between: by
    a binary from before slice 1, and by a slice-5 pod on the mailbox's own session there."""
    w = world()
    v = _r18_flag_after_record(w)
    legacy_password_write(v)
    _r17_old_signout(v)
    c("a binary from before slice 1 signs out everywhere: protected; the mailbox's reset",
      (protected(w, v), (email_reset(w, v), v.creds["P"].anchors)[1]), (True, A(MAIL)))
    w = world()
    v = _r18_flag_after_record(w)
    _r18_slice5(w, email_reset, w, v)
    _, sm = _r18_slice5(w, sign_in, w, v, "P", None, ("account",))
    _r18_slice5(w, sign_out_everywhere, w, v, sm, ["P"])
    c("a slice-5 pod, the mailbox's reset and sign out everywhere there: protected; the mailbox's reset",
      (protected(w, v), (email_reset(w, v), v.creds["P"].anchors)[1]), (True, A(MAIL)))


@scenario("W226")
def w226(c):
    """An entry follows the re-anchoring that narrows it: GH written through p while the account level
    trusted p, proven beside the untainted factor, removed by a binary from before slice 1."""
    w = world()
    w.orgs["X"].req = w.orgs["Y"].req = None
    a = Account(["TX", "TY"])
    first_sign_in_creates(w, a, "G0", "google")
    w.accounts.append(a)
    _, s0 = sign_in(w, a, "G0", landing=("account",))
    enrol(w, a, s0, [], "T")
    _, s1 = sign_in(w, a, "G0", "T", landing=("team", "TY"))
    write_in_session(w, a, s1, ["T"], "account_security", ("account",), "Lp", "link", provider="p")
    _, s2 = sign_in(w, a, "Lp", "T", landing=("team", "TX"))
    unlink(w, a, s2, ["T"], "G0")
    _, sp = sign_in(w, a, "Lp", landing=("account",))
    write_in_session(w, a, sp, ["Lp"], "account_security", ("account",), "GH", "link", provider="github")
    trust(w, a, ("account",))
    sign_in(w, a, "GH", "T", landing=("team", "TY"))
    _r17_old_signout(a)
    c("the account level; p alone there", (trust(w, a, ("account",)), sign_in(w, a, "Lp", landing=("account",))[0]),
      (A(), "challenge"))


@scenario("W227")
def w227(c):
    """The first enrolment's proof on every flagged-link source: p signing with a legacy key not reopened, its
    amr unusable, the link's primary proof; a user whose method is a push, a second factor its issuer family
    documents; an operator's flag on Google protects nothing."""
    for tweak in (lambda p: setattr(p, "sig_class", "legacy"),
                  lambda p: setattr(p, "asserted_amr", ("pwd", "rsa", "ngcmfa", "mfa"))):
        w = world()
        tweak(w.providers["p"])
        s = Account(["TX"])
        first_sign_in_creates(w, s, "Lp", "p")
        w.accounts.append(s)
        _, sp = sign_in(w, s, "Lp", landing=("account",))
        w.orgs["X"].req = None
        a = Account(["TX"]).add(Cred("P", "password"), Cred("Lp", "link", [org_anchor("X", "p")], provider="p"))
        w.accounts.append(a)
        _, st = sign_in(w, a, "P", landing=("account",))
        c("an SSO-only account enrols on p's fresh proof; the password thief of a password account p protects",
          (enrol(w, s, sp or [], ["Lp"], "T"), enrol(w, a, st or [], ["P"], "Tt")), (True, False))
    w = world()
    g = w.providers["google"]
    g.flag(("hwk", "pin"), asserted=("hwk", "pin"))
    a = Account(["TL"])
    first_sign_in_creates(w, a, "G", "google")
    w.accounts.append(a)
    c("an operator's flag on Google: a Google-only account protected; its mailbox's reset",
      (protected(w, a), (email_reset(w, a), a.creds["P"].anchors)[1]), (False, A()))


@scenario("W228")
def w228(c):
    """A stamp counts against a write only for a step claimed before it: a slice-5 binary's registration
    before mfa-idp-trust-armed's claim, read after."""
    w = world()
    w.idp_trust_armed = False
    w.webauthn_armed = w.passkey_armed = False   # a slice-5 binary serves only while no later step is claimed
    a = Account(["TL"])
    WRITER_STEPS[0] = frozenset({"records", "enforcement", "step_up"})
    try:
        register(w, a)
    finally:
        WRITER_STEPS[0] = None
    w.accounts.append(a)
    w.idp_claim_seq = next_id()
    w.idp_trust_armed = True
    _, s = sign_in(w, a, "P", landing=("account",))
    c("its anchors; the owner's enrolment on it", (a.creds["P"].anchors, enrol(w, a, s or [], ["P"], "T")), (A(), True))


@scenario("W229")
def w229(c):
    """A role an older binary set after the claim reads as unset in every super-admin branch."""
    w = world()
    y = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    y.role_annotated = False
    w.accounts.append(y)
    _, sy = sign_in(w, y, "P", "T", landing=("platform",))
    x = Account(["TL"]).add(Cred("P", "password"))
    z = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    c("an exec price feed; a pinless token; the administrator's reset of another account; granting the role",
      (org_flag_act(w, y, sy, ["T"], "X"), pat_mint(w, y, sy, ["T"], None) is not None,
       admin_reset(w, z, admin=y, session=sy, fresh=["T"]), grant_platform_role(w, y, sy, ["T"], x)),
      (False, False, False, False))


@scenario("W230")
def w230(c):
    """A grant an older binary rewrote carries mail, whatever its actors' primaries read later: W218 after
    the owner's own sign-in on its password and factor."""
    w = world()
    wv = Account(["TX"])
    first_sign_in_creates(w, wv, "L", "p")
    o = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    a.roles["X"], a.role_for["X"], a.role_anchors["X"] = "member", "member", frozenset()
    w.accounts += [wv, o, a]
    legacy_password_write(o)
    legacy_role_write(w, a, "X", "admin", o)
    sign_in(w, o, "P", "T", landing=("team", "TX"))
    _, sa = sign_in(w, a, "P", "T", landing=("team", "TX"))
    set_flag(w, a, sa, ["T"], "p", on=False)
    c("its grant; the member p protected; its mailbox reset",
      (MAIL in a.role_anchors.get("X", frozenset()), protected(w, wv), (email_reset(w, wv), wv.creds["P"].anchors)[1]),
      (True, True, A(MAIL)))




@scenario("W231")
def w231(c):
    """A slice-5 pod after mfa-idp-trust-armed's claim: the mailbox's reset of an account a flagged link
    protects, then a password change in that session; slice-6 code reads the password."""
    w = world()
    v = Account(["TL"])
    register(w, v)
    _, s = sign_in(w, v, "P", landing=("account",))
    write_in_session(w, v, s, ["P"], "account_security", ("account",), "L", "link", provider="p")
    w.accounts.append(v)
    protected(w, v)
    _r18_slice5(w, email_reset, w, v)
    _, sm = _r18_slice5(w, sign_in, w, v, "P", None, ("account",))
    _r18_slice5(w, write_in_session, w, v, sm, ["P"], "account_security", ("account",), "P", "password", None,
                "symmetric", "P")
    c("the password; the mailbox's password alone in org L",
      (v.creds["P"].anchors if (trust(w, v, ("account",)) is not None) else None,
       sign_in(w, v, "P", landing=("team", "TL"))[0]), (A(MAIL), "restricted"))


MUTANTS.update({
    "session_write_unstamped": "an in-session password write carries no writer stamp",
    "unlink_skips_rule_d": "taking a protecting flagged link away owes no proof of it",
    "record_source_bit_only": "a gone link was a source only if its entry said so when written",
    "record_not_updated_on_reanchor": "a record entry keeps what a re-anchored link counted for before",
    "rule_d_needs_usable_amr": "the first enrolment owes the proof only of a flagged link whose amr is usable",
    "google_flag_protects": "an operator's flag on the deployment-level Google connector protects",
    "stamp_ignores_write_time": "a stamp counts against a write made before the step's claim",
    "role_annotation_unread": "the super-admin branches read the platform role without its annotation",
    "grant_reading_reads_actors_now": "a mismatched grant carries only its actors' primaries as read now",
})
MUTANTS.pop("grant_reading_skips_primaries")   # mail subsumes the actors' primaries



@scenario("W232")
def w232(c):
    """Rule D asks every flagged link that protects the account, its proof multi-factor where its amr is
    usable: a password thief links flagged oidc on an account its own flagged p link protects, then enrols
    on the password and that link's fresh proof; a thief's oidc link the owner's first enrolment left
    unproven, the owner's factor and codes then removed: the thief's enrolment on that link's fresh proof."""
    w = world()
    w.orgs["X"].req = None
    o = w.providers["oidc"]
    o.flag(("hwk", "pin"), asserted=("hwk", "pin"))
    w.reopened_sig["oidc"] = {("legacy", o.issuer)}
    a = Account(["TX"]).add(Cred("P", "password"), Cred("Lp", "link", [org_anchor("X", "p")], provider="p"))
    w.accounts.append(a)
    _, st = sign_in(w, a, "P", landing=("account",))
    linked = write_in_session(w, a, st, ["P"], "account_security", ("account",), "Lo", "link", provider="oidc")
    c("the thief's oidc link on the password; the thief's enrolment on the password",
      (linked, enrol(w, a, st, ["P"], "T")), (False, False))
    b = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(b)
    _, tb = sign_in(w, b, "P", landing=("account",))
    write_in_session(w, b, tb, ["P"], "account_security", ("account",), "Lo", "link", provider="oidc")
    admin_reset(w, b)
    forced_rotation(w, b)
    _, sb = sign_in(w, b, "P", landing=("account",))
    enrol(w, b, sb, ["P"], "T")
    _, sb2 = sign_in(w, b, "P", "T", landing=("account",))
    remove_factor(w, b, sb2, ["T"], "RB")
    _, sb3 = sign_in(w, b, "P", "T", landing=("account",))
    remove_factor(w, b, sb3, ["T"], "T")
    _, sl = sign_in(w, b, "Lo", landing=("account",))
    c("the owner's factor and codes removed, the thief's link unproven: protected; the thief's enrolment on it",
      (protected(w, b), enrol(w, b, sl or [], ["Lo"], "Tt")), (True, False))


@scenario("W233")
def w233(c):
    """Taking a protecting flagged link away: the password thief's unlink and sign-out everywhere are refused,
    and its enrolment after each; a reuse revocation the thief's replay triggers keeps the protection and
    sends the first enrolment through the administrator's reset, and so does a flag turned off by an owner
    signing in through another provider. The owner's unlink on the link's own fresh proof ends the
    protection the link gave."""
    def victim(w):
        w.orgs["X"].req = None
        v = Account(["TL"])
        register(w, v)
        w.accounts.append(v)
        _, s = sign_in(w, v, "P", landing=("account",))
        write_in_session(w, v, s, ["P"], "account_security", ("account",), "L", "link", provider="p")
        return v
    w = world()
    v = victim(w)
    _, st = sign_in(w, v, "P", landing=("account",))
    c("the thief unlinks p on the password; then enrols on it",
      (unlink(w, v, st, ["P"], "L"), enrol(w, v, st, ["P"], "T")), (False, False))
    _, st = sign_in(w, v, "P", landing=("account",))
    c("the thief signs out everywhere on the password; then enrols on it",
      (sign_out_everywhere(w, v, st, ["P"]), enrol(w, v, st, ["P"], "T")), (False, False))
    w = world()
    v = victim(w)
    removed = reuse(w, v, v.creds["L"].lineage)
    _, st = sign_in(w, v, "P", landing=("account",))
    c("the thief's replay removes p's link: protected; the thief's enrolment on the password; the owner's",
      (removed, protected(w, v), enrol(w, v, st, ["P"], "T"), enrol(w, v, None, ["P"], "T")), (1, True, False, False))
    _, st = sign_in(w, v, "P", landing=("account",))
    ended = step_up(w, v, st, ["P"], "account_security", ("account",))[0]
    _, st = sign_in(w, v, "P", landing=("account",))
    c("the thief's account_security step-up on the password; protected then; its enrolment on the password",
      (ended, protected(w, v), enrol(w, v, st, ["P"], "T")), (True, False, False))
    admin_reset(w, v)
    forced_rotation(w, v)
    c("after the administrator's reset, on the password it wrote", enrol(w, v, None, ["P"], "T"), True)
    w = world()
    v = victim(w)
    oq = Account(["TX"])
    first_sign_in_creates(w, oq, "Lq", "q")
    enrol(w, oq, None, ["Lq"], "T")
    _, so = sign_in(w, oq, "Lq", "T")
    set_flag(w, oq, so, ["T"], "p", on=False)
    _, st = sign_in(w, v, "P", landing=("account",))
    c("p's flag turned off through q: protected; the thief's enrolment on the password",
      (protected(w, v), enrol(w, v, st, ["P"], "T")), (True, False))
    w = world()
    v = victim(w)
    _, sl = sign_in(w, v, "L", landing=("account",))
    c("the owner unlinks p on its fresh proof and the password; then enrols on the password",
      (unlink(w, v, sl, ["L", "P"], "L"), protected(w, v), enrol(w, v, None, ["P"], "T")), (True, False, True))


@scenario("W234")
def w234(c):
    """A factor or a recovery-code batch written after a step's claim by a binary that lacked the step is never
    held: a slice-5 pod after mfa-idp-trust-armed's claim enrols the password thief's TOTP on an account a
    flagged link protects."""
    w = world()
    w.orgs["X"].req = None
    a = Account(["TL"])
    register(w, a)
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", landing=("account",))
    write_in_session(w, a, s, ["P"], "account_security", ("account",), "L", "link", provider="p")
    _, st = _r18_slice5(w, sign_in, w, a, "P", None, ("account",))
    ok = _r18_slice5(w, enrol, w, a, st, ["P"], "T")
    c("the slice-5 pod enrols it; the TOTP held; its codes held; the thief's password and TOTP",
      (ok, held(w, a, a.creds["T"]), held(w, a, a.creds["RB"]), sign_in(w, a, "P", "T", landing=("account",))[0]),
      (True, False, False, "restricted"))


@scenario("W235")
def w235(c):
    """Decision 2 by issuer and kind too: a generic provider at Google's issuer, one at GitHub's, and an org's
    GitHub-team gate are never flagged, and a flag set on any anyway protects nothing and counts nowhere."""
    for issuer in ("https://accounts.google.com", "https://github.com", "the GitHub-team gate"):
        w = world()
        if issuer == "the GitHub-team gate":
            w.add(Provider("gx", org="X", issuer="https://idp.example/gate", family="generic"))
            w.providers["gx"].kind = "github"
        else:
            w.add(Provider("gx", org="X", issuer=issuer, family="generic"))
        w.orgs["X"].providers.append("gx")
        u = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
        _, su = sign_in(w, u, "P", "T")
        on = set_flag(w, u, su, ["T"], "gx", on=True)
        w.providers["gx"].flag()
        s = Account(["TX"])
        first_sign_in_creates(w, s, "Lg", "gx")
        c(issuer + ": turning the flag on; a flag set anyway: an account SSO-only through it protected; its amr usable",
          (on, protected(w, s), idp_amr_usable(w, w.providers["gx"])), (False, False, False))


@scenario("W236")
def w236(c):
    """A gone link was a source only when its provider's trust record was on at any time since its entry was
    written: p flagged, then turned off by untainted proofs, then linked; a binary from before slice 1 signs
    out everywhere."""
    w = world()
    u = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, su = sign_in(w, u, "P", "T")
    set_flag(w, u, su, ["T"], "p", on=False)
    v = Account(["TL"])
    register(w, v)
    w.accounts.append(v)
    _, s = sign_in(w, v, "P", landing=("account",))
    write_in_session(w, v, s, ["P"], "account_security", ("account",), "L", "link", provider="p")
    protected(w, v)
    _r17_old_signout(v)
    c("protected; the mailbox's reset", (protected(w, v), (email_reset(w, v), v.creds["P"].anchors)[1]),
      (False, A()))


@scenario("W237")
def w237(c):
    """The records apply annotates every role it finds but one whose latest user.updated audit row with
    super_admin_changed postdates the step's claim: an older binary set the role on Y before the claim and
    on Z after it, before the apply reached Z."""
    w = world()
    y = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    z = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    x = Account(["TL"]).add(Cred("P", "password"))
    legacy_sa_write(w, y)
    w.records_claim_seq = next_id()
    legacy_sa_write(w, z)
    _, sz = sign_in(w, z, "P", "T", landing=("platform",))
    c("Y's role, read; Z's; Z grants the platform role",
      (platform_role_read(w, y), platform_role_read(w, z), grant_platform_role(w, z, sz or [], ["T"], x)),
      (True, False, False))


@scenario("W238")
def w238(c):
    """A primary of a kind the binary does not know counts at the account level for untainted proofs only: an
    account SSO-only through p holding a passkey enrolled through p, read by a binary that knows passkeys and
    by a slice-7 binary."""
    w = world()
    a = Account(["TX"])
    first_sign_in_creates(w, a, "Lp", "p")
    pk = Cred("PK", "passkey", [org_anchor("X", "p")], cls="interim")
    pk.acct_cap = A(org_anchor("X", "p"))
    a.add(pk)
    known = trust(w, a, ("account",))
    w.known_kinds = {"totp", "recovery", "webauthn"}
    c("the account level: a binary that knows passkeys; a slice-7 binary", (known, trust(w, a, ("account",))),
      (A(org_anchor("X", "p")), A()))


@scenario("W239")
def w239(c):
    """A link an act that met no step-up wrote meets no step-up and proves no first enrolment until a sign-in
    proves it beside another primary that counts at the account level, or beside a held factor: before
    mfa-step-up-armed, an unenrolled super-admin's three-day-old bearer links the attacker's oidc identity, which
    then signs in through it; once armed, inside the platform's grace, the attacker links its Google through it."""
    w = world()
    w.armed, w.step_up_armed = False, False

    def stale(session):
        out = [q.moved(q.lineage) for q in session]
        for q in out:
            q.age = 3 * 24 * 60
        return out
    s = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    _, ss = sign_in(w, s, "P", landing=("platform",))
    x = Account(["TL"]).add(Cred("P", "password"))
    v = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    ok = write_in_session(w, s, stale(ss), [], "account_security", ("account",), "L1", "link", provider="oidc")
    out, fresh = sign_in(w, s, "L1", landing=("platform",))
    c("the bearer links it; the attacker signs in through it", (ok, out), (True, "full"))
    c("through it: the platform role granted; an enrolled super-admin's factor reset; an enrolment",
      (grant_platform_role(w, s, fresh, [], x), admin_reset(w, v, admin=s, session=fresh, fresh=()),
       enrol(w, s, fresh, [], "Tx")), (False, False, False))
    o = Account(["TL"]).add(Cred("P", "password"))
    _, so = sign_in(w, o, "P", landing=("account",))
    write_in_session(w, o, stale(so), [], "account_security", ("account",), "L2", "link", provider="oidc")
    sign_in(w, o, "L2", "P", landing=("account",))
    c("the owner's own such link, once a sign-in proved it beside the password: an enrolment on its fresh proof",
      enrol(w, o, None, ["L2"], "T"), True)
    w.super_admin_req = Req("aal2", deadline_passed=False)
    w.armed, w.step_up_armed = True, True
    _, sl = sign_in(w, s, "L1", landing=("account",))
    c("armed, inside the platform's grace, through it: the attacker's Google linked, to enrol on its sign-in",
      write_in_session(w, s, sl, ["L1"], "account_security", ("account",), "Lg", "link", provider="google"), False)


@scenario("W240")
def w240(c):
    """A token never makes an act asked armed or not, whatever maximum age the platform lifts: platform's
    maximum age lifted, a super-admin's token on a platform act; it grants the platform role, resets an
    enrolled account, re-addresses or erases a super-admin."""
    w = world()
    s = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, ss = sign_in(w, s, "P", "T", landing=("platform",))
    tok = pat_mint(w, s, ss, ["T"], None)
    w.max_age["platform"] = None
    x = Account(["TL"]).add(Cred("P", "password"))
    v = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    y = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    c("a platform act; the role granted; the reset; the address change",
      (pat_use(w, s, tok, category="platform"), grant_platform_role(w, s, tok.proofs, [], x),
       admin_reset(w, v, admin=s, session=tok.proofs, fresh=()),
       admin_change_address(w, s, tok.proofs, [], y, "y@example.com")), ("allowed", False, False, False))
    c("the token revokes a super-admin's role; disables it; re-enables it; sets it pending; erases it",
      (revoke_platform_role(w, s, tok.proofs, [], y), disable_super_admin(w, s, tok.proofs, [], y),
       admin_set_status(w, s, tok.proofs, [], y, "active"),
       admin_set_status(w, s, tok.proofs, [], y, "pending_password_change"),
       erase_account(w, s, tok.proofs, [], y)), (False, False, False, False, False))


@scenario("W241")
def w241(c):
    """The sealing step's PreApply and password-hashes --apply refuse while the ledger records an apply of a
    step their binary does not know: mfa-idp-trust-armed applied."""
    w = world()
    w.apply_records = {"records", "enforcement", "step_up", "idp_trust"}
    c("a binary of slices 1 to 5; one that knows every recorded step",
      (seal_apply(w, ("records", "enforcement", "step_up")),
       seal_apply(w, ("records", "enforcement", "step_up", "idp_trust"))), ("refused", "applied"))


@scenario("W242")
def w242(c):
    """ADR-190 (#4336)'s bootstrap rule and this record's addition: every creation path reserves the declared
    address; the reconcile that promotes an account found at it ends its sessions, tokens and SSO links, and
    removes its factors, recovery codes and passkeys, the declared password proving the enrolment that follows:
    an account a thief registered at the address before the reservation, holding a passkey, a token and a link."""
    w = world()
    w.bootstrap_address = "ops@example.com"
    x = Account(["TL"]).add(Cred("P", "password"), Cred("PK", "passkey", cls="pq"), Cred("Lg", "link", provider="google"))
    _, sx = sign_in(w, x, "PK", landing=("team", "TL"))
    tok = PAT(sx, "TL")
    tok.floor = x.pat_floor
    c("the declared address claimed at registration, an invitation's acceptance or a first sign-in",
      claim_address(w, "ops@example.com"), False)
    bootstrap_admin(w, x)
    c("promoted: its passkey; the thief's session; its token; its link",
      ("PK" in x.creds, use(w, x, sx, ("team", "TL")), pat_use(w, x, tok), "Lg" in x.creds),
      (False, "revoked", "refused", False))
    out, sp = sign_in(w, x, "P", landing=("platform",))
    c("the declared password at the platform; the first enrolment on it", (out, enrol(w, x, sp, ["P"], "T")),
      ("restricted", True))
    w = world()
    w.declared_secret = "declared-1"
    y = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    bootstrap_reconcile(w, y, drift=False)
    _, sy = sign_in(w, y, "P", landing=("account",))
    enrol(w, y, sy, ["P"], "PK", kind="passkey", cls="pq")
    w.declared_secret = "declared-2"
    bootstrap_reconcile(w, y, drift=True)
    c("a passkey a thief enrolled on the leaked declared password, after the rotation's reconcile; the thief's session",
      ("PK" in y.creds, use(w, y, sy, ("team", "TL"))), (False, "revoked"))
    z = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("PK", "passkey", cls="pq"))
    z.status = "disabled"
    c("a disabled administrator with no verifier recorded, which the next boot re-activates: its passkey; its status",
      (bootstrap_reconcile(w, z, drift=False), "PK" in z.creds, z.status), (True, False, "active"))


@scenario("W243")
def w243(c):
    """A token the floor refuses regenerates nothing: the first enrolment floors a token; its regeneration;
    re-enabled by a credentials step-up, then regenerated: the replacement in use."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    _, s = sign_in(w, a, "P", landing=("team", "TL"))
    tok = pat_mint(w, a, s, ["P"], "TL")
    enrol(w, a, s, ["P"], "T")
    _, s2 = sign_in(w, a, "P", "T", landing=("team", "TL"))
    c("the floored token regenerated", pat_regenerate(w, a, s2, ["T"], tok), None)
    _, s3 = sign_in(w, a, "P", "T", landing=("team", "TL"))
    pat_enable(w, a, s3, ["T"], tok)
    _, s4 = sign_in(w, a, "P", "T", landing=("team", "TL"))
    new = pat_regenerate(w, a, s4, ["T"], tok)
    c("re-enabled, then regenerated: the replacement in use", pat_use(w, a, new) if new else None, "allowed")


@scenario("W244")
def w244(c):
    """A removal no proof authorized keeps binding, until that level's deadline, what the removed credential
    met there: a password account meets org X through flagged p's link inside org X's grace; the thief's
    replay of the lineage that wrote the link removes it: the thief's password alone in org X, before and
    after."""
    w = world()
    w.orgs["X"].req = Req("aal2", deadline_passed=False, org="X")
    a = Account(["TX"]).add(Cred("P", "password"))
    _, s = sign_in(w, a, "P", landing=("account",))
    write_in_session(w, a, s, ["P"], "account_security", ("account",), "Lp", "link", provider="p")
    before = sign_in(w, a, "P", landing=("team", "TX"))[0]
    reuse(w, a, a.creds["Lp"].lineage)
    c("before the replay; after it", (before, sign_in(w, a, "P", landing=("team", "TX"))[0]),
      ("challenge", "restricted"))
    w = world()
    w.orgs["X"].req = Req("aal2", deadline_passed=False, org="X")
    a = Account(["TX"]).add(Cred("P", "password"))
    _, s = sign_in(w, a, "P", landing=("account",))
    write_in_session(w, a, s, ["P"], "account_security", ("account",), "Lp", "link", provider="p")
    protected(w, a)
    _r17_old_signout(a)
    c("the same link removed by a binary from before slice 1 instead: the password alone in org X",
      sign_in(w, a, "P", landing=("team", "TX"))[0], "restricted")


@scenario("W245")
def w245(c):
    """A deadline set again within one grace of its clearing by a stronger minimum gets the grace from then, and the
    level keeps that date; a failure at or below the remembered minimum restricts from the date taken back until
    the account meets that minimum again. Org A: member aal2,
    owner phishing_resistant, both platform-set; a link meets aal2; its flag voided on day 0 (deadline 7)
    and restored on day 1 (cleared)."""
    L = ("aal2", "link")

    def base():
        t = Timeline([L])
        t.join("org A", TReq("member", "aal2", setter="platform"), -30)
        t.drop(L, 0, removal=False)
        t.regain(L, 1)
        return t
    owner = TReq("owner", "phishing_resistant", setter="platform")
    t = base()
    t.set("org A", owner, 2)
    t.drop(L, 3, removal=False)
    c("promoted owner on day 2, the flag voided again on day 3: the deadline; days 3, 6, 7",
      (t.deadline_of("org A"), [t.outcome("org A", d) for d in (3, 6, 7)]), (9, ["grace", "grace", "restricted"]))
    t.regain(L, 8)
    c("the flag restored on day 8: days 8 and 9", [t.outcome("org A", d) for d in (8, 9)], ["grace", "restricted"])
    t = base()
    t.set("org A", owner, 2)
    t.drop(L, 3, removal=False)
    t.regain(L, 8)
    t.drop(L, 8, removal=False)
    c("restored on day 8 and voided again that day, past the window: day 8", t.outcome("org A", 8), "grace")
    t = base()
    t.drop(L, 2, removal=False)
    t.set("org A", owner, 2)
    u = base()
    u.set("org A", owner, 2)
    u.drop(L, 2, removal=False)
    c("on day 2, voided then promoted; promoted then voided: days 6 and 7, each",
      ([t.outcome("org A", d) for d in (6, 7)], [u.outcome("org A", d) for d in (6, 7)]),
      (["grace", "restricted"], ["grace", "restricted"]))


@scenario("W246")
def w246(c):
    """At the account level a requirement and a category's minimum level count only while their setting level
    accepts a method, a class and an algorithm, armed, that can meet them: org Z requires phishing_resistant
    and refuses every WebAuthn class; org Z requires it before slices 7 and 8 are armed; org Z's
    account_security minimum phishing_resistant before them."""
    def org_z(w):
        w.add(Org("Z"), Team("TZ", "Z"))
        return Account(["TZ"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w = world()
    a = org_z(w)
    w.orgs["Z"].refused_classes = {"interim", "pq"}
    w.orgs["Z"].req = Req("phishing_resistant", deadline_passed=True, org="Z")
    c("refusing every WebAuthn class: org Z; the account level",
      (sign_in(w, a, "P", "T", landing=("team", "TZ"))[0], sign_in(w, a, "P", "T", landing=("account",))[0]),
      ("restricted", "full"))
    w = world()
    w.webauthn_armed = w.passkey_armed = False
    a = org_z(w)
    w.orgs["Z"].req = Req("phishing_resistant", deadline_passed=True, org="Z")
    c("before slices 7 and 8: org Z; the account level",
      (sign_in(w, a, "P", "T", landing=("team", "TZ"))[0], sign_in(w, a, "P", "T", landing=("account",))[0]),
      ("restricted", "full"))
    w = world()
    w.webauthn_armed = w.passkey_armed = False
    a = org_z(w)
    w.orgs["Z"].cat_min_level["account_security"] = "phishing_resistant"
    _, s = sign_in(w, a, "P", "T", landing=("account",))
    c("before them, an account-level account_security step-up on a fresh TOTP",
      step_up(w, a, s, ["T"], "account_security", ("account",))[0], True)
    w = world()
    w.passkey_armed = False
    a = org_z(w)
    w.orgs["Z"].refused_classes = {"pq"}
    w.orgs["Z"].req = Req("phishing_resistant", deadline_passed=True, org="Z")
    withdraw(w, "interim", broken=False)
    w.enrol_grace["interim"] = False
    c("org Z refusing pq, interim withdrawn by the platform: the account level",
      sign_in(w, a, "P", "T", landing=("account",))[0], "full")
    w = world()
    w.passkey_armed = False
    a = org_z(w)
    w.orgs["Z"].refused_classes = {"pq"}
    w.orgs["Z"].req = Req("phishing_resistant", deadline_passed=True, org="Z")
    narrow(w, "Z", algs={"ML-DSA-87"}, hold=False)
    c("org Z refusing pq, its algorithms narrowed to ML-DSA-87: the account level",
      sign_in(w, a, "P", "T", landing=("account",))[0], "full")
    w = world()
    a = org_z(w)
    w.orgs["Z"].req = Req("phishing_resistant", deadline_passed=True, org="Z")
    w.allowed_methods = {"password", "link", "totp", "recovery"}
    c("the platform allowing neither WebAuthn nor passkeys: the account level",
      sign_in(w, a, "P", "T", landing=("account",))[0], "full")


@scenario("W247")
def w247(c):
    """The take-back window reads the failure's start, which the store dates for every cause but the hatch's
    unrecorded removal: a link held a day per cycle, its flag voided with no request for six days after each
    loss; the same link removed by the hatch instead, which keeps binding what the link met."""
    def run(removal, dated):
        t = Timeline([("aal2", "link")])
        t.join("org X", TReq("X", "aal2", setter="org X"), 0)
        out, on15 = [], None
        for day in range(0, 52):
            if day in (1, 8, 23, 38):
                t.drop(("aal2", "link"), day, removal=removal, quiet=True, dated=dated)
            if day in (7, 22, 37):
                t.regain(("aal2", "link"), day)
            used = 1 <= day < 8 or 15 <= day < 23 or 30 <= day < 38 or 45 <= day < 52
            if used and t.outcome("org X", day) == "restricted":
                out.append(day)
            if day == 15:
                on15 = t.deadline_of("org X")
        return out, on15
    later = list(range(15, 22)) + list(range(30, 37)) + list(range(45, 52))
    c("its flag voided, each loss dated: the used days restricted; the deadline on day 15", run(False, True),
      (later, 8))
    c("the hatch's unrecorded removal instead: the same", run(True, False), (list(range(1, 7)) + later, 22))


@scenario("W248")
def w248(c):
    """A super_admin requirement nothing armed can meet is refused wherever the edit is applied, and iterion
    admin mfa policy lowers the platform policy offline: before slices 7 and 8, the platform raising it to
    phishing_resistant, to aal2, and the offline tool raising it to phishing_resistant; the platform refusing a
    narrowing of its primary credentials that leaves a super-admin no allowed primary it holds that counts at the
    platform, which the offline tool widens back. Slice 7 armed, a super-admin meeting it with an
    interim key, then interim and pq named broken."""
    w = world()
    w.webauthn_armed = w.passkey_armed = False
    s = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, ss = sign_in(w, s, "P", "T", landing=("platform",))
    c("before slices 7 and 8: raised to phishing_resistant; to aal2; offline, to phishing_resistant",
      (platform_policy_edit(w, s, ss, ["T"], "super_admin_req", "phishing_resistant"),
       platform_policy_edit(w, s, ss, ["T"], "super_admin_req", "aal2"),
       offline_policy(w, "super_admin_req", "phishing_resistant")), (False, True, False))
    got = []
    for held in ("password", "org link", "google"):
        w = world()
        sa = Account(["TX"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
        sa.role_annotated = True
        if held == "org link":
            sa.add(Cred("Lq", "link", anchors=[org_anchor("X", "q")], provider="q"))
        elif held == "google":
            sa.add(Cred("G", "link", provider="google"))
        w.accounts.append(sa)
        got.append(platform_narrow_primaries_guarded(w, {"link"}))
    del sa.creds["G"]
    c("the primaries narrowed to links, a super-admin holding a password only; beside org X's q link; beside Google; "
      "its Google link then gone: the offline tool widening them to passwords and links; narrowing them to passkeys",
      tuple(got) + (offline_policy_primaries(w, {"password", "link"}), offline_policy_primaries(w, {"passkey"})),
      (False, False, True, True, False))
    w = world()
    w.passkey_armed = False
    s = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                                              Cred("K", "webauthn", cls="interim"))
    _, sk = sign_in(w, s, "P", "K", landing=("platform",))
    raised = platform_policy_edit(w, s, sk, ["K"], "super_admin_req", "phishing_resistant")
    withdraw(w, "interim", broken=True)
    withdraw(w, "pq", broken=True)
    out, st = sign_in(w, s, "P", "T", landing=("platform",))
    c("raised; once broken: the platform; its platform step-up lowering it; the offline tool; then the platform",
      (raised, out, platform_policy_edit(w, s, st or [], ["T"], "super_admin_req", "aal2"),
       offline_policy(w, "super_admin_req", "aal2"), sign_in(w, s, "P", "T", landing=("platform",))[0]),
      (True, "restricted", False, True, "full"))
    w = world()
    w.passkey_armed = False
    s = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                                              Cred("K", "webauthn", cls="interim"))
    withdraw(w, "interim", broken=False)
    withdraw(w, "pq", broken=False)
    _, sk = sign_in(w, s, "P", "K", landing=("platform",))
    c("interim and pq withdrawn by a rise, inside its hold: the raise to phishing_resistant",
      platform_policy_edit(w, s, sk, ["K"], "super_admin_req", "phishing_resistant"), False)
    w = world()
    w.passkey_armed = False
    s = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                                              Cred("K", "webauthn", cls="interim"))
    _, sk = sign_in(w, s, "P", "K", landing=("platform",))
    c("raised first: then interim withdrawn by a rise; pq; the algorithms narrowed to TOTP's",
      (platform_policy_edit(w, s, sk, ["K"], "super_admin_req", "phishing_resistant"),
       platform_withdraw(w, "interim"), platform_withdraw(w, "pq"), platform_narrow_guarded(w, {"SHA-512"})),
      (True, True, False, False))


@scenario("W249")
def w249(c):
    """Before mfa-records-armed the administrator's reset works as today: a token minted before it, once the
    reset's password is rotated."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    a = Account(["TL"]).add(Cred("P", "password"))
    _, s = sign_in(w, a, "P", landing=("team", "TL"))
    tok = PAT(s, "TL")
    tok.floor = a.pat_floor
    admin_reset(w, a)
    forced_rotation(w, a)
    c("the token; protected", (pat_use(w, a, tok), protected(w, a)), ("allowed", False))


@scenario("W250")
def w250(c):
    """A rise whose hold date passed before arming hands the grace from the first armed evaluation only to
    what fails by it: SHA-1 withdrawn, its hold date passed before arming; org Y's transport narrowed once
    armed. An account failing org Y only by the transport rise, inside its hold and after its hold date."""
    w = world()
    w.armed = False
    w.orgs["Y"].req = Req("aal2", deadline_passed=False, org="Y")
    a = Account(["TY"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric", transport="classical"),
                            Cred("R", "recovery", cls="symmetric", transport="pq"))
    withdraw(w, "symmetric_legacy", broken=False)
    w.enrol_grace["symmetric_legacy"] = False
    w.holds_ended_unarmed = {"symmetric_legacy"}
    w.armed = True
    narrow(w, "Y", pq=True)
    inside = sign_in(w, a, "P", "T", landing=("team", "TY"))[0]
    w.orgs["Y"].narrowing_hold = False
    c("inside the hold; after its hold date", (inside, sign_in(w, a, "P", "T", landing=("team", "TY"))[0]),
      ("full", "restricted"))


MUTANTS.update({
    "rule_d_any_link": "the first enrolment owes the proof of one protecting flagged link, not every one",
    "rule_d_unconfirmed_counts": "an unproven link's proof is the first enrolment's multi-factor proof where its amr is usable",
    "flag_kept_enrols": "a kept protection a flagged link gave lets the first enrolment through on a primary",
    "flag_kept_ends_with_sticky": "the step-up that ends a kept flagged protection also lifts the first enrolment's reset path",
    "stale_writer_factor_held": "a factor a binary lacking a claimed step wrote after the claim is held",
    "void_by_name_only": "decision 2 voids the Google and GitHub connectors by name only, not by issuer",
    "record_source_ever_flagged": "a gone link was a source when its provider was ever flagged",
    "apply_annotates_any_role": "the records apply annotates a role an older binary set after the claim",
    "unknown_primary_counts": "a primary of a kind the binary does not know counts as written",
    "unmet_link_meets_own_factor": "a primary an act that met no step-up wrote meets every step-up and proves a first enrolment",
    "token_makes_platform_acts": "a token grants the platform role, resets or re-addresses once platform's age is lifted",
    "seal_ignores_unknown_step": "the sealing step, the re-seal tool and its report act while the ledger records an entry of a step their binary does not know",
    "bootstrap_promotes_any": "the bootstrap promotes any account at the declared address",
    "declared_address_claimable": "an account claims the declared bootstrap address",
    "regenerate_revives_floored": "regenerating a token the floor refuses gives a live replacement",
    "no_proof_removal_unbinds": "a removal no proof authorized stops binding what the removed credential met",
    "meanwhile_at_once": "what a stronger minimum's deadline finds failed at or below the old minimum restricts at once",
    "taken_date_dropped": "what fails at or below the remembered minimum keeps the stronger minimum's grace",
    "account_req_unguarded": "the account level imports a requirement its setting level cannot meet",
    "category_guard_unarmed": "a minimum level counts though no armed method can meet it",
    "takeback_window_from_evaluation": "the take-back window runs from the evaluation, not the failure's start",
    "unmeetable_super_admin_accepted": "the platform policy accepts a super_admin requirement nothing armed meets",
    "no_offline_policy": "no offline tool lowers the platform policy",
    "reset_floors_before_records": "the administrator's reset disables tokens before mfa-records-armed",
    "prearming_any_hold": "any hold that ended before arming hands every hold-end failure the grace",
})


def _r19_flag_oidc(w):
    o = w.providers["oidc"]
    o.flag(("hwk", "pin"), asserted=("hwk", "pin"))
    w.reopened_sig["oidc"] = {("legacy", o.issuer)}


@scenario("W251")
def w251(c):
    """A link is a factor in all but name: on an account its own flagged p link protects, unenrolled, the
    password thief's link to the flagged deployment-level oidc on the password alone; the owner's on the password
    and p's fresh proof."""
    w = world()
    _r19_flag_oidc(w)
    w.orgs["X"].req = None
    w.orgs["Y"].req = Req(org="Y", deadline_passed=False)
    a = Account(["TX", "TY"]).add(Cred("P", "password"), Cred("Lp", "link", [org_anchor("X", "p")], provider="p"))
    w.accounts.append(a)
    _, st = sign_in(w, a, "P", landing=("account",))
    thief = write_in_session(w, a, st, ["P"], "account_security", ("account",), "Lo", "link", provider="oidc")
    _, so = sign_in(w, a, "P", landing=("account",))
    _, sl = sign_in(w, a, "Lp", landing=("account",))
    owner = write_in_session(w, a, (so or []) + (sl or []), ["P", "Lp"], "account_security", ("account",), "Lo2",
                             "link", provider="oidc")
    c("the thief's link; the owner's", (thief, owner), (False, True))
    b = Account(["TX"]).add(Cred("P", "password"), Cred("Lp", "link", [org_anchor("X", "p")], provider="p"))
    w.accounts.append(b)
    c("the attacker's oidc identity reaching another such account through an auto-link", auto_link(w, b, "Lo", "oidc"),
      False)
    k = _r20_owner_link(w, "p", teams=("TL",))
    reuse(w, k, k.creds["L"].lineage)
    c("an auto-link on an account whose first enrolment a replay sent to the reset path", auto_link(w, k, "Lo", "oidc"),
      False)


@scenario("W252")
def w252(c):
    """A link a stale bearer wrote before mfa-step-up-armed on an enrolled account is no multi-factor proof
    until proven: armed, oidc flagged, the attacker through it alone in org Y and at the account level."""
    w = world()
    w.armed, w.step_up_armed = False, False
    v = Account(["TY"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(v)
    _, so = sign_in(w, v, "P", "T", landing=("team", "TY"))
    stale = [q.moved(q.lineage) for q in so]
    for q in stale:
        q.age = 3 * 24 * 60
    write_in_session(w, v, stale, [], "account_security", ("account",), "Lx", "link", provider="oidc")
    w.armed, w.step_up_armed = True, True
    _r19_flag_oidc(w)
    c("org Y; the account level", (sign_in(w, v, "Lx", landing=("team", "TY"))[0],
                                   sign_in(w, v, "Lx", landing=("account",))[0]), ("challenge", "challenge"))
    w2 = world()
    w2.armed, w2.step_up_armed = False, False
    u = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w2.accounts.append(u)
    _, su = sign_in(w2, u, "P", "T", landing=("team", "TL"))
    stale2 = [q.moved(q.lineage) for q in su]
    for q in stale2:
        q.age = 3 * 24 * 60
    write_in_session(w2, u, stale2, [], "account_security", ("account",), "Lx", "link", provider="oidc")
    w2.armed, w2.step_up_armed = True, True
    _r19_flag_oidc(w2)
    c("in org L, under the platform's on_risk with no signal: org L; the account level",
      (sign_in(w2, u, "Lx", landing=("team", "TL"), on_risk=True)[0],
       sign_in(w2, u, "Lx", landing=("account",), on_risk=True)[0]), ("challenge", "challenge"))


@scenario("W253")
def w253(c):
    """An org owner its own flagged p link protects, unenrolled, org X requiring nothing: the password thief
    turns p's flag off, re-points p, deletes p, each on the password alone; the owner turns it off on the password
    and p's fresh proof."""
    def owner_world():
        w = world()
        w.orgs["X"].req = None
        adm = Account(["TX"])
        register(w, adm)
        w.accounts.append(adm)
        _, s = sign_in(w, adm, "P", landing=("team", "TX"))
        write_in_session(w, adm, s, ["P"], "account_security", ("account",), "Lp", "link", provider="p")
        return w, adm
    got = []
    for act in (lambda w, a, s, f: set_flag(w, a, s, f, "p", on=False),
                lambda w, a, s, f: edit_provider(w, a, s, f, "p"),
                lambda w, a, s, f: delete_provider(w, a, s, f, "p")):
        w, adm = owner_world()
        _, st = sign_in(w, adm, "P", landing=("team", "TX"))
        got.append(act(w, adm, st, ["P"]))
    w, adm = owner_world()
    _, so = sign_in(w, adm, "P", landing=("team", "TX"))
    _, sl = sign_in(w, adm, "Lp", landing=("team", "TX"))
    got.append(set_flag(w, adm, (so or []) + (sl or []), ["P", "Lp"], "p", on=False))
    c("flag off, re-point, deletion by the thief; the owner's flag off", tuple(got), (False, False, False, True))


@scenario("W254")
def w254(c):
    """A flagged link a reuse revocation took while the account was
    enrolled; the owner's own held-factor step-ups end the kept protection and remove its factor and codes:
    protected; the owner's re-enrolment on its password, the baseline of an account its owner unprotected."""
    w = world()
    w.orgs["X"].req = None
    v = Account(["TL"])
    register(w, v)
    w.accounts.append(v)
    _, s = sign_in(w, v, "P", landing=("account",))
    write_in_session(w, v, s, ["P"], "account_security", ("account",), "L", "link", provider="p")
    _, sl = sign_in(w, v, "L", landing=("account",))
    enrol(w, v, (s or []) + (sl or []), ["P", "L"], "T")
    reuse(w, v, v.creds["L"].lineage)
    _, so = sign_in(w, v, "P", "T", landing=("account",))
    remove_factor(w, v, so, ["T"], "RB")
    _, so = sign_in(w, v, "P", "T", landing=("account",))
    remove_factor(w, v, so, ["T"], "T")
    _, st = sign_in(w, v, "P", landing=("account",))
    c("protected; the owner's re-enrolment on its password", (protected(w, v), enrol(w, v, st, ["P"], "T2")),
      (False, True))


@scenario("W255")
def w255(c):
    """Rule D's proof is multi-factor wherever the provider's amr is usable: the thief holding the account's
    password and the reused IdP password, p's token asserting pwd only."""
    w = world()
    w.orgs["X"].req = None
    v = Account(["TL"])
    register(w, v)
    w.accounts.append(v)
    _, s = sign_in(w, v, "P", landing=("account",))
    write_in_session(w, v, s, ["P"], "account_security", ("account",), "L", "link", provider="p")
    w.providers["p"].asserted_amr = ("pwd",)
    _, st = sign_in(w, v, "P", landing=("account",))
    _, stl = sign_in(w, v, "L", landing=("account",))
    c("the thief's enrolment on the password and p's password-only proof",
      enrol(w, v, (st or []) + (stl or []), ["P", "L"], "T"), False)


@scenario("W256")
def w256(c):
    """A gone link's source status outlives its provider's later re-point to Google's issuer and the loss of
    its trust record: a binary from before slice 1 removes the link, then p is re-pointed; another, p deleted
    and its trust record lost."""
    got = []
    for later in ("repoint", "gone"):
        w = world()
        w.orgs["X"].req = None
        v = Account(["TL"])
        register(w, v)
        w.accounts.append(v)
        _, s = sign_in(w, v, "P", landing=("account",))
        write_in_session(w, v, s, ["P"], "account_security", ("account",), "L", "link", provider="p")
        protected(w, v)
        legacy_password_write(v)
        _r17_old_signout(v)
        if later == "repoint":
            adm = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
            _, sa = sign_in(w, adm, "P", "T", landing=("team", "TX"))
            edit_issuer(w, adm, sa, ["T"], "p", "https://accounts.google.com")
        else:
            del w.providers["p"]
            w.orgs["X"].providers.remove("p")
            del w.trust_records["p"]
        got.append((protected(w, v), (email_reset(w, v), v.creds["P"].anchors)[1]))
    c("re-pointed to Google's issuer; p deleted, its trust record lost: protected, the mailbox's reset", tuple(got),
      ((True, A(MAIL)), (True, A(MAIL))))


@scenario("W257")
def w257(c):
    """W239: a link an act that met no step-up wrote is proven only beside a primary no such act wrote: a stale
    bearer links the attacker's Google and GitHub before mfa-step-up-armed; the attacker signs in through each
    beside the other, then enrols."""
    w = world()
    w.armed, w.step_up_armed = False, False
    v = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(v)
    _, so = sign_in(w, v, "P", landing=("account",))
    stale = [q.moved(q.lineage) for q in so]
    for q in stale:
        q.age = 3 * 24 * 60
    write_in_session(w, v, stale, [], "account_security", ("account",), "Lg", "link", provider="google")
    write_in_session(w, v, stale, [], "account_security", ("account",), "Lh", "link", provider="github")
    w.armed, w.step_up_armed = True, True
    sign_in(w, v, "Lg", "Lh", landing=("account",))
    sign_in(w, v, "Lh", "Lg", landing=("account",))
    _, sg = sign_in(w, v, "Lg", landing=("account",))
    c("the attacker's enrolment on Google's sign-in", enrol(w, v, sg, [], "T"), False)


@scenario("W258")
def w258(c):
    """Rule D asks every protecting flagged link: the owner's p link and the password thief's oidc link, both
    written while neither provider was flagged, both flagged since: the thief's enrolment on the password and its
    own link's fresh proof."""
    w = world()
    w.orgs["X"].req = None
    w.providers["p"].flagged, w.providers["p"].required_amr = False, ()
    v = Account(["TL"])
    register(w, v)
    w.accounts.append(v)
    _, s = sign_in(w, v, "P", landing=("account",))
    write_in_session(w, v, s, ["P"], "account_security", ("account",), "Lp", "link", provider="p")
    _, st = sign_in(w, v, "P", landing=("account",))
    write_in_session(w, v, st, ["P"], "account_security", ("account",), "Lo", "link", provider="oidc")
    w.providers["p"].flag(("fido",), asserted=("fido", "mfa"))
    _r19_flag_oidc(w)
    _, st = sign_in(w, v, "P", landing=("account",))
    _, so = sign_in(w, v, "Lo", landing=("account",))
    c("the thief's enrolment on the password and its own oidc link's fresh proof",
      enrol(w, v, (st or []) + (so or []), ["P", "Lo"], "T"), False)

MUTANTS.update({
    "link_skips_rule_d": "a link on an account flagged links protect is written without the first enrolment's proofs",
    "config_act_skips_rule_d": "an actor's flag-off, re-point or deletion takes its own protecting link unproven",
    "unmet_link_multi": "a link an act that met no step-up wrote is multi-factor before it is proven",
    "unmet_proven_beside_unmet": "a link an unmet act wrote is proven beside another such link",
    "flag_kept_judged_at_enrolment": "the reset-path guard binds an account its owner's held-factor acts unprotected",
    "rule_d_usable_by_token": "the first enrolment's link proof is owed multi-factor only where the token meets required_amr",
    "record_source_current_issuer": "a gone link's source status reads the provider's issuer now",
    "record_source_missing_open": "a gone link whose provider's trust record is gone was no source",
})



@scenario("W259")
def w259(c):
    """A flag a boot or a discovery voided keeps the protection it gave, and the first enrolment's reset path it
    opened ends once the flag is on again over the same link: a password account's link to flagged oidc; the
    client rotated at a boot; the JWKS location moved at a discovery."""
    for how in ("client rotated", "JWKS moved"):
        w = world()
        w.orgs["X"].req = None
        v = Account(["TL"])
        register(w, v)
        w.accounts.append(v)
        _r19_flag_oidc(w)
        _, s = sign_in(w, v, "P", landing=("account",))
        write_in_session(w, v, s, ["P"], "account_security", ("account",), "Lo", "link", provider="oidc")
        if how == "client rotated":
            boot(w, "oidc", client="client-2")
        else:
            discover(w, "oidc", "https://idp.example/oidc/jwks2")
        _, st = sign_in(w, v, "P", landing=("account",))
        during = (protected(w, v), enrol(w, v, st, ["P"], "T"))
        _r19_flag_oidc(w)
        _, st = sign_in(w, v, "P", landing=("account",))
        thief = enrol(w, v, st, ["P"], "T")
        _, so = sign_in(w, v, "Lo", "P", landing=("account",))
        c(how + ": protected and the thief's enrolment on the password; re-flagged: the thief's; the owner's on "
          "oidc's fresh proof and the password", (during, thief, enrol(w, v, so, ["Lo", "P"], "T")),
          ((True, False), False, True))


@scenario("W260")
def w260(c):
    """The restricted credential links again the identity a removal no proof authorized took, on that identity's
    fresh proof, and no other: the owner's own replay removes its link to flagged p inside org X's grace."""
    w = world()
    w.orgs["X"].req = Req("aal2", deadline_passed=False, org="X")
    a = Account(["TX"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", landing=("account",))
    write_in_session(w, a, s, ["P"], "account_security", ("account",), "Lp", "link", provider="p")
    reuse(w, a, a.creds["Lp"].lineage)
    out, sr = sign_in(w, a, "P", landing=("team", "TX"))
    other = relink(w, a, sr, "Lx", "p")
    again = relink(w, a, sr, "Lp", "p")
    sign_in(w, a, "Lp", "P", landing=("account",))
    c("org X on the password; another identity linked; the same one linked again; then p alone in org X",
      (out, other, again, sign_in(w, a, "Lp", landing=("team", "TX"))[0]), ("restricted", False, True, "full"))
    b = Account(["TX"]).add(Cred("P", "password"))
    w.accounts.append(b)
    _, sb = sign_in(w, b, "P", landing=("account",))
    write_in_session(w, b, sb, ["P"], "account_security", ("account",), "Lp", "link", provider="p")
    reuse(w, b, b.creds["Lp"].lineage)
    _, sr = sign_in(w, b, "P", landing=("team", "TX"))
    email_reset(w, b)
    c("the same identity linked again through a session an email reset then revoked", relink(w, b, sr, "Lp", "p"),
      False)


@scenario("W261")
def w261(c):
    """A gone link was a source only when its provider's trust record was on since its entry was written and since
    the account's protection last ended: p turned off by a super-admin's untainted proofs ends the protection p's
    link gave; a binary from before slice 1 then signs out everywhere."""
    w = world()
    w.orgs["X"].req = None
    v = Account(["TL"])
    register(w, v)
    w.accounts.append(v)
    _, s = sign_in(w, v, "P", landing=("account",))
    write_in_session(w, v, s, ["P"], "account_security", ("account",), "L", "link", provider="p")
    protected(w, v)
    u = Account(["TX"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    u.role_annotated = True   # ending another account's only protection is a super-admin's act
    _, su = sign_in(w, u, "P", "T")
    set_flag(w, u, su, ["T"], "p", on=False)
    ended = protected(w, v)
    _r17_old_signout(v)
    _, st = sign_in(w, v, "P", landing=("account",))
    c("protected once p is off; once the link is gone; the owner's enrolment on its password",
      (ended, protected(w, v), enrol(w, v, st, ["P"], "T")), (False, False, True))


@scenario("W262")
def w262(c):
    """The offline tools refuse while the ledger records an apply of a step their binary does not know, or cannot
    be read: mfa-passkey-armed applied, a super-admin holding a passkey."""
    w = world()
    w.apply_records = {"records", "enforcement", "step_up", "idp_trust", "webauthn", "passkey"}
    old = ("records", "enforcement", "step_up", "idp_trust", "webauthn")
    s = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("PK", "passkey", cls="pq"))
    c("a binary of slices 1 to 7: the offline reset; the offline policy tool. The ledger unreadable: the reset",
      (offline_reset(w, s, knows=old), offline_policy(w, "super_admin_req", "aal2", knows=old),
       offline_reset(w, s, ledger_ok=False)), (False, False, False))
    c("a current binary: the reset; the passkey after it",
      (offline_reset(w, s, knows=old + ("passkey",)), "PK" in s.creds), (True, False))


MUTANTS.update({
    "rule_d_push_refused": "the first enrolment's link proof refuses a push its issuer family documents",
    "record_source_resurrects": "a gone link's source status ignores an end of the protection since its entry",
    "sa_reset_waits_records": "the reset of a super-admin asks its step-up only once records are armed",
    "offline_tools_ignore_unknown_step": "the offline tools run while the ledger records a step they do not know",
    "bootstrap_keeps_access": "the bootstrap's promoting reconcile keeps the account's sessions, tokens and links",
    "bootstrap_keeps_factors": "the bootstrap's promoting reconcile keeps the account's factors and passkeys",
    "role_revoke_dormant": "revoking the platform role asks no platform step-up before arming",
    "sa_disable_dormant": "disabling a super-admin asks no platform step-up before arming",
    "guard_ignores_rise": "the guards count a class a rise withdrew as one a level accepts",
    "void_reset_path_kept": "a voided flag's reset path outlives the flag on again over the same link",
    "relink_refused": "the restricted credential never links again an identity a removal no proof authorized took",
    "relink_any": "the restricted credential links any identity at a provider a removal no proof authorized took",
    "org_github_flaggable": "an org's GitHub-team gate is flagged",
    "hatch_removal_unbinds": "the hatch's unrecorded removal stops binding what the removed credential met",
})
MUTANTS.pop("bootstrap_promotes_any")


def _r20_owner_link(w, provider="p", teams=("TX",)):
    a = Account(list(teams))
    register(w, a)
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", landing=("account",))
    write_in_session(w, a, s, ["P"], "account_security", ("account",), "L", "link", provider=provider)
    return a


@scenario("W263")
def w263(c):
    """A recovery-code issue makes an account enrolled: on an account its own flagged p link protects,
    unenrolled, org X requiring nothing, the password thief's batch on the password alone; the owner's
    enrolment on the password and p's fresh proof, which issues the first batch."""
    w = world()
    w.orgs["X"].req = None
    a = _r20_owner_link(w)
    _, st = sign_in(w, a, "P", landing=("account",))
    thief = write_in_session(w, a, st, ["P"], "account_security", ("account",), "R", "recovery")
    _, so = sign_in(w, a, "P", landing=("account",))
    _, sl = sign_in(w, a, "L", landing=("account",))
    owner = enrol(w, a, (so or []) + (sl or []), ["P", "L"], "T")
    c("the thief's batch; the owner's enrolment and its first batch", (thief, owner, "RB" in a.creds),
      (False, True, True))


@scenario("W264")
def w264(c):
    """The bootstrap reconcile that installs the declared password ends the account's SSO links: a declared
    super-admin its own flagged oidc link protects; its mailbox's reset, then the next boot's reconcile:
    protected; the mailbox's reset again; its enrolment on that password; the declared password's enrolment."""
    w = world()
    _r19_flag_oidc(w)
    req, w.super_admin_req = w.super_admin_req, None
    sa = Account(["TL"], super_admin=True)
    register(w, sa)
    w.accounts.append(sa)
    _, s = sign_in(w, sa, "P", landing=("account",))
    write_in_session(w, sa, s, ["P"], "account_security", ("account",), "Lo", "link", provider="oidc")
    w.super_admin_req = req
    email_reset(w, sa)
    bootstrap_admin(w, sa)
    kept = protected(w, sa)
    declared = sa.creds["P"]
    email_reset(w, sa)
    mailed = sa.creds["P"].anchors
    _, sm = sign_in(w, sa, "P", landing=("platform",))
    by_mail = enrol(w, sa, sm, ["P"], "T")
    sa.creds["P"] = declared
    _, sd = sign_in(w, sa, "P", landing=("platform",))
    c("protected; the mailbox's password; its enrolment; the declared password's",
      (kept, mailed, by_mail, enrol(w, sa, sd, ["P"], "T")), (True, A(MAIL), False, True))


@scenario("W265")
def w265(c):
    """Taking a source from another account owes more than a primary's proof, and leaving it with none is no org
    admin's act: an org admin, unprotected, whose mailbox reset its password, turns flagged p off, re-points p,
    deletes p, while p alone protects a member; an enrolled admin turns it off."""
    got = []
    for act in ("off", "re-point", "delete", "enrolled"):
        w = world()
        w.orgs["X"].req = None
        adm = Account(["TX"])
        register(w, adm)
        w.accounts.append(adm)
        if act == "enrolled":
            adm.add(Cred("T", "totp", cls="symmetric"))
        mem = _r20_owner_link(w)
        mem.roles["X"] = "member"
        if act != "enrolled":
            email_reset(w, adm)
            _, sa = sign_in(w, adm, "P", landing=("team", "TX"))
            fresh = ["P"]
        else:
            _, sa = sign_in(w, adm, "P", "T", landing=("team", "TX"))
            fresh = ["T"]
        if act in ("off", "enrolled"):
            got.append(set_flag(w, adm, sa, fresh, "p", on=False))
        elif act == "re-point":
            got.append(edit_provider(w, adm, sa, fresh, "p"))
        else:
            got.append(delete_provider(w, adm, sa, fresh, "p"))
    c("the mailbox's off, re-point, deletion; the enrolled admin's off", tuple(got), (False, False, False, False))


@scenario("W266")
def w266(c):
    """The same through an admin its own flagged p link protects: its password thief turns flagged q off,
    q protecting a member: refused; the member protected."""
    w = world()
    w.orgs["X"].req = None
    w.providers["q"].flag(("fido",), asserted=("fido", "mfa"))
    adm = _r20_owner_link(w, "p")
    mem = Account(["TX"])
    register(w, mem)
    w.accounts.append(mem)
    _, s = sign_in(w, mem, "P", landing=("account",))
    write_in_session(w, mem, s, ["P"], "account_security", ("account",), "Lq", "link", provider="q")
    mem.roles["X"] = "member"
    _, st = sign_in(w, adm, "P", landing=("team", "TX"))
    c("q off by the admin's password thief; the member protected",
      (set_flag(w, adm, st, ["P"], "q", on=False), protected(w, mem)), (False, True))


@scenario("W267")
def w267(c):
    """The removal guard owes the proof rule D owes: the thief holding the account's password and the password
    reused at p, p's token asserting pwd only: its unlink; its sign-out everywhere; as the org's owner, p off."""
    got = []
    for act in ("unlink", "sign out", "off"):
        w = world()
        w.orgs["X"].req = None
        v = _r20_owner_link(w, "p", teams=("TX",) if act == "off" else ("TL",))
        w.providers["p"].asserted_amr = ("pwd",)
        _, st = sign_in(w, v, "P", landing=("team", "TX") if act == "off" else ("account",))
        _, stl = sign_in(w, v, "L", landing=("account",))
        sess = (st or []) + (stl or [])
        if act == "unlink":
            got.append(unlink(w, v, sess, ["P", "L"], "L"))
        elif act == "sign out":
            got.append(sign_out_everywhere(w, v, sess, ["P", "L"]))
        else:
            got.append(set_flag(w, v, sess, ["P", "L"], "p", on=False))
    c("unlink; sign-out everywhere; p off", tuple(got), (False, False, False))


@scenario("W268")
def w268(c):
    """The bootstrap reads the platform role through its annotation: an account found at the declared address with
    no verifier recorded, holding a passkey, whose role an older binary set after the claim, reconciled by the
    current binary: its passkey; its role read after it. At an aligned restart only that unset read makes the
    reconcile a grant."""
    w = world()
    w.records_claim_seq = next_id()
    x = Account(["TL"]).add(Cred("P", "password"), Cred("PK", "passkey", cls="pq"))
    legacy_sa_write(w, x)
    bootstrap_reconcile(w, x, drift=False)
    c("the passkey; the role", ("PK" in x.creds, platform_role_read(w, x)), (False, True))


@scenario("W269")
def w269(c):
    """A trust record never on reads as off, and outlives its provider: a link to org X's provider z, never
    flagged, removed by a binary from before slice 1, then z deleted: protected; the owner's enrolment."""
    w = world()
    w.orgs["X"].req = None
    w.add(Provider("z", org="X", family="entra"))
    w.orgs["X"].providers.append("z")
    a = Account(["TX"])
    register(w, a)
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", landing=("account",))
    write_in_session(w, a, s, ["P"], "account_security", ("account",), "Lz", "link", provider="z")
    protected(w, a)
    _r17_old_signout(a)
    del w.providers["z"]
    w.orgs["X"].providers.remove("z")
    _, st = sign_in(w, a, "P", landing=("account",))
    c("protected; the owner's enrolment on its password", (protected(w, a), enrol(w, a, st, ["P"], "T")),
      (False, True))


@scenario("W270")
def w270(c):
    """A session the administrator's reset revoked meets no step-up: the thief's lineage opened before the
    reset: a link written through it; a recovery-code batch."""
    w = world()
    w.orgs["X"].req = None
    _r19_flag_oidc(w)
    a = Account(["TL"])
    register(w, a)
    w.accounts.append(a)
    _, thief = sign_in(w, a, "P", landing=("account",))
    admin_reset(w, a)
    c("a link; a batch", (write_in_session(w, a, thief, [], "account_security", ("account",), "Lo", "link",
                                           provider="oidc"),
                          write_in_session(w, a, thief, [], "account_security", ("account",), "R", "recovery")),
      (False, False))


@scenario("W271")
def w271(c):
    """The batch refusal and the records guard each alone: on a pod that has not read mfa-records-armed's apply, an account
    a pod that read it let enrol (TOTP) asks a recovery-code batch."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T", landing=("account",))
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    c("the batch on the pod that has not read the apply",
      write_in_session(w, a, s, ["T"], "account_security", ("account",), "R", "recovery"), False)


@scenario("W272")
def w272(c):
    """Rule D's proof where the amr is usable by the signature class, whatever required_amr says: W255's thief
    (the account's password and the password reused at p, p's token asserting pwd only), p flagged with no
    required_amr; p's required_amr emptied by the thief as the org's owner: its enrolment on both."""
    got = []
    for how in ("none", "emptied"):
        w = world()
        w.orgs["X"].req = None
        if how == "none":
            w.providers["p"].required_amr = ()
        v = _r20_owner_link(w, "p")
        w.providers["p"].asserted_amr = ("pwd",)
        if how == "emptied":
            _, st = sign_in(w, v, "P", landing=("team", "TX"))
            if _change_provider(w, v, st, ["P"], "p", widens=True)[0]:
                w.providers["p"].required_amr = ()
        _, st = sign_in(w, v, "P", landing=("account",))
        _, stl = sign_in(w, v, "L", landing=("account",))
        got.append(enrol(w, v, (st or []) + (stl or []), ["P", "L"], "T"))
    c("no required_amr; emptied by the thief", tuple(got), (False, False))


MUTANTS.update({
    "rule_d_usable_reads_required_amr": "the first enrolment's usable amr reads required_amr and the family, not the signature class alone",
    "codes_issue_unenrolled": "a recovery-code batch is issued on an account neither enrolled nor holding a passkey",
    "bootstrap_drift_unjudged": "the bootstrap's reconcile leaves the account unprotected until it enrols",
    "config_act_strips_others": "a primary's proof alone takes a source from another account by a flag-off, re-point or deletion",
    "removal_guard_any_link_proof": "the removal guard accepts any fresh proof of the link, not the first enrolment's",
    "bootstrap_reads_raw_role": "the bootstrap decides a grant on the raw platform role, not its annotation",
    "record_never_on_reads_on": "a gone link whose provider's trust record was never on was a source",
    "stepup_ignores_revocation": "a revoked session's step-up is met",
})



@scenario("W273")
def w273(c):
    """A regeneration replaces the batch: an enrolled account regenerates its recovery codes."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                            Cred("RB", "recovery", cls="symmetric"))
    _, s = sign_in(w, a, "P", "T", landing=("account",))
    write_in_session(w, a, s, ["T"], "account_security", ("account",), "R2", "recovery")
    c("the old batch; the new", ("RB" in a.creds, "R2" in a.creds), (False, True))


@scenario("W274")
def w274(c):
    """A step is armed no sooner than twice the clock-skew bound after the last record lacking its capability left
    the registry: that record left nine minutes before the apply; eleven minutes before, by the clock of a writer
    five minutes fast, whose last row then reads as written before the claim."""
    w = world()
    w.apply_records = {"records", "enforcement", "step_up"}
    w.idp_trust_armed = False
    w.lacking_left_minutes = 9
    early = arm(w, "idp_trust")
    w.lacking_left_minutes = 11
    c("nine minutes; eleven, the writer's clock five minutes fast", (early, arm(w, "idp_trust")),
      ("refused before the claim", "applied"))
    c("that writer's last row, by its clock five minutes fast; a row a writer stamped three minutes before the "
      "claim: read as written after the claim", (stamped_after_claim(11, 5), stamped_after_claim(3)), (False, True))


@scenario("W275")
def w275(c):
    """From slice 1 until mfa-records-armed a Google-only super-admin makes none of the acts that ask their category
    armed or not, its proofs meeting no maximum age until #4347; its mailbox's reset is a way out."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    s = Account(["TL"], super_admin=True)
    first_sign_in_creates(w, s, "G", "google")
    x = Account(["TL"]).add(Cred("P", "password"))
    _, sg = sign_in(w, s, "G", landing=("platform",))
    c("through Google: the platform role granted", grant_platform_role(w, s, sg, ["G"], x), False)
    email_reset(w, s)
    _, sp = sign_in(w, s, "P", landing=("platform",))
    c("its mailbox's reset, then the grant on that password", grant_platform_role(w, s, sp, ["P"], x), True)


@scenario("W276")
def w276(c):
    """--assume-applied takes the offline tools past a ledger that cannot be read, logged and audited. It is refused
    while the ledger reads, for a step their binary does not know, and while a live member of the fleet holds a
    capability their binary lacks, or the registry cannot be read or lists no live server; under it the offline reset acts as if every step
    its binary knows were applied,
    and the policy tool only relaxes a requirement: a super-admin holding a passkey and a token."""
    w = world()
    known = ("records", "enforcement", "step_up", "idp_trust", "webauthn", "passkey")
    s = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("PK", "passkey", cls="pq"))
    _, sk = sign_in(w, s, "PK", landing=("team", "TL"))
    tok = PAT(sk, "TL")
    tok.floor = s.pat_floor
    w.fleet = [set(STEP_CAPABILITY.values())]
    c("a binary of slices 1 to 7 naming the steps it knows, a live server carrying mfa-passkey-v1",
      offline_reset(w, s, knows=known[:5], ledger_ok=False, assume_applied=known[:5]), False)
    w.fleet = [{STEP_CAPABILITY[x] for x in known[:5]}]
    c("that binary naming mfa-passkey-armed, every live member of slices 1 to 7",
      offline_reset(w, s, knows=known[:5], ledger_ok=False, assume_applied=known), False)
    w.fleet = [set(STEP_CAPABILITY.values())]
    c("a current binary while the ledger reads", offline_reset(w, s, ledger_ok=True, assume_applied=()), False)
    w.fleet = None
    c("a current binary while the fleet registry cannot be read",
      offline_reset(w, s, ledger_ok=False, assume_applied=()), False)
    w.fleet = [("runner", set(STEP_CAPABILITY.values()))]
    c("a current binary while the fleet registry lists no live server",
      offline_reset(w, s, ledger_ok=False, assume_applied=()), False)
    w.fleet = [set(STEP_CAPABILITY.values())]
    c("a current binary naming no step: the reset; the passkey after it; the token",
      (offline_reset(w, s, ledger_ok=False, assume_applied=()), "PK" in s.creds, pat_use(w, s, tok)),
      (True, False, "refused"))
    c("the policy tool under it: raising super_admin to phishing_resistant; lowering it to none",
      (offline_policy(w, "super_admin_req", "phishing_resistant", ledger_ok=False, assume_applied=()),
       offline_policy(w, "super_admin_req", None, ledger_ok=False, assume_applied=())), (False, True))


@scenario("W277")
def w277(c):
    """A leaked declared password, unrotated, opens nothing an enrolled declared administrator holds: its mailbox's
    reset, then the next boot's reconcile: the leaker's sign-in; the operator's with its TOTP. The operator's own
    in-product change, then a boot: the leaker's sign-in. A rotation's boot: the old TOTP; the new password enrols.
    An aligned slice-1 boot recorded the declared password's digest before the enrolment."""
    w = world()
    w.declared_secret = "declared-1"
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    sa.role_annotated = True
    bootstrap_reconcile(w, sa, drift=False)
    _, s = sign_in(w, sa, "P", landing=("account",))
    enrol(w, sa, s, ["P"], "T")
    email_reset(w, sa)
    bootstrap_reconcile(w, sa, drift=True)
    leaker = sign_in(w, sa, "P", landing=("platform",))[0]
    kept = "T" in sa.creds
    c("the mailbox's drift: the leaker; the operator with its TOTP",
      (leaker, sign_in(w, sa, "P", "T", landing=("platform",))[0] if kept else "its TOTP removed"),
      ("challenge", "full"))
    if kept:
        _, s2 = sign_in(w, sa, "P", "T", landing=("account",))
        write_in_session(w, sa, s2, ["T"], "account_security", ("account",), "P", "password", reproof="P")
    bootstrap_reconcile(w, sa, drift=True)
    c("the operator's own drift: the leaker", sign_in(w, sa, "P", landing=("platform",))[0], "challenge")
    w.declared_secret = "declared-2"
    bootstrap_reconcile(w, sa, drift=True)
    _, s3 = sign_in(w, sa, "P", landing=("platform",))
    c("a rotation: the old TOTP; the new declared password enrols", ("T" in sa.creds, enrol(w, sa, s3, ["P"], "T2")),
      (False, True))


@scenario("W280")
def w280(c):
    """The declared administrator is never its mailbox's: born at the first boot, its mailbox's reset; that
    password's enrolment; the next boot's reconcile, then the declared password's enrolment. An existing one an
    aligned boot found bare: the same."""
    got = []
    for born in (True, False):
        w = world()
        w.declared_secret = "declared-1"
        sa = Account(["TL"], super_admin=True)
        if born:
            bootstrap_create(w, sa)
        else:
            sa.add(Cred("P", "password"))
            sa.creds["P"].secret = "declared-1"
            sa.role_annotated = True
            w.accounts.append(sa)
            bootstrap_reconcile(w, sa)
        email_reset(w, sa)
        got.append(sa.creds["P"].anchors)
        _, sm = sign_in(w, sa, "P", landing=("account",))
        got.append(enrol(w, sa, sm, ["P"], "TM"))
        bootstrap_reconcile(w, sa)
        _, sd = sign_in(w, sa, "P", landing=("platform",))
        got.append(enrol(w, sa, sd, ["P"], "T"))
    c("born: the reset; its enrolment; the declared password's. Found bare at a boot: the same", tuple(got),
      (A(MAIL), False, True, A(MAIL), False, True))


@scenario("W281")
def w281(c):
    """A lineage a revocation ended meets no step-up and writes nothing, whichever revocation: the thief's lineage
    after the owner's sign-out everywhere; after its in-session password change; after a reuse revocation of it:
    a request; a link written through it."""
    got = []
    for how in ("sign-out", "change", "reuse"):
        w = world()
        w.orgs["X"].req = None
        _r19_flag_oidc(w)
        a = Account(["TL"])
        register(w, a)
        w.accounts.append(a)
        _, thief = sign_in(w, a, "P", landing=("account",))
        _, owner = sign_in(w, a, "P", landing=("account",))
        if how == "sign-out":
            sign_out_everywhere(w, a, owner, ["P"])
        elif how == "change":
            write_in_session(w, a, owner, ["P"], "account_security", ("account",), "P", "password", reproof="P")
        else:
            write_in_session(w, a, thief, [], "account_security", ("account",), "Lt", "link", provider="q")
            reuse(w, a, thief[-1].lineage)
        got.append(use(w, a, thief, ("account",)))
        got.append(write_in_session(w, a, thief, [], "account_security", ("account",), "Lo", "link", provider="oidc"))
    c("sign-out everywhere; password change; reuse: a request, a link, each", tuple(got),
      ("revoked", False, "revoked", False, "revoked", False))


@scenario("W278")
def w278(c):
    """An org admin's act never leaves another account unprotected: an unprotected owner's mailbox enrols a factor
    (W86), then turns p off, re-points p, deletes p, while p alone protects a member: refused, each; the member then;
    a super-admin's platform step-up turns p off."""
    got = []
    for act in ("off", "re-point", "delete"):
        w = world()
        w.orgs["X"].req = None
        adm = Account(["TX"])
        register(w, adm)
        w.accounts.append(adm)
        mem = _r20_owner_link(w)
        mem.roles["X"] = "member"
        email_reset(w, adm)
        _, sa = sign_in(w, adm, "P", landing=("account",))
        enrol(w, adm, sa, ["P"], "T")
        _, s2 = sign_in(w, adm, "P", "T", landing=("team", "TX"))
        if act == "off":
            got.append(set_flag(w, adm, s2, ["T"], "p", on=False))
        elif act == "re-point":
            got.append(edit_provider(w, adm, s2, ["T"], "p", issuer="https://idp.example/other"))
        else:
            got.append(delete_provider(w, adm, s2, ["T"], "p"))
        got.append(protected(w, mem))
    sa_ = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    sa_.role_annotated = True
    _, ss = sign_in(w, sa_, "P", "T", landing=("platform",))
    w.providers["p"].flagged = True
    c("off, re-point, deletion, each with the member after it; a super-admin's off",
      tuple(got) + (set_flag(w, sa_, ss, ["T"], "p", on=False),),
      (False, True, False, True, False, True, True))


@scenario("W279")
def w279(c):
    """The bootstrap's link removal is a removal no proof authorized: it keeps binding, until the level's deadline,
    what the removed link met there: a declared administrator meeting org X through flagged p inside org X's and
    the platform's grace; its mailbox's reset, then the next boot: the declared password in org X."""
    w = world()
    w.orgs["X"].req = Req("aal2", deadline_passed=False, org="X")
    w.super_admin_req = Req("aal2", deadline_passed=False)
    sa = Account(["TX"], super_admin=True)
    register(w, sa)
    sa.role_annotated = True
    w.accounts.append(sa)
    _, s = sign_in(w, sa, "P", landing=("account",))
    write_in_session(w, sa, s, ["P"], "account_security", ("account",), "L", "link", provider="p")
    email_reset(w, sa)
    bootstrap_reconcile(w, sa, drift=True)
    c("the declared password in org X", sign_in(w, sa, "P", landing=("team", "TX"))[0], "restricted")


MUTANTS.update({
    "bootstrap_drift_wipes": "a reconcile that installs the same declared password over a drift removes the factors",
    "others_guard_reads_actor": "an org admin's act leaves another account unprotected when the actor is enrolled",
    "bootstrap_link_removal_unbinds": "the bootstrap's link removal stops binding what the removed links met",
    "declared_admin_unmarked": "a declared administrator no reconcile wrote is its mailbox's until it enrols",
    "signout_keeps_sessions": "a sign-out everywhere leaves the account's sessions open",
    "lineage_revocation_ignored": "a reuse revocation leaves the reused lineage open",
})


@scenario("W282")
def w282(c):
    """A reconcile that installs a declared password other than the last it installed is a rotation, and with no
    verifier recorded, or none a ring key opens, the password it installs reads as another: an enrolled super-admin
    at the address the bootstrap newly declares: the reconcile; its TOTP; the declared password at the platform;
    the enrolment on it. An enrolled declared administrator whose verifier an aligned boot sealed under k1, k2 made
    current and the re-seal tool run: k1 retirable; its codes regenerated: k1 retirable; k1 retired, then its
    mailbox's reset and the next boot: its TOTP; its password and TOTP at the platform. k1 lost before any re-seal,
    its mailbox's reset, then the next boot: its TOTP."""
    w = world()
    w.declared_secret = "declared-1"
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    sa.role_annotated = True
    w.accounts.append(sa)
    done = bootstrap_reconcile(w, sa)
    out, sp = sign_in(w, sa, "P", landing=("platform",))
    c("the reconcile; its TOTP; the declared password at the platform; the enrolment on it",
      (done, "T" in sa.creds, out, enrol(w, sa, sp, ["P"], "T2")), (True, False, "restricted", True))
    def enrolled_under_k1():
        w = world()
        w.declared_secret, w.current_key, w.live_keys = "declared-1", "k1", {"k1"}
        sa = Account(["TL"], super_admin=True).add(Cred("P", "password"))
        sa.creds["P"].secret = "declared-1"
        sa.role_annotated = True
        w.accounts.append(sa)
        bootstrap_reconcile(w, sa)
        _, s = sign_in(w, sa, "P", landing=("account",))
        enrol(w, sa, s, ["P"], "T")
        return w, sa
    w, sa = enrolled_under_k1()
    w.current_key, w.live_keys = "k2", {"k1", "k2"}
    reseal_verifier(w, sa)
    r1 = key_retirable(w, "k1")
    _, s2 = sign_in(w, sa, "P", "T", landing=("account",))
    write_in_session(w, sa, s2, ["T"], "account_security", ("account",), "RB2", "recovery")
    r2 = key_retirable(w, "k1")
    w.live_keys = {"k2"}
    email_reset(w, sa)
    bootstrap_reconcile(w, sa)
    c("k2 current, the re-seal tool run: k1 retirable; the codes regenerated: k1 retirable; k1 retired, then the "
      "mailbox's drift: its TOTP; its password and TOTP at the platform",
      (r1, r2, "T" in sa.creds, sign_in(w, sa, "P", "T", landing=("platform",))[0]), (False, True, True, "full"))
    w, sa = enrolled_under_k1()
    w.current_key, w.live_keys = "k2", {"k2"}
    email_reset(w, sa)
    bootstrap_reconcile(w, sa)
    c("k1 lost before any re-seal, then the mailbox's drift: its TOTP", "T" in sa.creds, False)


@scenario("W283")
def w283(c):
    """The bootstrap protects its account from mfa-records-armed only: before it, a bare declared administrator's
    drift reconcile, then its mailbox's reset."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    sa.role_annotated = True
    w.accounts.append(sa)
    email_reset(w, sa)
    bootstrap_reconcile(w, sa, drift=True)
    kept = protected(w, sa)
    email_reset(w, sa)
    c("protected; the anchors of its mailbox's reset", (kept, sa.creds["P"].anchors), (False, A()))


@scenario("W284")
def w284(c):
    """With no declared password, a boot re-issues a pending administrator's temporary password, and logs it, until
    mfa-records-armed is read; the step's read marks the account protected until it enrols, the bootstrap's own
    password proving that enrolment; from then a boot re-issues and logs nothing, so the offline reset's temporary
    password stands: an administrator born pending at the first boot; another, its mailbox's reset once the step
    is read; a third, the offline reset once it is read, then a boot."""
    def born():
        w = world()
        w.records_armed, w.armed, w.step_up_armed = False, False, False
        w.apply_records = set()
        sa = Account(["TL"], super_admin=True)
        set_password(sa, set(), "bootstrap's first boot")
        sa.status, sa.role_annotated = "pending_password_change", True
        w.accounts.append(sa)
        reissued = bootstrap_reissue(w, sa)
        return w, sa, (reissued, getattr(sa, "reissue_logged", False))
    w, sa, before = born()
    arm(w, "records")
    v = sa.creds["P"].version
    again = bootstrap_reissue(w, sa)
    forced_rotation(w, sa)
    out, sp = sign_in(w, sa, "P", landing=("platform",))
    c("before the step: the boot's re-issue, logged; once read: protected; the next boot's re-issue; after the "
      "forced rotation, a sign-in at the platform; the enrolment on it",
      (before, protected(w, sa), again, sa.creds["P"].version == v + 1, out, enrol(w, sa, sp, ["P"], "T")),
      ((True, True), True, False, True, "full", True))
    w, sa, _ = born()
    arm(w, "records")
    email_reset(w, sa)
    _, sm = sign_in(w, sa, "P", landing=("account",))
    c("its mailbox's reset once the step is read: the anchors; the enrolment on that password",
      (sa.creds["P"].anchors, enrol(w, sa, sm, ["P"], "TM")), (A(MAIL), False))
    w, sa, _ = born()
    arm(w, "records")
    offline_reset(w, sa)
    v = sa.creds["P"].version
    c("the offline reset once the step is read, then a boot: its re-issue; the offline reset's password, still stored",
      (bootstrap_reissue(w, sa), sa.creds["P"].version == v), (False, True))
    c("a boot whose committed read fails, the primary's own entry showing the step's finished apply: its re-issue",
      bootstrap_reissue(w, sa, read="fallback"), False)


@scenario("W285")
def w285(c):
    """A session writes a password on the current one's re-proof only, and one it wrote before mfa-step-up-armed
    meets no step-up and proves no first enrolment until a sign-in proves it only when the password that re-proof
    proved was itself so, or it carried no re-proof, which no writer allows today: before mfa-step-up-armed, an
    account holding a password and a Google link, one holding only a password, and one an administrator reset
    change their passwords in a session; an account whose password was written with no re-proof does the same; a
    Google-only account sets a password."""
    w = world()
    w.armed, w.step_up_armed = False, False
    v = Account(["TL"]).add(Cred("P", "password"), Cred("Lg", "link", provider="google"))
    o = Account(["TL"]).add(Cred("P", "password"))
    r = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    u = Account(["TL"]).add(Cred("P", "password"), Cred("Lg", "link", provider="google"))
    u.creds["P"].unmet_written = True   # written with no re-proof by an act that met no step-up
    for a in (v, o, r, u):
        w.accounts.append(a)
    admin_reset(w, r)
    forced_rotation(w, r)
    changed = []
    for a in (v, o, r, u):
        _, s = sign_in(w, a, "P", landing=("account",))
        changed.append(write_in_session(w, a, s, ["P"], "account_security", ("account",), "P", "password",
                                        reproof="P"))
    g = Account(["TL"])
    first_sign_in_creates(w, g, "Lg", "google")
    _, sg = sign_in(w, g, "Lg", landing=("account",))
    c("the four changes; a password set without a current one's re-proof",
      (tuple(changed), write_in_session(w, g, sg, ["Lg"], "account_security", ("account",), "P", "password")),
      ((True, True, True, True), False))
    w.armed, w.step_up_armed = True, True
    met = []
    for a in (v, o, r):
        _, s = sign_in(w, a, "P", landing=("account",))
        met.append(enrol(w, a, s, ["P"], "T2"))
    c("armed, an enrolment on the changed password: beside Google; alone; after the administrator's reset",
      tuple(met), (True, True, True))
    _, su = sign_in(w, u, "P", landing=("account",))
    c("the password changed on the re-proof of one written with none: a link; an enrolment",
      (write_in_session(w, u, su, ["P"], "account_security", ("account",), "Lo", "link", provider="oidc"),
       enrol(w, u, su, ["P"], "T")), (False, False))
    sign_in(w, u, "P", "Lg", landing=("account",))
    _, su2 = sign_in(w, u, "P", landing=("account",))
    c("after a sign-in beside its Google link: the enrolment", enrol(w, u, su2, ["P"], "T"), True)


@scenario("W290")
def w290(c):
    """An edit that relaxes mfa_policies — any edit that does not only tighten it, a narrowing that leaves a requirement
    nothing armed can meet included —, a per-user exemption and naming a class broken ask their category armed or
    not from slice 3, which ships the policy: requirements armed, step-ups not, an unenrolled super-admin inside the
    platform's grace; a stolen three-day-old bearer lowers the super_admin requirement to none; exempts another
    account; the same super-admin's fresh password lowers it; then step-ups armed and the grace run out: the bearer
    at the platform. Such a bearer edits maximum ages and algorithms and names a class broken; the offline tool
    reopens a class named broken."""
    w = world()
    w.armed, w.step_up_armed = True, False
    w.super_admin_req = Req("aal2", deadline_passed=False)
    a = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    a.role_annotated = True
    w.accounts.append(a)
    m = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(m)
    _, s = sign_in(w, a, "P", landing=("platform",))
    stolen = [q.moved(q.lineage) for q in s]
    for q in stolen:
        q.age = 3 * 24 * 60
    c("through the bearer: the requirement lowered to none; another account exempted",
      (platform_policy_edit(w, a, stolen, [], "super_admin_req", None), grant_exemption(w, a, stolen, [], m)),
      (False, False))
    w.step_up_armed = True
    if w.super_admin_req is not None:
        w.super_admin_req.deadline_passed = True
    c("step-ups armed, the grace run out: the bearer at the platform", use(w, a, stolen, ("platform",)), "restricted")
    w2 = world()
    w2.armed, w2.step_up_armed = True, False
    w2.super_admin_req = Req("aal2", deadline_passed=False)
    b = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    b.role_annotated = True
    w2.accounts.append(b)
    _, sb = sign_in(w2, b, "P", landing=("platform",))
    c("on a fresh proof of its password: the requirement lowered to none",
      platform_policy_edit(w2, b, sb, ["P"], "super_admin_req", None), True)
    w3 = world()
    w3.armed, w3.step_up_armed = True, False
    w3.super_admin_req = Req("aal2", deadline_passed=False)
    w3.orgs["X"].req = Req("phishing_resistant", org="X")
    w3.accepted_algs = {"SHA-512", "ML-DSA-87", "ES384"}
    d = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    d.role_annotated = True
    w3.accounts.append(d)
    _, sd = sign_in(w3, d, "P", landing=("platform",))
    sd = [q.moved(q.lineage) for q in sd]
    for q in sd:
        q.age = 3 * 24 * 60
    c("through such a bearer: platform's maximum age removed; credentials' shortened; ML-DSA-65 allowed; the "
      "algorithms narrowed to TOTP's, org X's phishing_resistant requirement then unmeetable; symmetric named broken",
      (platform_policy_set(w3, d, sd, [], "max_age", ("platform", None)),
       platform_policy_set(w3, d, sd, [], "max_age", ("credentials", 30)),
       platform_policy_set(w3, d, sd, [], "accepted_algs", {"SHA-512", "ML-DSA-87", "ES384", "ML-DSA-65"}),
       platform_policy_set(w3, d, sd, [], "accepted_algs", {"SHA-512"}),
       name_broken(w3, d, sd, [], "symmetric")), (False, True, False, False, False))
    _, sf = sign_in(w3, d, "P", landing=("platform",))
    named = name_broken(w3, d, sf, ["P"], "symmetric")
    c("on its fresh password: symmetric named broken; the offline tool reopening it; the class then",
      (named, offline_reopen(w3, "symmetric"), "symmetric" in w3.withdrawn), (True, True, False))


@scenario("W291")
def w291(c):
    """A re-bind keeps the arm steps and the time the annotation carried: three passwords a current binary wrote;
    the re-seal run of a binary of slices 1 to 5 binds one again before mfa-idp-trust-armed's claim and two after:
    each password, read."""
    w = world()
    w.idp_trust_armed = False
    accts = []
    for _ in range(3):
        a = Account(["TL"]).add(Cred("P", "password"))
        a.creds["P"].writer_steps, a.creds["P"].written_seq = None, next_id()
        w.accounts.append(a)
        accts.append(a)
    old = ("records", "enforcement", "step_up")
    rehash(w, accts[0], rewriter=old)
    w.idp_trust_armed, w.idp_claim_seq = True, next_id()
    for a in accts[1:]:
        rehash(w, a, rewriter=old)
    got = []
    for a in accts:
        read_password(a, w)
        got.append(a.creds["P"].anchors)
    c("the three passwords, read", tuple(got), (A(), A(), A()))


@scenario("W292")
def w292(c):
    """The administrator's reset commits only on what it read: once mfa-records-armed is read, a stolen three-day-old
    bearer of a super-admin resets an unenrolled account, which asks no platform step-up, while its owner enrols a
    TOTP between the reset's read and its commit: the reset; the TOTP."""
    w = world()
    s = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    s.role_annotated = True
    _, ss = sign_in(w, s, "P", "T", landing=("platform",))
    stolen = [q.moved(q.lineage) for q in ss]
    for q in stolen:
        q.age = 3 * 24 * 60
    v = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(v)
    _, sv = sign_in(w, v, "P", landing=("account",))
    c("the reset; the owner's TOTP after it",
      (admin_reset(w, v, admin=s, session=stolen, fresh=(), between=lambda: enrol(w, v, sv, ["P"], "T")),
       "T" in v.creds), ("conflict", True))


@scenario("W298")
def w298(c):
    """With no password declared, an administrator born pending before mfa-records-armed rotates its temporary
    password at its first login, then the step is read: its sign-in; its enrolment on its own password."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    sa = Account(["TL"], super_admin=True)
    sa.add(Cred("P", "password"))
    sa.bootstrap_pw_version = sa.creds["P"].version
    sa.status, sa.role_annotated = "pending_password_change", True
    w.declared_admin = sa
    w.accounts.append(sa)
    forced_rotation(w, sa)
    arm(w, "records")
    out, s = sign_in(w, sa, "P", landing=("account",))
    c("its sign-in; its enrolment", (out, enrol(w, sa, s, ["P"], "T")), ("full", True))


MUTANTS.update({
    "bootstrap_reconcile_unwiped": "a reconcile that installs the declared password keeps the account's sessions, tokens and links",
    "regeneration_keeps_batch": "a recovery-code regeneration keeps the old batch",
    "autolink_skips_rule_d": "an auto-link is written on an account whose first enrolment owes proofs it cannot give",
    "relink_ignores_revocation": "a revoked session links an identity again",
    "unmet_link_no_risk": "a link an act that met no step-up wrote is no risk signal",
    "guard_ignores_algorithms": "the guards ignore a level's accepted algorithms",
    "guard_ignores_methods": "the guards ignore the methods a level allows",
    "withdrawal_unguarded": "a withdrawal or a narrowing leaves a super_admin requirement nothing armed can meet",
    "taken_moves_deadline": "an at-or-below failure moves the level's date back",
    "taken_restriction_sticks": "an at-or-below failure's restriction outlives meeting that minimum again",
    "sa_status_dormant": "re-enabling a super-admin or setting it pending asks no platform step-up before arming",
    "skew_wait_ignored": "a step is armed inside the clock-skew bound after a record lacking its capability left",
    "no_assume_applied": "an offline tool has no way past a ledger that cannot be read",
    "assume_applied_unchecked": "--assume-applied accepts a step its binary does not know",
})


MUTANTS.update({
    "bootstrap_marks_before_records": "the bootstrap protects its account before mfa-records-armed",
    "verifier_unrecorded": "an aligned boot that finds no verifier records none",
    "no_verifier_reads_drift": "a reconcile with no verifier recorded keeps the factors, as over a drift",
    "rotation_read_as_drift": "a reconcile that installs another declared password keeps the factors",
    "unmet_meets_ordinary_stepups": "a primary an act that met no step-up wrote meets the ordinary step-ups",
    "unmet_password_counts": "a password written before mfa-step-up-armed on an unproven one's re-proof meets the step-ups",
    "password_unmet_by_act": "a password a session changed before mfa-step-up-armed on a proven one's re-proof meets no step-up",
    "retired_key_reads_drift": "a drift against a verifier no ring key opens keeps the factors",
    "primary_guard_ignores_accounts": "a narrowing of the primaries leaves a super-admin no allowed primary it holds",
    "primary_guard_any_held": "the primaries guard counts a primary a super-admin holds that does not count at the platform",
    "no_offline_primaries": "the offline policy tool cannot widen the allowed primary credentials",
    "offline_policy_narrows_primaries": "the offline policy tool narrows the allowed primary credentials",
    "password_write_unproven": "a session writes a password without the current one's re-proof",
    "assume_applied_while_readable": "--assume-applied runs while the ledger reads",
    "assume_applied_ignores_fleet": "--assume-applied runs while a live member holds a capability its binary lacks",
    "assume_applied_fleet_unread": "--assume-applied runs while the fleet registry cannot be read",
    "assume_applied_as_named": "under --assume-applied the offline reset acts on the steps named",
    "assume_applied_policy_raises": "under --assume-applied the policy tool raises a requirement",
    "arms_on_uncommitted": "a pod arms from an apply record a majority has not acknowledged",
    "skew_wait_single_bound": "a step is armed once one clock-skew bound has passed after the last lacking record left",
    "status_gate_reads_row": "a status change is decided from the row: a request setting the status read asks nothing",
    "record_dies_with_provider": "a provider's deletion takes its trust record, which then reads as on",
    "sa_erase_dormant": "the administrator's erasure of a super-admin asks no platform step-up",
})


@scenario("W286")
def w286(c):
    """The declared administrator is protected from the read of mfa-records-armed, not from the next boot: created
    before the step, or found bare by a boot before it, then the step read with no boot since: protected; its
    mailbox's reset; the enrolment on that password; the declared password's enrolment."""
    got = []
    for born in (True, False):
        w = world()
        w.records_armed, w.armed, w.step_up_armed = False, False, False
        w.declared_secret = "declared-1"
        sa = Account(["TL"], super_admin=True)
        if born:
            bootstrap_create(w, sa)
        else:
            sa.add(Cred("P", "password"))
            sa.role_annotated = True
            w.accounts.append(sa)
            bootstrap_reconcile(w, sa, drift=False)
        arm(w, "records")
        declared = sa.creds["P"]
        prot = protected(w, sa)
        email_reset(w, sa)
        _, sm = sign_in(w, sa, "P", landing=("account",))
        got.append((prot, sa.creds["P"].anchors, enrol(w, sa, sm, ["P"], "TM") if sm else False))
        sa.creds["P"] = declared
        _, sd = sign_in(w, sa, "P", landing=("account",))
        got.append(enrol(w, sa, sd, ["P"], "T") if sd else False)
    c("born before the step; found bare before it: protected, the reset, its enrolment; the declared password's",
      tuple(got), ((True, A(MAIL), False), True, (True, A(MAIL), False), True))


@scenario("W287")
def w287(c):
    """An org admin's untainted acts that each leave a member another source, run concurrently, never leave it
    none: p and q, a member's only sources, turned off by two requests read before either writes."""
    w = world()
    w.orgs["X"].req = None
    w.providers["q"].flag(("fido",), asserted=("fido", "mfa"))
    mem = Account(["TX"])
    register(w, mem)
    w.accounts.append(mem)
    _, s = sign_in(w, mem, "P", landing=("account",))
    write_in_session(w, mem, s, ["P"], "account_security", ("account",), "Lp", "link", provider="p")
    _, so = sign_in(w, mem, "P", landing=("account",))
    _, sl = sign_in(w, mem, "Lp", landing=("account",))
    write_in_session(w, mem, (so or []) + (sl or []), ["P", "Lp"], "account_security", ("account",), "Lq", "link",
                     provider="q")
    mem.roles["X"] = "member"
    adm = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(adm)
    _, sa = sign_in(w, adm, "P", "T", landing=("team", "TX"))
    t1 = flag_off_begin(w, adm, sa, [], "p")
    t2 = flag_off_begin(w, adm, sa, [], "q")
    c("both read; the first write; the second; the member protected",
      (t1["ok"], t2["ok"], flag_off_commit(w, adm, t1), flag_off_commit(w, adm, t2), protected(w, mem)),
      (True, True, True, False, True))


@scenario("W288")
def w288(c):
    """A declared password the bootstrap installed before and replaced is never installed again (a stale pod's boot
    during the rotation's rollout, a rolled-back Secret): A rotated to B, then A at a boot, before and after the
    operator enrolled on B: the reconcile; the stored password; the B-era factor."""
    got = []
    for enrolled_on_b in (False, True):
        w = world()
        w.declared_secret = "declared-A"
        sa = Account(["TL"], super_admin=True)
        bootstrap_create(w, sa)
        _, s = sign_in(w, sa, "P", landing=("account",))
        enrol(w, sa, s, ["P"], "T")
        w.declared_secret = "declared-B"
        bootstrap_reconcile(w, sa, drift=True)
        if enrolled_on_b:
            _, s = sign_in(w, sa, "P", landing=("account",))
            enrol(w, sa, s, ["P"], "TB")
        b = sa.creds["P"].version
        w.declared_secret = "declared-A"
        got.append((bootstrap_reconcile(w, sa, drift=True), sa.audit[-1][0], sa.creds["P"].version == b,
                    "TB" in sa.creds))
    c("A back, B not yet enrolled; enrolled: the reconcile, its log, B still stored, the B-era factor", tuple(got),
      (("refused", "error", True, False), ("refused", "error", True, True)))


@scenario("W289")
def w289(c):
    """A disable or a role revocation of the enrolled declared administrator, the declared password unrotated: the
    next boot re-activates or re-grants it and keeps its factors: its TOTP; the leaker's enrolment."""
    got = []
    for act in ("disable", "revoke"):
        w = world()
        w.declared_secret = "declared-1"
        sa = Account(["TL"], super_admin=True)
        bootstrap_create(w, sa)
        _, s = sign_in(w, sa, "P", landing=("account",))
        enrol(w, sa, s, ["P"], "T")
        sec = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
        sec.role_annotated = True
        _, ss = sign_in(w, sec, "P", "T", landing=("platform",))
        if act == "disable":
            disable_super_admin(w, sec, ss, ["T"], sa)
        else:
            revoke_platform_role(w, sec, ss, ["T"], sa)
        bootstrap_reconcile(w, sa, drift=False)
        r = sign_in(w, sa, "P", landing=("account",))
        got.append(("T" in sa.creds, sa.status, role_read(w, sa), enrol(w, sa, r[1], ["P"], "TL") if r[1] else False))
    c("disabled; revoked: the TOTP, the status, the role, the leaker's enrolment", tuple(got),
      ((True, "active", True, False), (True, "active", True, False)))


MUTANTS.update({
    "declared_admin_marked_at_boot_only": "the declared administrator is marked at the next boot only, not at the read of mfa-records-armed",
    "source_version_unchecked": "a flag-off's write checks no protection-source version of the accounts it judged",
    "rollback_reads_rotation": "a declared password the bootstrap installed before and replaced is installed again, as a rotation",
    "regrant_wipes_matched": "a re-grant or re-activation under the same declared password removes the factors",
    "reissue_after_records": "a boot re-issues a pending administrator's temporary password once mfa-records-armed is read",
    "reseal_skips_verifier": "the re-seal tool leaves the bootstrap's verifier under the key it was sealed with",
    "policy_relaxation_dormant": "a relaxing edit of mfa_policies asks nothing more than the chokepoint before mfa-step-up-armed",
    "exemption_dormant": "a per-user exemption asks nothing more than the chokepoint before mfa-step-up-armed",
    "fallback_makes_known": "a read that falls back to the primary's own entry makes the pod known",
    "fallback_arms_on_claim": "a read that falls back to the primary's own entry arms a step on its claim",
    "assume_applied_empty_registry": "--assume-applied runs while the fleet registry lists no live server",
    "rebind_restamps": "a re-bind takes the rewriter's arm steps and time",
    "stamp_read_without_bound": "a row stamped before the claim reads as written before it, whatever the clock-skew bound",
})


@scenario("W293")
def w293(c):
    """A declared password installed before and replaced is never installed again, across the key ring's rotation:
    A leaked, rotated to B, the operator enrolled on B; the ring rotated k1 to k2, the re-seal tool run, the B-era
    codes regenerated, k1 then retirable and retired; A declared again: the reconcile, the stored password, the
    B-era factor, A's leaker's enrolment. The current verifier no ring key opens, the replaced ones opening: A
    declared again."""
    def setup():
        w = world()
        w.declared_secret, w.current_key, w.live_keys = "declared-A", "k1", {"k1"}
        sa = Account(["TL"], super_admin=True)
        bootstrap_create(w, sa)
        _, s = sign_in(w, sa, "P", landing=("account",))
        enrol(w, sa, s, ["P"], "TA")
        w.declared_secret = "declared-B"
        bootstrap_reconcile(w, sa, drift=True)
        _, s = sign_in(w, sa, "P", landing=("account",))
        enrol(w, sa, s, ["P"], "TB")
        return w, sa
    w, sa = setup()
    w.current_key, w.live_keys = "k2", {"k1", "k2"}
    reseal_verifier(w, sa)
    _, sr = sign_in(w, sa, "P", "TB", landing=("account",))
    write_in_session(w, sa, sr, ["TB"], "account_security", ("account",), "RB2", "recovery")
    c("the re-seal tool run, the B-era codes regenerated: k1 retirable", key_retirable(w, "k1"), True)
    w.live_keys = {"k2"}
    b = sa.creds["P"].version
    w.declared_secret = "declared-A"
    r = bootstrap_reconcile(w, sa, drift=True)
    _, sl = sign_in(w, sa, "P", landing=("platform",))
    c("after a routine rotation of the ring: the reconcile; B still stored; the B-era factor; A's leaker's enrolment",
      (r, sa.creds["P"].version == b, "TB" in sa.creds, enrol(w, sa, sl, ["P"], "TX") if sl else False),
      ("refused", True, True, False))
    w, sa = setup()
    sa.declared_verifier = ("k0", sa.declared_verifier[1])   # sealed under a key the ring no longer holds
    w.declared_secret = "declared-A"
    c("the current verifier no ring key opens, the replaced ones opening: A declared again",
      bootstrap_reconcile(w, sa, drift=True), "refused")


@scenario("W294")
def w294(c):
    """An aligned boot is judged against the verifier it read, before it records one: one naming another password
    makes it a rotation: an enrolled declared administrator whose operator changed the password to B in a session,
    then declared B and restarted: the boot; the operator's TOTP; its enrolment on B; then B leaked, its mailbox's
    reset and the next boot: the reconcile; the operator's new TOTP; B's leaker at the platform. A boot is aligned
    only when the stored password verifies the declared one and carries no anchor: a bare declared administrator
    its mailbox reset to the declared value."""
    w = world()
    w.declared_secret = "declared-A"
    sa = Account(["TL"], super_admin=True)
    bootstrap_create(w, sa)
    _, s = sign_in(w, sa, "P", landing=("account",))
    enrol(w, sa, s, ["P"], "T")
    _, s2 = sign_in(w, sa, "P", "T", landing=("account",))
    write_in_session(w, sa, s2, ["T"], "account_security", ("account",), "P", "password", reproof="P")
    sa.creds["P"].secret = "declared-B"
    w.declared_secret = "declared-B"
    aligned = bootstrap_reconcile(w, sa)
    kept = "T" in sa.creds
    _, s3 = sign_in(w, sa, "P", landing=("account",))
    again = enrol(w, sa, s3, ["P"], "T2") if s3 else False
    email_reset(w, sa)
    r = bootstrap_reconcile(w, sa)
    c("the aligned boot; the operator's TOTP; its enrolment on B; the drift's reconcile; the new TOTP; B's leaker "
      "at the platform",
      (aligned, kept, again, r, "T2" in sa.creds, sign_in(w, sa, "P", landing=("platform",))[0]),
      (True, False, True, True, True, "challenge"))
    w = world()
    w.declared_secret = "declared-1"
    sb = Account(["TL"], super_admin=True)
    bootstrap_create(w, sb)
    email_reset(w, sb)
    sb.creds["P"].secret = "declared-1"   # its mailbox typed the declared value
    r = bootstrap_reconcile(w, sb)
    _, so = sign_in(w, sb, "P", landing=("account",))
    c("a bare declared administrator its mailbox reset to the declared value, anchored mail: the next boot; the "
      "declared password's enrolment", (r, enrol(w, sb, so, ["P"], "T") if so else False), (True, True))


@scenario("W295")
def w295(c):
    """A pod that arms from a fallback read marks the declared administrator before it enforces the step: born before
    mfa-records-armed, its mailbox's reset before the step; the step applied, a pod's committed read failing and the
    primary's own entry answering: protected; the mailbox's enrolment on its password. The marking is one
    transaction on the account's version: a pod's marking whose read precedes the operator's enrolment and password
    change, its commit after them."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    w.slice = 2
    w.declared_secret = "declared-1"
    w.pods_mark = True
    sa = Account(["TL"], super_admin=True)
    bootstrap_create(w, sa)
    email_reset(w, sa)
    pod = Pod(w)
    arm(w, "records")
    pod.poll(ledger_ok=False, fallback=True)
    _, s = sign_in(w, sa, "P", landing=("account",))
    c("the fallback-armed pod: protected; the mailbox's enrolment", (protected(w, sa), enrol(w, sa, s, ["P"], "TM")),
      (True, False))
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    w.declared_secret = "declared-1"
    w.pods_mark = True
    sd = Account(["TL"], super_admin=True)
    bootstrap_create(w, sd)
    arm(w, "records")

    def enrols_and_changes():
        _, s1 = sign_in(w, sd, "P", landing=("account",))
        enrol(w, sd, s1, ["P"], "T")
        _, s2 = sign_in(w, sd, "P", "T", landing=("account",))
        write_in_session(w, sd, s2, ["T"], "account_security", ("account",), "P", "password", reproof="P")
    marked = _mark_declared(w, between=enrols_and_changes)
    c("a pod's marking whose read precedes the operator's enrolment and password change, its write after: the "
      "marking; the operator's password and TOTP at the platform",
      (marked, sign_in(w, sd, "P", "T", landing=("platform",))[0]), (False, "full"))


@scenario("W296")
def w296(c):
    """With no password declared, the records step's read marks the account at the declared address, and the password
    it holds then, carrying no anchor, proves its enrolment: an administrator that rotated the bootstrap's temporary
    password before the step: protected by the step's read; its sign-in at the platform; its enrolment on its
    password."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    w.slice = 1
    sa = Account(["TL"], super_admin=True)
    bootstrap_create(w, sa)
    sa.status = "pending_password_change"
    forced_rotation(w, sa)
    arm(w, "records")
    out, s = sign_in(w, sa, "P", landing=("platform",))
    c("protected; its sign-in at the platform; its enrolment",
      (protected(w, sa), out, enrol(w, sa, s, ["P"], "T") if s else False), (True, "full", True))


@scenario("W297")
def w297(c):
    """An org admin's untainted acts of two kinds, each leaving a member another source, run concurrently, never leave
    it none: p turned off and q re-pointed, each read before either writes."""
    w = world()
    w.orgs["X"].req = None
    w.providers["q"].flag(("fido",), asserted=("fido", "mfa"))
    mem = Account(["TX"])
    register(w, mem)
    w.accounts.append(mem)
    _, s = sign_in(w, mem, "P", landing=("account",))
    write_in_session(w, mem, s, ["P"], "account_security", ("account",), "Lp", "link", provider="p")
    _, so = sign_in(w, mem, "P", landing=("account",))
    _, sl = sign_in(w, mem, "Lp", landing=("account",))
    write_in_session(w, mem, (so or []) + (sl or []), ["P", "Lp"], "account_security", ("account",), "Lq", "link",
                     provider="q")
    mem.roles["X"] = "member"
    adm = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(adm)
    _, sa = sign_in(w, adm, "P", "T", landing=("team", "TX"))
    t1 = repoint_begin(w, adm, sa, [], "q")
    t2 = flag_off_begin(w, adm, sa, [], "p")
    c("both read; the flag-off's write; the re-point's; the member protected",
      (t1["ok"], t2["ok"], flag_off_commit(w, adm, t2), repoint_commit(w, adm, t1, issuer="https://idp.example/q2"),
       protected(w, mem)),
      (True, True, True, False, True))


MUTANTS.update({
    "reseal_skips_replaced_verifiers": "the re-seal tool carries the current verifier only, not the replaced ones",
    "rollback_needs_current_verifier": "the rollback refusal reads the replaced verifiers only when the current one opens",
    "aligned_boot_keeps_stale_verifier": "an aligned boot keeps a verifier that names another declared password",
    "fallback_arm_skips_marking": "a pod that arms from a fallback read leaves the declared administrator unmarked",
    "repoint_commit_unjudged": "a re-point's write checks no protection-source version of the accounts it judged",
    "aligned_by_value_only": "a boot reads as aligned a stored password that verifies the declared one but carries an anchor",
    "marking_without_claim": "the step's marking commits without its version check, over an account that enrolled "
                             "after its read",
    "temp_admin_marked_on_bootstrap_only": "with no password declared, the marking designates the bootstrap's password only",
    "fallback_boot_reissues": "a boot whose read falls back re-issues once the primary's own entry shows a claim a majority acknowledged",
    "relaxation_by_list": "only a lowered requirement relaxes the policy: a maximum age removed or an algorithm allowed asks nothing",
    "unmeetable_narrowing_tightens": "a narrowing that leaves a requirement nothing armed can meet counts as tightening",
    "broken_naming_dormant": "naming a class broken asks nothing more than the chokepoint before mfa-step-up-armed",
    "no_offline_reopen": "the offline policy tool cannot reopen a class named broken",
})


def _two_source_member(w):
    """A member of org X protected only by flagged links to p and q, no factor, org X requiring nothing; an org admin
    with a held factor, its grant untainted."""
    w.orgs["X"].req = None
    w.providers["q"].flag(("fido",), asserted=("fido", "mfa"))
    mem = Account(["TX"])
    register(w, mem)
    w.accounts.append(mem)
    _, s = sign_in(w, mem, "P", landing=("account",))
    write_in_session(w, mem, s, ["P"], "account_security", ("account",), "Lp", "link", provider="p")
    _, so = sign_in(w, mem, "P", landing=("account",))
    _, sl = sign_in(w, mem, "Lp", landing=("account",))
    write_in_session(w, mem, (so or []) + (sl or []), ["P", "Lp"], "account_security", ("account",), "Lq", "link",
                     provider="q")
    mem.roles["X"] = "member"
    adm = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(adm)
    _, sa = sign_in(w, adm, "P", "T", landing=("team", "TX"))
    return mem, adm, sa


@scenario("W300")
def w300(c):
    """A deletion takes a source of protection like a flag-off and a re-point: it checks and bumps the versions of
    the accounts it judges. p turned off and q deleted by an org admin, p and q a member's only sources, each read
    before either writes, in both orders: the reads; the writes; the member protected; its mailbox's reset."""
    w = world()
    mem, adm, sa = _two_source_member(w)
    t1 = flag_off_begin(w, adm, sa, [], "p")
    d = delete_provider(w, adm, sa, [], "q")
    f = flag_off_commit(w, adm, t1)
    prot = protected(w, mem)
    email_reset(w, mem)
    c("the flag-off read; the deletion; the flag-off write; protected; the mailbox's reset",
      (t1["ok"], d, f, prot, mem.creds["P"].anchors), (True, True, False, True, A(MAIL)))
    w = world()
    mem, adm, sa = _two_source_member(w)
    t2 = delete_begin(w, adm, sa, [], "q")
    f2 = set_flag(w, adm, sa, [], "p", False)
    d2 = delete_commit(w, adm, t2)
    c("the deletion's read; the flag-off; the deletion's write; protected", (t2["ok"], f2, d2, protected(w, mem)),
      (True, True, False, True))


@scenario("W301")
def w301(c):
    """The one-shot re-point bumps the versions too: p turned off and q re-pointed by an org admin, each read before
    either writes: the flag-off's read; the re-point; the flag-off's write; the member protected."""
    w = world()
    mem, adm, sa = _two_source_member(w)
    t1 = flag_off_begin(w, adm, sa, [], "p")
    e = edit_provider(w, adm, sa, [], "q", issuer="https://idp.example/q2")
    c("the flag-off read; the re-point; the flag-off write; protected",
      (t1["ok"], e, flag_off_commit(w, adm, t1), protected(w, mem)), (True, True, False, True))


@scenario("W302")
def w302(c):
    """The ring's rotation keeps every factor: a TOTP enrolled, its first batch issued, under k1; k2 made current and
    the re-seal tool run: the seed's key; k1 retirable; the owner regenerates its codes; k1 retirable; k1 retired:
    the password and the TOTP; the password and a code."""
    w = world()
    w.current_key, w.live_keys = "k1", {"k1"}
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", landing=("account",))
    enrol(w, a, s, ["P"], "T")
    w.current_key, w.live_keys = "k2", {"k1", "k2"}
    reseal_verifier(w, a)
    r1 = key_retirable(w, "k1")
    _, s2 = sign_in(w, a, "P", "T", landing=("account",))
    regen = write_in_session(w, a, s2, ["T"], "account_security", ("account",), "RB2", "recovery")
    r2 = key_retirable(w, "k1")
    w.live_keys = {"k2"}
    c("the seed's key; k1 retirable; the regeneration; k1 retirable; the TOTP; a code",
      (a.creds["T"].ring_key, r1, regen, r2, sign_in(w, a, "P", "T", landing=("account",))[0],
       sign_in(w, a, "P", "RB2", landing=("account",))[0]),
      ("k2", False, True, True, "full", "full"))


@scenario("W303")
def w303(c):
    """The records step claimed and its apply interrupted before it reached the roles: slice-1 code reads a role no
    slice-1 writer annotated as the claim's snapshot holds it, whatever the apply reached: a pre-slice-1 super-admin
    resets another account; a boot reconciles the declared administrator, its role from before slice 1, a Google
    link kept; an older binary's grant after the claim whose detached audit row was lost."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    w.declared_secret = "declared-1"
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    da = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("Lg", "link", provider="google"))
    da.creds["P"].secret, da.declared_verifier = "declared-1", ("k1", "declared-1")
    x = Account(["TL"]).add(Cred("P", "password"))
    victim = Account(["TL"]).add(Cred("P", "password"))
    w.accounts += [sa, da, x, victim]
    st = arm(w, "records", interrupted=True)
    _, s = sign_in(w, sa, "P", "T", landing=("platform",))
    reset = admin_reset(w, victim, admin=sa, session=s, fresh=["T"])
    boot = bootstrap_reconcile(w, da, drift=False)
    legacy_sa_write(w, x, audit_lost=True)
    c("the apply; the reset; the boot's write; the declared administrator's link; the lost-row grant",
      (st, reset, boot, "Lg" in da.creds, role_read(w, x)), ("applying", True, False, True, False))


@scenario("W304")
def w304(c):
    """Every reader compares a writer's stamp to a claim with the clock-skew bound: a TOTP a binary lacking
    mfa-webauthn-armed wrote, its writer's clock stamping it three, then seven, minutes before the claim: held."""
    w = world()
    w.webauthn_armed = w.passkey_armed = False
    w.apply_records = {"records", "enforcement", "step_up", "idp_trust"}
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    for minutes, cid in ((3, "T3"), (7, "T7")):
        t = Cred(cid, "totp", cls="symmetric")
        t.writer_steps, t.written_seq = frozenset({"records", "enforcement", "step_up", "idp"}), next_id()
        t.stamp_minutes_before = minutes
        a.add(t)
    arm(w, "webauthn")
    c("three minutes; seven", (held(w, a, a.creds["T3"]), held(w, a, a.creds["T7"])), (False, True))


@scenario("W305")
def w305(c):
    """A writer's arm steps are read for every step: a slice-3 binary (the boot race, the hatch) writes a TOTP before
    mfa-step-up-armed's claim, then a password and a TOTP after it: the password's anchors; the later TOTP held;
    the earlier one held."""
    w = world()
    w.step_up_armed = False
    w.idp_trust_armed = w.webauthn_armed = w.passkey_armed = False
    w.apply_records = {"records", "enforcement"}
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    slice3 = frozenset({"records", "enforcement"})
    t0 = Cred("T0", "totp", cls="symmetric")
    t0.writer_steps, t0.written_seq = slice3, next_id()
    a.add(t0)
    arm(w, "step_up")
    WRITER_STEPS[0] = slice3
    try:
        set_password(a, set(), "a slice-3 binary's password change after the step-up claim")
    finally:
        WRITER_STEPS[0] = None
    t = Cred("T", "totp", cls="symmetric")
    t.writer_steps, t.written_seq = slice3, next_id()
    a.add(t)
    read_password(a, w)
    c("the password; the later TOTP; the earlier one",
      (a.creds["P"].anchors, held(w, a, a.creds["T"]), held(w, a, a.creds["T0"])), (A(MAIL), False, True))


MUTANTS.update({
    "delete_unversioned": "a provider's deletion neither checks nor bumps the protection-source versions",
    "edit_unversioned": "the one-shot re-point bumps no protection-source version",
    "reseal_skips_factor_seeds": "the re-seal tool carries the verifiers only, not the TOTP seeds and WebAuthn records",
    "retire_ignores_batches": "a key leaves the ring while an unconsumed recovery-code batch is peppered under it",
    "role_unset_until_apply": "a role the records apply has not reached reads as unset",
    "role_read_trusts_audit_row": "an unannotated role keys on the detached, best-effort audit row, not the claim's snapshot",
    "writer_steps_late_only": "a writer's arm steps are read for slices 6 to 8 only",
    "rule_d_freshness_unchecked": "a flagged link's re-proof that asserts no authentication time proves a first enrolment",
})


@scenario("W306")
def w306(c):
    """Rule D's link proof is fresh by the maximum age: flagged p asserting no auth_time, an account p alone protects:
    its first enrolment in a session its password opened, p re-proven there; in a session p opened, its password
    re-proven there."""
    w = world()
    w.orgs["X"].req = None
    w.providers["p"].auth_time = False
    a = Account(["TL"])
    register(w, a)
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", landing=("account",))
    write_in_session(w, a, s, ["P"], "account_security", ("account",), "Lp", "link", provider="p")
    _, sp = sign_in(w, a, "P", landing=("account",))
    by_password = enrol(w, a, sp, ["P", "Lp"], "T")
    _, sl = sign_in(w, a, "Lp", landing=("account",))
    c("p re-proven in the password's session; p's own session, the password re-proven",
      (by_password, enrol(w, a, sl, ["P"], "T")), (False, True))


MUTANTS.update({
    "fallback_on_finished_only": "a read that falls back to the primary's own entry arms a step on a finished apply only",
    "fallback_ignores_ack": "a read that falls back arms no step on its claim's acknowledgement",
    "fallback_ignores_history": "a read that falls back arms no step on the apply-done event its history keeps",
    "census_counts_every_id": "mfa-records-armed's census and Apply count every account, registrations included",
    "census_cutoff_unbounded": "the census's cutoff is its own time, with no clock-skew bound",
    "apply_scoped_to_census": "the records apply migrates only the accounts its census counted",
    "resume_rewatches": "a --resume of an acknowledged claim watches the registry again for twice the skew bound",
    "resume_skips_watch_unacked": "a --resume of a claim no majority acknowledged skips the skew watch",
    "verifier_recorded_first": "a writing reconcile records the new verifier before it moves the current one among "
                               "the replaced, which then leaves none current",
    "aligned_boot_records_before_judging": "an aligned boot records a stale verifier before it judges, never a rotation",
    "aligned_rollback_unrefused": "an aligned boot declaring a password a replaced verifier verifies is judged, not refused",
    "role_read_by_row_stamp": "an unannotated role keys on the row's updated_at, which every write moves, its login stamp included",
    "role_snapshot_after_claim": "the hook writes the role snapshot again after the claim, at a resume or a re-apply",
    "bootstrap_disables_tokens": "the bootstrap disables the declared administrator's tokens behind a floor its owner lifts",
})


def _born_pending(w):
    sa = Account(["TL"], super_admin=True)
    set_password(sa, set(), "bootstrap's first boot")
    sa.status, sa.role_annotated = "pending_password_change", True
    w.accounts.append(sa)
    bootstrap_reissue(w, sa)
    return sa


@scenario("W400")
def w400(c):
    """A read that falls back to the primary's own entry arms on a claim a majority acknowledged, which a re-claim
    keeps in the entry's history: an administrator born pending before mfa-records-armed, no password declared; the
    step applied and the offline reset run; a census, then a re-apply that dies between its claim's swap and its
    acknowledgement: the re-apply; a boot whose committed read fails: its re-issue; the offline reset's password
    still stored; a pod booted then, its read falling back: armed."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    sa = _born_pending(w)
    arm(w, "records")
    offline_reset(w, sa)
    v = sa.creds["P"].version
    census_again(w, "records")
    st = arm(w, "records", interrupted="before_ack")
    pod = Pod(w)
    pod.poll(False, fallback=True)
    c("the re-apply; a fallback boot's re-issue; the offline reset's password; a fallback-armed pod",
      (st, bootstrap_reissue(w, sa, read="fallback"), sa.creds["P"].version == v, "records" in pod.armed),
      ("applying", False, True, True))


@scenario("W401")
def w401(c):
    """mfa-records-armed's census and Apply count the accounts created before the census's cutoff, the census's time
    on the store's clock less the clock-skew bound, so no registration moves either count, and the apply migrates
    every record with no anchor field whatever its account's age: --apply under steady sign-ups, one a minute, by
    writers whose clocks run four minutes slow, every third an older binary's in the boot race: the apply; every
    record migrated. A --resume of a claim a majority acknowledged runs the fleet check once, without the skew watch:
    the last record lacking mfa-records-v1 left three minutes before the resume: the claim acknowledged; not."""
    c("the apply; the attempt it applied at; every record migrated", records_run(), ("applied", 1, True))
    got = []
    for interrupted in (True, "before_ack"):
        w = world()
        w.records_armed, w.armed, w.step_up_armed = False, False, False
        w.apply_records = set()
        arm(w, "records", interrupted=interrupted)
        w.lacking_left_minutes = 3
        got.append(arm(w, "records"))
    c("the resume, the last lacking record gone three minutes: the claim acknowledged; not acknowledged",
      tuple(got), ("applied", "refused before the claim"))


def _leaked_rotation(crash_after):
    """A declared administrator born under A; A's leaker enrols TA on A; the operator declares B, and the reconcile
    dies after its crash_after write."""
    w = world()
    w.declared_secret = "declared-A"
    sa = Account(["TL"], super_admin=True)
    bootstrap_create(w, sa)
    _, s = sign_in(w, sa, "P", landing=("account",))
    enrol(w, sa, s, ["P"], "TA")
    w.declared_secret = "declared-B"
    r = bootstrap_reconcile(w, sa, crash_after=crash_after)
    return w, sa, r


@scenario("W403")
def w403(c):
    """A declared password a replaced verifier verifies is never installed, nor judged, again, the boot aligned or
    not: an enrolled declared administrator rotated from A to B, enrolled on B, whose operator changes the password
    back to A in a session and declares A: the boot; its TOTP; A's leaker at the platform. An aligned boot that
    also re-activates the account is judged against the verifier it read: an enrolled declared administrator whose
    operator changed the password to B in a session and declared B, disabled meanwhile: the boot; its TOTP; its
    status."""
    w = world()
    w.declared_secret = "declared-A"
    sa = Account(["TL"], super_admin=True)
    bootstrap_create(w, sa)
    w.declared_secret = "declared-B"
    bootstrap_reconcile(w, sa, drift=True)
    _, s = sign_in(w, sa, "P", landing=("account",))
    enrol(w, sa, s, ["P"], "TB")
    _, s2 = sign_in(w, sa, "P", "TB", landing=("account",))
    write_in_session(w, sa, s2, ["TB"], "account_security", ("account",), "P", "password", reproof="P")
    sa.creds["P"].secret = "declared-A"
    w.declared_secret = "declared-A"
    r = bootstrap_reconcile(w, sa)
    c("A declared again over its own in-session write: the boot; its TOTP; A's leaker at the platform",
      (r, "TB" in sa.creds, sign_in(w, sa, "P", landing=("platform",))[0]), ("refused", True, "challenge"))
    w = world()
    w.declared_secret = "declared-A"
    sb = Account(["TL"], super_admin=True)
    bootstrap_create(w, sb)
    _, s = sign_in(w, sb, "P", landing=("account",))
    enrol(w, sb, s, ["P"], "T")
    _, s2 = sign_in(w, sb, "P", "T", landing=("account",))
    write_in_session(w, sb, s2, ["T"], "account_security", ("account",), "P", "password", reproof="P")
    sb.creds["P"].secret = "declared-B"
    w.declared_secret = "declared-B"
    sb.status = "disabled"
    c("aligned, re-activating, its verifier naming A: the boot; its TOTP; its status",
      (bootstrap_reconcile(w, sb), "T" in sb.creds, sb.status), (True, False, "active"))


@scenario("W404")
def w404(c):
    """A role no slice-1 writer annotated reads as its account held it at the records step's claim: a super-admin
    from before slice 1 signs in after the claim, the apply interrupted, its login stamp moving updated_at: its
    role; its reset of another account. An older binary's grant after the claim, the apply then resumed to its end:
    the resume; that role."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    victim = Account(["TL"]).add(Cred("P", "password"))
    x = Account(["TL"]).add(Cred("P", "password"))
    w.accounts += [sa, victim, x]
    arm(w, "records", interrupted=True)
    _, s = sign_in(w, sa, "P", "T", landing=("platform",))
    role = role_read(w, sa)
    reset = admin_reset(w, victim, admin=sa, session=s, fresh=["T"])
    legacy_sa_write(w, x)
    done = arm(w, "records")
    c("its role after its sign-in; its reset; the resume; the role an older binary granted after the claim",
      (role, reset, done, role_read(w, x)), (True, True, "applied", False))


@scenario("W405")
def w405(c):
    """The bootstrap reconcile revokes the declared administrator's tokens, ADR-190 (#4336)'s bootstrap rule, and a
    revocation is final: an enrolled declared administrator holding a token pinned to its team; its mailbox's reset,
    then the next boot: the token's use; its re-enable; its regeneration; a new token's mint."""
    w = world()
    w.declared_secret = "declared-1"
    sa = Account(["TL"], super_admin=True)
    bootstrap_create(w, sa)
    _, s = sign_in(w, sa, "P", landing=("account",))
    enrol(w, sa, s, ["P"], "T")
    _, s2 = sign_in(w, sa, "P", "T", landing=("team", "TL"))
    tok = pat_mint(w, sa, s2, ["T"], "TL")
    email_reset(w, sa)
    bootstrap_reconcile(w, sa)
    _, s3 = sign_in(w, sa, "P", "T", landing=("team", "TL"))
    c("the token's use; its re-enable; its regeneration; a new token",
      (tok is not None, pat_use(w, sa, tok), pat_enable(w, sa, s3, ["T"], tok),
       pat_regenerate(w, sa, s3, ["T"], tok) is not None, pat_mint(w, sa, s3, ["T"], "TL") is not None),
      (True, "refused", False, False, True))


MUTANTS.update({
    "rule_d_untimed_opening_unaged": "a provider's opening proof that asserts no authentication time proves a first "
                                     "enrolment whatever the session's age",
    "snapshot_overrides_slice1_annotation": "the claim's snapshot decides a role a slice-1 writer annotated, before "
                                            "or after the claim, and an older binary rewrote",
})


@scenario("W500")
def w500(c):
    """Rule D's untimed opening proof takes the callback's time: flagged p asserting no auth_time, an account p alone
    protects: the owner's session p opened three days ago, its bearer stolen, the password re-proven there: the
    enrolment; in a session p opened now, the password re-proven there: the enrolment."""
    got = []
    for age in (3 * 24 * 60, 0):
        w = world()
        w.orgs["X"].req = None
        w.providers["p"].auth_time = False
        a = Account(["TL"])
        register(w, a)
        w.accounts.append(a)
        _, s = sign_in(w, a, "P", landing=("account",))
        write_in_session(w, a, s, ["P"], "account_security", ("account",), "Lp", "link", provider="p")
        _, sl = sign_in(w, a, "Lp", landing=("account",))
        for q in sl:
            q.age = age
        got.append(enrol(w, a, sl, ["P"], "T"))
    c("a stale p-opened session, the password re-proven; a fresh one", tuple(got), (False, True))


@scenario("W502")
def w502(c):
    """The claim's snapshot speaks only for a role no slice-1 writer annotated: x a super-admin at
    mfa-records-armed's claim; a super-admin revokes it through its platform step-up; an older binary (the boot race,
    the hatch) sets it again: x's role. y, a super-admin at the claim no slice-1 writer touched, an older binary
    revoking then setting it again (the stated residual): y's role."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    x = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    y = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    w.accounts += [sa, x, y]
    arm(w, "records")
    _, s = sign_in(w, sa, "P", "T", landing=("platform",))
    rev = revoke_platform_role(w, sa, s, ["T"], x)
    legacy_sa_write(w, x)
    y.super_admin = False
    y.role_writes.append((next_id(), False))
    legacy_sa_write(w, y)
    c("the revocation; x's role; y's role", (rev, role_read(w, x), role_read(w, y)), (True, False, True))


MUTANTS.update({
    "reseal_skips_credential_records": "the re-seal tool carries the TOTP seeds only, not the WebAuthn and passkey "
                                       "credential records",
    "retire_ignores_credential_records": "a key leaves the ring while a WebAuthn or passkey credential record is "
                                         "sealed under it",
})


@scenario("W503")
def w503(c):
    """The ring's rotation keeps every credential record: a WebAuthn second factor and a passkey sealed under k1, k2
    made current and the codes regenerated under it: k1 retirable before the re-seal tool runs; after it; k1
    retired: the password and the WebAuthn key; the passkey."""
    w = world()
    w.current_key, w.live_keys = "k1", {"k1"}
    a = Account(["TL"])
    register(w, a)
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", landing=("account",))
    enrol(w, a, s, ["P"], "K", kind="webauthn", cls="interim")
    _, s2 = sign_in(w, a, "P", "K", landing=("account",))
    enrol(w, a, s2, ["K"], "PK", kind="passkey", cls="interim")
    w.current_key, w.live_keys = "k2", {"k1", "k2"}
    _, s3 = sign_in(w, a, "P", "K", landing=("account",))
    write_in_session(w, a, s3, ["K"], "account_security", ("account",), "RB2", "recovery")
    before = key_retirable(w, "k1")
    reseal_verifier(w, a)
    after = key_retirable(w, "k1")
    w.live_keys = {"k2"}
    c("k1 retirable before the tool; after it; the password and the WebAuthn key; the passkey",
      (before, after, sign_in(w, a, "P", "K", landing=("account",))[0], sign_in(w, a, "PK", landing=("account",))[0]),
      (False, True, "full", "full"))


MUTANTS.update({
})


MUTANTS.update({
})


MUTANTS.update({
    "replaced_password_designated": "a boot's marking designates a stored password a verifier the bootstrap replaced verifies",
    "own_removal_unversioned": "an account's own unlink bumps no protection-source version",
    "role_unset_before_claim": "before mfa-records-armed's claim, a role no slice-1 writer annotated reads as unset",
})


@scenario("W602")
def w602(c):
    """An account's own removal of a source of protection bumps its protection-source version in the removal's own
    write: a member's two sources, its links to flagged p and q; an enrolled org admin turns q off, read before the
    member unlinks p on that link's fresh proof, written after: the unlink; the flag-off's write; the member."""
    w = world()
    w.orgs["X"].req = None
    w.providers["q"].flag(("fido",), asserted=("fido", "mfa"))
    mem = Account(["TX"])
    register(w, mem)
    w.accounts.append(mem)
    _, s = sign_in(w, mem, "P", landing=("account",))
    write_in_session(w, mem, s, ["P"], "account_security", ("account",), "Lp", "link", provider="p")
    _, so = sign_in(w, mem, "P", landing=("account",))
    _, sl = sign_in(w, mem, "Lp", landing=("account",))
    write_in_session(w, mem, (so or []) + (sl or []), ["P", "Lp"], "account_security", ("account",), "Lq", "link",
                     provider="q")
    mem.roles["X"] = "member"
    adm = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(adm)
    _, sa = sign_in(w, adm, "P", "T", landing=("team", "TX"))
    t = flag_off_begin(w, adm, sa, [], "q")
    _, sm = sign_in(w, mem, "P", landing=("account",))
    c("the unlink; the flag-off's write; the member protected",
      (unlink(w, mem, sm, ["P", "Lp"], "Lp"), flag_off_commit(w, adm, t), protected(w, mem)), (True, False, True))


@scenario("W603")
def w603(c):
    """Before mfa-records-armed's claim, a role no slice-1 writer annotated reads as the flag reads: slice 1
    deployed, the step not claimed: a super-admin from before slice 1, its role and its administrator's reset of
    another account; the declared administrator from before slice 1, its password aligned: its boot."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    victim = Account(["TL"]).add(Cred("P", "password"))
    w.accounts += [sa, victim]
    _, s = sign_in(w, sa, "P", "T", landing=("platform",))
    role = role_read(w, sa)
    reset = admin_reset(w, victim, admin=sa, session=s, fresh=["T"])
    da = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    da.creds["P"].secret = "declared-0"
    w.declared_secret = "declared-0"
    w.accounts.append(da)
    c("its role; its reset of another account; the declared administrator's boot",
      (role, reset, bootstrap_reconcile(w, da)), (True, True, False))


MUTANTS.update({
    "snapshot_unacknowledged_claims": "the records step claims though no majority acknowledged its hook's role snapshot",
    "seal_reads_applies_only": "the sealing step, the re-seal tool and its report read the ledger's applies, not its censuses",
    "seal_ignores_key_checks": "the sealing step, the re-seal tool and its report ignore the live servers' key-check capabilities",
    "retire_ignores_verifiers": "a key leaves the ring while a bootstrap verifier, current or replaced, is sealed under it",
    "passkey_signs_in_unopened": "a passkey whose record no live ring key opens still signs in",
    "census_cutoff_per_run": "--apply's live census and each resume count against their own cutoff, not the recorded census's",
    "census_runs_skew_watch": "the census waits out the skew watch as the pre-claim hook does",
})


@scenario("W701")
def w701(c):
    """The records step's pre-claim hook writes the role snapshot, a majority acknowledging it within the ledger's
    bound, before the claim, and refuses without that acknowledgement: a super-admin from before slice 1; the
    snapshot's write unacknowledged: the apply; the role, a failover after it; acknowledged: the apply; the role."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    w.accounts.append(sa)
    w.snapshot_acknowledged = False
    st = arm(w, "records")
    r1 = role_read(w, sa)
    w.snapshot_acknowledged = True
    st2 = arm(w, "records")
    c("unacknowledged: the apply; the role; acknowledged: the apply; the role",
      (st, r1, st2, role_read(w, sa)), ("refused before the claim", True, "applied", True))


@scenario("W702")
def w702(c):
    """A key leaves the ring on the report of a binary that knows every record kind of the steps the ledger records,
    and that report counts the verifiers too: mfa-records-armed applied, the declared administrator enrolled, its
    TOTP, codes and verifier under k1, k2 made current: a binary of slice P's report; the current binary's, before
    the re-seal tool; after it, the codes regenerated. A declared administrator holding none, its verifier alone
    under k1: the current report, before the re-seal; after it."""
    w = world()
    w.apply_records, w.finished, w.apply_done = {"records"}, {"records"}, {"records"}
    w.declared_secret, w.current_key, w.live_keys = "declared-1", "k1", {"k1"}
    sa = Account(["TL"], super_admin=True)
    bootstrap_create(w, sa)
    _, s = sign_in(w, sa, "P", landing=("account",))
    enrol(w, sa, s, ["P"], "T")
    w.current_key, w.live_keys = "k2", {"k1", "k2"}
    slice_p = reseal_report(w, "k1", knows=())
    before = reseal_report(w, "k1")
    reseal_verifier(w, sa)
    _, s2 = sign_in(w, sa, "P", "T", landing=("account",))
    write_in_session(w, sa, s2, ["T"], "account_security", ("account",), "RB2", "recovery")
    c("slice P's report; the current one before the re-seal; after it, the codes regenerated",
      (slice_p, before, reseal_report(w, "k1")), ("refused", False, True))
    w = world()
    w.declared_secret, w.current_key, w.live_keys = "declared-1", "k1", {"k1"}
    sb = Account(["TL"], super_admin=True)
    bootstrap_create(w, sb)
    w.current_key, w.live_keys = "k2", {"k1", "k2"}
    b = reseal_report(w, "k1")
    reseal_verifier(w, sb)
    c("the verifier alone under k1: the report before the re-seal; after it", (b, reseal_report(w, "k1")),
      (False, True))


@scenario("W703")
def w703(c):
    """The sealing step, the re-seal tool and its report refuse on either of two facts, each alone: the ledger records
    mfa-records-armed's census, not its apply, the fleet back on slice P, the bootstrap's verifier under k1: a binary
    of slice P's report. Slice 1 deployed, dormant, the ledger recording none of its steps, a live server's key check
    naming mfa-records-v1, the verifier under k1: the same report; --apply."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.ledger_entries = {"records"}
    w.declared_secret, w.current_key, w.live_keys = "declared-1", "k1", {"k1"}
    bootstrap_create(w, Account(["TL"], super_admin=True))
    w.current_key, w.live_keys = "k2", {"k1", "k2"}
    first = reseal_report(w, "k1", knows=())
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.key_checks = [{"mfa-records-v1"}]
    w.declared_secret, w.current_key, w.live_keys = "declared-1", "k1", {"k1"}
    bootstrap_create(w, Account(["TL"], super_admin=True))
    w.current_key, w.live_keys = "k2", {"k1", "k2"}
    c("a census entry alone: slice P's report; a live key check alone: the report; --apply",
      (first, reseal_report(w, "k1", knows=()), seal_apply(w, ())), ("refused", "refused", "refused"))


@scenario("W704")
def w704(c):
    """A record no live ring key opens verifies nothing: a WebAuthn second factor and a passkey sealed under k1, k1
    retired before the re-seal tool ran: the passkey's sign-in; the password and the WebAuthn key."""
    w = world()
    w.current_key, w.live_keys = "k1", {"k1"}
    a = Account(["TL"])
    register(w, a)
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", landing=("account",))
    enrol(w, a, s, ["P"], "K", kind="webauthn", cls="interim")
    _, s2 = sign_in(w, a, "P", "K", landing=("account",))
    enrol(w, a, s2, ["K"], "PK", kind="passkey", cls="interim")
    w.current_key, w.live_keys = "k2", {"k2"}
    c("the passkey's sign-in; the password and the WebAuthn key",
      (sign_in(w, a, "PK", landing=("account",))[0], sign_in(w, a, "P", "K", landing=("account",))[0]),
      ("refused", "restricted"))


@scenario("W705")
def w705(c):
    """An account two flagged links protect, neither provider asserting an authentication time, cannot give both
    links' fresh proof, only one of them opening a session: it enrols through the administrator's reset. p and q
    flagged, neither asserting auth_time: a first enrolment in a session p, q or the password opened, every
    credential re-proven there; the administrator's reset, then the enrolment on its temporary password."""
    def build():
        w = world()
        w.orgs["X"].req = None
        w.providers["p"].flagged = False
        w.providers["q"].asserted_amr = ("fido", "mfa")
        a = Account(["TL"])
        register(w, a)
        w.accounts.append(a)
        for cid, pid in (("Lp", "p"), ("Lq", "q")):
            _, s = sign_in(w, a, "P", landing=("account",))
            write_in_session(w, a, s, ["P"], "account_security", ("account",), cid, "link", provider=pid)
        for pid in ("p", "q"):
            w.providers[pid].flagged = True
            w.providers[pid].required_amr = ("fido",)
            w.providers[pid].auth_time = False
        return w, a
    met = []
    for opener in ("Lp", "Lq", "P"):
        w, a = build()
        _, s = sign_in(w, a, opener, landing=("account",))
        met.append(bool(s) and enrol(w, a, s, ["P", "Lp", "Lq"], "T"))
    w, a = build()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(sa)
    _, ss = sign_in(w, sa, "P", "T", landing=("platform",))
    reset = admin_reset(w, a, admin=sa, session=ss, fresh=["T"])
    _, sr = sign_in(w, a, "P", landing=("account",))
    c("opened by p, by q, by the password: the enrolment; the administrator's reset; the enrolment on its password",
      (tuple(met), reset, enrol(w, a, sr, ["P"], "T") if sr else False), ((False, False, False), True, True))


@scenario("W706")
def w706(c):
    """--census records its cutoff, its time on the store's clock less the clock-skew bound, and --apply's live
    census, Apply and every resume count against that recorded cutoff, so the gap between --census and --apply
    moves no count; the census runs the fleet check without the skew watch, which runs only before the claim:
    sign-ups through the three minutes between --census and --apply: the outcome; its attempt; every record
    migrated. The last record lacking mfa-records-v1 gone three minutes: the census; the --apply."""
    c("three minutes between --census and --apply: the outcome; its attempt; every record migrated",
      records_run(latency=3), ("applied", 1, True))
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    w.lacking_left_minutes = 3
    c("the last lacking record gone three minutes: the census; the --apply",
      (census_check(w, "records"), arm(w, "records")), ("censused", "refused before the claim"))


MUTANTS.update({
    "signin_skips_replaced_check": "a sign-in presenting a password a replaced verifier verifies proves the "
                                   "enrolment",
    "enrol_skips_replaced_check": "the enrolment's re-proof of a password a replaced verifier verifies proves it",
    "forced_rotation_skips_replaced_check": "the forced rotation of a password a replaced verifier verifies passes "
                                            "its designation on",
    "own_factor_removal_unversioned": "an account's own factor or passkey removal bumps no protection-source version",
    "own_signout_removal_unversioned": "an account's own sign-out everywhere that removes a link bumps no "
                                       "protection-source version",
    "own_code_consumption_unversioned": "the consumption of an account's last recovery code bumps no "
                                        "protection-source version",
    "own_removal_leaves_declared_unmarked": "an own removal that leaves the declared administrator holding none "
                                            "leaves it unmarked until the next boot",
    "removal_accepts_untimed_opening": "taking away a protecting flagged link that asserts no authentication time "
                                       "accepts the opening proof only the first enrolment accepts",
})


def _declared_born_pending():
    """The declared administrator, no password declared: born pending before mfa-records-armed, its forced rotation
    sets its own password P0, the step read, its first enrolment."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    sa = Account(["TL"], super_admin=True)
    sa.add(Cred("P", "password"))
    sa.bootstrap_pw_version = sa.creds["P"].version
    sa.status, sa.role_annotated = "pending_password_change", True
    w.declared_admin = sa
    w.accounts.append(sa)
    forced_rotation(w, sa)
    arm(w, "records")
    _, s = sign_in(w, sa, "P", landing=("account",))
    enrol(w, sa, s, ["P"], "T")
    return w, sa


@scenario("W803")
def w803(c):
    """A role a slice-1 writer annotated reads by that annotation alone, before the claim too: slice 1 deployed and
    dormant, x a super-admin a slice-1 writer revoked through a platform step-up; an older binary sets it again
    before the hook's snapshot: x's role before the claim; the claim; x's role after it."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    sa.role_annotated = True
    x = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    w.accounts += [sa, x]
    _, s = sign_in(w, sa, "P", "T", landing=("platform",))
    rev = revoke_platform_role(w, sa, s, ["T"], x)
    legacy_sa_write(w, x)
    pre = role_read(w, x)
    st = arm(w, "records")
    c("the revocation; x's role before the claim; the claim; after it", (rev, pre, st, role_read(w, x)),
      (True, False, "applied", False))


def _flag_off_member(second):
    """A member of org X created by its first sign-in through flagged q, its sign-up link; beside it, second: a TOTP
    ("totp"), a batch left with one code ("code"), or a link to flagged p a session wrote ("link"). An enrolled org
    admin's session."""
    w = world()
    w.orgs["X"].req = None
    w.providers["q"].flag(("fido",), asserted=("fido", "mfa"))
    mem = Account(["TX"])
    first_sign_in_creates(w, mem, "Lq", "q")
    set_password(mem, set(), "registration")
    mem.roles["X"] = "member"
    if second == "link":
        _, sl = sign_in(w, mem, "Lq", "P", landing=("account",))
        write_in_session(w, mem, sl, ["P", "Lq"], "account_security", ("account",), "Lp", "link", provider="p")
    elif second == "totp":
        t = Cred("T", "totp", cls="symmetric")
        t.ring_key = "k1"
        mem.add(t)
    else:
        rb = Cred("RB", "recovery", cls="symmetric", codes=1)
        rb.ring_key = "k1"
        mem.add(rb)
    adm = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(adm)
    _, sa = sign_in(w, adm, "P", "T", landing=("team", "TX"))
    return w, mem, adm, sa


@scenario("W806")
def w806(c):
    """An account's own factor removal bumps its protection-source version in its own write: a member's sources, its
    sign-up link to flagged q and a TOTP; an enrolled org admin turns q off, read before the member removes its TOTP
    on that factor's step-up, written after: the removal; the flag-off's write; the member."""
    w, mem, adm, sa = _flag_off_member("totp")
    t = flag_off_begin(w, adm, sa, [], "q")
    _, sm = sign_in(w, mem, "P", "T", landing=("account",))
    c("the removal; the flag-off's write; the member protected",
      (remove_factor(w, mem, sm, ["T"], "T"), flag_off_commit(w, adm, t), protected(w, mem)), (True, False, True))


@scenario("W807")
def w807(c):
    """An account's own sign-out everywhere that removes a link bumps its protection-source version: a member's
    sources, its sign-up link to flagged q and a link to flagged p a session wrote; an enrolled org admin turns q off,
    read before the member signs out everywhere on p's fresh proof, written after: the sign-out; p's link; the
    flag-off's write; the member."""
    w, mem, adm, sa = _flag_off_member("link")
    t = flag_off_begin(w, adm, sa, [], "q")
    _, sm = sign_in(w, mem, "Lp", "P", landing=("account",))
    so = sign_out_everywhere(w, mem, sm, ["P", "Lp"])
    c("the sign-out; p's link kept; the flag-off's write; the member protected",
      (so, "Lp" in mem.creds, flag_off_commit(w, adm, t), protected(w, mem)), (True, False, False, True))


@scenario("W808")
def w808(c):
    """The consumption of an account's last recovery code bumps its protection-source version: a member's sources,
    its sign-up link to flagged q and a batch left with one code; an enrolled org admin turns q off, read before the
    member signs in with its last code, written after: the batch gone; the flag-off's write; the member."""
    w, mem, adm, sa = _flag_off_member("code")
    t = flag_off_begin(w, adm, sa, [], "q")
    sign_in(w, mem, "P", "RB", landing=("account",))
    c("the batch gone; the flag-off's write; the member protected",
      ("RB" not in mem.creds, flag_off_commit(w, adm, t), protected(w, mem)), (True, False, True))


@scenario("W809")
def w809(c):
    """An own removal that leaves the declared administrator holding none marks it in its own write: no password
    declared, enrolled, it removes its TOTP then its batch: protected; its mailbox's reset: the password's anchors;
    the next boot; the mailbox's sign-in at the platform; its enrolment."""
    w, sa = _declared_born_pending()
    _, s = sign_in(w, sa, "P", "T", landing=("account",))
    remove_factor(w, sa, s, ["T"], "T")
    _, s2 = sign_in(w, sa, "P", "RB", landing=("account",))
    remove_factor(w, sa, s2, ["RB"], "RB")
    prot = protected(w, sa)
    email_reset(w, sa)
    anchors = sa.creds["P"].anchors
    bootstrap_reconcile(w, sa, drift=False)
    out, sl = sign_in(w, sa, "P", landing=("platform",))
    c("protected; the mailbox's password anchors; its sign-in; its enrolment",
      (prot, anchors, out, bool(sl) and enrol(w, sa, sl, ["P"], "TM")), (True, A(MAIL), "restricted", False))


@scenario("W810")
def w810(c):
    """A provider's proof that asserts no authentication time is fresh for the first enrolment alone, never for taking
    a protecting link away: flagged p asserting no auth_time, an account p alone protects: in a session p opened now,
    the password re-proven there: the first enrolment's proofs; the unlink of p. In a session p opened three days
    ago: the same."""
    got = []
    for age in (0, 3 * 24 * 60):
        w = world()
        w.orgs["X"].req = None
        w.providers["p"].auth_time = False
        a = Account(["TL"])
        register(w, a)
        w.accounts.append(a)
        _, s = sign_in(w, a, "P", landing=("account",))
        write_in_session(w, a, s, ["P"], "account_security", ("account",), "Lp", "link", provider="p")
        _, sl = sign_in(w, a, "Lp", "P", landing=("account",))
        for q in sl:
            if q.cid == "Lp":
                q.age = age
        got.append((first_enrolment_proof(w, a, sl, ["P", "Lp"]), unlink(w, a, sl, ["P", "Lp"], "Lp")))
    c("opened now: the proofs; the unlink. Three days ago: the proofs; the unlink", tuple(got),
      ((True, False), (False, False)))


MUTANTS.update({
    "census_fingerprint_all_ids": "the records step's census fingerprints every account id, not those its recorded "
                                  "cutoff counts",
    "designation_by_writer": "the marking designates only a password a bootstrap wrote, not the stored password an "
                             "aligned boot verifies against the declared one",
    "aligned_noverifier_keeps": "a reconcile that grants the role or re-activates the account on an aligned password "
                                "keeps the factors when it opens no verifier",
    "preclaim_annotation_dropped": "an older binary's rewrite before the claim drops a slice-1 annotation of the "
                                   "platform role, the flag and then the snapshot deciding",
})


@scenario("W900")
def w900(c):
    """The declared password proves the marked administrator's enrolment, whoever wrote it: before slice 1 the
    account changed its own password in a session to B and the operator declared B; slice 1's first boot, aligned,
    records its verifier; mfa-records-armed then read: the boot; the sign-in on B; its enrolment."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    w.declared_secret = "declared-A"
    sa = Account(["TL"], super_admin=True)
    bootstrap_create(w, sa)
    sa.declared_verifier, sa.declared_history = None, set()   # created by a binary from before slice 1
    set_password(sa, set(), "a session's change before slice 1", secret="declared-B")
    w.declared_secret = "declared-B"
    boot = bootstrap_reconcile(w, sa)
    arm(w, "records")
    out, s = sign_in(w, sa, "P", landing=("account",))
    c("the boot; the sign-in on B; its enrolment",
      (boot, out, enrol(w, sa, s, ["P"], "T") if s else False), (False, "full", True))


@scenario("W901")
def w901(c):
    """A role a slice-1 writer annotated reads by that annotation alone, before the claim too: slice 1 rolling out,
    a super-admin revokes z through its platform step-up; an older binary of the rollout sets z again: z's role before
    the claim; mfa-records-armed applied: z's role."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    z = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    w.accounts += [sa, z]
    _, s = sign_in(w, sa, "P", "T", landing=("platform",))
    rev = revoke_platform_role(w, sa, s, ["T"], z)
    legacy_sa_write(w, z)
    before = role_read(w, z)
    arm(w, "records")
    c("the revocation; z's role before the claim; after it", (rev, before, role_read(w, z)), (True, False, False))



def _replaced_stored_world(leaker_before_arm=False):
    """A password a verifier the bootstrap replaced verifies, stored while no act is in flight: the declared
    administrator created on A before mfa-records-armed; B declared, the rotation complete; the declaration removed;
    its owner sets A again in a session (A's leaker then signing in, the account unprotected); the step read, its
    marking designating A, blind with no password declared."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    w.declared_secret = "declared-A"
    da = Account(["TL"], super_admin=True)
    bootstrap_create(w, da)
    w.declared_secret = "declared-B"
    bootstrap_reconcile(w, da)
    w.declared_secret = None
    _, s = sign_in(w, da, "P", landing=("account",))
    write_in_session(w, da, s, ["P"], "account_security", ("account",), "P", "password", reproof="P")
    da.creds["P"].secret = "declared-A"
    if leaker_before_arm:
        da.leaker_session = sign_in(w, da, "P", landing=("account",))[1]
    arm(w, "records")
    return w, da


@scenario("W1000")
def w1000(c):
    """A password a session writes on a replaced password's re-proof inherits no designation: A, which a verifier the
    bootstrap replaced verifies, stored with no act in flight, the marking designating it blind; A's leaker signed in
    before the step's read changes it to C in that lineage on A's re-proof: the change; C designated; C's sign-in at
    the platform; its enrolment."""
    w, da = _replaced_stored_world(leaker_before_arm=True)
    changed = write_in_session(w, da, da.leaker_session, ["P"], "account_security", ("account",), "P", "password",
                               reproof="P")
    out, s2 = sign_in(w, da, "P", landing=("platform",))
    c("the change; C designated; C's sign-in at the platform; its enrolment",
      (changed, da.reset_pw_version == da.creds["P"].version, out, bool(s2) and enrol(w, da, s2, ["P"], "TX")),
      (True, False, "restricted", False))


@scenario("W1305")
def w1305(c):
    """A sign-in that presents a password a replaced verifier verifies proves nothing the designation gives: the same
    world, A designated blind: A's leaker's sign-in at the account level; a token it mints there."""
    w, da = _replaced_stored_world()
    out, s = sign_in(w, da, "P", landing=("account",))
    c("the sign-in; a token", (out, (pat_mint(w, da, s, ["P"], "TL") if s else None) is not None),
      ("restricted", False))


@scenario("W1306")
def w1306(c):
    """The enrolment's re-proof checks the replaced verifiers too: the same world, A's leaker signed in before the
    step's read: its first enrolment on A's re-proof after the marking."""
    w, da = _replaced_stored_world(leaker_before_arm=True)
    c("the enrolment", enrol(w, da, da.leaker_session, ["P"], "TX"), False)


@scenario("W1001")
def w1001(c):
    """An own removal's marking designates no password that carries an anchor: the declared administrator, no
    password declared, enrolled, linked to oidc in its session; its mailbox's reset while it is enrolled, anchored
    mail; its owner, through the link and its TOTP, removes the TOTP, then its batch through a code: marked; the
    mailbox's password designated; its sign-in at the platform; its enrolment."""
    w, sa = _declared_born_pending()
    _, s = sign_in(w, sa, "P", "T", landing=("account",))
    linked = write_in_session(w, sa, s, ["T"], "account_security", ("account",), "Lo", "link", provider="oidc")
    email_reset(w, sa)
    _, so = sign_in(w, sa, "Lo", "T", landing=("account",))
    r1 = remove_factor(w, sa, so, ["T"], "T")
    _, so2 = sign_in(w, sa, "Lo", "RB", landing=("account",))
    r2 = remove_factor(w, sa, so2, ["RB"], "RB")
    out, sm = sign_in(w, sa, "P", landing=("platform",))
    c("the link; the removals; marked; the mailed password designated; its sign-in at the platform; its enrolment",
      (linked, r1, r2, sa.reset_marker, sa.reset_pw_version == sa.creds["P"].version, out,
       bool(sm) and enrol(w, sa, sm, ["P"], "TM")),
      (True, True, True, True, False, "restricted", False))


@scenario("W1002")
def w1002(c):
    """The marking designates the stored declared password, a rehash or a re-seal of it included: D declared, an
    aligned boot; the re-seal tool rewrites its hash before mfa-records-armed is read; the step read, its marking: D
    designated; the sign-in on D; its enrolment. Enrolled on D, a login rehash of D, then its own removal of its TOTP
    and its batch: D designated; the sign-in on D; its enrolment."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    w.declared_secret = "declared-D"
    da = Account(["TL"], super_admin=True)
    bootstrap_create(w, da)
    bootstrap_reconcile(w, da)
    rehash(w, da)
    arm(w, "records")
    out, s = sign_in(w, da, "P", landing=("account",))
    c("re-sealed before the read: D designated; the sign-in on D; its enrolment",
      (da.reset_pw_version == da.creds["P"].version, out, bool(s) and enrol(w, da, s, ["P"], "T")),
      (True, "full", True))
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    w.declared_secret = "declared-D"
    db = Account(["TL"], super_admin=True)
    bootstrap_create(w, db)
    arm(w, "records")
    _, s1 = sign_in(w, db, "P", landing=("account",))
    enrol(w, db, s1, ["P"], "T")
    rehash(w, db)
    _, s2 = sign_in(w, db, "P", "T", landing=("account",))
    remove_factor(w, db, s2, ["T"], "T")
    _, s3 = sign_in(w, db, "P", "RB", landing=("account",))
    remove_factor(w, db, s3, ["RB"], "RB")
    out2, s4 = sign_in(w, db, "P", landing=("account",))
    c("a login rehash, then its own removals: D designated; the sign-in on D; its enrolment",
      (db.reset_pw_version == db.creds["P"].version, out2, bool(s4) and enrol(w, db, s4, ["P"], "T2")),
      (True, "full", True))


@scenario("W1003")
def w1003(c):
    """A boot's marking reads the stored password as slice-1 code reads it and designates none that carries an anchor:
    no password declared, the declared administrator on its own password before mfa-records-armed; the step applied,
    no pod's read yet; an older binary of the boot race writes its password, its field naming another hash; a slice-1
    boot: marked; that password designated; its sign-in at the platform; its enrolment."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    w.pods_mark = True
    sa = Account(["TL"], super_admin=True)
    sa.add(Cred("P", "password"))
    sa.bootstrap_pw_version = sa.creds["P"].version
    sa.status, sa.role_annotated = "pending_password_change", True
    w.declared_admin = sa
    w.accounts.append(sa)
    forced_rotation(w, sa)
    arm(w, "records")
    legacy_password_write(sa)
    bootstrap_reconcile(w, sa, drift=False)
    out, s = sign_in(w, sa, "P", landing=("platform",))
    c("marked; the older binary's password designated; its sign-in at the platform; its enrolment",
      (sa.reset_marker, sa.reset_pw_version == sa.creds["P"].version, out,
       bool(s) and enrol(w, sa, s, ["P"], "TX")),
      (True, False, "restricted", False))


@scenario("W1004")
def w1004(c):
    """The first enrolment is one transaction: a thief holding an account's password signs in between the owner's
    enrolment's read and its commit: its request; a token it mints; the enrolment; after the commit, the thief's
    session."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, so = sign_in(w, a, "P", landing=("account",))
    got = {}

    def thief():
        _, st = sign_in(w, a, "P", landing=("team", "TL"))
        got["s"] = st
        got["req"] = use(w, a, st, ("team", "TL")) if st else None
        got["tok"] = pat_mint(w, a, st, ["P"], "TL") if st else None
    r = enrol(w, a, so, ["P"], "T", between=thief)
    c("the thief's request; its token; the enrolment; its session after",
      (got["req"], got["tok"] is not None, r, use(w, a, got["s"], ("team", "TL")) if got["s"] else None),
      ("full", True, True, "revoked"))


MUTANTS.update({
    "reproof_skips_replaced_check": "a password change's re-proof of a password a replaced verifier verifies passes "
                                    "the designation on to the password it writes",
    "designation_ignores_anchor": "with no password declared, a marking designates the stored password whatever "
                                  "anchor it carries",
    "boot_designates_anchored": "a boot's marking designates the stored password whatever anchor it carries",
    "marking_reads_raw_annotation": "a marking judges the stored password's annotation as written, not as slice-1 "
                                    "code reads it",
    "marked_session_unrestricted": "a lineage a sign-in the marking restricts opens is evaluated, and meets step-ups, as "
                                   "any other",
    "marking_designates_by_identity": "the marking designates the bootstrap's write by its identity alone, which no "
                                      "rehash or re-seal binds again, never verifying the declared plaintext",
})


@scenario("W1200")
def w1200(c):
    """The forced rotation passes on the designation of the password it proves, whoever wrote it: the declared
    administrator of W900, marked when mfa-records-armed is read; a super-admin setting it pending_password_change:
    the forced rotation from B to C; C designated; C's sign-in; its enrolment. The administrator of W296, no password
    declared, marked on its own password: the same."""
    def setter(w):
        sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
        sa.role_annotated = True
        w.accounts.append(sa)
        _, ss = sign_in(w, sa, "P", "T", landing=("platform",))
        return sa, ss

    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    w.declared_secret = "declared-A"
    da = Account(["TL"], super_admin=True)
    bootstrap_create(w, da)
    da.declared_verifier, da.declared_history = None, set()   # created by a binary from before slice 1
    set_password(da, set(), "a session's change before slice 1", secret="declared-B")
    w.declared_secret = "declared-B"
    bootstrap_reconcile(w, da)
    arm(w, "records")
    sa, ss = setter(w)
    pend = admin_set_status(w, sa, ss, ["T"], da, "pending_password_change")
    forced_rotation(w, da)
    out, s = sign_in(w, da, "P", landing=("account",))
    c("W900's administrator: set pending; C designated; C's sign-in; its enrolment",
      (pend, da.reset_pw_version == da.creds["P"].version, out, bool(s) and enrol(w, da, s, ["P"], "T")),
      (True, True, "full", True))
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    w.slice = 1
    da = Account(["TL"], super_admin=True)
    bootstrap_create(w, da)
    da.status = "pending_password_change"
    forced_rotation(w, da)
    arm(w, "records")
    sa, ss = setter(w)
    pend = admin_set_status(w, sa, ss, ["T"], da, "pending_password_change")
    forced_rotation(w, da)
    out, s = sign_in(w, da, "P", landing=("account",))
    c("W296's administrator: the same",
      (pend, da.reset_pw_version == da.creds["P"].version, out, bool(s) and enrol(w, da, s, ["P"], "T")),
      (True, True, "full", True))


@scenario("W1201")
def w1201(c):
    """The claim's snapshot decides through a re-apply: a super-admin from before slice 1; mfa-records-armed applied,
    then censused and applied again: its role after the claim; the re-claim; its role."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(sa)
    arm(w, "records")
    before = role_read(w, sa)
    census_again(w, "records")
    again = arm(w, "records")
    c("its role after the claim; the re-claim; its role", (before, again, role_read(w, sa)), (True, "applied", True))


@scenario("W1202")
def w1202(c):
    """A racing --apply never takes the claim's snapshot away: a super-admin from before slice 1; two runs of
    mfa-records-armed's --apply, the second's hook, which read the entry before the first's claim, writing its
    snapshot after that claim: the first's claim; the role."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(sa)
    out = arm(w, "records", racing=True)
    c("the first's claim; the role", (out, role_read(w, sa)), ("applied", True))


@scenario("W1203")
def w1203(c):
    """An account's own removal of its recovery-code batch bumps its protection-source version in its own write: a
    member's sources, its sign-up link to flagged q and a batch of three codes; an enrolled org admin turns q off, read
    before the member removes its batch on a code's step-up, written after: the removal; the flag-off's write; the
    member."""
    w, mem, adm, sa = _flag_off_member("code")
    mem.creds["RB"].codes = 3
    t = flag_off_begin(w, adm, sa, [], "q")
    _, sm = sign_in(w, mem, "P", "RB", landing=("account",))
    c("the removal; the flag-off's write; the member protected",
      (remove_factor(w, mem, sm, ["RB"], "RB"), flag_off_commit(w, adm, t), protected(w, mem)), (True, False, True))


MUTANTS.update({
    "forced_rotation_designation_by_writer": "the forced rotation passes on only the designation of a password an "
                                             "administrator's reset or the bootstrap wrote",
    "reclaim_names_no_snapshot": "a re-claim of mfa-records-armed records no snapshot in its apply record, its hook "
                                 "having written none",
    "snapshot_slot_replaced": "a racing hook replaces the one snapshot record the claim's apply record names",
    "own_batch_removal_unversioned": "an account's own removal of its recovery-code batch bumps no protection-source "
                                     "version",
    "own_batch_removal_unmarked": "an own batch removal that leaves the declared administrator holding none leaves "
                                  "it unmarked until the next boot",
})


MUTANTS.update({
})


def _window_thief(w, a, got, landing=("team", "TL")):
    """A thief holding the account's current password signs in before an act commits: its request; a token."""
    def thief():
        _, st = sign_in(w, a, "P", landing=landing)
        got["s"] = st
        got["req"] = use(w, a, st, landing) if st else None
        got["tok"] = pat_mint(w, a, st, ["P"], "TL") if st else None
    return thief


@scenario("W1300")
def w1300(c):
    """A sign-in the marking restricts reaches only the restricted credential at every request: the declared
    administrator, no password declared, enrolled, linked to Google in its session; it removes its TOTP then its
    batch, marked; its mailbox's reset; a sign-in through the link: the sign-in; its request at the team; a token it
    mints there."""
    w, sa = _declared_born_pending()
    _, s = sign_in(w, sa, "P", "T", landing=("account",))
    write_in_session(w, sa, s, ["T"], "account_security", ("account",), "Lg", "link", provider="google")
    _, s1 = sign_in(w, sa, "P", "T", landing=("account",))
    remove_factor(w, sa, s1, ["T"], "T")
    _, s2 = sign_in(w, sa, "P", "RB", landing=("account",))
    remove_factor(w, sa, s2, ["RB"], "RB")
    email_reset(w, sa)
    out, sl = sign_in(w, sa, "Lg", landing=("team", "TL"))
    c("the sign-in; its request; a token",
      (out, use(w, sa, sl, ("team", "TL")) if sl else None,
       (pat_mint(w, sa, sl, ["Lg"], "TL") if sl else None) is not None),
      ("restricted", "restricted", False))


@scenario("W1302")
def w1302(c):
    """The email reset is one transaction: an unprotected account; before the reset commits, a thief holding the old
    password signs in: its request; a token it mints; after the reset, its session."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    got = {}
    email_reset(w, a, between=_window_thief(w, a, got))
    c("the thief's request; its token; its session after",
      (got["req"], got["tok"] is not None, use(w, a, got["s"], ("team", "TL")) if got["s"] else None),
      ("full", True, "revoked"))


@scenario("W1303")
def w1303(c):
    """An in-session password change is one transaction: before it commits, a thief holding the old password signs in:
    the change; the thief's request; a token it mints; after the change, its session."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, so = sign_in(w, a, "P", landing=("account",))
    got = {}
    changed = write_in_session(w, a, so, ["P"], "account_security", ("account",), "P", "password", reproof="P",
                               between=_window_thief(w, a, got))
    c("the change; the thief's request; its token; its session after",
      (changed, got["req"], got["tok"] is not None, use(w, a, got["s"], ("team", "TL")) if got["s"] else None),
      (True, "full", True, "revoked"))


@scenario("W1500")
def w1500(c):
    """Two acts on one account conflict on its version: an account whose password a thief holds starts its first
    enrolment with a TOTP the thief planted; between the enrolment's read and its commit, the administrator's reset
    commits: the reset; the enrolment; the planted factor; marked; the owner's forced rotation and enrolment."""
    w = world()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    sa.role_annotated = True
    v = Account(["TL"]).add(Cred("P", "password"))
    w.accounts += [sa, v]
    _, st = sign_in(w, v, "P", landing=("account",))
    _, s = sign_in(w, sa, "P", "T", landing=("platform",))
    got = {}

    def reset():
        got["reset"] = admin_reset(w, v, admin=sa, session=s, fresh=["T"])
    r = enrol(w, v, st, ["P"], "TT", between=reset)
    forced_rotation(w, v)
    _, so = sign_in(w, v, "P", landing=("account",))
    c("the reset; the enrolment; the planted factor; marked; the owner's enrolment",
      (got.get("reset"), r, "TT" in v.creds, v.reset_marker, bool(so) and enrol(w, v, so, ["P"], "TO")),
      (True, "conflict", False, True, True))


@scenario("W1506")
def w1506(c):
    """An act whose commit's compare-and-set loses commits nothing: an in-session password change whose compare-and-set
    loses to a sign-in's rehash of the same password: the change; the owner's session; its sign-in again; a token it
    mints."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, so = sign_in(w, a, "P", landing=("account",))
    r = write_in_session(w, a, so, ["P"], "account_security", ("account",), "P", "password", reproof="P",
                         cas_lost=True)
    out, s2 = sign_in(w, a, "P", landing=("team", "TL"))
    c("the change; the owner's session; the sign-in; a token",
      (r, use(w, a, so, ("account",)), out, (pat_mint(w, a, s2, [], "TL") if s2 else None) is not None),
      (False, "full", "full", True))


@scenario("W1507")
def w1507(c):
    """An own removal that leaves the account holding none ends every lineage of the account and opens its caller's new
    root: password, TOTP and codes, a lineage open in team TL; the account removes its TOTP, then its batch: that
    lineage; the remover's new root."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                            Cred("RB", "recovery", cls="symmetric"))
    w.accounts.append(a)
    _, other = sign_in(w, a, "P", "T", landing=("team", "TL"))
    _, s1 = sign_in(w, a, "P", "T", landing=("account",))
    remove_factor(w, a, s1, ["T"], "T")
    c("after the TOTP's removal, the other lineage", use(w, a, other, ("team", "TL")), "full")
    _, s2 = sign_in(w, a, "P", "RB", landing=("account",))
    remove_factor(w, a, s2, ["RB"], "RB")
    root = getattr(a, "caller_root", None)
    c("after the batch's removal: the other lineage; the remover's new root",
      (use(w, a, other, ("team", "TL")), use(w, a, root, ("account",)) if root else None), ("revoked", "full"))


MUTANTS.update({
    "own_removal_keeps_lineages": "an own removal that leaves the account holding no factor, code or passkey ends no "
                                  "other lineage",
    "change_keeps_sessions": "an in-session password change leaves the account's other sessions open",
    "marking_restricts_signins_only": "a marking restricts only the sign-ins made after it: a lineage it finds, opened "
                                      "through no designated password, keeps its power",
})


@scenario("W1407")
def w1407(c):
    """An own removal that leaves the account holding nothing ends every lineage of the account, its caller's bearer
    included, and opens its caller's new root: an enrolled member whose full session a thief stole, and a copy of
    the bearer the member removes from; it removes its only factor: the removal; the stolen session; the copy; the
    member's new root."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, sx = sign_in(w, a, "P", "T", landing=("team", "TL"))
    _, so = sign_in(w, a, "P", "T", landing=("account",))
    copy = so   # a copy of the member's bearer: the same rows
    r = remove_factor(w, a, so, [], "T")
    root = getattr(a, "caller_root", None)
    c("the removal; the stolen session; the copy of the member's bearer; the member's new root",
      (r, use(w, a, sx, ("team", "TL")), use(w, a, copy, ("account",)),
       use(w, a, root, ("account",)) if root else None),
      (True, "revoked", "revoked", "full"))


@scenario("W1408")
def w1408(c):
    """The forced rotation ends every lineage opened before it: a member's administrator's reset; a holder of the
    temporary password signs in; the forced rotation: that lineage after."""
    w = world()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    sa.role_annotated = True
    v = Account(["TL"]).add(Cred("P", "password"))
    w.accounts += [sa, v]
    _, s = sign_in(w, sa, "P", "T", landing=("platform",))
    admin_reset(w, v, admin=sa, session=s, fresh=["T"])
    _, st = sign_in(w, v, "P", landing=("team", "TL"))
    forced_rotation(w, v)
    c("the lineage opened on the temporary password, after the rotation",
      (use(w, v, st, ("team", "TL")) if st else None,), ("revoked",))


@scenario("W1411")
def w1411(c):
    """A marking restricts every lineage opened through no designated password, an older one included, its tokens
    too: the declared administrator, no password declared, born before mfa-records-armed, linked to Google in its
    session; a sign-in through the link and a token minted there; the step read, its marking: that lineage's request at
    the platform; a token it mints there; the token from before."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    sa = Account(["TL"], super_admin=True)
    sa.add(Cred("P", "password"))
    sa.bootstrap_pw_version = sa.creds["P"].version
    sa.role_annotated = True
    w.declared_admin = sa
    w.accounts.append(sa)
    _, s = sign_in(w, sa, "P", landing=("account",))
    write_in_session(w, sa, s, ["P"], "account_security", ("account",), "Lg", "link", provider="google")
    _, sg = sign_in(w, sa, "Lg", landing=("platform",))
    old_tok = pat_mint(w, sa, sg, ["Lg"], "TL") if sg else None
    arm(w, "records")
    c("marked; the older lineage's request at the platform; a token it mints there; its token from before the step",
      (sa.reset_marker, use(w, sa, sg, ("platform",)) if sg else None,
       (pat_mint(w, sa, sg, ["Lg"], None) if sg else None) is not None,
       pat_use(w, sa, old_tok) if old_tok is not None else None),
      (True, "restricted", False, "refused"))




MUTANTS.update({
})


@scenario("W1700")
def w1700(c):
    """The in-session password change spares no lineage: an enrolled member signs in and a copy of that lineage's
    bearer is stolen; the member changes its password in that lineage, its proofs within the maximum age: the change;
    the stolen copy's request then; a token it mints. The same unenrolled, before mfa-step-up-armed."""
    got = []
    for enrolled_member in (True, False):
        w = world()
        if not enrolled_member:
            w.step_up_armed = False
        a = Account(["TL"]).add(Cred("P", "password"))
        if enrolled_member:
            a.add(Cred("T", "totp", cls="symmetric"))
        w.accounts.append(a)
        _, so = sign_in(w, a, "P", "T" if enrolled_member else None, landing=("account",))
        stolen = so   # a copy of the bearer: the same lineage's rows
        r = write_in_session(w, a, so, [], "account_security", ("account",), "P", "password", reproof="P")
        got += [r, use(w, a, stolen, ("team", "TL")), pat_mint(w, a, stolen, [], "TL") is not None]
    c("enrolled: the change; the stolen copy's request; its token. Unenrolled, step-ups unarmed: the same",
      tuple(got), (True, "revoked", False, True, "revoked", False))


@scenario("W1905")
def w1905(c):
    """The offline reset marks the account in its transaction: an enrolled member; the offline reset dies right after
    its commit: marked; its TOTP."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    offline_reset(w, a, crash_after="commit")
    c("marked; its TOTP", (a.reset_marker, "T" in a.creds), (True, False))


@scenario("W1906")
def w1906(c):
    """An in-session password change's raise is in its transaction: an unenrolled member, a session a thief opened on
    the old password; the change dies right after its commit: the change; the thief's session."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, st = sign_in(w, a, "P", landing=("team", "TL"))
    _, so = sign_in(w, a, "P", landing=("account",))
    r = write_in_session(w, a, so, ["P"], "account_security", ("account",), "P", "password", reproof="P",
                         crash_after="commit")
    c("the change; the thief's session", (r, use(w, a, st, ("team", "TL"))), (True, "revoked"))


@scenario("W1907")
def w1907(c):
    """The first enrolment's raise and token floor are in its transaction: an unenrolled member whose password a thief
    holds, the thief's session and a token it minted; the owner's first enrolment dies right after its commit: the
    enrolment; the thief's session; its token."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, st = sign_in(w, a, "P", landing=("team", "TL"))
    tok = pat_mint(w, a, st, ["P"], "TL")
    _, so = sign_in(w, a, "P", landing=("account",))
    r = enrol(w, a, so, ["P"], "T", crash_after="commit")
    c("the enrolment; the thief's session; its token",
      (r, use(w, a, st, ("team", "TL")), pat_use(w, a, tok) if tok else None), (True, "revoked", "refused"))


@scenario("W1908")
def w1908(c):
    """A writing reconcile's raise and token revocation are in its transaction: nothing armed, the declared
    administrator on a leaked password, a leaker's session and a token it minted; a new password declared, the
    reconcile dies right after its commit: the leaker's session; its token."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    w.declared_secret = "declared-1"
    y = Account(["TL"], super_admin=True).add(Cred("P", "password"))
    w.accounts.append(y)
    bootstrap_reconcile(w, y, drift=False)
    _, sy = sign_in(w, y, "P", landing=("team", "TL"))
    tok = pat_mint(w, y, sy, ["P"], "TL")
    w.declared_secret = "declared-2"
    bootstrap_reconcile(w, y, drift=True, crash_after="commit")
    c("the leaker's session; its token", (use(w, y, sy, ("team", "TL")), pat_use(w, y, tok) if tok else None),
      ("revoked", "refused"))


@scenario("W1909")
def w1909(c):
    """The forced rotation's raise is in its transaction: an unprotected member, a session it had open; a super-admin
    sets it pending_password_change, which revokes no session (auth_admin.go:86-91); the forced rotation dies right
    after its commit: that session."""
    w = world()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    sa.role_annotated = True
    v = Account(["TL"]).add(Cred("P", "password"))
    w.accounts += [sa, v]
    _, sv = sign_in(w, v, "P", landing=("team", "TL"))
    _, s = sign_in(w, sa, "P", "T", landing=("platform",))
    pend = admin_set_status(w, sa, s, ["T"], v, "pending_password_change")
    forced_rotation(w, v, crash_after="commit")
    c("the status change; the session", (pend, use(w, v, sv, ("team", "TL"))), (True, "revoked"))


@scenario("W1910")
def w1910(c):
    """An own removal's raise is in its transaction: an enrolled member, another lineage open; it removes its only
    factor, the process dying right after the commit: that lineage."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, sx = sign_in(w, a, "P", "T", landing=("team", "TL"))
    _, so = sign_in(w, a, "P", "T", landing=("account",))
    remove_factor(w, a, so, ["T"], "T", crash_after="commit")
    c("the other lineage", use(w, a, sx, ("team", "TL")), "revoked")


@scenario("W1912")
def w1912(c):
    """The administrator's reset floors the tokens in its transaction: an enrolled member and a token its thief minted
    in a full session; the reset dies right after its commit; the owner's forced rotation: the thief's token on a pod
    that has not read mfa-records-armed, which enforces no marking."""
    w = world()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    sa.role_annotated = True
    v = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts += [sa, v]
    _, sv = sign_in(w, v, "P", "T", landing=("team", "TL"))
    tok = pat_mint(w, v, sv, ["T"], "TL")
    _, s = sign_in(w, sa, "P", "T", landing=("platform",))
    admin_reset(w, v, admin=sa, session=s, fresh=["T"], crash_after="commit")
    forced_rotation(w, v)
    w.records_armed = False
    after = pat_use(w, v, tok)
    w.records_armed = True
    c("the thief's token on a pod that has not read the step", after, "refused")


@scenario("W1911")
def w1911(c):
    """A sign-out everywhere that commits between a first enrolment's read and its commit makes it conflict: a thief
    holding a copy of an unenrolled member's fresh lineage enrols its own TOTP from it; between the enrolment's read
    and its commit, the member signs out everywhere from its own session: the enrolment; the thief's factor; the
    thief's new root."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, sm = sign_in(w, a, "P", landing=("account",))
    stolen = [q.moved(q.lineage) for q in sm]
    r = enrol(w, a, stolen, [], "TX", between=lambda: sign_out_everywhere(w, a, sm, []))
    root = getattr(a, "caller_root", None)
    c("the enrolment; the thief's factor; the thief's new root",
      (r, "TX" in a.creds, use(w, a, root, ("account",)) if root else None), ("conflict", False, None))


MUTANTS.update({
    "version_bump_missing": "a credential act commits without bumping the account's version, so a concurrent credential "
                            "act that read the account before it commits over it",
    "raise_outside_txn": "an email reset's raise is written after its transaction, so a process that dies after the "
                         "commit leaves a thief's session open",
    "marking_outside_txn": "the administrator's reset writes its marking after its transaction, so a process that dies "
                           "after the commit leaves the account unmarked, its factors removed",
    "link_consumption_outside_txn": "an email reset consumes its link after its transaction, so a process that dies after "
                                    "the commit leaves the link to reset again",
    "stand_in_counts_as_designated": "a stand-in proof passes a marking as the designated password's",
    "reset_keeps_tokens": "the administrator's and the offline reset disable no token, the marking alone refusing them",
    "reset_floor_outside_txn": "the administrator's reset writes its token floor after its transaction, so a process "
                               "that dies after the commit leaves a thief's token standing on a pod that has not read "
                               "mfa-records-armed, which enforces no marking",
    "offline_marking_outside_txn": "the offline reset writes its marking after its transaction, so a process that dies "
                                   "after the commit leaves the account unmarked, its factors removed",
    "change_raise_outside_txn": "an in-session password change writes its raise after its transaction, so a process "
                                "that dies after the commit leaves a thief's session open",
    "enrolment_raise_outside_txn": "the first enrolment writes its raise and its token floor after its transaction, so "
                                   "a process that dies after the commit leaves a thief's session and token standing "
                                   "beside the new factor",
    "bootstrap_revocation_outside_txn": "a writing reconcile writes its raise and its token revocation after its "
                                        "transaction, so a process that dies after the commit leaves a leaker's "
                                        "session and token standing",
    "rotation_raise_outside_txn": "the forced rotation writes its raise after its transaction, so a process that dies "
                                  "after the commit leaves a session opened on the temporary password standing",
    "own_removal_raise_outside_txn": "an own removal that leaves the account holding none writes its raise after its "
                                     "transaction, so a process that dies after the commit leaves every other "
                                     "lineage open",
    "change_spares_own_lineage": "an in-session password change spares the lineage that asked for it, so a stolen "
                                 "copy of its bearer outlives the change",
    "enrolment_spares_own_bearer": "the first enrolment re-stamps its caller's bearer instead of opening a new root, "
                                   "so a stolen copy of that bearer outlives it",
    "own_removal_spares_own_bearer": "an own removal that leaves the account holding none re-stamps its caller's "
                                     "bearer instead of opening a new root, so a stolen copy of that bearer outlives it",
    "signout_unstamped": "a sign-out everywhere raises the generation without writing the account's standing stamp, "
                         "so an act whose transaction it overlaps commits after it",
})


@scenario("W1900")
def w1900(c):
    """The forced rotation checks the password it proves against the replaced verifiers, no act in flight: W1000's
    world, A designated blind; a super-admin sets the declared administrator pending_password_change: A's leaker's
    forced rotation to C: the status change; C designated; C's sign-in at the platform; its enrolment."""
    w, da = _replaced_stored_world()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    sa.role_annotated = True
    w.accounts.append(sa)
    _, ss = sign_in(w, sa, "P", "T", landing=("platform",))
    pend = admin_set_status(w, sa, ss, ["T"], da, "pending_password_change")
    forced_rotation(w, da)
    out, s2 = sign_in(w, da, "P", landing=("platform",))
    c("the status change; C designated; C's sign-in; its enrolment",
      (pend, da.reset_pw_version == da.creds["P"].version, out, bool(s2) and enrol(w, da, s2, ["P"], "TX")),
      (True, False, "restricted", False))


@scenario("W1901")
def w1901(c):
    """A marking that holds the declared plaintext designates no password a replaced verifier verifies: the declared
    administrator on A before mfa-records-armed, B declared and the rotation complete; its owner sets A again in a
    session; A declared again; the step read, its marking: the boot; designated; A's leaker's sign-in at the
    platform; its enrolment."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    w.declared_secret = "declared-A"
    da = Account(["TL"], super_admin=True)
    bootstrap_create(w, da)
    w.declared_secret = "declared-B"
    bootstrap_reconcile(w, da)
    _, s = sign_in(w, da, "P", landing=("account",))
    write_in_session(w, da, s, ["P"], "account_security", ("account",), "P", "password", reproof="P")
    da.creds["P"].secret = "declared-A"
    w.declared_secret = "declared-A"
    refused = bootstrap_reconcile(w, da)
    arm(w, "records")
    out, sl = sign_in(w, da, "P", landing=("platform",))
    c("the boot; designated; A's sign-in; its enrolment",
      (refused, da.reset_pw_version == da.creds["P"].version, out, bool(sl) and enrol(w, da, sl, ["P"], "TX")),
      ("refused", False, "restricted", False))


@scenario("W1902")
def w1902(c):
    """An email reset's raise is in its transaction: an unprotected account, a session a thief opened on the old
    password; the reset dies right after its commit: the thief's session."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, st = sign_in(w, a, "P", landing=("team", "TL"))
    email_reset(w, a, crash_after="commit")
    c("the thief's session", use(w, a, st, ("team", "TL")), "revoked")


@scenario("W1903")
def w1903(c):
    """An email reset's link is consumed in its transaction: the reset dies right after its commit; the same link
    presented again: its reset."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    link = {"used": False}
    first = email_reset(w, a, link=link, crash_after="commit")
    c("the first reset's outcome; the same link again", (first is not False, email_reset(w, a, link=link)),
      (True, False))


@scenario("W1904")
def w1904(c):
    """An administrator's reset marks the account and designates its temporary password in its transaction: an enrolled
    member; the reset dies right after its commit: marked; the temporary password designated; its TOTP."""
    w = world()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    sa.role_annotated = True
    v = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts += [sa, v]
    _, s = sign_in(w, sa, "P", "T", landing=("platform",))
    admin_reset(w, v, admin=sa, session=s, fresh=["T"], crash_after="commit")
    c("marked; the temporary password designated; its TOTP",
      (v.reset_marker, v.reset_pw_version == v.creds["P"].version, "T" in v.creds), (True, True, False))


@scenario("W1707")
def w1707(c):
    """A reset's token floor holds on every slice-1 pod, one that has not read mfa-records-armed included, which enforces
    no marking: an enrolled member and a token its thief minted in a full session; the administrator's reset and the
    owner's forced rotation; the token on a pod that has not read the step."""
    w = world()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    sa.role_annotated = True
    v = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts += [sa, v]
    _, sv = sign_in(w, v, "P", "T", landing=("team", "TL"))
    tok = pat_mint(w, v, sv, ["T"], "TL")
    _, s = sign_in(w, sa, "P", "T", landing=("platform",))
    r = admin_reset(w, v, admin=sa, session=s, fresh=["T"])
    rot = forced_rotation(w, v)
    w.records_armed = False
    after = pat_use(w, v, tok)
    w.records_armed = True
    c("the reset; the rotation; the thief's token on a pod that has not read the step", (r, rot, after),
      (True, True, "refused"))


@scenario("W1803")
def w1803(c):
    """A stand-in names no password, so a marking restricts it: the declared administrator, no password declared, a
    token a binary from before slice 1 minted (its stand-in) and one slice-1 code minted through its password before
    the step; mfa-records-armed read, its marking: each token."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    sa = Account(["TL"], super_admin=True)
    sa.add(Cred("P", "password"))
    sa.bootstrap_pw_version = sa.creds["P"].version
    sa.role_annotated = True
    w.declared_admin = sa
    w.accounts.append(sa)
    legacy = PAT(legacy_session(w, sa), "TL")
    _, s = sign_in(w, sa, "P", landing=("team", "TL"))
    minted = pat_mint(w, sa, s, ["P"], "TL")
    before = (pat_use(w, sa, legacy), pat_use(w, sa, minted))
    arm(w, "records")
    c("before the step, each token; marked; the stand-in's token; the slice-1 token through the designated password",
      (before, sa.reset_marker, pat_use(w, sa, legacy), pat_use(w, sa, minted)),
      (("allowed", "allowed"), True, "refused", "allowed"))


# ---------------------------------------------------------------- round 30 (D30)

@scenario("W2000")
def w2000(c):
    """An act reads its caller's standing again in its transaction: a thief holding a copy of an unenrolled member's
    fresh lineage holds its first enrolment's request past its checks; the member signs out everywhere from its own
    session; the request then reaches the enrolment's reads: the enrolment; the thief's factor; the thief's new root;
    the member's password sign-in."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, sm = sign_in(w, a, "P", landing=("account",))
    stolen = [q.moved(q.lineage) for q in sm]
    r = _held(lambda: enrol(w, a, stolen, [], "TX"), lambda: sign_out_everywhere(w, a, sm, []))
    root = getattr(a, "caller_root", None)
    c("the enrolment; the thief's factor; the thief's new root; the member's password sign-in",
      (r is True, "TX" in a.creds, use(w, a, root, ("account",)) if root else None,
       sign_in(w, a, "P", landing=("account",))[0]),
      (False, False, None, "full"))


@scenario("W2001")
def w2001(c):
    """A password thief's first enrolment request passes its checks on a fresh proof of the password; the owner's
    email reset commits before the enrolment's reads: the enrolment; the thief's factor; the owner's sign-in on the
    password its reset wrote; the thief's new root."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, st = sign_in(w, a, "P", landing=("account",))
    r = _held(lambda: enrol(w, a, st, ["P"], "TX"), lambda: email_reset(w, a))
    root = getattr(a, "caller_root", None)
    c("the enrolment; the thief's factor; the owner's sign-in on its reset's password; the thief's new root",
      (r is True, "TX" in a.creds, sign_in(w, a, "P", landing=("account",))[0],
       use(w, a, root, ("account",)) if root else None),
      (False, False, "full", None))


@scenario("W2002")
def w2002(c):
    """An act on another account commits on its actor's version too: a thief holding a copy of a super-admin's fresh
    platform lineage resets an enrolled member; the super-admin signs out everywhere (a) while the reset's request is
    held past its checks, (b) between the reset's read and its commit: each reset; the member's TOTP after each."""
    out = []
    for when in ("held", "in_txn"):
        w = world()
        sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
        sa.role_annotated = True
        v = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
        w.accounts += [sa, v]
        _, ss = sign_in(w, sa, "P", "T", landing=("platform",))
        stolen = [q.moved(q.lineage) for q in ss]
        if when == "held":
            r = _held(lambda: admin_reset(w, v, admin=sa, session=stolen, fresh=()),
                      lambda: sign_out_everywhere(w, sa, ss, []))
        else:
            r = admin_reset(w, v, admin=sa, session=stolen, fresh=(),
                            between=lambda: sign_out_everywhere(w, sa, ss, []))
        out.append((r is True, "T" in v.creds))
    c("held: the reset, the member's TOTP; in its transaction: the reset, the member's TOTP", tuple(out),
      ((False, True), (False, True)))


@scenario("W2008")
def w2008(c):
    """A held act's standing read again stops the declared password's leaker: A leaked, its leaker signs in on A,
    designated, and holds its first enrolment's request past its checks; the operator declares B and a boot rotates:
    the rotation; the enrolment; the leaker's factor; the leaker's new root; the operator's sign-in on B at the account
    level; its enrolment."""
    w = world()
    w.declared_secret = "A"
    da = bootstrap_create(w, Account(["TL"], super_admin=True))
    _, sl = sign_in(w, da, "P", landing=("account",))
    got = {}

    def rotate():
        w.declared_secret = "B"
        got["rot"] = bootstrap_reconcile(w, da)
    r = _held(lambda: enrol(w, da, sl, [], "TX"), rotate)
    root = getattr(da, "caller_root", None)
    out, so = sign_in(w, da, "P", landing=("account",))
    c("the rotation; the enrolment; the leaker's factor; its new root; the operator's sign-in on B; its enrolment",
      (got.get("rot"), r is True, "TX" in da.creds, use(w, da, root, ("account",)) if root else None, out,
       bool(so) and enrol(w, da, so, [], "TO")),
      (True, False, False, None, "restricted", True))


@scenario("W2006")
def w2006(c):
    """A later factor's write reads its caller's standing again: a thief holding a copy of an enrolled member's fresh
    lineage holds a request writing its own TOTP past its checks; the member signs out everywhere: the write; the
    thief's factor."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, sm = sign_in(w, a, "P", "T", landing=("account",))
    stolen = [q.moved(q.lineage) for q in sm]
    r = _held(lambda: write_in_session(w, a, stolen, [], "account_security", ("account",), "TX", "totp"),
              lambda: sign_out_everywhere(w, a, sm, []))
    c("the write; the thief's factor", (r, "TX" in a.creds), (False, False))


@scenario("W2007")
def w2007(c):
    """An own removal reads its caller's standing again: a thief holding a copy of an enrolled member's fresh lineage
    holds a request removing the member's only TOTP past its checks; the member signs out everywhere: the removal;
    the member's TOTP; the thief's new root."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, sm = sign_in(w, a, "P", "T", landing=("account",))
    stolen = [q.moved(q.lineage) for q in sm]
    a.caller_root = None
    r = _held(lambda: remove_factor(w, a, stolen, [], "T"), lambda: sign_out_everywhere(w, a, sm, []))
    root = getattr(a, "caller_root", None)
    c("the removal; the member's TOTP; the thief's new root",
      (r, "T" in a.creds, use(w, a, root, ("account",)) if root else None), (False, True, None))


def revoke_lineage_of(w, acct, session):
    """A lineage revocation in a request of its own -- that session signed out -- ends that lineage and writes the
    account's standing stamp in one transaction (section 8 *Raises*), so an act a copy of that lineage holds is
    refused, or conflicts. A step-up revokes the lineage it replaces too, writing nothing an act commits on. R34: a
    sign-out presenting a token whose lineage no longer stands -- revoked, ended by its account's generation or held --
    revokes and writes nothing, as a repeat presentation at the refresh route does: the route is public and unthrottled
    (pkg/server/auth_routes.go:52) and LogoutOf signs out any row the token finds (pkg/auth/service.go:2001), so a stale
    token presented in a loop would write the stamp every act on the account compares (W2800)."""
    if session and revoked(acct, session) and "stale_signout_bumps" not in MUT:
        return
    if "lineage_retirement_keeps_standing" not in MUT:
        acct.revoked_lineages = getattr(acct, "revoked_lineages", set()) | {q.lineage for q in session}
    if "lineage_retirement_unstamped" not in MUT:
        bump_stamp(acct)


def _held(act, raise_):
    """A request held between its checks and the act's reads: raise_ commits right after the act's step-up check
    returns, before the act reads anything else."""
    g = globals()
    orig, fired = g["step_up"], []

    def wrapped(*a, **k):
        r = orig(*a, **k)
        if not fired:
            fired.append(1)
            raise_()
        return r
    g["step_up"] = wrapped
    try:
        return act()
    finally:
        g["step_up"] = orig


@scenario("W2003")
def w2003(c):
    """A sign-in's gate reads are no older than its root's generation: a thief holding an unenrolled member's password
    signs in while the member's first enrolment commits: (a) the enrolment commits after the gate read the factors,
    before the sign-in's stamp; (b) the sign-in reads its generation on the primary after the enrolment's commit, the
    factors where a lagging secondary still holds the account without it: each sign-in; that session's next
    request."""
    import copy
    out = []
    for how in ("order", "replica"):
        w = world()
        a = Account(["TL"]).add(Cred("P", "password"))
        w.accounts.append(a)
        _, so = sign_in(w, a, "P", landing=("account",))
        if how == "order":
            g = globals()
            orig, fired = g["challenged"], []

            def wrapped(*x, **k):
                r = orig(*x, **k)
                if not fired:
                    fired.append(1)
                    enrol(w, a, so, ["P"], "T")
                return r
            g["challenged"] = wrapped
            try:
                r, s = sign_in(w, a, "P", landing=("team", "TL"))
            finally:
                g["challenged"] = orig
        else:
            replica = copy.deepcopy(a)
            enrol(w, a, so, ["P"], "T")
            r, s = sign_in(w, gate_view(a, replica), "P", landing=("team", "TL"))
            for p in (s or []):
                p.generation = a.generation   # NewSessionRoot reads the generation on the primary
        out.append((r, use(w, a, s, ("team", "TL")) if s else None))
    c("the enrolment after the gate's read: the sign-in, its next request; the lagging secondary: the same",
      tuple(out), (("full", "revoked"), ("challenge", None)))


@scenario("W2004")
def w2004(c):
    """A sign-out everywhere's token revocation commits with its raise: a thief holding a copy of an enrolled member's
    fresh lineage mints a token while the member signs out everywhere, the mint landing after the sign-out read the
    account and before its raise: the mint; the thief's token after the sign-out; a token the thief minted before."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, sm = sign_in(w, a, "P", "T", landing=("team", "TL"))
    stolen = [q.moved(q.lineage) for q in sm]
    early = pat_mint(w, a, stolen, [], "TL")
    got = {}
    g = globals()
    orig, fired = g["after_loss"], []

    def wrapped(*x, **k):
        r = orig(*x, **k)
        if not fired:
            fired.append(1)
            got["tok"] = pat_mint(w, a, stolen, [], "TL")
        return r
    g["after_loss"] = wrapped
    try:
        sign_out_everywhere(w, a, sm, [])
    finally:
        g["after_loss"] = orig
    tok = got.get("tok")
    c("the mint; the thief's token after the sign-out; the earlier token",
      (tok is not None, pat_use(w, a, tok) if tok else None, pat_use(w, a, early)), (True, "refused", "refused"))


MUTANTS.update({
    "enrolment_trusts_request_standing": "the first enrolment commits on the standing its request's middleware read, "
                                         "an access token that expired while the request was held included",
    "factor_write_trusts_request_standing": "an in-session write (a factor, a batch, a link, a password) commits on "
                                            "the standing its request's middleware read, an access token that "
                                            "expired while the request was held included",
    "removal_trusts_request_standing": "an own removal commits on the standing its request's middleware read, an "
                                       "access token that expired while the request was held included",
    "cross_account_act_ignores_actor_raise": "an act on another account commits on its target's version alone, so an "
                                             "actor's raise never conflicts with it",
    "signin_reads_generation_last": "a sign-in stamps its root with the generation it reads after the gate read the "
                                    "factors, so an act that commits between them leaves it a session at the new "
                                    "generation",
    "gate_reads_lagging_secondary": "a sign-in's gate reads the factors through the URI's read preference, so a "
                                    "lagging secondary hides an enrolment whose raise the primary's generation read "
                                    "already sees",
    "signout_token_pass_before_raise": "a sign-out everywhere revokes the tokens before its raise and runs no pass "
                                       "after it, so a token minted between them survives",
    "signout_keeps_tokens": "a sign-out everywhere revokes no personal access token",
})



@scenario("W2005")
def w2005(c):
    """The caller's new root takes the links its old lineage wrote, as a step-up's new lineage does: an unenrolled
    member links GitHub in its session, then makes its first enrolment from that session; a stolen copy of that
    session's retired refresh token is presented after it (a reuse revocation of the old lineage): the links it
    removes; the GitHub link; the member's new root."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, so = sign_in(w, a, "P", landing=("account",))
    linked = write_in_session(w, a, so, [], "account_security", ("account",), "Lg", "link", provider="github")
    old = so[-1].lineage
    r = enrol(w, a, so, [], "T")
    root = getattr(a, "caller_root", None)
    gone = reuse(w, a, old)
    c("linked; enrolled; the links the reuse removes; the GitHub link; the member's new root",
      (linked, r, gone, "Lg" in a.creds, use(w, a, root, ("account",)) if root else None),
      (True, True, 0, True, "full"))


MUTANTS.update({
    "new_root_keeps_lineage": "the caller's new root keeps its old lineage's id, so a reuse revocation of the old "
                              "lineage ends the new root",
    "new_root_leaves_links": "the caller's new root leaves the links its old lineage wrote on that lineage, so a "
                             "stolen copy of its retired refresh token removes them",
})


@scenario("W2009")
def w2009(c):
    """An act reads its caller's standing again in its transaction, its access token's expiry included: each request
    held past its checks until the access token it carries expires, nothing else moving: an unenrolled member's
    first enrolment; an enrolled member's write of a second TOTP; its removal of its only TOTP; an account with no
    password unlinking one of its two providers; a super-admin's reset of an enrolled member: each act; what it
    would have written or removed."""
    out = []
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", landing=("account",))
    out.append((_held(lambda: enrol(w, a, s, [], "TX"), lambda: expire_access(s)), "TX" in a.creds))
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", "T", landing=("account",))
    out.append((_held(lambda: write_in_session(w, a, s, [], "account_security", ("account",), "T2", "totp"),
                      lambda: expire_access(s)), "T2" in a.creds))
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", "T", landing=("account",))
    out.append((_held(lambda: remove_factor(w, a, s, [], "T"), lambda: expire_access(s)), "T" in a.creds))
    w = world()
    w.step_up_armed = False
    a = Account(["TL"])
    first_sign_in_creates(w, a, "G", "google")
    first_sign_in_creates(w, a, "H", "github")
    _, s = sign_in(w, a, "H", landing=("account",))
    out.append((_held(lambda: unlink(w, a, s, ["H"], "G"), lambda: expire_access(s)), "G" in a.creds))
    w = world()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    sa.role_annotated = True
    v = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts += [sa, v]
    _, s = sign_in(w, sa, "P", "T", landing=("platform",))
    out.append((_held(lambda: admin_reset(w, v, admin=sa, session=s, fresh=()), lambda: expire_access(s)),
                "T" in v.creds))
    c("the enrolment, its factor; the write, its TOTP; the removal, the TOTP; the unlink, Google; the reset, the "
      "member's TOTP", tuple(out),
      (("refused", False), (False, False), (False, True), (False, True), ("refused", True)))


@scenario("W2104")
def w2104(c):
    """The administrator's reset commits on the version its admission read: once mfa-records-armed is read, a stolen
    three-day-old bearer of a super-admin resets an unenrolled account, which asks no platform step-up; its owner
    enrols a TOTP once the reset's admission is judged, before its transaction, the bearer still standing: the
    reset; the TOTP."""
    w = world()
    s = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    s.role_annotated = True
    _, ss = sign_in(w, s, "P", "T", landing=("platform",))
    stolen = [q.moved(q.lineage) for q in ss]
    for q in stolen:
        q.age = 3 * 24 * 60
    v = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(v)
    _, sv = sign_in(w, v, "P", landing=("account",))
    c("the reset; the owner's TOTP after it",
      (admin_reset(w, v, admin=s, session=stolen, fresh=(), between_admission=lambda: enrol(w, v, sv, ["P"], "T")),
       "T" in v.creds), ("conflict", True))


@scenario("W2105")
def w2105(c):
    """A reuse revocation is one transaction that bumps the version: a thief holding a copy of an unenrolled member's
    fresh lineage enrols its own TOTP from it; between the enrolment's read and its commit, the member's client
    presents that lineage's refresh token again, which the store detects as a reuse: the enrolment; the thief's
    factor; the thief's new root."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, sm = sign_in(w, a, "P", landing=("account",))
    stolen = [q.moved(q.lineage) for q in sm]
    a.caller_root = None
    r = enrol(w, a, stolen, [], "TX", between=lambda: reuse(w, a, sm[-1].lineage))
    root = getattr(a, "caller_root", None)
    c("the enrolment; the thief's factor; the thief's new root",
      (r, "TX" in a.creds, use(w, a, root, ("account",)) if root else None), ("conflict", False, None))


MUTANTS.update({
    "reset_trusts_request_standing": "the administrator's reset commits on the standing its actor's request's "
                                     "middleware read, an access token that expired while the request was held "
                                     "included",
    "unlink_trusts_request_standing": "an unlink commits on the standing its request's middleware read, an access "
                                      "token that expired while the request was held included",
    "reuse_unstamped": "a reuse revocation of a lineage writes no standing stamp, so an act that lineage made, its "
                       "transaction overlapping the revocation, commits after it and opens the thief's new root",
})


MUTANTS.update({
    "act_reads_version_after_admission": "an act reads the account's version after its admission was judged, so a raise "
                                         "or an act that commits between them is missed and it commits on checks that "
                                         "no longer hold",
    "unlink_unversioned": "an unlink that changes no protection takes neither the claim nor the account's version, so "
                          "two unlinks sent at once each decide on what the other removes",
    "boot_never_fills_empty_designation": "a boot that finds the account marked with no password designated designates "
                                          "none, even the declared password it finds aligned",
})


@scenario("W2100")
def w2100(c):
    """A boot fills an empty designation with the declared password it finds aligned: the declared administrator on
    D, its mailbox's reset to X before mfa-records-armed; the step read, the pod's marking finds no password it may
    designate; a super-admin sets it pending_password_change and the operator's forced rotation sets D; the next
    boot: the pod's designation; the boot's; the operator's enrolment on D."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    w.declared_secret = "D"
    da = bootstrap_create(w, Account(["TL"]))
    email_reset(w, da)
    da.creds["P"].secret = "X"   # the mailbox's own password, before the step: no anchor
    arm(w, "records")
    blind = getattr(da, "reset_pw_version", None)
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    sa.role_annotated = True
    w.accounts.append(sa)
    _, ss = sign_in(w, sa, "P", "T", landing=("platform",))
    admin_set_status(w, sa, ss, ["T"], da, "pending_password_change")
    forced_rotation(w, da)
    da.creds["P"].secret = "D"   # the operator rotates to the declared password
    bootstrap_admin(w, da, installs=False)
    _, s = sign_in(w, da, "P", landing=("platform",))
    c("the pod's designation; the boot's; the operator's enrolment on D",
      (blind, getattr(da, "reset_pw_version", None) == da.creds["P"].version, bool(s) and enrol(w, da, s, ["P"], "TD")),
      (None, True, True))


@scenario("W2101")
def w2101(c):
    """Two unlinks sent at once are decided one after the other: before mfa-step-up-armed, an account with no
    password signing in through Google and GitHub, nothing protecting it; it unlinks Google in a session GitHub
    opened, and between that unlink's read and its commit, GitHub in a session Google opened: the Google unlink; the
    GitHub one; Google kept; a sign-in through Google."""
    w = world()
    w.step_up_armed = False
    a = Account(["TL"])
    first_sign_in_creates(w, a, "G", "google")
    first_sign_in_creates(w, a, "H", "github")
    _, sg = sign_in(w, a, "G", landing=("account",))
    _, sh = sign_in(w, a, "H", landing=("account",))
    got = {}

    def other():
        got["H"] = unlink(w, a, sg, ["G"], "H")
    r = unlink(w, a, sh, ["H"], "G", between=other)
    out = sign_in(w, a, "G", landing=("account",))[0] if "G" in a.creds else None
    c("the Google unlink; the GitHub one; Google kept; a sign-in through Google",
      (r, got.get("H"), "G" in a.creds, out), ("conflict", True, True, "full"))


@scenario("W2102")
def w2102(c):
    """A sign-out everywhere that commits after a first enrolment's admission and before its transaction leaves it
    nothing to commit, its standing read again: a thief holding a copy of an unenrolled member's fresh lineage enrols its own TOTP from it; the member
    signs out everywhere once the enrolment's step-up is judged: the enrolment; the thief's factor; the thief's new
    root."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, sm = sign_in(w, a, "P", landing=("account",))
    stolen = [q.moved(q.lineage) for q in sm]
    r = enrol(w, a, stolen, [], "TX", between_admission=lambda: sign_out_everywhere(w, a, sm, []))
    root = getattr(a, "caller_root", None)
    c("the enrolment; the thief's factor; the thief's new root",
      (r, "TX" in a.creds, use(w, a, root, ("account",)) if root else None), ("refused", False, None))


@scenario("W2103")
def w2103(c):
    """An administrator's reset that commits after a first enrolment's admission and before its transaction leaves
    it nothing to commit, its standing read again: W1500's thief, the reset committing once the thief's enrolment's step-up is judged: the reset; the
    enrolment; the planted factor; marked; the thief's new root."""
    w = world()
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    sa.role_annotated = True
    v = Account(["TL"]).add(Cred("P", "password"))
    w.accounts += [sa, v]
    _, st = sign_in(w, v, "P", landing=("account",))
    _, s = sign_in(w, sa, "P", "T", landing=("platform",))
    got = {}

    def reset():
        got["reset"] = admin_reset(w, v, admin=sa, session=s, fresh=["T"])
    r = enrol(w, v, st, ["P"], "TT", between_admission=reset)
    root = getattr(v, "caller_root", None)
    c("the reset; the enrolment; the planted factor; marked; the thief's new root",
      (got.get("reset"), r, "TT" in v.creds, v.reset_marker, use(w, v, root, ("account",)) if root else None),
      (True, "refused", False, True, None))


# ---------------------------------------------------------------- round 31 (D31)

def _sa_bearer(w):
    """A super-admin signed in at the platform on its password and TOTP, and a thief's copy of that fresh lineage."""
    sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    sa.role_annotated = True
    w.accounts.append(sa)
    _, ss = sign_in(w, sa, "P", "T", landing=("platform",))
    return sa, ss, [q.moved(q.lineage) for q in ss]


def _plain(w, teams=("TL",), super_admin=False):
    a = Account(list(teams), super_admin=super_admin).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    if super_admin:
        a.role_annotated = True
    w.accounts.append(a)
    return a


@scenario("W2200")
def w2200(c):
    """A write a category gates reads its actor's standing again at the write, as a credential act does: a thief
    holding a copy of a super-admin's fresh platform lineage holds, past its checks, (a) a per-user exemption for its
    own account, (b) the removal of the platform's super_admin requirement, (c) lifting the credentials category's
    maximum age, (d) naming the symmetric class broken, (e) the erasure of another super-admin, (f) the deletion of org
    X; the super-admin signs out everywhere while each is held: each act; its effect."""
    out = []
    w = world()
    sa, ss, st = _sa_bearer(w)
    th = _plain(w)
    out.append((_held(lambda: grant_exemption(w, sa, st, [], th), lambda: sign_out_everywhere(w, sa, ss, [])),
                th.exempt))
    w = world()
    sa, ss, st = _sa_bearer(w)
    out.append((_held(lambda: platform_policy_edit(w, sa, st, [], "super_admin_req", None),
                      lambda: sign_out_everywhere(w, sa, ss, [])), w.super_admin_req is not None))
    w = world()
    sa, ss, st = _sa_bearer(w)
    before = w.max_age["credentials"]
    out.append((_held(lambda: platform_policy_set(w, sa, st, [], "max_age", ("credentials", None)),
                      lambda: sign_out_everywhere(w, sa, ss, [])), w.max_age["credentials"] == before))
    w = world()
    sa, ss, st = _sa_bearer(w)
    out.append((_held(lambda: name_broken(w, sa, st, [], "symmetric"), lambda: sign_out_everywhere(w, sa, ss, [])),
                w.withdrawn.get("symmetric")))
    w = world()
    sa, ss, st = _sa_bearer(w)
    other = _plain(w, super_admin=True)
    other.role_annotated = True
    out.append((_held(lambda: erase_account(w, sa, st, [], other), lambda: sign_out_everywhere(w, sa, ss, [])),
                other.status))
    w = world()
    sa, ss, st = _sa_bearer(w)
    out.append((_held(lambda: delete_org(w, sa, st, [], "X"), lambda: sign_out_everywhere(w, sa, ss, [])),
                "X" in w.pending_deletion))
    c("the exemption, the thief exempt; the requirement removed, still set; the maximum age lifted, unchanged; the "
      "class named broken, withdrawn; the erasure, the other's status; the org's deletion, pending",
      tuple(out), ((False, False), (False, True), (False, True), (False, None), ("refused", "active"), (False, False)))


@scenario("W2201")
def w2201(c):
    """The same for an org owner's acts: a thief holding a copy of org X's owner's fresh lineage holds, past its
    checks, (a) its own account's promotion to owner, (b) an invitation of its address as admin, (c) turning unflagged
    q's flag on, (d) turning p's flag off; the owner signs out everywhere while each is held: each act; its effect."""
    out = []

    def owner():
        w = world()
        o = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
        w.accounts.append(o)
        _, so = sign_in(w, o, "P", "T")
        return w, o, so, [q.moved(q.lineage) for q in so]
    w, o, so, st = owner()
    th = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(th)
    out.append((_held(lambda: role_change(w, o, st, [], ("team", "TX"), th, role="owner"),
                      lambda: sign_out_everywhere(w, o, so, [])), th.roles.get("X")))
    w, o, so, st = owner()
    inv = Account([]).add(Cred("P", "password"))
    out.append((_held(lambda: invite(w, o, st, [], ("team", "TX"), inv, role="admin"),
                      lambda: sign_out_everywhere(w, o, so, [])), inv.roles.get("X")))
    w, o, so, st = owner()
    out.append((_held(lambda: set_flag(w, o, st, [], "q", True), lambda: sign_out_everywhere(w, o, so, [])),
                w.providers["q"].flagged))
    w, o, so, st = owner()
    out.append((_held(lambda: set_flag(w, o, st, [], "p", False), lambda: sign_out_everywhere(w, o, so, [])),
                w.providers["p"].flagged))
    c("the promotion, the thief's role; the invitation, its role; q's flag on, q flagged; p's flag off, p flagged",
      tuple(out), ((False, None), (False, None), (False, False), (False, True)))


@scenario("W2202")
def w2202(c):
    """The acts section 8 lists beside the five the model encoded read their caller's standing again: a thief holding
    a copy of a fresh lineage holds, past its checks, (a) a token's mint, its owner signing out everywhere; (b) a
    token's mint, its owner making its first enrolment from another session; (c) a token's regeneration, its owner
    signing out everywhere; (d) a super-admin's grant of the platform role to the thief's own account, (e) its
    disable of another super-admin, (f) its change of that one's address, the super-admin signing out everywhere:
    each act; its effect."""
    out = []
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, sm = sign_in(w, a, "P", "T", landing=("team", "TL"))
    st = [q.moved(q.lineage) for q in sm]
    tok = _held(lambda: pat_mint(w, a, st, [], "TL"), lambda: sign_out_everywhere(w, a, sm, []))
    out.append((tok is not None, pat_use(w, a, tok) if tok else None))
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, sm = sign_in(w, a, "P", landing=("team", "TL"))
    st = [q.moved(q.lineage) for q in sm]
    _, so = sign_in(w, a, "P", landing=("account",))
    tok = _held(lambda: pat_mint(w, a, st, [], "TL"), lambda: enrol(w, a, so, ["P"], "T"))
    out.append((tok is not None, pat_use(w, a, tok) if tok else None))
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, sm = sign_in(w, a, "P", "T", landing=("team", "TL"))
    old = pat_mint(w, a, sm, [], "TL")
    st = [q.moved(q.lineage) for q in sm]
    new = _held(lambda: pat_regenerate(w, a, st, [], old), lambda: sign_out_everywhere(w, a, sm, []))
    out.append((new is not None, pat_use(w, a, new) if new else None))
    w = world()
    sa, ss, st = _sa_bearer(w)
    th = _plain(w)
    out.append((_held(lambda: grant_platform_role(w, sa, st, [], th), lambda: sign_out_everywhere(w, sa, ss, [])),
                th.super_admin))
    w = world()
    sa, ss, st = _sa_bearer(w)
    v = _plain(w, super_admin=True)
    v.role_annotated = True
    out.append((_held(lambda: admin_set_status(w, sa, st, [], v, "disabled"),
                      lambda: sign_out_everywhere(w, sa, ss, [])), v.status))
    w = world()
    sa, ss, st = _sa_bearer(w)
    v = _plain(w, super_admin=True)
    v.role_annotated = True
    out.append((_held(lambda: admin_change_address(w, sa, st, [], v, "thief@example.com"),
                      lambda: sign_out_everywhere(w, sa, ss, [])), getattr(v, "address", None)))
    c("the mint past a sign-out, its use; past the first enrolment, its use; the regeneration, its use; the role "
      "grant, the thief's role; the disable, the status; the address change, the address", tuple(out),
      ((False, None), (False, None), (False, None), ("refused", False), ("refused", "active"), ("refused", None)))


@scenario("W2203")
def w2203(c):
    """CheckStanding's status and the administrator's disable, each alone: (a) a thief holding a copy of an
    unenrolled member's fresh lineage holds its first enrolment past its checks while an administrator erases the
    member: the enrolment, the thief's factor; (b) an administrator disables an enrolled member while a thief holds a
    copy of its session and a token minted from it: the thief's session, the token, after the disable; (c) a thief's
    mint held past an administrator's erasure of the member, the status read again alone guarding it: a token."""
    out = []
    w = world()
    sa, ss, _ = _sa_bearer(w)
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, sm = sign_in(w, a, "P", landing=("account",))
    st = [q.moved(q.lineage) for q in sm]
    r = _held(lambda: enrol(w, a, st, [], "TX"), lambda: erase_account(w, sa, ss, ["T"], a))
    out.append((r, "TX" in a.creds))
    w = world()
    sa, ss, _ = _sa_bearer(w)
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, sm = sign_in(w, a, "P", "T", landing=("team", "TL"))
    st = [q.moved(q.lineage) for q in sm]
    tok = pat_mint(w, a, st, [], "TL")
    admin_set_status(w, sa, ss, ["T"], a, "disabled")
    out.append((use(w, a, st, ("team", "TL")), pat_use(w, a, tok)))
    w = world()
    sa, ss, _ = _sa_bearer(w)
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, sm = sign_in(w, a, "P", "T", landing=("team", "TL"))
    st = [q.moved(q.lineage) for q in sm]
    out.append(_held(lambda: pat_mint(w, a, st, [], "TL"), lambda: erase_account(w, sa, ss, ["T"], a)) is not None)
    c("the enrolment past the erasure, the thief's factor; after the disable, the thief's session, its token; a "
      "mint past the erasure, which no version guards: a token", tuple(out),
      (("refused", False), ("revoked", "refused"), False))


@scenario("W2204")
def w2204(c):
    """A raise outside an act commits whatever version it read, so a session that loops acts on the account starves
    neither: an attacker holding member M's password and a TOTP it planted, signed in on them, regenerates M's
    recovery codes between the read and the commit of (a) M's sign-out everywhere from M's own session, (b) an
    administrator's disable of M: each raise; the attacker's session after it; then, after (b), the administrator's
    reset of M while it is disabled: the reset; the planted TOTP; M's status, still disabled."""
    out = []
    for how in ("signout", "disable"):
        w = world()
        sa, ss, _ = _sa_bearer(w)
        m = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                                Cred("TX", "totp", cls="symmetric"))
        w.accounts.append(m)
        _, sx = sign_in(w, m, "P", "TX", landing=("account",))
        _, so = sign_in(w, m, "P", "T", landing=("account",))

        def loop():
            write_in_session(w, m, sx, [], "account_security", ("account",), "RBx", "recovery")
        if how == "signout":
            r = sign_out_everywhere(w, m, so, [], between=loop)
            out.append((r, use(w, m, sx, ("account",))))
        else:
            r = admin_set_status(w, sa, ss, ["T"], m, "disabled", between=loop)
            out.append((r, use(w, m, sx, ("account",)), admin_reset(w, m, admin=sa, session=ss, fresh=["T"]),
                        "TX" in m.creds, m.status))
    c("the owner's sign-out, the attacker's session; the disable, the attacker's session, the reset, the planted "
      "TOTP, the status after the reset", tuple(out), ((True, "revoked"), (True, "revoked", True, False, "disabled")))


@scenario("W2205")
def w2205(c):
    """Slice P's grant-revocation-pending marker: the declared administrator on D, before mfa-records-armed; its
    mailbox's thief resets it to X and signs in; a slice-P boot installs D under GrantUnderRevocation, the thief
    signing in on X again between its pass before and its write, and dies before its pass after; the next boot runs
    slice 1 and finds D aligned: the thief's session after it; a token it mints then; the marker."""
    w = world()
    w.records_armed, w.armed, w.step_up_armed = False, False, False
    w.apply_records = set()
    w.declared_secret = "D"
    da = bootstrap_create(w, Account(["TL"]))
    email_reset(w, da)
    da.creds["P"].secret = "X"   # the mailbox's thief's own password, before the step: no anchor
    sign_in(w, da, "P", landing=("team", "TL"))
    got = {}

    def races():
        got["s"] = sign_in(w, da, "P", landing=("team", "TL"))[1]

    def install():
        set_password(da, set(), "bootstrap reconcile", secret="D")
        da.bootstrap_pw_version = da.creds["P"].version
    slice_p_grant(w, da, install, between=races)
    bootstrap_reconcile(w, da)
    s = got.get("s")
    c("the thief's session; a token it mints; the marker",
      (use(w, da, s, ("team", "TL")) if s else None, (pat_mint(w, da, s, [], "TL") if s else None) is not None,
       getattr(da, "grant_revocation_pending", False)),
      ("revoked", False, False))


@scenario("W2206")
def w2206(c):
    """A lineage a revocation ended meets no step-up, the step-up's own guard alone: an enrolled member signs in,
    then signs out everywhere; its old session asks an account_security step-up with a fresh TOTP, and a super-admin's
    old session, after its own sign-out everywhere, a platform one: each met."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", "T", landing=("account",))
    sign_out_everywhere(w, a, s, [])
    sa, ss, _ = _sa_bearer(w)
    sign_out_everywhere(w, sa, ss, [])
    c("the member's step-up; the super-admin's",
      (step_up(w, a, s, ["T"], "account_security", ("account",))[0],
       step_up(w, sa, ss, ["T"], "platform", ("platform",))[0]), (False, False))


@scenario("W2207")
def w2207(c):
    """CheckStanding's and identityFromPAT's reads are on the primary, as the sign-in's gate reads are: a thief
    holding a copy of an unenrolled member's session and a token minted from it; the member's first enrolment commits
    on the primary while a lagging secondary still holds the account as before: the thief's next request; the token's
    use."""
    import copy
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, sm = sign_in(w, a, "P", landing=("team", "TL"))
    st = [q.moved(q.lineage) for q in sm]
    tok = pat_mint(w, a, st, [], "TL")
    replica = copy.deepcopy(a)
    _, so = sign_in(w, a, "P", landing=("account",))
    enrol(w, a, so, ["P"], "T")
    c("the thief's next request; the token's use",
      (use(w, standing_view(a, replica), st, ("team", "TL")), pat_use(w, standing_view(a, replica), tok)),
      ("revoked", "refused"))


@scenario("W2208")
def w2208(c):
    """A step-up revokes the lineage it replaces, every copy of its bearer with it: an enrolled member signs in and a
    thief copies its bearer; the member steps up with a fresh TOTP: the thief's copy's next request; its write of a
    TOTP; the member's own next request."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", "T", landing=("account",))
    st = [q.moved(q.lineage) for q in s]
    step_up(w, a, s, ["T"], "account_security", ("account",))
    c("the copy's request; its TOTP write; the member's request",
      (use(w, a, st, ("account",)), write_in_session(w, a, st, [], "account_security", ("account",), "TX", "totp"),
       use(w, a, s, ("account",))), ("revoked", False, "full"))


MUTANTS.update({
    "exemption_trusts_request_standing": "a per-user exemption commits on the standing its request's middleware "
                                         "read, its actor signed out everywhere meanwhile",
    "policy_edit_trusts_request_standing": "a platform policy edit (a requirement removed, a maximum age lifted, a "
                                           "class named broken) commits on the standing its request's middleware "
                                           "read",
    "widening_trusts_request_standing": "a provider's widening (its flag turned on, its issuer family set) commits "
                                        "on the standing its request's middleware read",
    "provider_config_trusts_request_standing": "a provider's flag-off, re-point or deletion commits on the standing "
                                               "its request's middleware read",
    "members_act_trusts_request_standing": "a role change or an invitation commits on the standing its request's "
                                           "middleware read, its granter signed out everywhere meanwhile",
    "erasure_trusts_request_standing": "an administrator's erasure commits on the standing its request's middleware "
                                       "read",
    "org_deletion_trusts_request_standing": "an org's deletion commits on the standing its request's middleware read",
    "mint_trusts_request_standing": "a token's mint, regeneration or re-enabling commits on the standing its "
                                    "request's middleware read, its caller's lineage ended meanwhile",
    "role_grant_trusts_request_standing": "granting or revoking the platform role commits on the standing its "
                                          "actor's request's middleware read",
    "status_change_trusts_request_standing": "an administrator's status change commits on the standing its actor's "
                                             "request's middleware read",
    "address_change_trusts_request_standing": "an administrator's address change commits on the standing its "
                                              "actor's request's middleware read",
    "standing_ignores_status": "an act's transaction reads its caller's lineage and generation again, not its "
                               "account's status, so an erasure committed meanwhile refuses nothing",
    "disable_raises_nothing": "an administrator's disable sets the status alone: no raise, no stamp, no token floor",
    "raise_refused_on_moved_version": "a raise outside an act (a sign-out everywhere, an administrator's disable) "
                                      "commits only on the version it read, so a session that loops acts on the "
                                      "account starves it",
    "reset_reenables_disabled": "the administrator's reset of a disabled account sets it pending_password_change, "
                                "re-enabling it before the administrator does",
    "pending_marker_ignored": "a slice-1 boot that finds slice P's grant-revocation-pending marker set and the "
                              "declared password aligned ends nothing",
    "standing_reads_lagging_secondary": "CheckStanding and identityFromPAT read the account, the lineage and the "
                                        "token through the URI's read preference",
    "stepup_keeps_old_lineage": "a step-up opens a new lineage and leaves the one it replaces standing, every copy "
                                "of its bearer with it",
    "stepup_bumps_version": "a step-up bumps the account's credential version (section 8's current text), so a "
                            "session that steps up in a loop starves the owner's acts; W1004's enrolment conflicts",
    "mint_bumps_version": "a token's mint bumps the account's credential version (section 8's current text), so a "
                          "session that mints in a loop starves the owner's acts; W1004's enrolment conflicts",
})


# ---------------------------------------------------------------- round 31

@scenario("W2300")
def w2300(c):
    """Every act of the administrator on another account reads its actor's standing again and commits on its actor's
    version, as the reset does (W2002): a thief holding a copy of a super-admin's fresh platform lineage; the
    super-admin signs out everywhere while each request is held past its checks: granting the thief's own account the
    platform role; revoking another super-admin's role; disabling it; re-enabling one disabled; moving its address;
    erasing it. In another run, the sign-out between the grant's read and its commit; in a third, the target's own
    email reset between an address change's read and its commit: each act; what it wrote."""
    def world_of():
        w = world()
        sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
        sa.role_annotated = True
        x = Account(["TL"]).add(Cred("P", "password"))
        v = Account(["TL"], super_admin=True).add(Cred("P", "password"))
        v.role_annotated, v.address = True, "v@example.com"
        w.accounts += [sa, x, v]
        _, ss = sign_in(w, sa, "P", "T", landing=("platform",))
        return w, sa, x, v, ss, [q.moved(q.lineage) for q in ss]
    out = []
    for act in ("grant", "revoke", "disable", "enable", "address", "erase"):
        w, sa, x, v, ss, stolen = world_of()
        if act == "enable":
            v.status = "disabled"
        before = (x.super_admin, v.super_admin, v.status, v.address)
        call = {"grant": lambda: grant_platform_role(w, sa, stolen, [], x),
                "revoke": lambda: revoke_platform_role(w, sa, stolen, [], v),
                "disable": lambda: admin_set_status(w, sa, stolen, [], v, "disabled"),
                "enable": lambda: admin_set_status(w, sa, stolen, [], v, "active"),
                "address": lambda: admin_change_address(w, sa, stolen, [], v, "evil@example.com"),
                "erase": lambda: erase_account(w, sa, stolen, [], v)}[act]
        r = _held(call, lambda: sign_out_everywhere(w, sa, ss, []))
        out.append((r, (x.super_admin, v.super_admin, v.status, v.address) == before))
    w, sa, x, v, ss, stolen = world_of()
    r = grant_platform_role(w, sa, stolen, [], x, between=lambda: sign_out_everywhere(w, sa, ss, []))
    out.append((r, not x.super_admin))
    w, sa, x, v, ss, stolen = world_of()
    r = admin_change_address(w, sa, ss, ["T"], v, "new@example.com", between=lambda: email_reset(w, v))
    out.append((r, v.address == "v@example.com"))
    c("held: the grant, the role revocation, the disable, the re-enable, the address change, the erasure, each and "
      "nothing written; between the grant's read and its commit: the grant, nothing written; the target's email "
      "reset between an address change's read and its commit: the change, nothing written", tuple(out),
      tuple([("refused", True)] * 6 + [("conflict", True)] * 2))


@scenario("W2301")
def w2301(c):
    """A lineage revocation in a request of its own ends an act a copy of that lineage holds: a thief holding a copy of
    an unenrolled member's fresh lineage holds its first enrolment's request past its checks while the member signs
    that session out; in another run, the member signs that session out between the enrolment's read and its
    commit: each enrolment; the thief's factor; the thief's new root. Then a thief's mint held while the member signs
    that session out: a token."""
    out = []
    for when in ("held", "in_txn"):
        w = world()
        a = Account(["TL"]).add(Cred("P", "password"))
        w.accounts.append(a)
        _, sm = sign_in(w, a, "P", landing=("account",))
        stolen = [q.moved(q.lineage) for q in sm]
        a.caller_root = None
        if when == "held":
            r = _held(lambda: enrol(w, a, stolen, [], "TX"), lambda: revoke_lineage_of(w, a, sm))
        else:
            r = enrol(w, a, stolen, [], "TX", between=lambda: revoke_lineage_of(w, a, sm))
        root = getattr(a, "caller_root", None)
        out.append((r, "TX" in a.creds, use(w, a, root, ("account",)) if root else None))
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, sm = sign_in(w, a, "P", landing=("team", "TL"))
    stolen = [q.moved(q.lineage) for q in sm]
    out.append(_held(lambda: pat_mint(w, a, stolen, [], "TL"), lambda: revoke_lineage_of(w, a, sm)) is not None)
    c("held: the enrolment, the thief's factor, its new root; between its read and its commit: the same; a mint "
      "held while that session is signed out, which no version guards: a token",
      tuple(out), (("refused", False, None), ("conflict", False, None), False))


@scenario("W2302")
def w2302(c):
    """An act on a provider reads its actor's standing again in the transaction of its provider write: W261's world, a
    thief holding a copy of the super-admin's fresh lineage turns p off, the super-admin signing out everywhere
    between the request's checks and its write; in another run, re-points p, the sign-out landing once its step-up is
    judged: each act; p flagged; the member protected."""
    out = []
    for act in ("flag_off", "repoint"):
        w = world()
        w.orgs["X"].req = None
        v = Account(["TL"])
        register(w, v)
        w.accounts.append(v)
        _, s = sign_in(w, v, "P", landing=("account",))
        write_in_session(w, v, s, ["P"], "account_security", ("account",), "L", "link", provider="p")
        u = Account(["TX"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
        u.role_annotated = True
        w.accounts.append(u)
        _, su = sign_in(w, u, "P", "T")
        stolen = [q.moved(q.lineage) for q in su]
        if act == "flag_off":
            ticket = flag_off_begin(w, u, stolen, ["T"], "p")
            sign_out_everywhere(w, u, su, [])
            r = flag_off_commit(w, u, ticket)
        else:
            r = _held(lambda: edit_provider(w, u, stolen, ["T"], "p", issuer="https://evil.example"),
                      lambda: sign_out_everywhere(w, u, su, []))
        out.append((r, w.providers["p"].flagged, protected(w, v)))
    c("the flag-off, p flagged, the member protected; the re-point, the same", tuple(out),
      ((False, True, True), (False, True, True)))


@scenario("W2209")
def w2209(c):
    """An act on another account reads its actor's standing again, its access token's expiry included, the actor's
    version not moving: each request of a super-admin held past its checks until its access token expires: granting
    the platform role to an account; revoking another super-admin's role; disabling it; moving its address; erasing
    it: each act; what it would have written."""
    out = []
    for act in ("grant", "revoke", "disable", "address", "erase"):
        w = world()
        sa = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
        sa.role_annotated = True
        x = Account(["TL"]).add(Cred("P", "password"))
        v = Account(["TL"], super_admin=True).add(Cred("P", "password"))
        v.role_annotated, v.address = True, "v@example.com"
        w.accounts += [sa, x, v]
        _, ss = sign_in(w, sa, "P", "T", landing=("platform",))
        before = (x.super_admin, v.super_admin, v.status, v.address)
        call = {"grant": lambda: grant_platform_role(w, sa, ss, [], x),
                "revoke": lambda: revoke_platform_role(w, sa, ss, [], v),
                "disable": lambda: admin_set_status(w, sa, ss, [], v, "disabled"),
                "address": lambda: admin_change_address(w, sa, ss, [], v, "evil@example.com"),
                "erase": lambda: erase_account(w, sa, ss, [], v)}[act]
        r = _held(call, lambda: expire_access(ss))
        out.append((r, (x.super_admin, v.super_admin, v.status, v.address) == before))
    c("the grant, the role revocation, the disable, the address change, the erasure: each, and nothing written",
      tuple(out), tuple([("refused", True)] * 5))


MUTANTS.update({
    "admin_act_ignores_actor_raise": "an act of the administrator on another account but the reset commits on its "
                                     "target's version alone, so its actor's raise never conflicts with it",
    "admin_act_ignores_target_version": "an act of the administrator on another account but the reset commits over "
                                        "an act of its target that committed since its read",
    "lineage_retirement_keeps_standing": "signing a session out leaves its lineage standing for an act a copy of "
                                         "it holds",
    "lineage_retirement_unstamped": "signing a session out writes no standing stamp, so an act a copy of that "
                                    "lineage holds, its transaction overlapping it, commits after it",
})


# ---------------------------------------------------------------- round 32

def _snap(w, acct):
    """What a failover to a member that lacks a commit restores: the account's row and records as they were before it,
    its tokens' rows in place."""
    import copy
    state = {k: copy.deepcopy(v) for k, v in acct.__dict__.items() if not k.startswith("_") and k != "tokens"}
    rows = [(t, dict(t.__dict__)) for t in acct.tokens]
    return state, rows, set(w.retired_by_step_up)


def _restore(w, acct, snap):
    state, rows, retired = snap
    for k in [k for k in acct.__dict__ if not k.startswith("_")]:
        del acct.__dict__[k]
    acct.__dict__.update(state)
    acct.tokens = [t for t, _ in rows]
    for t, d in rows:
        t.__dict__.clear()
        t.__dict__.update(d)
    w.retired_by_step_up = retired


def durable_act(w, acct, fn, secret=None, binding=None):
    """Section 8 (Stores): an act commits with write concern majority within its bound. With no data-bearing majority
    (w.majority_down) the primary applies it unacknowledged: the act answers credential_not_durable naming its id,
    and shows no one-time secret its first answer alone may show. Returns (answer, act id, what it shows)."""
    snap = _snap(w, acct)
    pw_before = getattr(acct.creds.get("P"), "version", None)
    r = fn()
    if r is not True:
        return r, None, None
    act_id = next_id()
    acct.act_pw = dict(getattr(acct, "act_pw", {}),
                       **{str(act_id): getattr(acct.creds.get("P"), "version", None) != pw_before})
    acct.act_ids = getattr(acct, "act_ids", frozenset()) | {act_id}   # written with the version it bumps
    w.act_index = dict(getattr(w, "act_index", {}), **{str(act_id): acct})   # R34: one unique index across accounts
    acct.act_bindings = dict(getattr(acct, "act_bindings", {}), **{str(act_id): binding})   # R33: what it is bound to
    if getattr(w, "majority_down", False):
        w.unacked = getattr(w, "unacked", []) + [(acct, snap, act_id)]
        return "not_durable", act_id, (secret if "not_durable_shows_secret" in MUT else None)
    return True, act_id, secret


def retry_act(w, acct, act_id, binding=None):
    """R32 (section 8, Stores): the retry presents the act's id and reads the account first: done only once a majority
    acknowledged the commit that wrote it; while the primary alone holds it, credential_not_durable again; absent, the
    act is made again."""
    owner = getattr(w, "act_index", {}).get(str(act_id))
    if owner is not None and owner is not acct and "act_id_keyed_per_account" not in MUT:
        return "mismatch"   # R34: an id another account's act drew, its record found by the id alone
    if act_id not in getattr(acct, "act_ids", frozenset()):
        return "absent"
    bound = getattr(acct, "act_bindings", {}).get(str(act_id))
    if binding is not None and bound is not None and binding != bound and "retry_ignores_binding" not in MUT:
        return "mismatch"   # R33: 422 idempotency_key_mismatch -- another account, actor, kind or input
    presented = getattr(binding, "presented", None)
    if (presented is None and "retry_requires_presented_password" in MUT
            and getattr(acct, "act_pw", {}).get(str(act_id))):
        return "mismatch"   # the mutant: section 8's literal text, an act that wrote a password whose retry presents none
    if (presented is not None and "retry_blind_to_password" not in MUT
            and getattr(acct.creds.get("P"), "secret", None) != presented):
        return "mismatch"   # R34: the password the digest leaves out, verified under Argon2id against the stored hash
    if (any(a is acct and i == act_id for a, _, i in getattr(w, "unacked", []))
            and "retry_done_on_local_read" not in MUT):
        return "not_durable"
    return "done"


def durable_removal(w, acct, fn, redo, kind="removal"):
    """R32 (section 8, Stores): a write that only removes access -- a raise outside an act, a token's revocation, a
    member's removal, an invitation's withdrawal -- answers done once the primary applied it and says whether a
    majority acknowledged it; one no majority acknowledged is logged at error outside the database with its account
    and kind, and counted (R34), and the operator's replay once the set is restored makes it again (redo). R34 (Jo,
    option A): nothing holds it outside the database; a failover to the member that lacks it rolls it back until that
    replay, the residual the record names."""
    snap = _snap(w, acct)
    r = fn()
    if r is not True:
        return r
    if getattr(w, "majority_down", False):
        w.unacked = getattr(w, "unacked", []) + [(acct, snap, None)]
        if "unacked_removal_unlogged" not in MUT:   # outside the database: a failover keeps it
            w.removal_log = getattr(w, "removal_log", []) + [{"account": acct, "kind": kind, "redo": redo}]
        if "unacked_removal_uncounted" not in MUT:
            w.removals_not_durable = getattr(w, "removals_not_durable", 0) + 1   # R34: the metric
        return "done", False
    return "done", True


def failover(w):
    """A failover to the member that was down: every commit no majority acknowledged rolls back, newest first."""
    for acct, snap, _ in reversed(getattr(w, "unacked", [])):
        _restore(w, acct, snap)
    w.unacked = []


def set_whole(w):
    """The member is back: a majority acknowledges what the primary holds."""
    w.majority_down, w.unacked = False, []


def operator_restore(w):
    """R32 (cloud-admin-guide): once the set is whole, the operator makes every logged access removal again."""
    for entry in getattr(w, "removal_log", []):
        entry["redo"]()
    w.removal_log = []


def end_sessions(w, acct):
    """What a sign-out everywhere ends, made again by the operator: every session of the account, its tokens floored,
    the pending invitations a session created."""
    acct.generation += 1
    bump_stamp(acct)
    acct.revoked_before = next_id()
    if getattr(acct, "pending_invites", None):
        acct.pending_invites = []
    return True


def revoke_token(w, acct, tok):
    """Revoking a token, an access removal that carries no category (section 3): its row's revocation. R35: a
    revocation of a revoked token writes nothing; a revocation of a disabled one revokes it, a revocation being final
    (section 7) where a disabling is lifted by a re-enabling."""
    if getattr(tok, "revoked", False) and "token_reremoval_writes" not in MUT:
        return True   # R35: a raise whose object has already ended writes nothing
    if not getattr(tok, "enabled", True) and "revoke_disabled_noop" in MUT:
        return True   # the mutant: section 8's "a revocation ... of a token already ... disabled writes nothing"
    tok.revoked = True
    tok.row_writes = getattr(tok, "row_writes", 0) + 1   # its revoked_at, a write on its row
    return True


def disable_token(w, acct, tok):
    """R35: disabling a token, an access removal that carries no category (section 3): its row's disabling, which a
    re-enabling lifts (section 7); a disabling of a token already disabled or revoked writes nothing."""
    if (getattr(tok, "revoked", False) or not getattr(tok, "enabled", True)) and "token_reremoval_writes" not in MUT:
        return True   # R35: a raise whose object has already ended writes nothing
    tok.enabled = False
    tok.row_writes = getattr(tok, "row_writes", 0) + 1   # its disabled_at, a write on its row
    return True


def flow_start(w, acct, session, fresh, team):
    """R32: a flow a gated request starts and a callback completes -- a forge connection's connect or
    re-authorisation, a GitHub App's installation or manifest: a credentials step-up on the team; its pending state
    records the lineage that started it, as the SSO link's started identity does."""
    if not step_up(w, acct, session, fresh, "credentials", ("team", team))[0]:
        return None
    if "flow_state_drops_lineage" in MUT:
        recorded = None
    elif "flow_state_by_reference" in MUT:
        recorded = session   # the mutant: the starter's own client, which a step-up of its own moves along
    else:
        recorded = [q.moved(q.lineage) for q in session]   # R33: the lineage and generation, by value (Valkey)
    return {"acct": acct, "team": team, "session": recorded,
            "stamp": getattr(acct, "standing_stamp", 0),   # R32: the starter's standing stamp, read at its start
            "grant": getattr(acct, "grant_stamps", {}).get(org_of(w, ("team", team)), 0),   # R35: its grant there
            "authority": getattr(acct, "authority_stamp", 0),   # R35: its status and platform role
            "by_token": token_of(session) is not None}


def _flow_lineage(w, pending):
    """R33: the lineage a flow's state recorded, judged as recorded: a step-up that replaced it -- its own starter's
    included -- refuses the flow, for a stolen copy shares that lineage and a successor cannot tell the starter's
    client from the copy (the mutant follows the successor)."""
    session = pending["session"]
    if session and "flow_follows_step_up" in MUT:
        succ, lin = getattr(w, "step_up_successor", {}), session[-1].lineage
        while str(lin) in succ:
            lin = succ[str(lin)]
        session = [q.moved(lin) for q in session]
    return session


def flow_callback(w, pending):
    """R32: the callback, a GET with no bearer, writes the stored credential through the standing helper as the lineage
    its state records: a flow whose starter no longer stands writes nothing."""
    if pending is None:
        return False
    if pending.get("by_token") and "token_flow_compares_raise_stamp" not in MUT:
        if (getattr(pending["acct"], "authority_stamp", 0) != pending.get("authority", 0)
                and "callback_ignores_stamp" not in MUT):
            return False   # R35: a token's flow: its owner's status or platform role changed since it started
    elif (getattr(pending["acct"], "standing_stamp", 0) != pending.get("stamp")
            and "callback_ignores_stamp" not in MUT):
        return False   # R32: a standing change since the flow started -- a raise, a status change -- refuses it
    if (getattr(pending["acct"], "grant_stamps", {}).get(org_of(w, ("team", pending["team"])), 0)
            != pending.get("grant", 0) and "callback_ignores_stamp" not in MUT):
        return False   # R35: a role write on its grant in the flow's team or its org since the flow started
    if ("callback_trusts_flow" not in MUT
            and not standing_write(w, pending["acct"], _flow_lineage(w, pending), "flow_callback")):
        return False   # cons's mutant: the callback writes on its state alone
    w.stored_credentials = getattr(w, "stored_credentials", []) + [pending["team"]]
    return True


@scenario("W2401")
def w2401(c):
    """The standing helper reads its actor's standing and authority again and moves no credential version: (a) member
    M's first enrolment while a thief holding a copy of M's lineage invites an account between the enrolment's read
    and its commit; (b) a super-admin's reset of enrolled M, whose password a thief holds with a TOTP it planted, the
    thief's session inviting between the reset's read and its commit; (c) a super-admin's disable of an account while
    a copy of its own lineage moves an ordinary account's address between the disable's read and its commit: each act
    and its effect. Then super-admin S's request held past its checks while super-admin B revokes S's platform role:
    (d) the removal of the super_admin requirement, (e) a per-user exemption, (f) org X's deletion, (g) S's grant of
    the platform role, (h) S's reset of a member: each and its effect. Then S's role revoked between the read and the
    commit of (i) S's grant, (j) S's reset: each and its effect."""
    out = []
    w = world()
    m = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(m)
    _, so = sign_in(w, m, "P", landing=("account",))
    _, sx = sign_in(w, m, "P", landing=("team", "TL"))
    st = [q.moved(q.lineage) for q in sx]
    inv = Account([]).add(Cred("P", "password"))
    r = enrol(w, m, so, ["P"], "T", between=lambda: invite(w, m, st, [], ("team", "TL"), inv))
    out.append((r, "T" in m.creds))
    w = world()
    sa, ss, _ = _sa_bearer(w)
    m = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                            Cred("TX", "totp", cls="symmetric"))
    w.accounts.append(m)
    _, sx = sign_in(w, m, "P", "TX", landing=("team", "TL"))
    inv = Account([]).add(Cred("P", "password"))
    r = admin_reset(w, m, admin=sa, session=ss, fresh=["T"],
                    between=lambda: invite(w, m, sx, [], ("team", "TL"), inv))
    out.append((r, "TX" in m.creds))
    w = world()
    sa, ss, st = _sa_bearer(w)
    t2 = Account(["TL"]).add(Cred("P", "password"))
    d = Account(["TL"]).add(Cred("P", "password"))
    w.accounts += [t2, d]
    r = admin_set_status(w, sa, ss, ["T"], t2, "disabled",
                         between=lambda: admin_change_address(w, sa, st, [], d, "x@example.com"))
    out.append((r, t2.status))

    def two():
        w = world()
        s_ = _plain(w, super_admin=True)
        b = _plain(w, super_admin=True)
        th = _plain(w)
        _, s_s = sign_in(w, s_, "P", "T", landing=("platform",))
        _, s_b = sign_in(w, b, "P", "T", landing=("platform",))
        return w, s_, b, th, [q.moved(q.lineage) for q in s_s], s_b
    w, s_, b, th, st, sb = two()
    r = _held(lambda: platform_policy_edit(w, s_, st, [], "super_admin_req", None),
              lambda: revoke_platform_role(w, b, sb, ["T"], s_))
    out.append((r, w.super_admin_req is not None))
    w, s_, b, th, st, sb = two()
    r = _held(lambda: grant_exemption(w, s_, st, [], th), lambda: revoke_platform_role(w, b, sb, ["T"], s_))
    out.append((r, th.exempt))
    w, s_, b, th, st, sb = two()
    r = _held(lambda: delete_org(w, s_, st, [], "X"), lambda: revoke_platform_role(w, b, sb, ["T"], s_))
    out.append((r, "X" in w.pending_deletion))
    w, s_, b, th, st, sb = two()
    r = _held(lambda: grant_platform_role(w, s_, st, [], th), lambda: revoke_platform_role(w, b, sb, ["T"], s_))
    out.append((r, th.super_admin))
    w, s_, b, th, st, sb = two()
    r = _held(lambda: admin_reset(w, th, admin=s_, session=st, fresh=()),
              lambda: revoke_platform_role(w, b, sb, ["T"], s_))
    out.append((r, "T" in th.creds))
    w, s_, b, th, st, sb = two()
    r = grant_platform_role(w, s_, st, [], th, between=lambda: revoke_platform_role(w, b, sb, ["T"], s_))
    out.append((r, th.super_admin))
    w, s_, b, th, st, sb = two()
    r = admin_reset(w, th, admin=s_, session=st, fresh=(),
                    between=lambda: revoke_platform_role(w, b, sb, ["T"], s_))
    out.append((r, "T" in th.creds))
    c("the enrolment, the factor; the reset, the planted TOTP; the disable, the status; held past S's role "
      "revocation: the requirement's removal, the requirement still set; the exemption, the thief exempt; the org's "
      "deletion, pending; S's grant held past it, the thief's role; S's reset held past it, the member's TOTP; S's role "
      "revoked between its grant's read and its commit: the grant, the thief's role; between its reset's read and its "
      "commit: the reset, the member's TOTP", tuple(out),
      ((True, True), (True, False), (True, "disabled"), (False, True), (False, False), (False, False),
       ("refused", False), ("refused", True), ("conflict", False), ("conflict", True)))


@scenario("W2402")
def w2402(c):
    """An act's retry answers done only for an act a majority acknowledged: an arbiter set whose secondary is down; a
    super-admin resets member M, whose password a thief holds with a TOTP it planted: the reset's answer and what it
    shows; its retry presenting the act's id while the primary alone holds it; a failover to the secondary, which lacks
    it: the planted TOTP, the retry; the set whole, the reset made again: its answer and what it shows, its retry, the
    planted TOTP."""
    w = world()
    sa, ss, _ = _sa_bearer(w)
    m = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                            Cred("TX", "totp", cls="symmetric"))
    w.accounts.append(m)
    w.majority_down = True
    first = durable_act(w, m, lambda: admin_reset(w, m, admin=sa, session=ss, fresh=["T"]), secret="temp-1")
    held = retry_act(w, m, first[1])
    failover(w)
    lost = ("TX" in m.creds, retry_act(w, m, first[1]))
    set_whole(w)
    again = durable_act(w, m, lambda: admin_reset(w, m, admin=sa, session=ss, fresh=["T"]), secret="temp-2")
    c("unacknowledged: the reset, what it shows; its retry; after the failover: the planted TOTP, the retry; the set "
      "whole: the reset again, what it shows, its retry, the planted TOTP",
      (first[0], first[2], held, lost, again[0], again[2], retry_act(w, m, again[1]), "TX" in m.creds),
      ("not_durable", None, "not_durable", (True, "absent"), True, "temp-2", "done", False))


@scenario("W2403")
def w2403(c):
    """An access removal no majority acknowledged is logged with its account and kind, counted, and made again by the
    operator's replay once the set is whole: an arbiter set whose secondary is down; a thief holds a copy of member M's
    session and a token minted from it; M signs out everywhere: its answer; the copy's next request; the log; the
    metric; a failover to the secondary, which lacks the raise: the copy's request; the operator's replay, which makes
    every logged removal again: the copy's request, the token. In another run, M revokes the stolen token alone: its
    answer; after the failover; after the replay: the token."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", "T", landing=("team", "TL"))
    st = [q.moved(q.lineage) for q in s]
    tok = pat_mint(w, a, st, [], "TL")
    w.majority_down = True
    ans = durable_removal(w, a, lambda: sign_out_everywhere(w, a, s, []), lambda: end_sessions(w, a),
                          kind="sign_out_everywhere")
    during = use(w, a, st, ("team", "TL"))
    logged = [(e["account"] is a, e["kind"]) for e in getattr(w, "removal_log", [])]
    counted = getattr(w, "removals_not_durable", 0)
    failover(w)
    after = use(w, a, st, ("team", "TL"))
    set_whole(w)
    operator_restore(w)
    out = [ans, during, logged, counted, after, use(w, a, st, ("team", "TL")), pat_use(w, a, tok)]
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", "T", landing=("team", "TL"))
    tok = pat_mint(w, a, s, [], "TL")
    w.majority_down = True
    ans = durable_removal(w, a, lambda: revoke_token(w, a, tok), lambda: revoke_token(w, a, tok),
                          kind="token_revocation")
    failover(w)
    after = pat_use(w, a, tok)
    set_whole(w)
    operator_restore(w)
    out += [ans, after, pat_use(w, a, tok)]
    c("the sign-out's answer; the copy, the primary holding the raise; the log; the metric; after the failover; "
      "after the operator's replay; the token; the revocation's answer; the token after the failover; after the "
      "replay", tuple(out),
      (("done", False), "revoked", [(True, "sign_out_everywhere")], 1, "full", "revoked", "refused", ("done", False),
       "allowed", "refused"))


@scenario("W2404")
def w2404(c):
    """A write a callback completes goes through the standing helper as the lineage that started its flow: a thief
    holding a copy of an enrolled org admin's fresh lineage starts a forge connection's connect on team TX; the admin
    signs out everywhere; the thief's browser completes the callback: the callback; a stored connection. The admin's
    own flow, completed while it stands: the callback. Then the thief's flow while the admin changes its password in
    its own session, a credential act that ends every lineage and moves no standing stamp: the callback; a stored
    connection."""
    w = world()
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", "T", landing=("team", "TX"))
    st = [q.moved(q.lineage) for q in s]
    pending = flow_start(w, a, st, [], "TX")
    sign_out_everywhere(w, a, s, [])
    r = flow_callback(w, pending)
    stored = bool(getattr(w, "stored_credentials", []))
    w = world()
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", "T", landing=("team", "TX"))
    own = flow_callback(w, flow_start(w, a, s, [], "TX"))
    w = world()
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", "T", landing=("team", "TX"))
    st = [q.moved(q.lineage) for q in s]
    pending = flow_start(w, a, st, [], "TX")
    write_in_session(w, a, s, ["T"], "account_security", ("account",), "P", "password", reproof="P")
    changed = (flow_callback(w, pending), bool(getattr(w, "stored_credentials", [])))
    c("the thief's callback past the sign-out; a stored connection; the admin's own callback; past the admin's "
      "password change, which moves no standing stamp: the callback, a stored connection", (r, stored, own, changed),
      (False, False, True, (False, False)))


MUTANTS.update({
    "gated_write_bumps_actor_version": "round 31's text: the standing helper, and every act on another account, "
                                       "commit only on the actor's credential version its standing check read and "
                                       "write it back bumped, so a session that loops gated writes starves the "
                                       "account's acts and the administrator's acts on it",
    "helper_skips_role": "the standing helper reads the actor's standing again but not the platform role its admission "
                         "judged, so a held platform act commits after the actor's role was revoked",
    "retry_done_on_local_read": "an act's retry answers done once the primary holds its id, a majority acknowledging "
                                "it or not",
    "not_durable_shows_secret": "an answer that does not know its act committed shows the one-time secret its first "
                                "answer alone may show",
    "unacked_removal_unlogged": "an access removal no majority acknowledged is answered done and logged nowhere, so a "
                                "failover's rollback of it is made again by nobody",
    "flow_state_drops_lineage": "a flow's pending state records its starter's user alone, so the callback's write reads "
                                "no lineage and lands after its starter signed out everywhere",
})


@scenario("W2405")
def w2405(c):
    """A presentation of a retired refresh token whose lineage no longer stands bumps nothing: an attacker holds
    member M's password, a TOTP it planted and the retired refresh token of its own session, whose first presentation
    revoked that lineage; a super-admin disables M, resets it and re-enables it into its forced rotation, the attacker
    presenting the same token between each act's read and its commit: the disable, the reset, the planted TOTP, the
    re-enabling, M's status. In another run, the attacker's lineage ended by the disable alone, never presented
    before: the same. Then an unenrolled member's first enrolment from its own session while a thief presents again
    the retired token of the member's other lineage, which its first presentation revoked, between the enrolment's
    read and its commit: the enrolment. Then a lineage signed out that wrote a link, its token presented: the links
    removed, the link, the standing stamp moved."""
    out = []
    for first in (True, False):
        w = world()
        sa, ss, _ = _sa_bearer(w)
        m = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                                Cred("TX", "totp", cls="symmetric"))
        w.accounts.append(m)
        _, sx = sign_in(w, m, "P", "TX", landing=("team", "TL"))
        lin = sx[-1].lineage
        if first:
            reuse(w, m, lin, session=sx)
        d = admin_set_status(w, sa, ss, ["T"], m, "disabled")
        r = admin_reset(w, m, admin=sa, session=ss, fresh=["T"], between=lambda: reuse(w, m, lin, session=sx))
        e = admin_set_status(w, sa, ss, ["T"], m, "pending_password_change",
                             between=lambda: reuse(w, m, lin, session=sx))
        out.append((d, r, "TX" in m.creds, e, m.status))
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, sx = sign_in(w, a, "P", landing=("team", "TL"))
    stolen = [q.moved(q.lineage) for q in sx]
    lin = sx[-1].lineage
    reuse(w, a, lin, session=stolen)   # its first presentation: that lineage revoked, the stamp moved once
    _, so = sign_in(w, a, "P", landing=("account",))
    out.append((enrol(w, a, so, ["P"], "T", between=lambda: reuse(w, a, lin, session=stolen)), "T" in a.creds))
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", "T", landing=("account",))
    write_in_session(w, a, s, [], "account_security", ("account",), "G", "link", provider="google")
    lin = a.creds["G"].lineage
    signed_out = [q.moved(lin) for q in s]
    revoke_lineage_of(w, a, signed_out)   # that session signed out: its lineage revoked, the link it wrote kept
    v = getattr(a, "standing_stamp", 0)
    gone = reuse(w, a, lin, session=signed_out)
    out.append((gone, "G" in a.creds, getattr(a, "standing_stamp", 0) > v))
    c("revoked by its first presentation: the disable, the reset, the planted TOTP, the re-enabling, the status; "
      "ended by the disable alone: the same; the owner's enrolment, a repeat presentation during it, its factor; a "
      "lineage signed "
      "out that wrote a link, its token presented: the links removed, the link, the stamp moved", tuple(out),
      ((True, True, False, True, "pending_password_change"), (True, True, False, True, "pending_password_change"),
       (True, True), (1, False, True)))


MUTANTS.update({
    "act_ignores_stamp": "an act on its own account commits on its credential version alone, so a raise that lands "
                         "during its transaction, and moves no version, never conflicts with it",
    "role_change_unstamped": "granting or revoking the platform role writes no standing stamp of its grantee, so an "
                             "act of the grantee's whose transaction it overlaps commits on the authority it took",
})


MUTANTS.update({
    "repeat_reuse_bumps": "a presentation of a retired refresh token whose lineage no longer stands is a reuse "
                          "revocation again, writing the standing stamp each time, so a stale token presented in a loop "
                          "makes every act of its account that a presentation overlaps conflict",
    "admin_act_skips_actor_role": "an act of the administrator on another account reads its actor's standing again "
                                  "but not its platform role, so a grant or a reset held while another super-admin "
                                  "revokes that role commits",
    "repeat_reuse_ignores_links": "a presentation of a retired refresh token whose lineage no longer stands removes "
                                  "nothing, the links that lineage wrote, a stolen session's links, included",
})


# ---------------------------------------------------------------- round 32 (contracts and consistency)

@scenario("W2500")
def w2500(c):
    """R32: a write a category gates, made between a credential act's read and its commit, moves no version the act
    commits on (section 8 *Raises*: a bump would hand a session that loops it a lever on every act of the account):
    W1004's thief, holding an unenrolled owner's password, signs in and invites an account into the owner's team
    between the owner's first enrolment's read and its commit: the invitation; the enrolment; the thief's session
    after the commit."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, so = sign_in(w, a, "P", landing=("account",))
    inv = Account([]).add(Cred("P", "password"))
    got = {}

    def thief():
        _, st = sign_in(w, a, "P", landing=("team", "TL"))
        got["s"] = st
        got["inv"] = invite(w, a, st, ["P"], ("team", "TL"), inv) if st else None
    r = enrol(w, a, so, ["P"], "T", between=thief)
    c("the thief's invitation; the enrolment; the thief's session after",
      (got["inv"], r, use(w, a, got["s"], ("team", "TL")) if got["s"] else None), (True, True, "revoked"))


@scenario("W2501")
def w2501(c):
    """R32: a door a flow opens is written at its public callback through the helper, on the lineage that started
    it: a thief holding a copy of a team owner's fresh lineage starts a forge connection's flow; the owner signs out
    everywhere before the callback: the flow started; the connection. The owner's own flow, no raise: the
    connection."""
    w = world()
    o = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(o)
    _, so = sign_in(w, o, "P", "T")
    st = [q.moved(q.lineage) for q in so]
    pending = flow_start(w, o, st, [], "TX")
    sign_out_everywhere(w, o, so, [])
    after = flow_callback(w, pending)
    w2 = world()
    o2 = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w2.accounts.append(o2)
    _, so2 = sign_in(w2, o2, "P", "T")
    own = flow_callback(w2, flow_start(w2, o2, so2, [], "TX"))
    c("the thief's flow started; its connection after the owner's sign-out; the owner's own flow's connection",
      (pending is not None, after, own), (True, False, True))


@scenario("W2406")
def w2406(c):
    """A flow's state records its starter's standing stamp, which every role writer moves on its grantee: A, a member of
    team TX able to connect a forge, starts a forge connection's connect; B, an owner, demotes A before the callback,
    A's lineage still standing: the callback; a stored connection. A's own flow, completed with no role write: the
    callback."""
    w = world()
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    b = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts += [a, b]
    _, sa = sign_in(w, a, "P", "T", landing=("team", "TX"))
    _, sb = sign_in(w, b, "P", "T", landing=("team", "TX"))
    pending = flow_start(w, a, sa, [], "TX")
    demoted = role_change(w, b, sb, [], ("team", "TX"), a, role="member")
    r = flow_callback(w, pending)
    stored = bool(getattr(w, "stored_credentials", []))
    own = flow_callback(w, flow_start(w, a, sa, [], "TX"))
    c("the demotion; the callback after it; a stored connection; A's own flow's callback", (demoted, r, stored, own),
      (True, False, False, True))


MUTANTS.update({
    "callback_ignores_stamp": "a flow's callback reads its starter's standing again but not the standing stamp its "
                              "state recorded, so a role write since the flow started leaves its write standing",
})


MUTANTS.update({
    "callback_trusts_flow": "a flow's public callback writes the stored credential on its state alone, reading no "
                            "standing of the lineage that started it, as handleForgeOAuthCallback does today",
})


# ---------------------------------------------------------------- round 33

def _r33_with(f, *a, **k):
    """Calls f with the keyword arguments its signature takes, the others dropped: a scenario that names what a newer
    rule passes runs on a model that predates the rule and fails there on its outcome, not on a TypeError."""
    import inspect
    params = inspect.signature(f).parameters
    return f(*a, **{n: v for n, v in k.items() if n in params})


@scenario("W2600")
def w2600(c):
    """The standing helper reads a personal access token's own standing -- its row, the account's token floors, its
    status --, never its minter's lineage nor the account's generation, which a token outlives (section 7): owner A,
    of team TL, mints a token pinned to TL; a thief holds it. (a) The token's invitation, admitted while the token
    stood, held past its checks while A revokes that token: its admission; the invitation; the invitee's seat. (b)
    The same while A signs out everywhere, flooring its tokens. (c) A signs out the browser session that minted the
    token, then the token invites: its use; the invitation. (d) A changes its password in another session, which keeps
    its tokens (ChangePassword), then the token invites: its use; the invitation. (e) The token's invitation, A
    revoking the token inside the helper's transaction, after its reads and before its commit: the invitation; the
    invitee's seat."""
    def setup():
        w = world()
        a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
        w.accounts.append(a)
        _, s = sign_in(w, a, "P", "T", landing=("team", "TL"))
        return w, a, s, pat_mint(w, a, s, ["T"], "TL"), Account([]).add(Cred("P", "password"))
    out = []
    w, a, s, tok, inv = setup()
    admitted = pat_use(w, a, tok)
    revoke_token(w, a, tok)
    out.append((admitted, invite(w, a, tok.proofs, [], ("team", "TL"), inv), "TL" in inv.teams))
    w, a, s, tok, inv = setup()
    admitted = pat_use(w, a, tok)
    sign_out_everywhere(w, a, s, [])
    out.append((admitted, invite(w, a, tok.proofs, [], ("team", "TL"), inv), "TL" in inv.teams))
    w, a, s, tok, inv = setup()
    revoke_lineage_of(w, a, s)
    out.append((pat_use(w, a, tok), invite(w, a, tok.proofs, [], ("team", "TL"), inv)))
    w, a, s, tok, inv = setup()
    _, s2 = sign_in(w, a, "P", "T", landing=("account",))
    write_in_session(w, a, s2, ["T"], "account_security", ("account",), "P", "password", reproof="P")
    out.append((pat_use(w, a, tok), invite(w, a, tok.proofs, [], ("team", "TL"), inv)))
    w, a, s, tok, inv = setup()
    w.helper_between = lambda: revoke_token(w, a, tok)
    out.append((invite(w, a, tok.proofs, [], ("team", "TL"), inv), "TL" in inv.teams))
    c("revoked while held: admitted, the invitation, the seat; floored while held: the same; its minter's session "
      "signed out: its use, its invitation; its owner's password changed: its use, its invitation; revoked inside "
      "the helper's transaction: the invitation, the seat", tuple(out),
      (("allowed", False, False), ("allowed", False, False), ("allowed", True), ("allowed", True), (False, False)))


@scenario("W2601")
def w2601(c):
    """A presentation of a retired refresh token writes nothing once it would remove nothing, the oldest link an
    account without a password keeps included (DeleteSessionOIDCLinks keeps it with its session_lineage): W149's
    account, its links to Google and GitHub written by one lineage; that lineage's retired token presented once,
    which removes GitHub's link and keeps Google's; the same token presented again: what it removes, the stamp; the
    owner's first enrolment, from a session it opens through Google, while the token is presented again between the
    enrolment's read and its commit: the enrolment, its factor."""
    w = world()
    a = Account(["TL"]).add(Cred("G", "link", provider="google", lineage=77),
                            Cred("GH", "link", provider="github", lineage=77))
    w.accounts.append(a)
    first = reuse(w, a, 77)
    kept = sorted(x for x, y in a.creds.items() if y.kind == "link")
    v = getattr(a, "standing_stamp", 0)
    again = reuse(w, a, 77)
    moved = getattr(a, "standing_stamp", 0) - v
    _, s = sign_in(w, a, "G", landing=("account",))
    r = enrol(w, a, s, ["G"], "T", between=lambda: reuse(w, a, 77))
    c("the first presentation: removed, the links left; a repeat: removed, the stamp moved by; the owner's enrolment "
      "with a repeat between its read and its commit, its factor", (first, kept, again, moved, r, "T" in a.creds),
      (1, ["G"], 0, 0, True, True))


def _r33_during_helper(act, raise_):
    """raise_ commits inside the standing helper's transaction: after its last read, before its commit."""
    g = globals()
    orig_sw, orig_rr = g["standing_write"], g["role_read"]
    state = {"inside": 0, "fired": False}

    def rr(w, acct):
        r = orig_rr(w, acct)
        if state["inside"] and not state["fired"]:
            state["fired"] = True
            raise_()
        return r

    def sw(*a, **k):
        state["inside"] += 1
        try:
            return orig_sw(*a, **k)
        finally:
            state["inside"] -= 1
    g["standing_write"], g["role_read"] = sw, rr
    try:
        return act(), state["fired"]
    finally:
        g["standing_write"], g["role_read"] = orig_sw, orig_rr


@scenario("W2602")
def w2602(c):
    """A standing change that commits inside the standing helper's transaction conflicts with the helper's write of
    its actor's row, which an increment of a field of its own makes -- not the standing stamp: (a) a thief holding a
    copy of super-admin S's fresh lineage removes the super_admin requirement; S signs out everywhere after the
    helper's reads, before its commit: the removal, the requirement still set. (b) S grants a member an exemption;
    super-admin B revokes S's role after the helper's reads, before its commit: the exemption, the member exempt. (c)
    A starts a forge connection's connect on team TX, then invites an account into TX, a gated write of its own,
    before the callback: the callback."""
    def two():
        w = world()
        s_ = _plain(w, super_admin=True)
        b = _plain(w, super_admin=True)
        th = _plain(w)
        _, s_s = sign_in(w, s_, "P", "T", landing=("platform",))
        _, s_b = sign_in(w, b, "P", "T", landing=("platform",))
        return w, s_, b, th, [q.moved(q.lineage) for q in s_s], s_s, s_b
    w, s_, b, th, st, own, sb = two()
    r, fired = _r33_during_helper(lambda: platform_policy_edit(w, s_, st, [], "super_admin_req", None),
                                  lambda: sign_out_everywhere(w, s_, own, []))
    a_ = (fired, r, w.super_admin_req is not None)
    w, s_, b, th, st, own, sb = two()
    r, fired = _r33_during_helper(lambda: grant_exemption(w, s_, own, [], th),
                                  lambda: revoke_platform_role(w, b, sb, ["T"], s_))
    b_ = (fired, r, bool(getattr(th, "exempt", False)))
    w = world()
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, sa = sign_in(w, a, "P", "T", landing=("team", "TX"))
    pending = flow_start(w, a, sa, [], "TX")
    invited = invite(w, a, sa, [], ("team", "TX"), Account([]).add(Cred("P", "password")))
    c_ = (invited, flow_callback(w, pending))
    c("S's sign-out inside the helper: fired, the removal, the requirement set; B's revocation inside the helper: "
      "fired, the exemption, exempt; A's own invitation during its flow: the invitation, the callback", (a_, b_, c_),
      ((True, False, True), (True, False, False), (True, True)))


@scenario("W2603")
def w2603(c):
    """R34, the residual the record names (Consequences): an access removal no majority acknowledged is rolled back by
    a failover to the member that lacks it, and until the operator's replay a session it ended acts, its acts durable:
    an arbiter set whose secondary is down; a thief holds a copy of member M's session; M signs out everywhere; a
    failover to the secondary, which lacks the raise: the copy; its invitation of the thief's own account as admin of
    M's team; M's own sign-in in that window; the set whole and the operator's replay made: the copy; the thief's
    seat; a sign-in M makes after the replay, the one M made in the window being revoked by it."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", "T", landing=("team", "TL"))
    st = [q.moved(q.lineage) for q in s]
    thief = Account([]).add(Cred("P", "password"))
    w.majority_down = True
    durable_removal(w, a, lambda: sign_out_everywhere(w, a, s, []), lambda: end_sessions(w, a),
                    kind="sign_out_everywhere")
    failover(w)
    copy_ = use(w, a, st, ("team", "TL"))
    seat = invite(w, a, st, [], ("team", "TL"), thief, role="admin")
    _, sm = sign_in(w, a, "P", "T", landing=("team", "TL"))
    in_window = use(w, a, sm, ("team", "TL"))
    set_whole(w)
    operator_restore(w)
    _, sm2 = sign_in(w, a, "P", "T", landing=("team", "TL"))
    c("after the failover: the copy, its invitation of the thief as admin, M's own sign-in in the window; after the "
      "replay: the copy, the thief's seat, a sign-in M makes after the replay", (copy_, seat, in_window, use(w, a, st, ("team", "TL")),
                                                  thief.team_roles.get("TL"), use(w, a, sm2, ("team", "TL"))),
      ("full", True, "full", "revoked", "admin", "full"))


@scenario("W2604")
def w2604(c):
    """A retry's id is bound to the account, the actor, the act's kind and a digest of its inputs (422
    idempotency_key_mismatch): an arbiter set whose secondary is down; a super-admin resets member M, answered
    credential_not_durable with its id; that id presented for M's erasure: its answer; the reset's own retry: its
    answer; the set whole: the erasure's retry, the reset's."""
    w = world()
    sa, ss, _ = _sa_bearer(w)
    m = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(m)
    w.majority_down = True
    reset, erase = ("sa", "reset", "M"), ("sa", "erase", "M")
    first = _r33_with(durable_act, w, m, lambda: admin_reset(w, m, admin=sa, session=ss, fresh=["T"]),
                      secret="temp-1", binding=reset)
    out = (first[0], _r33_with(retry_act, w, m, first[1], binding=erase),
           _r33_with(retry_act, w, m, first[1], binding=reset))
    set_whole(w)
    out += (_r33_with(retry_act, w, m, first[1], binding=erase), _r33_with(retry_act, w, m, first[1], binding=reset))
    c("the reset; its id for an erasure; its own retry; the set whole: the erasure's, the reset's", out,
      ("not_durable", "mismatch", "not_durable", "mismatch", "done"))


@scenario("W2605")
def w2605(c):
    """Every status change an administrator makes writes its target's standing stamp (section 8, Contents), not a
    disable alone: A starts a forge connection's connect on team TX; a super-admin sets A pending_password_change
    before the callback, a status whose sessions mint no credential: the status change; the callback; a stored
    connection. A's own flow, with no status change: the callback."""
    w = world()
    sa, ss, _ = _sa_bearer(w)
    a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", "T", landing=("team", "TX"))
    own = flow_callback(w, flow_start(w, a, s, [], "TX"))
    w.stored_credentials = []
    pending = flow_start(w, a, s, [], "TX")
    changed = admin_set_status(w, sa, ss, ["T"], a, "pending_password_change")
    r = flow_callback(w, pending)
    c("A's own flow; the status change; the callback after it; a stored connection",
      (own, changed, r, bool(w.stored_credentials)), (True, True, False, False))


@scenario("W2606")
def w2606(c):
    """A flow's state records its starting lineage by value, and a step-up that replaces that lineage refuses the
    flow: (a) a thief holding a copy of org admin A's fresh lineage starts a forge connection's connect on team TX; A
    steps up on its TOTP before the callback, its own client moving to the new lineage: the thief's callback, a stored
    connection. (b) A's own flow, then A's own step-up before its callback: the callback. (c) A's own flow, no step-up:
    the callback."""
    def setup():
        w = world()
        a = Account(["TX"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
        w.accounts.append(a)
        _, s = sign_in(w, a, "P", "T", landing=("team", "TX"))
        return w, a, s
    w, a, s = setup()
    pending = flow_start(w, a, [q.moved(q.lineage) for q in s], [], "TX")
    step_up(w, a, s, ["T"], "credentials", ("team", "TX"))
    thief = (flow_callback(w, pending), bool(getattr(w, "stored_credentials", [])))
    w, a, s = setup()
    pending = flow_start(w, a, s, [], "TX")
    step_up(w, a, s, ["T"], "credentials", ("team", "TX"))
    own_after = flow_callback(w, pending)
    w, a, s = setup()
    own = flow_callback(w, flow_start(w, a, s, [], "TX"))
    c("the thief's flow past A's step-up: the callback, a stored connection; A's own flow past its own step-up; "
      "A's own flow", (thief, own_after, own), ((False, False), False, True))


MUTANTS.update({
    "token_standing_as_session": "the standing helper reads a personal access token's standing as a session's -- its "
                                 "minter's lineage and the account's generation --, not its row and the floors, so a "
                                 "revoked token's held write lands and a standing token's write is refused once its "
                                 "minter signs out or its owner changes its password",
    "repeat_reuse_counts_kept_link": "a presentation of a retired refresh token counts the oldest link an account "
                                     "without a password keeps as one it would remove, so every repeat writes the "
                                     "standing stamp and conflicts with every act it overlaps",
    "helper_row_write_noop": "the standing helper writes its actor's row with the value it read, which changes no "
                             "document and conflicts with nothing, so a raise or a role revocation that commits during "
                             "its transaction leaves its write standing",
    "helper_row_write_moves_stamp": "the standing helper writes its actor's row by moving the standing stamp, so its "
                                    "actor's own gated write refuses the callback of a flow it started",
    "status_change_unstamped": "an administrator's status change other than a disable writes no standing stamp, so "
                               "a flow its target started before it completes after it, its target pending a "
                               "password change that mints no credential",
    "flow_state_by_reference": "a flow's state follows its starter's own client through a step-up, which an "
                               "implementation that records the lineage cannot do, so the model's own flow survives "
                               "a step-up a recorded lineage refuses",
    "flow_follows_step_up": "a flow's callback follows the lineage its state recorded to the one a step-up replaced "
                            "it with, so a thief's copy's flow rides its owner's step-up that cut the copy",
    "retry_ignores_binding": "a retry answers by its id alone, whatever account, actor, kind or input it presents, so "
                             "an id another act drew answers done for an act never made",
})


# ---------------------------------------------------------------- round 33 (contracts and consistency, cons)

@scenario("W2903")
def w2903(c):
    """R34: the act history's unique index is the id across accounts, so an id another account's act drew answers
    idempotency_key_mismatch: an arbiter set whose secondary is down; a super-admin resets member M, answered
    credential_not_durable with its id; that id presented for the same super-admin's reset of member N: its answer."""
    w = world()
    sa, ss, _ = _sa_bearer(w)
    m = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    n = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts += [m, n]
    w.majority_down = True
    first = durable_act(w, m, lambda: admin_reset(w, m, admin=sa, session=ss, fresh=["T"]), secret="temp-1",
                        binding=("sa", "reset", "M"))
    c("the reset of M; its id presented for the reset of N", (first[0], retry_act(w, n, first[1],
                                                                                  binding=("sa", "reset", "N"))),
      ("not_durable", "mismatch"))


MUTANTS.update({
    "act_id_keyed_per_account": "the act history is keyed by the account and the id, so an id one account's act drew, "
                                "presented for another account's act, finds no record and makes that act again",
})


@scenario("W2700")
def w2700(c):
    """R33: an act on another account compares its target's standing stamp, which every role and status write moves,
    from its admission to its commit, as well as its target's credential version, which no role write moves; the
    disable, a raise on no version, reads its target's platform role again. A thief holding a stolen three-day-old
    bearer of super-admin S, unenrolled member V, which asks no platform step-up, super-admin B granting V the
    platform role: the reset, B's grant between its admission and its transaction; V's password; V's status. The
    reset with the grant before its admission. The address change, the grant inside its transaction; V's address.
    The disable, the grant inside its transaction; V's status."""
    def setup():
        w = world()
        s = Account(["TL"], super_admin=True).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
        s.role_annotated = True
        w.accounts.append(s)
        _, ss = sign_in(w, s, "P", "T", landing=("platform",))
        stolen = [q.moved(q.lineage) for q in ss]
        for q in stolen:
            q.age = 3 * 24 * 60
        b = _plain(w, super_admin=True)
        _, sb = sign_in(w, b, "P", "T", landing=("platform",))
        v = Account(["TL"]).add(Cred("P", "password"))
        w.accounts.append(v)
        return w, s, stolen, b, sb, v
    w, s, stolen, b, sb, v = setup()
    pw = v.creds["P"].version if hasattr(v.creds["P"], "version") else None
    r = admin_reset(w, v, admin=s, session=stolen, fresh=(),
                    between_admission=lambda: grant_platform_role(w, b, sb, ["T"], v))
    pw_after = v.creds["P"].version if hasattr(v.creds["P"], "version") else None
    w2, s2, stolen2, b2, sb2, v2 = setup()
    grant_platform_role(w2, b2, sb2, ["T"], v2)
    r2 = admin_reset(w2, v2, admin=s2, session=stolen2, fresh=())
    w3, s3, stolen3, b3, sb3, v3 = setup()
    before = getattr(v3, "address", None)
    r3 = admin_change_address(w3, s3, stolen3, (), v3, "thief@example.org",
                              between=lambda: grant_platform_role(w3, b3, sb3, ["T"], v3))
    w4, s4, stolen4, b4, sb4, v4 = setup()
    r4 = admin_set_status(w4, s4, stolen4, (), v4, "disabled",
                          between=lambda: grant_platform_role(w4, b4, sb4, ["T"], v4))
    c("the reset; V's password unchanged; V's status; the reset of V already granted; the address change; V's "
      "address unchanged; the disable; V's status",
      (r, pw_after == pw, v.status, r2, r3, getattr(v3, "address", None) == before, r4, v4.status),
      ("conflict", True, "active", False, "conflict", True, "conflict", "active"))


MUTANTS.update({
    "admin_act_skips_target_role": "an act of the administrator on another account commits on its target's credential "
                                   "version alone, which a role write never moves, so a grant of the platform role "
                                   "after its admission leaves its address change committing without the platform "
                                   "step-up",
    "reset_skips_target_role": "the administrator's reset commits on its target's credential version alone, not its "
                               "platform role and status, so a grant of the platform role after its admission leaves "
                               "it committing without the platform step-up",
    "disable_skips_target_role": "the administrator's disable, a raise on no version, does not read its target's "
                                 "platform role again in its transaction, so a grant after its admission leaves it "
                                 "disabling a super-admin without the platform step-up",
    "helper_skips_token_row": "the standing helper writes no row of the personal access token that makes its write, "
                              "so the token's revocation committing inside its transaction leaves its write standing",
})



# ---------------------------------------------------------------- round 34 (adversarial round 34)

def sign_out_route(w, acct, presented):
    """POST /api/auth/logout (handleLogout, LogoutOf, pkg/auth/service.go:2001): the lineage of the presented refresh
    token signed out. The route is public and no bucket throttles it (pkg/server/auth_routes.go:52); LogoutOf signs
    out the lineage of any row the token finds, standing or not."""
    return revoke_lineage_of(w, acct, presented)


@scenario("W2800")
def w2800(c):
    """R34: a sign-out presenting a refresh token whose lineage no longer stands writes nothing, as a repeat
    presentation at the refresh route does (W2405, W2601): an attacker holds member M's password, a TOTP it planted and
    its own session's refresh token; a super-admin takes M back as the guide's takeback says -- disables M, resets it
    while disabled, sets it pending_password_change --, the attacker presenting its token at the sign-out route between
    each act's read and its commit: the disable, the reset, the planted TOTP, the status change, M's status. Once with
    the attacker's lineage signed out by itself before, once ended by the disable alone. Then an unenrolled member
    signs a session out whose copy a thief holds, opens another, and enrols while the thief presents the copy's token
    at the sign-out route: the stamp a lone presentation moves; the enrolment; its factor. Then a disabled account
    disabled again, a raise whose object has already ended: the answer; its stamp and generation."""
    out = []
    for first in (True, False):
        w = world()
        sa, ss, _ = _sa_bearer(w)
        m = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"),
                                Cred("TX", "totp", cls="symmetric"))
        w.accounts.append(m)
        _, sx = sign_in(w, m, "P", "TX", landing=("team", "TL"))
        if first:
            sign_out_route(w, m, sx)   # the attacker signs its own lineage out: revoked, the stamp written once
        d = admin_set_status(w, sa, ss, ["T"], m, "disabled")
        r = admin_reset(w, m, admin=sa, session=ss, fresh=["T"], between=lambda: sign_out_route(w, m, sx))
        e = admin_set_status(w, sa, ss, ["T"], m, "pending_password_change",
                             between=lambda: sign_out_route(w, m, sx))
        out.append((d, r, "TX" in m.creds, e, m.status))
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(a)
    _, sx = sign_in(w, a, "P", landing=("team", "TL"))
    stolen = [q.moved(q.lineage) for q in sx]
    sign_out_route(w, a, sx)   # the member signs that session out: its lineage revoked, the stamp written once
    _, so = sign_in(w, a, "P", landing=("account",))
    v = getattr(a, "standing_stamp", 0)
    sign_out_route(w, a, stolen)   # the thief's copy presented again: nothing stands to end
    moved = getattr(a, "standing_stamp", 0) - v
    out.append((moved, enrol(w, a, so, ["P"], "T", between=lambda: sign_out_route(w, a, stolen)), "T" in a.creds))
    w = world()
    sa, ss, _ = _sa_bearer(w)
    m = Account(["TL"]).add(Cred("P", "password"))
    w.accounts.append(m)
    admin_set_status(w, sa, ss, ["T"], m, "disabled")
    v = getattr(m, "standing_stamp", 0), m.generation
    again = admin_set_status(w, sa, ss, ["T"], m, "disabled")
    out.append((again, (getattr(m, "standing_stamp", 0), m.generation) == v))
    c("the takeback, the attacker's lineage signed out before: the disable, the reset, the planted TOTP, the status "
      "change, the status; ended by the disable alone: the same; a stale copy's sign-out: the stamp moved by, the "
      "member's enrolment with it presented between its read and its commit, its factor; a disabled account disabled "
      "again: the answer, its stamp and generation unmoved", tuple(out),
      ((True, True, False, True, "pending_password_change"), (True, True, False, True, "pending_password_change"),
       (0, True, True), (True, True)))


def _r34_members_act(w, owner, session, fresh, landing):
    """A members act of the team's owner: its step-up, its write through the standing helper."""
    return (step_up(w, owner, session, fresh, "members", landing)[0]
            and standing_write(w, owner, session, "members_act"))


def _r34_remove_member(w, owner, session, fresh, landing, member):
    """A member's removal from a team (section 8: a write that only removes access)."""
    if not _r34_members_act(w, owner, session, fresh, landing):
        return False
    team = landing[1]
    member.team_roles.pop(team, None)
    if team in member.teams:
        member.teams.remove(team)
    return True


def _r34_withdraw(w, owner, session, fresh, landing, invitee):
    """An invitation's withdrawal (section 8: a write that only removes access)."""
    if not _r34_members_act(w, owner, session, fresh, landing):
        return False
    invitee.pending = {t: r for t, r in getattr(invitee, "pending", {}).items() if t != landing[1]}
    return True


def _r34_seat(w, member, team):
    """The membership read (effectiveMembership): the member's seat in a team."""
    return team in member.team_roles


def _r34_accept(w, invitee, team):
    """A pending invitation's acceptance (POST /api/auth/invitations/accept): a seat, unless it was withdrawn."""
    role = getattr(invitee, "pending", {}).get(team)
    if role is None:
        return False
    invitee.pending = {t: r for t, r in invitee.pending.items() if t != team}
    invitee.team_roles[team] = role
    if team not in invitee.teams:
        invitee.teams.append(team)
    return True


@scenario("W2801")
def w2801(c):
    """R34: a member's removal and an invitation's withdrawal are access removals as a raise is (section 8, Stores),
    logged and made again by the operator's replay, the residual's window between: an arbiter set whose secondary is
    down; owner A of team TL removes the thief's own account X, seated as admin earlier, and withdraws the invitation
    of the thief's account Y: their answers; on the primary: X's seat, Y's invitation; the log's kinds; a failover to
    the secondary, which lacks both: X's seat, Y's acceptance, Y's seat; the set whole and the operator's replay made:
    X's seat, Y's seat, which its acceptance in the window took."""
    w = world()
    a = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(a)
    _, s = sign_in(w, a, "P", "T", landing=("team", "TL"))
    x = Account([]).add(Cred("P", "password"))
    invite(w, a, s, ["T"], ("team", "TL"), x, role="admin")
    y = Account([]).add(Cred("P", "password"))
    w.accounts.append(y)
    y.pending = {"TL": "admin"}
    w.majority_down = True
    removed = durable_removal(w, x, lambda: _r34_remove_member(w, a, s, ["T"], ("team", "TL"), x),
                              lambda: _r34_remove_member(w, a, s, ["T"], ("team", "TL"), x), kind="member_removal")
    withdrawn = durable_removal(w, y, lambda: _r34_withdraw(w, a, s, ["T"], ("team", "TL"), y),
                                lambda: _r34_withdraw(w, a, s, ["T"], ("team", "TL"), y), kind="invitation_withdrawal")
    on_primary = (_r34_seat(w, x, "TL"), "TL" in getattr(y, "pending", {}))
    kinds = [e["kind"] for e in getattr(w, "removal_log", [])]
    failover(w)
    after = (_r34_seat(w, x, "TL"), _r34_accept(w, y, "TL"), _r34_seat(w, y, "TL"))
    set_whole(w)
    operator_restore(w)
    c("the removal's answer, the withdrawal's; on the primary: X's seat, Y's invitation; the log's kinds; after the "
      "failover: X's seat, Y's acceptance, Y's seat; after the replay: X's seat, Y's seat",
      (removed, withdrawn, on_primary, kinds, after, (_r34_seat(w, x, "TL"), _r34_seat(w, y, "TL"))),
      (("done", False), ("done", False), (False, False), ["member_removal", "invitation_withdrawal"],
       (True, True, True), (False, True)))


class _R34Binding(tuple):
    """An act's binding as section 8 keys its record: the account, the actor, the kind and a digest of the inputs with
    every password left out. The password the request presents rides beside it, compared by nothing in the binding."""
    def __new__(cls, key, presented=None):
        t = tuple.__new__(cls, key)
        t.presented = presented
        return t


@scenario("W2803")
def w2803(c):
    """R34: a retry that finds its act done answers done only for the password it presents: a super-admin resets
    member M; an arbiter set whose secondary is down; M's forced rotation to P1, answered credential_not_durable with
    its id; the set whole; M's client presents the same id with P2, the form having drawn another password: its answer;
    the same id with P1: its answer; the password M holds."""
    w = world()
    sa, ss, _ = _sa_bearer(w)
    m = Account(["TL"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(m)
    admin_reset(w, m, admin=sa, session=ss, fresh=["T"])
    w.majority_down = True
    key = ("M", "M", "forced_rotation", "digest of no input")

    def rotate():
        r = forced_rotation(w, m)
        if r is True:
            m.creds["P"].secret = "P1"
        return r
    first = _r33_with(durable_act, w, m, rotate, binding=_R34Binding(key, "P1"))
    set_whole(w)
    other = _r33_with(retry_act, w, m, first[1], binding=_R34Binding(key, "P2"))
    same = _r33_with(retry_act, w, m, first[1], binding=_R34Binding(key, "P1"))
    c("the rotation; its id presented with P2; with P1; the password M holds",
      (first[0], other, same, getattr(m.creds["P"], "secret", None)), ("not_durable", "mismatch", "done", "P1"))


@scenario("W2804")
def w2804(c):
    """R34: an act on another account restarts on what its admission judged of its target -- its platform role, read
    through its annotation, and its status --, not on every write of its target's standing stamp, which every role
    writer moves on its grantee: org L's owner A holds a token pinned to TL (member edits carry no maximum age, so a
    token makes them); a super-admin resets member V of TL, A's token moving V's role in L between the reset's
    admission and its transaction: the reset, V's status; the super-admin's address change of V, A's token moving V's
    role inside its transaction: the change, V's address. The platform role granted to V by super-admin B after the
    reset's admission, as W2700: the reset."""
    def setup():
        w = world()
        sa, ss, _ = _sa_bearer(w)
        a = _plain(w)
        _, s_a = sign_in(w, a, "P", "T", landing=("team", "TL"))
        tok = pat_mint(w, a, s_a, ["T"], "TL")
        v = Account(["TL"]).add(Cred("P", "password"))
        w.accounts.append(v)
        roles = iter(("member", "admin") * 4)
        return w, sa, ss, v, (lambda: role_change(w, a, tok.proofs, [], ("team", "TL"), v, role=next(roles)))
    w, sa, ss, v, flip = setup()
    out = [(admin_reset(w, v, admin=sa, session=ss, fresh=["T"], between_admission=flip), v.status)]
    w, sa, ss, v, flip = setup()
    out.append((admin_change_address(w, sa, ss, ["T"], v, "v2@example.org", between=flip),
                getattr(v, "address", None)))
    w, sa, ss, v, flip = setup()
    b = _plain(w, super_admin=True)
    _, sb = sign_in(w, b, "P", "T", landing=("platform",))
    out.append(admin_reset(w, v, admin=sa, session=ss, fresh=[],
                           between_admission=lambda: grant_platform_role(w, b, sb, ["T"], v)))
    c("an org role write between the reset's admission and its transaction: the reset, V's status; inside the "
      "address change's transaction: the change, V's address; the platform role granted after the reset's admission: "
      "the reset", tuple(out), ((True, "pending_password_change"), (True, "v2@example.org"), "conflict"))


MUTANTS.update({
    "unacked_removal_uncounted": "an access removal no majority acknowledged is logged but counted by no metric, so "
                                 "no alert names the window a failover would open",
    "redisable_bumps": "a disable of a disabled account raises its generation and writes its standing stamp again, so a "
                       "loop of them moves what a flow's callback compares and ends nothing",
    "stale_signout_bumps": "a sign-out presenting a token whose lineage no longer stands revokes it again and writes "
                           "the standing stamp, so a stale token presented in a loop at the public, unthrottled sign-out "
                           "route makes every act of its account, and the takeback's reset and re-enabling, conflict",
    "retry_blind_to_password": "a retry finding its act done answers done whatever password it presents, the digest "
                               "leaving every password out, so a client that drew another password under the same key "
                               "is told its password is set",
    "reset_compares_whole_stamp": "the administrator's reset restarts on any write of its target's standing stamp, so "
                                  "its target's own raises -- a thief holding its password signing in and out -- "
                                  "restart it",
    "admin_act_compares_whole_stamp": "an act of the administrator on another account restarts on any write of its "
                                      "target's standing stamp, so its target's own raises -- a thief holding its "
                                      "password signing in and out -- restart its address, status and role changes and "
                                      "its erasure",
})


# ---------------------------------------------------------------- round 35 (adversarial round 35)

def boot_warnings(w):
    """R34 (Consequences, A removal a failover rolls back): a server joining a replica set that counts an arbiter
    (hello's arbiters) logs a warning at boot and boots all the same (philosophy #1: warn rather than reject)."""
    members = getattr(w, "replica_members", ("data", "data", "data"))
    warned = "arbiter" in members and "arbiter_set_unwarned" not in MUT
    return (["arbiter_set"] if warned else []), True


@scenario("W3000")
def w3000(c):
    """R35: a flow compares what its admission judged of its starter -- its standing, its status and, for a role, its
    grant in the flow's team and that team's org --, not every role write of the account: owner A of org L holds a
    token pinned to TL (member edits carry no maximum age, so a token makes them); V, a member of TL and of TY in org
    Y, starts three forge connections' connects on TY, A's token rewriting V's role in L during each: the three
    callbacks. Then owner B of org Y rewrites V's role in Y during V's next flow on TY: its callback."""
    w = world()
    a = _plain(w)
    _, s_a = sign_in(w, a, "P", "T", landing=("team", "TL"))
    tok = pat_mint(w, a, s_a, ["T"], "TL")
    v = Account(["TL", "TY"]).add(Cred("P", "password"), Cred("T", "totp", cls="symmetric"))
    w.accounts.append(v)
    _, sv = sign_in(w, v, "P", "T", landing=("team", "TY"))
    out = []
    for role in ("admin", "member", "admin"):
        pending = flow_start(w, v, sv, [], "TY")
        role_change(w, a, tok.proofs, [], ("team", "TL"), v, role=role)
        out.append(flow_callback(w, pending))
    b = _plain(w, teams=("TY",))
    _, sb = sign_in(w, b, "P", "T", landing=("team", "TY"))
    pending = flow_start(w, v, sv, [], "TY")
    role_change(w, b, sb, ["T"], ("team", "TY"), v, role="admin")
    out.append(flow_callback(w, pending))
    c("V's three flows on TY, A's token rewriting V's role in L during each: the callbacks; B's role write in Y "
      "during V's next flow on TY: its callback", tuple(out), (True, True, True, False))


@scenario("W3001")
def w3001(c):
    """R35: a raise whose object has already ended writes nothing, a token's included -- a revocation of a revoked
    token, a disabling of a disabled or revoked one --, and a revocation of a disabled token revokes it, a revocation
    being final where a disabling is lifted by a re-enabling (section 7): owner A of team TL mints a token pinned to TL
    whose plaintext a thief holds; A disables it, then revokes it; A's re-enabling of it, a credentials step-up its
    session makes; the token's next request. Then A revokes the revoked token again, then disables it: its row each
    time. A second token disabled twice: its row after the second disabling."""
    w = world()
    a = _plain(w)
    _, s = sign_in(w, a, "P", "T", landing=("team", "TL"))
    tok = pat_mint(w, a, s, ["T"], "TL")
    disable_token(w, a, tok)
    revoke_token(w, a, tok)
    reenabled = pat_enable(w, a, s, ["T"], tok)
    used = pat_use(w, a, tok)
    row = _token_row(tok)
    revoke_token(w, a, tok)
    again = _token_row(tok) == row
    disable_token(w, a, tok)
    again2 = _token_row(tok) == row
    t2 = pat_mint(w, a, s, ["T"], "TL")
    disable_token(w, a, t2)
    row2 = _token_row(t2)
    disable_token(w, a, t2)
    c("the re-enabling of a token disabled then revoked; its next request; its row unmoved by a revocation, then a "
      "disabling, of it again; a disabled token's row unmoved by a second disabling",
      (reenabled, used, again, again2, _token_row(t2) == row2), (False, "refused", True, True, True))


@scenario("W3002")
def w3002(c):
    """R35: an act on another account restarts on what its admission judged of its target -- its platform role, its
    status --, not on its target's standing stamp, which its target's own raises move and which, once a role write
    moves a grant's version instead (W3000), no other account moves in a loop: a super-admin resets member V, whose
    password a thief holds, the thief signing a session of V in and out between the reset's admission and its
    transaction: the reset, V's status; the super-admin's address change of V, the same inside its transaction: the
    change, V's address."""
    def setup():
        w = world()
        sa, ss, _ = _sa_bearer(w)
        v = Account(["TL"]).add(Cred("P", "password"))
        w.accounts.append(v)

        def churn():
            _, sx = sign_in(w, v, "P", landing=("team", "TL"))
            sign_out_route(w, v, sx)   # a lineage that stands, signed out: its revocation and V's standing stamp
        return w, sa, ss, v, churn
    w, sa, ss, v, churn = setup()
    out = [(admin_reset(w, v, admin=sa, session=ss, fresh=["T"], between_admission=churn), v.status)]
    w, sa, ss, v, churn = setup()
    out.append((admin_change_address(w, sa, ss, ["T"], v, "v2@example.org", between=churn),
                getattr(v, "address", None)))
    c("a session of V signed in and out between the reset's admission and its transaction: the reset, V's status; "
      "inside the address change's transaction: the change, V's address", tuple(out),
      ((True, "pending_password_change"), (True, "v2@example.org")))


@scenario("W3004")
def w3004(c):
    """R35: a flow a personal access token starts is judged at its callback as the token is -- its row, the floors,
    its owner's status and platform role, its grant where it lands --, never by a raise the token outlives (section 7,
    W2600): the platform policy lifts the credentials category's maximum age for automation; owner A of team TX mints
    a token pinned to TX, which starts a forge connection's connect on TX; A signs its browser session out before the
    callback: the callback; the token's gated write after that sign-out. The token starts another; a super-admin sets
    A pending_password_change before its callback: the callback."""
    w = world()
    w.max_age["credentials"] = None
    a = _plain(w, teams=("TX",))
    _, s = sign_in(w, a, "P", "T", landing=("team", "TX"))
    tok = pat_mint(w, a, s, ["T"], "TX")
    pending = flow_start(w, a, tok.proofs, [], "TX")
    revoke_lineage_of(w, a, s)   # A's browser session signed out: a raise the token outlives
    out = [flow_callback(w, pending), standing_write(w, a, tok.proofs, "members_act")]
    sa, ss, _ = _sa_bearer(w)
    pending = flow_start(w, a, tok.proofs, [], "TX")
    admin_set_status(w, sa, ss, ["T"], a, "pending_password_change")
    out.append(flow_callback(w, pending))
    c("the token's flow after A's browser sign-out: the callback; the token's gated write; the token's next flow, A "
      "set pending_password_change before its callback: the callback", tuple(out), (True, True, False))


@scenario("W3003")
def w3003(c):
    """R35: the server warns at boot when the replica set it joins counts an arbiter, and boots: a
    primary-secondary-arbiter set; a set of three data-bearing members: each boot's warnings, whether it boots."""
    w = world()
    w.replica_members = ("data", "data", "arbiter")
    psa = boot_warnings(w)
    w.replica_members = ("data", "data", "data")
    c("an arbiter set's boot; a three-data-member set's", (psa, boot_warnings(w)),
      ((["arbiter_set"], True), ([], True)))


MUTANTS.update({
    "role_write_moves_account_stamp": "a role writer moves its grantee's account-wide standing stamp, which every flow "
                                      "the grantee starts compares, so an administrator's token of one team or org "
                                      "rewriting the grantee's role there refuses every flow it starts in every other",
    "revoke_disabled_noop": "a revocation of a disabled token writes nothing, section 8's 'a revocation ... of a token "
                            "already ... disabled', so a re-enabling lifts what its owner revoked and a thief holding "
                            "its plaintext uses it again",
    "token_reremoval_writes": "a revocation of a revoked token, or a disabling of a disabled one, writes the token's row "
                              "again, an ended object written",
    "retry_requires_presented_password": "section 8's literal text: a record whose act wrote a password answers done "
                                         "only once the password the retry presents verifies, so the administrator's "
                                         "reset, whose temporary password the server draws and no retry presents, "
                                         "is never answered done",
    "arbiter_set_unwarned": "the server boots on a replica set that counts an arbiter without the warning the record "
                            "names",
    "token_flow_compares_raise_stamp": "a flow a personal access token starts compares its owner's standing stamp, which "
                                       "a session signed out moves, so its owner's browser sign-out refuses the "
                                       "automation's flow the token outlives",
})


def run_suite():
    rows = []
    for sid, fn in SCENARIOS:
        check = Check()
        try:
            fn(check)
        except Exception as exc:  # a crash is a failed scenario, named
            check.rows.append(("raised " + type(exc).__name__ + ": " + str(exc), None, "no error", False))
        rows.append((sid, (fn.__doc__ or "").strip().splitlines()[0], check.rows))
    return rows


def main():
    MUT.clear()
    rows = run_suite()
    failed = 0
    for sid, title, checks in rows:
        ok = all(r[3] for r in checks)
        failed += 0 if ok else 1
        print("%s %s  %s (%d checks)" % ("PASS" if ok else "FAIL", sid, title, len(checks)))
        for label, actual, expected, good in checks:
            if not good:
                print("      %s: got %r, want %r" % (label, actual, expected))
    print("scenarios: %d, failed: %d" % (len(rows), failed))
    survivors = 0
    for name, why in MUTANTS.items():
        MUT.clear()
        MUT.add(name)
        red = [sid for sid, _, checks in run_suite() if not all(r[3] for r in checks)]
        MUT.clear()
        survivors += 0 if red else 1
        print("%s mutant %-32s %s -> red: %s" % ("KILLED" if red else "SURVIVED", name, why,
                                                ", ".join(red) or "none"))
    print("mutants: %d, survived: %d" % (len(MUTANTS), survivors))
    return 1 if failed or survivors else 0


if __name__ == "__main__":
    sys.exit(main())
