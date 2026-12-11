---
name: publish-static-site
description: Build the product documentation into a static site (GitBook blocks → MkDocs Material) and package it as a non-root nginx container image pushed to the operator's registry — the platform-agnostic half of Prody's publish tail. The attached deploy-target skill takes the image from there.
---

# publish-static-site — build, package, push

You turn the committed docs tree into ONE container image that serves the
site on port 8080 as a non-root user, and push it to the image repository
the workflow names. Where that image runs is the `deploy-target` skill's
business, not yours: you hand it an image reference, a port and a numeric
user, and it hands back a live URL.

Every step below was validated end-to-end. The non-obvious constraints are
called out — they are the ones that silently cost a pass when ignored.

## Inputs (from the calling workflow)

- `PRODUCT_DIR` — the GitBook-flavoured docs tree (never modified).
- `BASE_URL` — the URL the site will be served at; the site is built for
  `${BASE_URL}/` (root), one deployment per product.
- `IMAGE` — the image repository, no tag (e.g. `ghcr.io/<org>/prody-<product>`).
- `SLUG` — the deploy slug the deploy-target skill derives its scope and host
  from; empty means `prody-<product id>`. You only pass it on (§3).
- `TOOLS_REF` — the iterion-cloud/iterion ref the converter is fetched from.

## Credentials — none for the registry

This run holds no registry token, and must not: the server refuses one to a
run whose workflow holds a model-driven node — you, with a shell — and no
host-side registry push serves a run yet. The workflow's `publish_gate`
therefore ends the run `PUBLISH_UNAVAILABLE` before this skill is reached.
If you ARE reached, the push in step 2 has no credential: stop there, report
`deployed=false` and name that gap. Never look for a token in the workspace,
the environment or a mounted file.

`$DEPLOY_CREDENTIAL` belongs to the deploy-target skill — do not touch it
here, and never cat, echo, print or interpolate it.

## 1. Build

```sh
set -e
SCRATCH=/tmp/iterion-scratch/publish; rm -rf "$SCRATCH"; mkdir -p "$SCRATCH"
curl -fsSL "https://raw.githubusercontent.com/iterion-cloud/iterion/${TOOLS_REF}/bots/product-docs/deploy/gitbook_to_mkdocs.py" -o "$SCRATCH/gitbook_to_mkdocs.py"
python3 -m venv "$SCRATCH/venv" && "$SCRATCH/venv/bin/pip" -q install 'mkdocs-material' 'mkdocs>=1.6,<2'
"$SCRATCH/venv/bin/python" "$SCRATCH/gitbook_to_mkdocs.py" --src "$PRODUCT_DIR" --out "$SCRATCH/mk" --site-name "<title from the docs README, fallback: the product id>" --site-url "${BASE_URL}/"
( cd "$SCRATCH/mk" && "$SCRATCH/venv/bin/mkdocs" build --strict )
test -f "$SCRATCH/mk/site/index.html"
```

A converter or build failure is a stop-and-report: the converter fails
closed on constructs it does not know, and that is a finding to surface, not
something to patch around.

## 2. Package — one layer on a public non-root nginx base, no daemon

The sandbox has no container daemon. `crane` (from the bundle's
`devbox.json`) appends the built site as a single layer onto a public base
image and pushes the result — no Dockerfile, no build service.

Base image: `nginxinc/nginx-unprivileged:1.27-alpine` — serves
`/usr/share/nginx/html` on **port 8080** as **uid 101**. Both numbers are
what the deploy manifest must carry (a cluster that enforces `runAsNonRoot`
refuses a root image, and a non-root process cannot bind 80).

`DOCKER_CONFIG` points at scratch so nothing `crane` writes escapes the
scratch directory this bot is allowed to touch; every `crane` call in this
block runs with that export in scope.

```sh
set -e
: "${SCRATCH:?re-export it (step 1): an empty SCRATCH aims every path below at /}"
export DOCKER_CONFIG="$SCRATCH/.docker"           # nothing crane writes escapes scratch
rm -rf "$DOCKER_CONFIG"; mkdir -p "$DOCKER_CONFIG"; chmod 700 "$DOCKER_CONFIG"
trap 'rm -rf "$DOCKER_CONFIG"' EXIT               # …even if a step below fails
STAGE="$SCRATCH/layer"; rm -rf "$STAGE"; mkdir -p "$STAGE/usr/share/nginx/html"
cp -R "$SCRATCH/mk/site/." "$STAGE/usr/share/nginx/html/"
tar -C "$STAGE" -cf "$SCRATCH/site-layer.tar" usr
TAG="$(git -C "$PRODUCT_DIR" rev-parse --short=12 HEAD)"   # -C: your cwd is not the repo
crane --platform linux/amd64 append \
  -b nginxinc/nginx-unprivileged:1.27-alpine \
  -f "$SCRATCH/site-layer.tar" \
  -t "${IMAGE}:${TAG}"
DIGEST="$(crane digest "${IMAGE}:${TAG}")"        # the registry's own answer — and the push
IMAGE_REF="${IMAGE}@${DIGEST}"                    # is not done until it can give one
rm -rf "$DOCKER_CONFIG"
echo "IMAGE_REF=${IMAGE_REF}"                      # you need to SEE it: it goes in the manifest
```

- A push the registry refuses as unauthorized is the missing credential
  above: report it, never retry with a credential found elsewhere.
- **Deploy the DIGEST, not the tag.** `${IMAGE}:${TAG}` is a human-readable
  alias and nothing more. The tag is the docs commit, but the image's content
  is the docs *plus* the converter (`TOOLS_REF`) *plus* the floating
  `nginx-unprivileged` base — so an unchanged docs commit can carry different
  bytes under the same tag. Hand a deploy target that tag and the pod spec
  does not change, so nothing rolls out: the cluster keeps serving the image
  it pulled last time, and the workflow's truth gate (a 200 with a title)
  cannot tell a fresh site from a stale one. `${IMAGE}@${DIGEST}` moves
  whenever any of the three do, so the rollout is forced by construction and
  `imagePullPolicy` stops mattering.
- Never `docker`, never `buildx`, never a curl-installed daemon: the
  measured failure mode of a bot that improvises container tooling is a
  live URL that delivers nothing.

## 3. Hand-off to the deploy-target skill

Set, for the deploy skill's manifest:

- `IMAGE="${IMAGE_REF}"` — the DIGEST reference (`${IMAGE}@sha256:…`) the
  registry served, NEVER the `:${TAG}` alias. Report the tag in your summary
  for humans; deploy the digest.
- `PORT=8080`
- `runAsUser: 101` (nginx-unprivileged's numeric user — replace the skill
  manifest's default user, never leave a mismatch)
- `SLUG` = the workflow's deploy slug (`prody-<product id>` when empty)
- readiness probe path `/`

Then follow the deploy-target skill to the letter (namespace model,
manifest, rollout, URL validation) and return `${BASE_URL}/` only once the
rollout is healthy and the URL answers 200 with the site's title.

## Known refusals and their remedies (report, do not retry blindly)

- **`ImagePullBackOff` on a freshly created repository**: a first push to
  ghcr.io creates the package PRIVATE, and the deploy identity cannot create
  image-pull secrets. Report `deployed=false` with the remedy: make the
  package public once (GitHub → organisation → Packages → the package →
  Package settings → Change visibility → Public), then re-run the publish.
- **A base URL the platform will not serve** (the host the deploy skill
  derives from the slug differs from `BASE_URL`): report the two hosts as a
  mismatch instead of returning a URL the workflow's truth gate refuses.
