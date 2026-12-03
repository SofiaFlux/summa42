# Summa42 sandbox image (`deploy/sandbox`)

The OCI image that runs agentic Attempts (`M1A-T3`, `M1A-T8`) and the
bare-harness half of the `M1A-T6` parity benchmark. Both halves run in the
**same pinned image**, so a parity result compares executors, not toolchains.

The image follows the image-adoption contract in
`docs/superpowers/specs/2026-11-26-agentic-workspace-executor-design.md` §2.2:

- no `VOLUME` declarations;
- `ENTRYPOINT` is `/usr/local/bin/s42-entrypoint`;
- no setuid/setgid binaries;
- no `docker`, `podman`, `nerdctl`, `ssh`, or `sudo` binaries;
- no pre-baked model authentication directories (`~/.claude`, `~/.codex`, ...);
- credentials never enter the image: the Box injects them on the far side of
  `/run/s42-proxy/proxy.sock`.

## Contents

| Component | Version source |
| --- | --- |
| Base | `node:22-bookworm-slim` (override with `NODE_VERSION`) |
| Go | `GO_VERSION` build arg, default `1.27.4` |
| Claude Code | `CLAUDE_CODE_VERSION` build arg, default `2.1.334` |
| Harness | `claude` (first-slice `PREPAID_QUOTA` harness) |
| npm registry | `NPM_REGISTRY` build arg, default `https://registry.npmjs.org` |

Also installed: `git`, `python3`, `make`, `jq`, `curl`, `ca-certificates`.

If the npm registry is slow or resets, point the build at a mirror and raise
the retry budget (the native Claude Code tarball is ~190 MB):

```bash
docker build -f deploy/sandbox/Dockerfile \
  --build-arg NPM_REGISTRY=https://registry.npmmirror.com \
  -t ghcr.io/sofiaflux/summa42-sandbox:dev .
```

## Build

Build from the **repository root**; the proxy bridge is compiled from the main
Go module and the POSIX shell entrypoint is installed beside it:

```bash
docker build -f deploy/sandbox/Dockerfile \
  -t ghcr.io/sofiaflux/summa42-sandbox:dev .
```

Pin the tool versions for a benchmark round instead of relying on defaults:

```bash
docker build -f deploy/sandbox/Dockerfile \
  --build-arg GO_VERSION=1.27.4 \
  --build-arg CLAUDE_CODE_VERSION=2.1.334 \
  -t ghcr.io/sofiaflux/summa42-sandbox:2026-12-02 .
```

## Publish and pin by digest

The Project manifest rejects tag-only images; `sandbox_image` must be
`<registry>/<image>@sha256:<digest>`.

```bash
docker push ghcr.io/sofiaflux/summa42-sandbox:2026-12-02
docker image inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' \
  ghcr.io/sofiaflux/summa42-sandbox:2026-12-02
```

Use the resulting `ghcr.io/sofiaflux/summa42-sandbox@sha256:...` reference in
the Project manifest.

## Audit the image before first use

`agentic-probe` runs the Box's real image audit (inspect + offline scan) and a
verified container create/inspect/start. It needs no model call, so it can be
run before any credential or budget exists:

```bash
go build -o /tmp/summa42-box ./cmd/summa42-box

/tmp/summa42-box agentic-probe \
  --image ghcr.io/sofiaflux/summa42-sandbox@sha256:<digest> \
  -- claude --version
```

Expected result:

```json
{
  "image_audit_passed": true,
  "inspect_verified": true,
  "exit_code": 0
}
```

A rejection names the finding (`SETUID:`, `CLI:`, `AUTH:`, a `VOLUME`, or a
wrong entrypoint) and the image must be rebuilt, not waived.

Manual spot-check of the same invariants:

```bash
docker run --rm --network=none --user=65532:65532 \
  ghcr.io/sofiaflux/summa42-sandbox@sha256:<digest> \
  sh -c 'find / -xdev -perm /6000; command -v ssh sudo docker podman nerdctl'
```

## Runtime contract

- The container runs as UID/GID `65532:65532` with `--read-only`,
  `--cap-drop=ALL`, `--security-opt=no-new-privileges`, and `--network=none`.
- The Box mounts `/workspace` (read-write) and `/run/s42-proxy` (read-only).
- `s42-entrypoint` is a POSIX shell script. It creates `/tmp/home` on the `/tmp`
  tmpfs, sets `HOME`, `TMPDIR`, `GOTMPDIR`, `GOCACHE`, and `GOMODCACHE`, starts
  the Go `s42-bridge` helper on `127.0.0.1:80` -> `/run/s42-proxy/proxy.sock`,
  then `exec`s the harness. Port 80 is intentional: the Box sets
  `ANTHROPIC_BASE_URL=http://127.0.0.1/provider/anthropic`. Docker sets
  `net.ipv4.ip_unprivileged_port_start=0` inside containers, so UID 65532 may
  bind it without capabilities; if a runtime does not, the entrypoint fails
  with a clear `listen on 127.0.0.1:80` error.
- `S42_WALL_SECONDS` bounds the harness run with `timeout -s KILL`; on expiry
  the entrypoint exits `137` (`128+SIGKILL`). When the variable is absent the
  host-side Attempt context remains the authority. The entrypoint is the only
  process launcher, so the architecture gate needs no new allowlist entry.
- With no proxy socket mounted (for example during the offline image audit) the
  entrypoint logs that the bridge is not started and still runs the command.

## Rebuild policy

Rebuild and re-approve the digest whenever the harness, the Go toolchain, or the
base distribution changes, then repeat the `M1A-T6` benchmark. The image is
Owner-approved Project data; an agent never selects or mutates it.
