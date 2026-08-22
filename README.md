# rentgpu server image

This image extends the official digest-pinned llama.cpp CUDA 12.8 server image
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
- `RENTGPU_TAILSCALE_HOSTNAME` — tailnet node name. Must match
  `^rentgpu-[a-z0-9](?:[a-z0-9-]{0,53}[a-z0-9])?$`.
- `RENTGPU_PROFILE` — optional. With RunPod's automatic `RUNPOD_POD_ID` it
  derives `rentgpu-<profile>-<pod-id-prefix>` when no explicit hostname is set.
- `RENTGPU_TAILSCALE_AUTH_KEY` — one-use auth key; never passed to llama.cpp.
- `RENTGPU_TAILSCALE_STATE_DIR` — ephemeral node state, default `/tmp/rentgpu-tsnet`.
- `RENTGPU_CHILD_UID` / `RENTGPU_CHILD_GID` — the unprivileged user llama.cpp
  runs as, default `65534`. Must not be `0`.
- `RENTGPU_IDLE_TIMEOUT` — optional positive Go duration such as `15m`. When
  set, `RUNPOD_POD_ID` and RunPod's pod-scoped `RUNPOD_API_KEY` must also be
  present.

All other environment variables remain available to llama.cpp. The supervisor
overrides `LLAMA_ARG_HOST` and `LLAMA_ARG_PORT` for the child.

`GET /status` remains available after child failure and reports child state,
model readiness, active and total request counts, idle-shutdown state, and
lifecycle timestamps. Other paths proxy to llama.cpp only while its health
endpoint is ready.

## Idle self-termination

When `RENTGPU_IDLE_TIMEOUT` is configured, the interval begins when the model
first becomes ready and resets when the last activity-bearing response ends.
Normal and streaming responses remain active until the reverse proxy finishes
them, so they block deletion across the idle threshold. `/status`, `/health`,
`/metrics`, and `/v1/models` are probes and do not extend the interval.

At expiry the supervisor atomically blocks new inference, logs a fixed
lifecycle reason, and makes one `runpodctl remove pod $RUNPOD_POD_ID` attempt.
The legacy command shape is intentional: RunPod's current pod-scoped
credential path rejects the newer noun-first self-command
([runpodctl#293](https://github.com/runpod/runpodctl/issues/293)). CLI stdout,
stderr, and errors are discarded. A failed attempt is not retried; serving
resumes and the independent provider hard deadline remains the fallback.

Before loading a model, the supervisor runs `llama-server --list-devices` with
the same unprivileged identity and filtered environment used for inference. It
refuses to start the serving child unless at least one CUDA device is visible.
`GET /status` reports only the resulting accelerator state and device count;
the bounded probe output is never logged or returned.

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
variables are removed from the child environment.

Idle deletion necessarily gives `runpodctl` the supervisor's inherited
pod-scoped credential. The command receives only the validated Pod ID, and its
stdout, stderr, and returned error are never logged or exposed through status.

The image declares no public inference port, and the listener port must not be
mapped, forwarded, or proxied by the host provider. Doing so would place
inference on a public interface, which is the thing the tailnet listener exists
to avoid.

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
- llama.cpp runs under a distinct unprivileged UID. Removing a variable from
  the child's environment does not hide it from a process sharing the
  supervisor's UID, which could read `/proc/1/environ` and the tailnet node
  keys directly. `RENTGPU_CHILD_UID` and `RENTGPU_CHILD_GID` are rejected when
  set to `0`, and the state directory is `0700` and owned by the supervisor.

### Model file permissions

Because llama.cpp no longer runs as root, model files and any GPU device nodes
must be readable by `RENTGPU_CHILD_UID`. Models written by a root bootstrap
process at mode `0644` are fine. If yours are not, set `RENTGPU_CHILD_UID` to
the owning user rather than reaching for `0`, which the supervisor refuses.

## Building

```bash
docker buildx build --target test .        # unit tests, including -race
docker buildx build --load -t rentgpu-server .
```

The base images are pinned by digest. Update them deliberately, one at a time.

## Running

```bash
docker run --rm --gpus all \
  -e RENTGPU_TAILSCALE_AUTH_KEY="$TS_AUTHKEY" \
  -e RENTGPU_TAILSCALE_HOSTNAME=rentgpu-inference-1 \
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
