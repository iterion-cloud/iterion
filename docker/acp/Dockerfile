# Use an isolated build context containing only the staged release files.
# The operator supplies a local Node image and runs the result by image ID.
ARG NODE_IMAGE
FROM ${NODE_IMAGE}
COPY --chmod=0555 iterion-acp-guest /usr/local/bin/iterion-acp-guest
COPY claude/package.json /opt/iterion/claude/
COPY claude/dist /opt/iterion/claude/dist/
COPY claude/node_modules /opt/iterion/claude/node_modules/
COPY --chmod=0555 claude/bin/claude /opt/iterion/claude/bin/claude
COPY codex/package.json /opt/iterion/codex/
COPY codex/dist /opt/iterion/codex/dist/
COPY codex/node_modules /opt/iterion/codex/node_modules/
COPY --chmod=0555 codex/bin/codex /opt/iterion/codex/bin/codex
USER 65534:65534
WORKDIR /tmp
ENTRYPOINT ["/usr/local/bin/iterion-acp-guest"]
