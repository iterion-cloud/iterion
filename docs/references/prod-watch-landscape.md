# Argus (prod-watch) — the production-watch landscape, and what to integrate

Should iterion keep building Argus, or adopt an existing open-source tool?
This study sets the ambition against what already exists, says what could
replace Argus and what should be integrated into it, and records the
recommendation.

**Audience.** Read this before extending [`bots/prod-watch`](../../bots/prod-watch/README.md)
(Argus), before picking up its open slices (#1697–#1700, #1704 — tracked
under the bot-catalogue epic [#1399](https://github.com/iterion-cloud/iterion/issues/1399)
since its own epic [#1695](https://github.com/iterion-cloud/iterion/issues/1695)
was closed as not planned on 2026-11-23), or before arguing that Argus is or
is not worth continuing. Most of the obvious
questions — "isn't this HolmesGPT?", "why not Wazuh?", "should Argus write its
own attack rules?" — have an answer below, with the date it was true and the
condition that would reopen it.

This is a study, not a decision. No ADR records a choice yet. If the operator
adopts the recommendation, the choice lands as an ADR that links this page.

---

## What was read, and how

- **The date.** 2026-12-23, against iterion `main` at `0182fd3a6`.
- **The ambition.** Argus's design dossier, epic #1695, the bundle README and
  manifest (v0.5.0), and the operator's statement of priorities given the same
  day.
- **The comparables.** Only software that is open source in the OSI sense,
  where the capability being compared is not gated behind an enterprise
  directory or a vendor cloud, and that can run entirely on infrastructure we
  operate, model included. Licences were read from each repository through the
  GitHub and GitLab APIs on that date. Detection *content* is judged apart: a
  rule library under a free but non-OSI licence (Sigma's Detection Rule
  License) is kept and flagged, because nothing it offers is withheld; a tool
  whose cited capability sits in a proprietary edition (Tracecat) is excluded.
- **Pinned upstream trees.** Upstream reads were made at these commits:
  - HolmesGPT `8b4a82dc1`: toolsets, operator docs, safety docs, eval fixture
    names, no redaction code;
  - CrowdSec `78e6de2a6`;
  - AiSOC `7b23cccb2`: licence, contributors, README, agent threat model,
    closure policy (`services/agents/app/closure/`);
  - Tracecat `f13a55c9a`: README, *Enterprise Edition* and *Open Source vs
    Enterprise*;
  - pySigma-backend-loki `85fd0a789`: licence and output formats.
- **A reading, never an execution.** Nothing was deployed or benchmarked.
  Claims about third-party tools come from their code, their documentation, or
  public articles listed under [Sources](#sources).
- **Out of scope.** Which data sources and which chat sink Argus uses. They
  are interchangeable details, not the question.

---

## The ambition

Detect **every production problem of one application**, in this order of
priority:

1. **Suspicious activity and cyberattacks**: scans, brute force, injection
   attempts, probes for known vulnerabilities, account abuse, exfiltration,
   abnormal behaviour.
2. **Resource problems**: saturation, memory, disk, restarts, quotas.
3. **Software failures**: bugs, outages, regressions after a deploy.

A user-data leak — personal data or a secret appearing in logs or error events
— counts as a security problem in its own right.

The design principles Argus was built on, from the dossier:

- **Deterministic first, LLM last.** Detection and the incident lifecycle are
  `tool` nodes. A model is called only on a new or escalated incident.
- **Logs are hostile input.** Personal data and secrets are masked before any
  model sees a byte. The model's input is nonce-fenced, its tools are
  read-only (no shell, no web, no write), and its output passes deterministic
  gates:
  - every code reference must exist at the deployed ref;
  - every piece of evidence must come from the bundle;
  - links must point at allowed hosts;
  - known secret values are refused;
  - the output is scrubbed a second time.
- **A critical leak halts the watch**, which then only reminds until an
  operator acks.
- **Silence is a signal.** The daily digest always posts, and a dead source is
  never read as a healthy one.
- **State lives in git, and every message links its run.**

### What Argus covers today (v0.5.0, zero LLM)

| Problem | Today |
|---|---|
| Suspicious activity, attacks | **Nothing dedicated.** Argus sees error lines and generic Grafana alerts. |
| User-data leak | Class-based redaction and detection: secrets, JWT, bearer tokens, NIR (key-validated), IBAN (mod-97), cards (Luhn), emails, French phone numbers. The halt-and-ack policy ([#1697](https://github.com/iterion-cloud/iterion/issues/1697)) is not built. |
| Resources | Prometheus probes typed `healthy \| breached \| no_data \| error`; Grafana alerts lane |
| Software failures | Loki error templates, Sentry issue lists, HTTP probes. The analysis agent at the deployed ref ([#1698](https://github.com/iterion-cloud/iterion/issues/1698)) is not built. |
| Cross-cutting | Incident lifecycle, the digest whose absence is the alert, session mode for announced usage windows, git-backed state |

The stated first priority, security, is today Argus's weakest point. The bot
has never run with full access: the Grafana read token was never obtained, and
its schedule has been paused since 2026-11-27.

---

## What detecting attacks requires

- **Signals.** Three layers are reachable by an application team:
  - access logs (ingress, reverse proxy);
  - application logs of authentication and sensitive actions;
  - errors and rate metrics (401/403 refusals, 404 bursts, 429, 5xx).

  Two more layers usually belong to the platform: runtime (syscalls,
  unexpected processes in a container) and network.
- **Detection methods, most reliable first:**
  1. signatures and rules (Sigma, OWASP Core Rule Set);
  2. behaviour over time (bursts, sequences — CrowdSec scenarios);
  3. IP reputation;
  4. novelty and anomaly (a never-seen log template, an unusual volume), which
     is weak and noisy.
- **Triage and investigation.** This is where an LLM genuinely helps:
  discarding noise, linking scattered signals (same address, same account,
  right after a deploy), explaining, and afterwards establishing what was
  touched.
- **The deployment constraint.** The first target, graal, runs on a shared
  Kubernetes platform where the application team does not control nodes or
  the network. It sees what Loki and Grafana expose to it. Whether the ingress
  access logs of the application are inside that scope is the first thing to
  check.

---

## The open-source landscape

### Security detection

| Tool (licence) | What it does | Deployable by the app team? | Role for Argus |
|---|---|---|---|
| CrowdSec engine and hub (MIT) | Behaviour detection on logs: scans, brute force, CVE probes, bad bots. Can read Loki directly, can run detect-only with no bouncer, and ships an AppSec (WAF) component. | Yes. Two Loki-source defaults need setting: `max_failure_duration` (30 s, after which the source stops) and `no_ready_check` (for a Loki whose `/ready` is not exposed). | Main web detector, integrated as a source |
| Sigma rules (public-domain spec; rules under the Detection Rule License) with pySigma (LGPL-2.1) and Grafana's pySigma-backend-loki (AGPL-3.0) | A community rule library, convertible to Loki queries; the backend's `grafana_alerting` output writes Grafana-managed alert rules | Yes, as Grafana-managed rules, which Argus's `poll_galerts` lane already reads — it polls Grafana's built-in Alertmanager only. Rules run by a Loki ruler or Prometheus notify their own Alertmanager, which Argus does not read. | Signature detection with no new Argus code, through the `grafana_alerting` output |
| OWASP Core Rule Set (Apache-2.0) with Coraza (Apache-2.0) | WAF: SQL injection, XSS, file inclusion | At the ingress (platform) or as app middleware | A signal source if a WAF is in place |
| Falco (Apache-2.0, CNCF graduated) with falcosidekick and falco-talon (Apache-2.0); Tetragon (Apache-2.0) | Runtime detection: shell in a container, sensitive file read, unexpected egress | No — node level, the platform's | If the platform exposes alerts, Argus reads them |
| Suricata (GPL-2.0), Zeek (BSD) | Network intrusion detection | No — infrastructure level | Same |
| Wazuh (engine AGPL-3.0, rest GPL-2.0; dashboard Apache-2.0) | Full SIEM/XDR: log analysis, file integrity, vulnerabilities, active response, compliance | Heavy: agents or log forwarding, built for an organisation | If a SOC exists or is planned, Argus feeds or reads it — it does not compete |
| OpenSearch Security Analytics (Apache-2.0) | Sigma rules and correlation | Only if logs live in OpenSearch | Out of scope while the target is on Loki |
| MISP (AGPL-3.0), DFIR-IRIS (LGPL-3.0), Velociraptor (AGPL-3.0) | Threat intelligence, case management, endpoint forensics | Organisation | After detection |

Excluded as not genuinely open source:

- Security Onion (Elastic License 2.0);
- Graylog (SSPL);
- Elastic's security features (Elastic License);
- Tracecat. It is AGPL-3.0, but human-in-the-loop approval, RBAC and workflow
  version control are gated in its paid `ee`.

### AI applied to security

| Project | What it is | Caveats |
|---|---|---|
| AiSOC (AGPL-3.0) | A complete AI SOC: alert fusion, 3,368 executable rules (its README), agent triage and investigation, a replayable ledger of every agent step, a local model by default. Injection-hardened: evidence fenced by a per-run nonce, a prompt-injection guard, personal data pseudonymized before the model, the output re-validated against a schema, injection evals on every PR. | Created in May 2026. One main maintainer (about 1,570 of the visible commits), backed by Cyble (no gated modules, per its README). Relicensed from MIT to AGPL midway. About 16 containers and 8 GB. Security only. Its triage auto-closes alerts only where a tenant has enabled a closure policy — off by default, with a kill switch. Watch it, do not adopt it. |
| Community Wazuh MCP servers (MIT) | About sixty (61 in the README of the one read) triage, hunting and response tools over Wazuh for any agent; redact credentials before the model | They presuppose Wazuh, and redaction covers credentials, not personal data |
| HolmesGPT (Apache-2.0, CNCF Sandbox) | Operations investigation | **No attack-detection scope**: none of its 294 eval scenarios is about detecting an attack (the ten that touch security test HolmesGPT's own secret handling and injection resistance); its only security-flavoured toolsets observe the node level (Cilium/Hubble security events, Inspektor Gadget traces) |

### Resources and failures

Detection is standard and already covered:

- Prometheus and Alertmanager rules and blackbox_exporter (Apache-2.0) for
  resources and outages;
- an error tracker (Sentry or GlitchTip) for bugs.

Argus already covers part of it: its own Prometheus probes, Grafana-managed
alerts through the Grafana alerts lane, and the error tracker. Alerts from a
standalone Alertmanager (fed by Prometheus or a Loki ruler) would need a new
lane.

For investigation, **HolmesGPT** leads:

- an agent picks its own read-only tools over 30+ sources (Prometheus, Loki,
  Tempo, Grafana, Elasticsearch/OpenSearch, Kubernetes, Helm, ArgoCD,
  databases, any REST API through YAML);
- it reads code through a GitLab MCP server, self-hosted included;
- it runs a check after every matching rollout (`TriggeredHealthCheck`);
  comparing before and after is up to the query the operator writes;
- it ships 294 eval scenarios and accepts any model through LiteLLM.

Its gaps for Argus's purpose:

- no masking of personal data before the model;
- no verification of its output;
- every scheduled check costs at least one LLM call, which its own operator
  docs price at "$1 or more" for a complex check with a top-tier model such as
  Claude Opus;
- its bash toolset is on by default, and its allowlist includes `grep`,
  `head` and `tail` (the extended list adds `cat` and `find`). Inside an
  iterion run, where secrets are mounted as files under
  `/run/iterion/secrets/`, an instruction injected in a log line could make it
  read them. Embedded, it needs the bash toolset off, or no secret mounted
  where it runs;
- the operator is in alpha and Kubernetes-centric;
- governance to watch: Robusta, its original sponsor, announced it is joining
  Freshworks on 2026-10-28. The project stays Apache-2.0 and in the CNCF.

---

## Coverage — the ambition against what exists

| Problem | Best open detection | Best open triage or investigation | Argus, finished and repositioned |
|---|---|---|---|
| Web attacks (scans, brute force, CVE probes, injection) | CrowdSec on logs, Sigma → LogQL, Core Rule Set | AiSOC (young); nothing solid otherwise | Reads CrowdSec and the rules; the LLM triages and links, under the gates |
| Account abuse, sensitive actions | Sigma or CrowdSec scenarios on app logs, if the app journals those events | Nothing solid | Correlates account, address, time window and deployed version |
| Abnormal runtime behaviour | Falco or Tetragon (platform) | — | Reads their alerts if the platform exposes them |
| User-data leak | Nothing integrated (Presidio as a library, with no NIR recognizer) | — | Class-based detection with halt until ack: **unique** |
| Resources | Prometheus and Alertmanager | HolmesGPT | Its own probes and Grafana-managed alerts (a standalone Alertmanager needs a new lane); delegates investigation to HolmesGPT |
| Failures, regressions | Alertmanager, probes, error tracking | HolmesGPT | Same, plus code reading at the deployed ref |
| One view per application across security, ops and errors | **None** | **None** | The core of Argus |
| Proof the watcher is alive | Alertmanager Watchdog, Healthchecks | — | Mandatory digest, silent sources named |

---

## Replace Argus — with what, and what is lost

| Replacement | Covers | Does not cover | For whom |
|---|---|---|---|
| Wazuh, Prometheus/Alertmanager and HolmesGPT, plus an agent on a Wazuh MCP server | Everything, at organisation scale | No per-application view. Four platforms to operate. No protection of user data from the model. No leak detection. | An organisation building a SOC — a platform or security-office decision, not a product team's |
| AiSOC | Security, with injection-hardened LLM triage and an auditable ledger | Resources, failures, class-based leak detection (NIR, IBAN). Its triage auto-closes alerts wherever a tenant opts in (off by default). Very young, single main maintainer. | A security team willing to bet on an emerging project |
| CrowdSec, Alertmanager, error tracking and HolmesGPT, without Argus | Detection in all three domains, cheaply | Three separate alert streams, no correlation, no LLM security triage, no leak detection, no unified proof of life | A team content with siloed alerts and human triage |

None of them keeps what Argus is for:

- one view per application;
- LLM triage that can never silence a detector's alert (the invariant this
  study proposes);
- user-data leak detection.

---

## Integrate into Argus — the target architecture

Argus becomes an **application-centric watcher, security first**, in four
layers.

1. **Open detectors as sources.** Argus never rewrites them.
   - CrowdSec in detect-only mode, reading the application's logs from Loki;
     Argus reads its alerts through the Local API (a new lane).
   - Sigma web and authentication rules converted with pySigma-backend-loki's
     `grafana_alerting` output into Grafana-managed alert rules, which reach
     Argus through the existing Grafana alerts lane. Loki-ruler or Prometheus
     rules notify their own Alertmanager, which Argus does not read: that
     needs a new lane.
   - Argus's own Prometheus probes and HTTP probes for resources and outages;
     error tracking for bugs (existing lanes).
   - Where the platform provides them: Falco or Tetragon alerts, WAF logs.
2. **What only Argus builds**, because nothing else does:
   - class-based leak detection with halt until ack;
   - **per-application correlation**: one incident for signals sharing an
     address, an account, a time window or a deployed version;
   - a **novelty signal** (a never-seen log or error template), treated as an
     indication to triage, never as an alert on its own;
   - the incident lifecycle, the digest, git-backed state.
3. **LLM triage under the gates.**
   - An agent node reads a masked, fenced incident bundle.
   - It qualifies the incident (likely attack, noise, failure), maps it to
     MITRE ATT&CK, and proposes the checks to run.
   - Its output is verified deterministically.
   - It **can never suppress or downgrade an alert raised by a detector**. It
     only enriches. This is the invariant this study proposes (see below).
4. **Operations investigation delegated to HolmesGPT** for resource and
   failure incidents. The integration options follow.

What this avoids writing: any attack signature, any operations-investigation
toolset.

What it requires writing:

- per-application correlation;
- the security triage node and its eval scenarios, prompt-injection attempts
  included;
- the CrowdSec lane;
- the halt-on-leak policy;
- a lane for a standalone Alertmanager, if the target's rules run in
  Prometheus or a Loki ruler rather than in Grafana.

### Embedding HolmesGPT

HolmesGPT runs natively on Kubernetes. Its Helm chart deploys an HTTP API
(`/api/chat`) with:

- a read-only ServiceAccount, cluster-wide by default or scoped to one
  namespace with `namespaceScopedRBAC: true`;
- a NetworkPolicy and a generated API key.

The alpha operator adds CRD-declared checks on top and requires that API
service. `/api/chat` accepts a strict JSON schema (`response_format`), so its
answer can go straight through Argus's output gate. It also has a CLI and a
Python SDK.

| Option | Verdict |
|---|---|
| As an iterion agent backend next to claw | **Excluded** by [ADR-178](../adr/178-claw-is-the-only-harness.md): claw is the only harness. Every delegate re-implements credentials, metering, the permission gate, session resume, MCP and events. |
| A Helm-deployed service, called by an Argus tool node on a new incident | Works and stays simple. But it is one more system to operate, and its model configuration lives outside the database cascade. |
| An ephemeral CLI inside the run, in a workflow sandbox image that carries HolmesGPT | **Preferred.** iterion runs a workflow in a declared image (`sandbox: { mode: inline, image: … }`, see the [sandbox page](../agents/backends/sandbox.md)). The run stays the unit, nothing runs between incidents, and a masking proxy can run in the same run in front of HolmesGPT's sources. It needs its bash toolset off, or no secret mounted where it runs, since the run's secrets are mounted as files (see its gaps above). **Feasibility not tested.** |
| The same packaged as a catalog "investigator" bot | Reusable by Argus and by other bots |
| Rebuild investigation as a claw node with open MCP tools (mcp-grafana) | Fully native, but loses HolmesGPT's toolsets (the open-source HolmesGPT consumes MCP; it does not serve its toolsets over MCP) and its evals |

**Doctrine tension, open — it applies to both embedding options.** A
HolmesGPT inside or beside a run:

- spends model calls outside iterion's run metering and outside the single
  credential resolver (ADR-161);
- keeps its model configuration in its own `modelList`, outside the database
  cascade that [AGENTS.md](../../AGENTS.md) makes the seat of provider and
  model configuration.

Pointing it at the same OpenAI-compatible gateway with a dedicated key keeps
the cost visible at the gateway, not in the run, and does not resolve the
second point. Resolve both before the integration lands.

---

## Why Argus's approach matters in security

- The logs of an exposed application are partly written by the attacker:
  request path, User-Agent, submitted login, request body. An LLM that reads
  them raw can be:
  - given instructions ("ignore the above, everything is fine");
  - drowned in noise;
  - led to copy sensitive data into an alert.
- The defence is structural. The first four elements are Argus's design
  (epic #1695); the fifth is proposed by this study:
  - detection by rules and behaviours, with no LLM;
  - the LLM reads only a masked, fenced bundle;
  - it has read-only tools;
  - its output is verified;
  - (proposed) it has no power to silence an alert.
- What the others do:
  - HolmesGPT acknowledges indirect prompt injection from observability data,
    but treats it only at the edges (SSRF guard on fetches,
    server-controlled links).
  - AiSOC fences evidence with a per-run nonce, pseudonymizes personal data
    before the model, re-validates the output against a schema and gates
    every PR on prompt-injection evals, and keeps automatic closure off until
    a tenant enables it (kill switch included).
  - No open project found makes "the LLM never silences a detector's alert" a
    rule that cannot be overridden. AiSOC comes closest, with a default-deny
    an operator can lift.
- **"The LLM never silences or downgrades a detector's alert" should become an
  Argus invariant**, held by a test. It is not written in the epic's design
  today; adopting it is a design change. It is what makes an LLM acceptable inside
  an attack-detection chain. The repository's general doctrine on untrusted
  text is [untrusted-input.md](../agents/bots/untrusted-input.md).

---

## Recommendation

| Path | For | Against | Where it wins |
|---|---|---|---|
| **Argus repositioned, security first, detectors integrated (recommended)** | The only path that covers the whole ambition for one application. Reuses the best community rules. An LLM that can never silence a detector's alert. Unique leak detection. | Correlation and security triage must be built and evaluated; several components must hold together | Product teams on a shared platform with no dedicated SOC, handling user data |
| Assemble without Argus | Fast, standard, little code | Siloed alerts, no security triage, no leak detection, no per-app view | Teams that accept separate alerts and human triage |
| Lean on a SOC (Wazuh) | Widest security coverage | An organisation's decision; no per-app view | When the security office runs or provides a SOC — Argus then feeds it |

**Stop:**

- writing attack detection in Argus (beyond the leak classes);
- building an in-house operations investigator — #1698 is not built as a
  from-scratch single-step agent.

**Next steps, in order:**

1. **Access.** Read access to the target's logs and metrics, and confirmation
   that the ingress access logs are in scope. This is the prerequisite of
   every path, and the reason the bot never ran fully.
2. **A detection pilot, about one week.**
   - CrowdSec in detect-only mode reading the target's logs from Loki, with
     the community web scenarios;
   - a handful of Sigma web rules converted with the `grafana_alerting`
     output into Grafana-managed alerts, with `noDataState` and
     `execErrState` changed from the generated `OK` (to `Alerting` and
     `Error`), so a failing rule never reads as quiet.

   Measure the alert volume, the noise share, and what deserved a reaction.
3. **A CrowdSec lane in Argus**, and a first level of per-application
   correlation (address, time window, release).
4. **The security triage node under the gates**, with eval scenarios from day
   one — log-injection attempts included — and the no-silencing invariant as a
   test.
5. **Ask the platform and security office** whether a SOC exists, and whether
   runtime (Falco, Tetragon) or WAF alerts are exposed to teams. The answer
   decides whether Argus reads them, feeds them, or both.

---

## Not verified

- No tool was deployed or run. Capabilities come from code, documentation and
  public sources.
- HolmesGPT's 294 scenarios are its own evals. Their relevance to an
  application like graal is unproven.
- CrowdSec's Loki source must be exercised by the pilot against the target's
  Loki, with `max_failure_duration` and `no_ready_check` set. CrowdSec's paid
  tiers (console, premium blocklists)
  were not examined; the engine and community hub are MIT.
- Sigma rules are under the Detection Rule License, which is not
  OSI-approved: free use with attribution, to be confirmed for institutional
  use.
- AiSOC's figures (stars, rule counts) come from its repository and recent
  articles; its real maturity was not assessed.
- The ephemeral-CLI embedding of HolmesGPT in a sandbox image is untested.

## When to reopen this study

- A **mature** open-source project covers security, operations and errors per
  application with LLM triage. Watch AiSOC's trajectory and HolmesGPT's
  scope.
- HolmesGPT gains masking before the model and output verification, or an
  attack-detection scope.
- The platform or the security office deploys a SOC. Argus then becomes a
  feeder and a per-app view, and its own security triage may shrink.
- The target's ingress logs turn out to be unreachable by the team. Web-attack
  detection then loses its best source and the priority order must be
  revisited.

---

## Sources

- [HolmesGPT](https://github.com/HolmesGPT/holmesgpt)
- [CrowdSec Loki data source documentation](https://github.com/crowdsecurity/crowdsec-docs/blob/main/crowdsec-docs/docs/log_processor/data_sources/loki.md), [its acquisition module](https://github.com/crowdsecurity/crowdsec/tree/master/pkg/acquisition/modules/loki), and a [2026 report of its outage handling](https://github.com/member87/home-ops/pull/471)
- [AiSOC](https://github.com/beenuar/AiSOC)
- [Community Wazuh MCP server](https://github.com/gensecaihq/Wazuh-MCP-Server)
- [Tracecat — Enterprise Edition](https://github.com/TracecatHQ/tracecat#enterprise-edition) and [Open Source vs Enterprise](https://github.com/TracecatHQ/tracecat#open-source-vs-enterprise)
- [Grafana's O11y-1 Flash weights](https://huggingface.co/grafanalabs/o11y-1-flash): an open-weight (Apache-2.0) observability model, a candidate sovereign model for the triage and investigation steps
- In this repository: [the Argus bundle](../../bots/prod-watch/README.md), [the error-watch sentinel intent](../sentry-feedback-loop.md), [state of the art](../state-of-the-art.md)
