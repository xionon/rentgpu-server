# rentgpu server image

This image extends the official digest-pinned llama.cpp CUDA 13 server image
with one static Go supervisor. The supervisor owns a tailnet-only `tsnet`
listener and starts `llama-server` on a separate loopback-only port.

## Runtime contract

The image entrypoint is `rentgpu-supervisor`. Every container argument is
forwarded to `llama-server`; the supervisor appends the private host and port.
It rejects `--host`, `--port`, `--host=...`, `--port=...`, and `-p` arguments so
runtime input cannot expose the child listener.

Environment variables:

- `RENTGPU_LISTEN_ADDR` — tailnet listener, default `:8080`.
- `RENTGPU_CHILD_ADDR` — required to be loopback, default `127.0.0.1:8081`.
- `RENTGPU_LLAMA_SERVER` — child executable, default `/app/llama-server`.
- `RENTGPU_PROFILE` — profile name used with RunPod's automatic
  `RUNPOD_POD_ID` to derive `rentgpu-<profile>-<pod-id-prefix>`.
- `RENTGPU_TAILSCALE_HOSTNAME` — optional explicit hostname override for local
  testing; serving Pods derive it from the two variables above.
- `RENTGPU_TAILSCALE_AUTH_KEY` — one-use auth key; never passed to llama.cpp.
- `RENTGPU_TAILSCALE_STATE_DIR` — ephemeral node state, default `/tmp/rentgpu-tsnet`.

All other environment variables remain available to llama.cpp. The supervisor
overrides `LLAMA_ARG_HOST` and `LLAMA_ARG_PORT` for the child.

`GET /status` remains available after child failure and reports child state,
model readiness, active and total request counts, and lifecycle timestamps.
Other paths proxy to llama.cpp only while its health endpoint is ready.

## Logging and data handling

The supervisor emits only lifecycle messages and the numeric child exit code.
It has no access log, debug log, metrics, tracing, cache, database, queue, or
error tracker. Reverse-proxy errors become a fixed 503 response without
serializing their cause. Child stdout and stderr are discarded because their
third-party logging contract cannot guarantee prompt redaction.

Request paths, queries, headers, bodies, response bodies, environment values,
and child arguments are never written by the supervisor. Tests drive a marker
through request, response, status, cancellation, child-output, and child-exit
paths. Tailscale's verbose and user log callbacks are disabled. Credential
variables are removed from the child environment. The image audit separately
checks history, extracted filenames, and the shipped binary.

The image declares no public inference port. RunPod SSH can be enabled for
bring-up, but RunPod must not map or proxy port 8080.

## Repository commands

From the repository root:

```text
just rentgpu image-test
just rentgpu image-build
just rentgpu image-audit
just rentgpu image-publish
just rentgpu image-pin sha256:<digest>
```

Build and test target `linux/amd64`. Publication refuses a dirty worktree and
uses `ghcr.io/xionon/rentgpu-server:<12-character-commit>`.

## Security invariants

These are enforced by the program, not by convention or documentation. Runtime
configuration cannot switch them off.

- `llama-server` binds to loopback only. `RENTGPU_CHILD_ADDR` is rejected at
  startup unless it parses as a loopback address, and `--host`/`--port`
  arguments are refused so they cannot be overridden from the command line.
- Inherited `LLAMA_ARG_HOST` and `LLAMA_ARG_PORT` values are stripped from the
  child environment and replaced with values derived from the validated
  loopback address.
- Inference is reachable only through the authenticated `tsnet` listener. The
  supervisor never opens a listener on a host interface.
- The Tailscale auth key is removed from the child process environment and is
  never written to logs or status output. Configuration errors that involve a
  credential are reported without echoing its value.

## Building

```bash
docker buildx build --target test .        # unit tests, including -race
docker buildx build --load -t rentgpu-server .
```

The base images are pinned by digest. Update them deliberately, one at a time.

## Running

The entrypoint is `rentgpu-supervisor`. Every container argument is forwarded
to `llama-server`.

```bash
docker run --rm --gpus all \
  -e RENTGPU_TAILSCALE_AUTH_KEY="$TS_AUTHKEY" \
  -e RENTGPU_TAILSCALE_HOSTNAME=inference-node-1 \
  -v /models:/models \
  rentgpu-server -m /models/model.gguf
```

Use a one-use, pre-authorized, ephemeral Tailscale auth key. Ephemeral nodes
remove themselves from the tailnet when the container stops, which matters when
the host is a short-lived rented GPU.

`RENTGPU_TAILSCALE_HOSTNAME` is the portable way to name the node. It must
start with `rentgpu-` and otherwise be a valid DNS label, matching
`^rentgpu-[a-z0-9](?:[a-z0-9-]{0,53}[a-z0-9])?$`. The prefix keeps these nodes
identifiable on a tailnet shared with other machines.

The `RENTGPU_PROFILE` plus `RUNPOD_POD_ID` derivation is an optional
convenience for RunPod. It produces `rentgpu-<profile>-<pod-id-prefix>`. If
neither an explicit hostname nor a valid profile and pod ID is present, the
supervisor refuses to start rather than picking a name for you.

## License

Apache-2.0. See [LICENSE](LICENSE).
