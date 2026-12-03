# syntax=docker/dockerfile:1
# Audited Summa42 sandbox image: the execution environment for agentic Attempts
# (M1A-T3/T8) and for the M1A-T6 bare-harness parity baseline.
#
# Build from the repository root so the proxy bridge can be compiled from the
# main module and the shell entrypoint can be installed beside it:
#
#   docker build -f deploy/sandbox/Dockerfile \
#     -t ghcr.io/sofiaflux/summa42-sandbox:dev .
#
# The image satisfies the M1A-T1 §2.2 image-adoption audit: no VOLUME, the
# expected /usr/local/bin/s42-entrypoint ENTRYPOINT, no setuid/setgid binaries,
# no container/ssh/sudo CLIs, and no pre-baked model auth directories.
ARG NODE_VERSION=22
ARG GO_VERSION=1.27.4

FROM golang:${GO_VERSION}-bookworm AS gotoolchain

FROM node:${NODE_VERSION}-bookworm-slim

ARG CLAUDE_CODE_VERSION=2.1.334
ARG NPM_REGISTRY=https://registry.npmjs.org
ARG CLAUDE_CODE_PLATFORM=linux-x64

ENV DEBIAN_FRONTEND=noninteractive \
    HOME=/tmp/home \
    GOPATH=/tmp/go \
    GOCACHE=/tmp/go-cache \
    GOMODCACHE=/tmp/go-mod \
    GOTMPDIR=/tmp/go-tmp \
    GOTOOLCHAIN=local \
    PATH=/usr/local/go/bin:/usr/local/bin:/usr/local/sbin:/usr/sbin:/usr/bin:/sbin:/bin

RUN apt-get update \
 && apt-get install -y --no-install-recommends \
      ca-certificates curl git jq make passwd python3 \
 && rm -rf /var/lib/apt/lists/*

# Pinned Go toolchain, matching the repository's go.mod. Copied from the
# official Go image so the build never depends on a mirror or redirect.
COPY --from=gotoolchain /usr/local/go /usr/local/go
RUN go version

# Pinned Claude Code harness: the first-slice PREPAID_QUOTA agentic harness.
# npm sometimes skips the platform-native optional dependency in a container
# build, so fetch it explicitly and place it in the global node_modules tree
# where cli-wrapper.cjs resolves it. Both registries support byte ranges, so
# the download resumes instead of restarting after a reset connection.
RUN npm config set registry "${NPM_REGISTRY}" \
 && npm install -g --no-fund --no-audit "@anthropic-ai/claude-code@${CLAUDE_CODE_VERSION}" \
 && for attempt in 1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20; do \
      curl -fLsS -C - -o /tmp/claude-native.tgz \
        "${NPM_REGISTRY}/@anthropic-ai/claude-code-${CLAUDE_CODE_PLATFORM}/-/claude-code-${CLAUDE_CODE_PLATFORM}-${CLAUDE_CODE_VERSION}.tgz" \
      && break; \
      echo "native package download attempt $attempt failed" >&2; sleep 2; \
    done \
 && tar -tzf /tmp/claude-native.tgz >/dev/null \
 && mkdir -p "/usr/local/lib/node_modules/@anthropic-ai/claude-code-${CLAUDE_CODE_PLATFORM}" \
 && tar -xzf /tmp/claude-native.tgz \
      -C "/usr/local/lib/node_modules/@anthropic-ai/claude-code-${CLAUDE_CODE_PLATFORM}" --strip-components=1 \
 && rm -f /tmp/claude-native.tgz \
 && npm cache clean --force \
 && claude --version

# Audited entrypoint: writable HOME, loopback TCP -> proxy Unix socket bridge,
# Box-supplied wall-time wrapper, then exec of the harness argv. The script is
# the only process launcher; the Go helper only listens and forwards bytes, so
# no new process-start allowlist entry is needed (M1A-T3 design, section 2.2).
COPY go.mod go.sum /src/
COPY deploy/sandbox/entrypoint /src/deploy/sandbox/entrypoint
RUN mkdir -p /tmp/home /tmp/go-tmp /tmp/go-cache /tmp/go-mod \
 && cd /src \
 && CGO_ENABLED=0 GOFLAGS=-mod=mod go build -trimpath -buildvcs=false -ldflags='-s -w' \
      -o /usr/local/bin/s42-bridge ./deploy/sandbox/entrypoint \
 && install -m 0755 /src/deploy/sandbox/entrypoint/s42-entrypoint /usr/local/bin/s42-entrypoint \
 && rm -rf /src

# Unprivileged runtime identity used by the Box (--user=65532:65532).
RUN groupadd --gid 65532 s42 \
 && useradd --uid 65532 --gid 65532 --no-create-home --home-dir /tmp/home --shell /bin/false s42

# Image-adoption audit invariants: strip every setuid/setgid bit rather than
# trusting the base image.
RUN find / -xdev \( -perm -4000 -o -perm -2000 \) -print -exec chmod a-s {} + || true

# ...and remove container, SSH and privilege-escalation CLIs if a base layer
# pulled them in.
RUN for bin in docker podman nerdctl ssh sudo; do \
      for dir in /bin /sbin /usr/bin /usr/sbin /usr/local/bin /usr/local/sbin; do \
        rm -f "$dir/$bin"; \
      done; \
    done

# No pre-baked model auth directories, package caches, or scratch state.
RUN rm -rf /root/.claude /root/.codex /root/.gemini /root/.copilot /root/.commandcode \
           /root/.npm /root/.npmrc /root/.cache /tmp/* \
 && mkdir -p /tmp/home /tmp/go-tmp /tmp/go-cache /tmp/go-mod \
 && chown -R 65532:65532 /tmp/home /tmp/go-tmp /tmp/go-cache /tmp/go-mod

USER 65532:65532
WORKDIR /workspace
ENTRYPOINT ["/usr/local/bin/s42-entrypoint"]
