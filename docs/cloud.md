# Cloud Mode

Cloud mode runs iterion as a multi-tenant **control plane for AI agents** — the
same Go core as the CLI, but with orgs, quotas, bound credentials, inbound
webhooks, and an audit trail, serving a shared always-on run engine over
HTTP/WS. Runs persist to a Mongo + S3-compatible blob store, and jobs dispatch
to a runner pool via NATS JetStream. Reading map:

| You want | Read |
|---|---|
| The platform overview + governed execution loop | [cloud-overview.md](cloud-overview.md) |
| Control plane / data plane internals | [cloud-architecture.md](cloud-architecture.md) |
| Deploy it (Helm, secrets, probes) | [cloud-deployment.md](cloud-deployment.md) + [chart README](../charts/iterion/README.md) |
| Operate it (orgs, quotas, DLQ, SMTP) | [cloud-admin-guide.md](cloud-admin-guide.md) |
| Trigger agent workflows from a forge / any system | [webhooks.md](webhooks.md) |
| Limits, metering, denial semantics | [quotas-and-limits.md](quotas-and-limits.md) |
| Every secret kind in one map | [secrets-reference.md](secrets-reference.md) |
| The REST surface | [cloud-rest-api.md](cloud-rest-api.md) |

## Architecture at a glance

| Component | Implementation | Role |
|---|---|---|
| **Server** | `iterion server` (`pkg/server/`) | HTTP/WS API + embedded studio + dispatch of runs to the queue |
| **Runner pod** | `iterion runner` (`pkg/runner/`) | Consumes the NATS queue, executes workflows, can launch a per-run sandbox pod via Kubernetes |
| **Queue** | NATS JetStream (`pkg/queue/`) | At-least-once delivery, distributed lease coordination |
| **Run store** | MongoDB + S3-compatible blob (`pkg/store/`) | Replaces the local `.iterion/` filesystem store |
| **Config** | `pkg/config/` | Reads env vars + YAML for Mongo/NATS/S3/Sandbox/Runner sections |
| **Metrics** | `pkg/cloud/metrics/` | Prometheus registry exposed on `/metrics` |

```yaml
# values.yaml — minimal example (see charts/iterion/values.yaml for the full schema)
config:
  mongo:
    uri: "mongodb://mongo:27017/iterion"
    database: "iterion"
  nats:
    url: "nats://nats:4222"
  s3:
    endpoint: "https://s3.example.com"
    bucket: "iterion-runs"
    region: "us-east-1"
    usePathStyle: true
```

## Deploy

- **Helm (OCI registry)**:

  ```bash
  helm upgrade --install iterion \
    oci://ghcr.io/iterion-cloud/charts/iterion \
    --version <semver> \
    -f values.yaml
  ```

  The chart is published to GHCR on every release (job `publish-chart` in `.github/workflows/release.yml`); pick a `--version` from the [iterion releases](https://github.com/iterion-cloud/iterion/releases). It bundles server + runner Deployments, KEDA-based runner autoscaling on queue depth, and optional sandbox RBAC for per-run pods. To install from a local checkout instead (chart hacking, unreleased fixes), use `helm upgrade --install iterion ./charts/iterion -f values.yaml`.
- **Local stack** for testing cloud mode end-to-end: `task cloud:up` (i.e. `docker compose -p iterion-cloud -f docker-compose.cloud.yml up -d --build`) brings up Mongo + NATS + SeaweedFS (the S3 object store, as in prod) + iterion server + runner — see [`docker/`](../docker/) for the bucket init and the S3 identity; `task cloud:test:s3` runs the S3 compatibility bench against it. Its first boot pins the secrets key (`ITERION_SECRETS_KEY`, the dev default or a root `.env` override) to the id `default` in the Mongo volume ([the key id pins](secrets-reference.md#the-key-id-pins)): to change the key afterwards, give the new one a new id in `.env` — `ITERION_SECRETS_KEYS=new=<base64 key>` and `ITERION_SECRETS_KEY_ID=new`, plus `default=<old key>,` in front when the old records must still open — or start from a fresh volume (`task cloud:down`, which drops the volumes, then `task cloud:up`); a new `ITERION_SECRETS_KEY` alone refuses the server's boot
- **Container image**: `ghcr.io/iterion-cloud/iterion:latest` (built by `.github/workflows/image.yml` on every main push and tag; scanned by `.github/workflows/trivy.yml` post-build and weekly — non-blocking, findings land in the repo Security tab)
- **Health probes**: `GET /healthz` (liveness, always 200 — including through a drain) and `GET /readyz` (503 while draining or when Mongo is unreachable; a NATS/S3/Valkey failure reports `degraded` and still answers 200). The runner serves the same pair on its metrics port. See [probes-and-graceful-shutdown.md](probes-and-graceful-shutdown.md)
- **Auth**: JWT/cookie based — `ITERION_JWT_SECRET` signs access tokens issued by login/refresh, `ITERION_SECRETS_KEY` seals credentials, API clients present the access JWT as `Authorization: Bearer`, the `__Host-iterion_auth` cookie, or WS `?t=`, and health/auth bootstrap endpoints are auth-exempt

---

👉 **For deployment, secrets, NetworkPolicy egress, observability, resume and migration from a filesystem store, see the full operator runbook: [cloud-deployment.md](cloud-deployment.md).**
