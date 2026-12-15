# The scratch image release-qualification.yml signs and promotes through
# _sign-image.yml, pushed to ghcr.io/<owner>/iterion-qualification only. One
# text file and a label, no RUN on the target platform: it builds for
# linux/amd64 and linux/arm64 on one amd64 runner without emulation.
FROM scratch AS marker
ARG QUALIFICATION_RUN=local
LABEL cloud.iterion.qualification-run=$QUALIFICATION_RUN
COPY qualification.txt /qualification.txt

# No Go binary this image ships carries the Exact build tag (ADR-181 D1).
# The exact-tag-probe stage reads the buildinfo of every Go binary in the
# marker stage, however it got there, and fails the build when one was
# built with the tag; the image this file builds is the last stage, made only
# once the probe passed, with the probe's report. internal/ciguard's
# exact_release_* tests pin this block in every Dockerfile an image workflow
# builds and run its command over fixture trees.
FROM --platform=$BUILDPLATFORM golang:1.27-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f AS exact-tag-probe
WORKDIR /exact-tag-probe
RUN --mount=type=bind,from=marker,target=/image \
    GOTOOLCHAIN=local go version -m /image > go-binaries && \
    awk -F '\t' 'function flush() { if (bin != "") print bin "\t" tags } !/^\t/ { flush(); bin = $0; tags = "-tags=" } $2 == "build" && $3 ~ /^-tags=/ { tags = $3; if ($3 ~ /iterion_exact/) { print "exact-tag-probe: " bin " refused, built with " $3 > "/dev/stderr"; bad = 1 } } END { flush(); exit bad }' go-binaries > report

FROM marker
COPY --from=exact-tag-probe /exact-tag-probe/report /usr/share/iterion/exact-tag-probe.txt
