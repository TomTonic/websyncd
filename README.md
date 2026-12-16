# websyncd

websyncd is a small Go daemon that keeps a local file in sync with a remote HTTP resource using HEAD/GET, optional webhooks/SSE, and robust polling fallback.

See [What's new](NEWS.md) for the new and changed features of each release.

## Features

- **Bandwidth-efficient polling** — issues a `HEAD` request first; only fetches the full body with `GET` when the resource has actually changed (using `ETag` / `Last-Modified` conditional headers).
- **Webhook trigger** — listens for `POST /` on a configurable address so external systems can push an immediate sync without waiting for the next poll tick.
- **Resource event stream (SSE) trigger** — connects to a Server-Sent Events endpoint and triggers a sync on every event, with automatic reconnection on failure (exponential backoff with jitter).
- **HTTP/3 Auto-Upgrade** — enabled by default; the first request to an origin uses TCP and the `Alt-Svc` response header is parsed. If the server advertises `h3`, subsequent requests automatically use HTTP/3 (QUIC). A per-origin cooldown prevents repeated QUIC attempts when UDP is blocked. Set `ENABLE_HTTP3=false` to opt out entirely.
- **Atomic file writes** — writes to a temporary file in the same directory, then renames it into place, so readers never see a partial file.
- **Instance locking** — holds an exclusive `flock` on a lock file in `$TMPDIR` (keyed by a SHA-256 of the resource URL + output path) to prevent two daemons from racing over the same file. The operating system releases the lock when the process exits, even after `SIGKILL` or an OOM kill, so a restarted instance can start immediately.
- **Graceful shutdown** — handles `SIGINT` / `SIGTERM` and stops all goroutines cleanly.
- **Operational logging** — emits detailed sync diagnostics: trigger source, download decision, local replace/skip decision, protocol (`HTTP`/`HTTPS` + HTTP version), transfer rate, size delta, and freshness delta.
- **Heartbeat endpoints** — optional probe endpoints for orchestration: `GET /healthz` (liveness: internal ticker running and no sync stuck, independent of upstream availability) and `GET /readyz` (readiness: a sync has succeeded and the last 3 syncs did not all fail).
- **Secret-safe logging** — URLs are redacted in logs, probe responses and error messages: credentials (`user:password@`) are removed and query values are replaced by `REDACTED` (e.g. `https://example.com/feed?token=REDACTED`), so access tokens in `RESOURCE_URL` or `RESOURCE_EVENT_URL` do not end up in container logs.
- **Container-friendly configuration** — all settings are read from environment variables; no config files required.

## Usage

### Build

```sh
go build -o websyncd ./cmd/websyncd
```

### Version

```sh
./websyncd --version
```

prints the version, commit and build date. The same information is logged at startup, and every HTTP request carries the header `User-Agent: websyncd/<version> (+https://github.com/TomTonic/websyncd)`.

### Run

```sh
RESOURCE_URL=https://example.com/data.json \
OUTPUT_PATH=/var/data/data.json \
./websyncd
```

### Docker

Pull the published image from GHCR:

```sh
docker pull ghcr.io/tomtonic/websyncd:latest
```

The image runs as the unprivileged user `65532:65532`, contains no shell tools beyond Alpine's base, and has a built-in `HEALTHCHECK` (`websyncd healthcheck`, see below). It sets `HEARTBEAT_ADDR=:8081` inside the container so the health check works out of the box; set `HEARTBEAT_ADDR=` (empty) to disable the probe endpoints, the health check then always passes.

Run a single sync service with a named volume (Docker initializes it with the image's `/data` owner, so no chown is needed):

```sh
docker run --rm \
  -e RESOURCE_URL=https://example.com/data.json \
  -e OUTPUT_PATH=/data/data.json \
  -e MAX_DOWNLOAD_BYTES=10MiB \
  -v websyncd-data:/data \
  ghcr.io/tomtonic/websyncd:latest
```

With a **bind mount**, the host directory must be writable for UID 65532, or the container must run as the directory owner (see [File permissions](#file-permissions)):

```sh
mkdir -p data
docker run --rm --user "$(id -u):$(id -g)" \
  -e RESOURCE_URL=https://example.com/data.json \
  -e OUTPUT_PATH=/data/data.json \
  -v "$(pwd)/data:/data" \
  ghcr.io/tomtonic/websyncd:latest
```

**`OUTPUT_FILE_ATTRIBUTES` and non-root:** setting a different owner/group requires `chown`, which an unprivileged user cannot do; websyncd then refuses to start and explains why. Run the container as root (`--user 0:0`) when you need `OUTPUT_FILE_ATTRIBUTES` with a foreign UID/GID. Setting only the mode, with the container's own UID/GID, works without root. See [File permissions](#file-permissions).

### Health check command

```sh
websyncd healthcheck          # checks /healthz on HEARTBEAT_ADDR
websyncd healthcheck readyz   # checks /readyz instead
```

The command reads `HEARTBEAT_ADDR` (wildcard hosts such as `:8081` or `0.0.0.0:8081` are queried via loopback), prints the probe response, and exits `0` if the probe returns `200 OK`, `1` otherwise. With an empty `HEARTBEAT_ADDR` it prints a note and exits `0`. This is what the image's `HEALTHCHECK` runs; for Kubernetes, prefer HTTP probes on the same endpoints.

An example `docker-compose.yaml` is included that runs two services writing into the same named volume `data`:

- `adguard-filter-updater` downloads `https://adguardteam.github.io/AdGuardSDNSFilter/Filters/filter.txt` into `/data/adguard-filter.txt` and keeps it in sync with the online version.
- `stevenblack-hosts-updater` downloads `https://raw.githubusercontent.com/StevenBlack/hosts/master/hosts` into `/data/stevenblack-hosts.txt` and keeps it in sync with the online version.

Start both services:

```sh
docker compose up -d
docker compose cp adguard-filter-updater:/data/adguard-filter.txt .
```

Mount the same volume into the containers that consume the files.

### File permissions

websyncd writes each download to a temporary file in the output directory and renames it over `OUTPUT_PATH`. The user websyncd runs as therefore needs:

| Access | Why |
|---|---|
| Write and search (`wx`) permission on the output directory | To create the temporary file and rename it. If the directory is missing, write permission on the closest existing parent, to create it. |
| Read permission on an existing output file | An identical download does not replace the file; websyncd compares it with the existing one. |
| Ownership of an existing output file, or root | Without `OUTPUT_FILE_ATTRIBUTES`, the replacement gets the owner and group of the file it replaces. Giving a file to another user needs root (another group works if websyncd is a member of it). |
| Root | `OUTPUT_FILE_ATTRIBUTES` with an owner or group other than websyncd's own. |

In a directory with the sticky bit (such as `/tmp`), only root, the file's owner and the directory's owner can replace a file. A read-only mount (`:ro`) cannot work.

websyncd checks all of this at startup, before it makes any request, by trying the file operations of a sync on a probe file. If a sync could not store its result, websyncd logs a diagnostic and exits with status `1`. The check runs again before every sync: a permission problem that appears while websyncd runs fails that sync without contacting the server, counts toward `/readyz`, and is retried with backoff. The diagnostic names the user websyncd runs as, the owner and mode of the output directory and file, and the fixes:

```text
Cannot start: cannot keep the owner of existing file /etc/coredns/denylist.d/hosts.txt: operation not permitted.
  running as: uid=65532 gid=65532 groups=65532
  /etc/coredns/denylist.d: owner=65532:65532 mode=drwxr-xr-x
  /etc/coredns/denylist.d/hosts.txt: owner=0(root):0(root) mode=-rw-r--r--
  without OUTPUT_FILE_ATTRIBUTES, websyncd gives the new file the owner and group of the file it replaces; giving a file to another user needs root.
  fix one of:
    1. give /etc/coredns/denylist.d/hosts.txt to uid 65532: on the Docker host: chown 65532:65532 <host path of /etc/coredns/denylist.d/hosts.txt> (or delete the file)
    2. run the container as root: user: "0:0" (compose) or --user 0:0 (docker run)
  see https://github.com/TomTonic/websyncd#file-permissions
```

**In a container**, the image runs as `65532:65532`. Fix permission problems in one of two ways:

1. Give the host directory, and an output file that already exists, to UID 65532. Run this on the Docker host, with the host path of the mounted directory:

   ```sh
   sudo chown 65532:65532 /srv/denylists            # the directory mounted into the container
   sudo chown 65532:65532 /srv/denylists/hosts.txt  # an output file written by an earlier version
   ```

   With directory mode `0755` and file mode `0644` (the default), other containers that mount the same directory, such as a DNS server, can still read the files. Named volumes need none of this: Docker initializes them with the owner of the image's `/data`.
2. Run the container as root: `user: "0:0"` in compose, `--user 0:0` with `docker run`. This is also required for `OUTPUT_FILE_ATTRIBUTES` with a foreign owner.

**Upgrading from 0.2.x:** earlier images ran as root, so existing output directories and files usually belong to root. With the first way, change the owner of both.

**Without a container**, give the directory (and an existing output file) to the user that runs websyncd, or run websyncd as the owner of the directory, for example with `User=` in a systemd unit.

## CI and Release Workflows

- **CI** (`.github/workflows/ci.yaml`) checks that `go.mod`/`go.sum` are tidy, runs `go test ./... -race` with a coverage gate (every package must reach 80 % statement coverage), runs each fuzz test for 10s, runs a pinned `golangci-lint`, and builds Linux binaries for amd64, arm64, armv7 and armv6 (uploaded as artifacts).
- **govulncheck** (`.github/workflows/govulncheck.yaml`) fails on known vulnerabilities reachable from websyncd's code; it runs on every push and pull request and weekly, because advisories appear without code changes.
- All third-party actions are pinned by commit SHA; Renovate updates them and the pinned tool versions (`GOLANGCI_LINT_VERSION`, `GOVULNCHECK_VERSION`).
- **Release** (`.github/workflows/release.yaml`) runs on `v*` tag pushes, waits for successful CI completion for the same commit, and then
  - pushes a multi-arch image (linux/amd64, linux/arm64, linux/arm/v7, linux/arm/v6) with SBOM and build provenance to GHCR,
  - attests the build provenance of the binaries and the image,
  - creates a **draft** GitHub Release with the Linux binaries and a `SHA256SUMS` file. The maintainer replaces the generated placeholder notes and publishes the release.

### Versions and tags

Releases are tagged `vMAJOR.MINOR.PATCH` following [Semantic Versioning](https://semver.org); pre-releases use a suffix such as `v1.0.0-rc.1`. Any other `v*` tag makes the release workflow fail.

| Git tag        | Image tags pushed to `ghcr.io/tomtonic/websyncd`          | GitHub Release |
|----------------|-----------------------------------------------------------|----------------|
| `v1.2.3`       | `1.2.3`, `v1.2.3`, `1.2`, `1`, `latest`                   | draft          |
| `v1.2.3-rc.1`  | `1.2.3-rc.1`, `v1.2.3-rc.1` (no `latest`, `1.2` or `1`)   | draft, marked as pre-release |

Pin `1` or `1.2` to follow a major or minor line, a full version for reproducible deployments. Pre-releases never move `latest` or the major/minor tags.

To verify a downloaded binary:

```sh
sha256sum -c SHA256SUMS --ignore-missing
gh attestation verify websyncd-linux-amd64 --repo TomTonic/websyncd
```

### Environment Variables

| Variable             | Required | Default  | Description |
|----------------------|----------|----------|-------------|
| `RESOURCE_URL`       | yes      | —        | URL of the remote resource to sync. Must be a valid `http://` or `https://` URL.     |
| `RESOURCE_EVENT_URL` | no       | `—`      | If set, connect to this Server-Sent Events (SSE) stream and trigger a sync attempt on each event. Must be a valid `http://` or `https://` URL. See "Event stream" below for details. |
| `OUTPUT_PATH`        | yes      | —        | Local file path to write the resource to. Missing parent directories are created automatically (see "Atomic writes" below for their permissions). |
| `OUTPUT_FILE_ATTRIBUTES` | no   | `—`      | Optional output file attributes in format `uid:gid:mode` (for example `1000:1000:0644`). When set, replacements are written with exactly these owner/group/permissions. When unset and target exists, owner/group/permissions are inherited from the existing file. When unset and target does not exist, owner/group follow process defaults and permissions default to `ugo+r` (`0644`). |
| `POLL_INTERVAL`      | no       | `1h`    | How often to poll the remote resource (Go duration string, e.g. `30s`, `5m`). The minimum value is 5 seconds. Polls are driven by an internal 5s tick, so the interval is rounded up to a multiple of 5s (e.g. `7s` → 10s). The first poll happens one interval after startup; the sync at startup is separate. |
| `WEBHOOK_ADDR`       | no       | `—`      | If set, start an HTTP webhook server that accepts `POST /` to trigger an immediate sync attempt (e.g. `127.0.0.1:8080` or `:9000`). Must be `host:port` where `host` is an IP address, hostname, or empty and `port` is a numeric port. If the address cannot be bound (for example because the port is in use), websyncd exits with an error at startup. **The webhook has no authentication**: `:9000` listens on all interfaces, and anyone who can reach it can trigger syncs. Triggers are coalesced, so a flood causes at most one sync at a time, but each accepted trigger can still cause an upstream request. Bind to `127.0.0.1` or a private interface, or protect it with a firewall or reverse proxy. |
| `HEARTBEAT_ADDR`     | no       | `—`      | If set, start HTTP probe endpoints at this address (e.g. `127.0.0.1:8081` or `:8081`). `GET /healthz` reports liveness, `GET /readyz` reports readiness. See Heartbeat endpoints section for status codes. Must be `host:port` where `host` is an IP address, hostname, or empty and `port` is a numeric port. If the address cannot be bound, websyncd exits with an error at startup. |
| `HTTP_TIMEOUT`       | no       | `30s`    | Upper bound for each waiting phase of an HTTP request, not for its total duration: connection setup (TCP dial, TLS/QUIC handshake), the wait for the response headers, and the time the response body may stall without receiving any data. A download that keeps receiving data may take longer than this value. The `RESOURCE_EVENT_URL` stream has no body stall limit, because event streams can legitimately stay silent between events. |
| `LOCK_TTL`           | no       | —        | **Deprecated, ignored.** The instance lock no longer expires; it is released by the operating system when the holding process exits. If set, a warning is logged at startup. |
| `ENABLE_HTTP3`       | no       | `true`   | Set to `false` to disable HTTP/3 Auto-Upgrade entirely (useful when QUIC is blocked or causes problems). When `true` (default), the first request to an origin uses TCP; if the server's `Alt-Svc` response header advertises `h3`, subsequent requests use HTTP/3 (QUIC) automatically. A per-origin cooldown of ~7 minutes prevents repeated QUIC retries after a failure. |
| `DOWNLOAD_PROGRESS_INTERVAL` | no | `5s` | How often to emit progress log messages during long-running downloads (Go duration string, e.g. `5s`, `1m`, `500ms`). |
| `WEBSYNCD_IN_CONTAINER` | no    | `false`  | Set to `true` (or `1`) by the container image. It only changes the wording of permission diagnostics: fixes then name host paths and the container user (see [File permissions](#file-permissions)). |
| `LOG_LEVEL`          | no       | `info`   | `info` logs one line per sync plus startup, connection and error messages; `debug` additionally logs every step of each sync (see "Log output" below). |
| `MAX_DOWNLOAD_BYTES` | no       | `0`      | Maximum allowed size for a downloaded response body. A non-negative integer with an optional unit: `B`, decimal `KB`/`MB`/`GB`/`TB` (powers of 1000) or binary `KiB`/`MiB`/`GiB`/`TiB` (powers of 1024), case-insensitive, e.g. `10MiB` or `500 MB`. Use a value >0 to protect against runaway responses; `0` means no limit. |

Unset or empty optional variables use their defaults. A variable that is set to an invalid value (for example `POLL_INTERVAL=30` without unit, `HTTP_TIMEOUT=0s`, `ENABLE_HTTP3=flase` or `MAX_DOWNLOAD_BYTES=10XB`) is a startup error that names the variable; websyncd exits instead of silently using a default. Durations must be positive Go duration strings such as `30s`, `5m` or `1h`; booleans accept `true`/`false` (also `1`/`0`).

### Semantics and Status Codes of HTTP Probing Endpoints

Both endpoints answer `GET` with a small `key=value` text body (`status`, `probe`, `reason`, `loop_beat_age`, `last_success_age`, `last_failure_age`, `consecutive_failures`, `sync_in_progress`, `sync_progress_age` while a sync runs, and `last_error` with URLs redacted).

- `/healthz` (Liveness): "is the process working, or should it be restarted?" It does not depend on the upstream.
  - `200 OK`: the internal 5s ticker is running and no sync is stuck.
  - `500`, `reason=loop_heartbeat_stalled` (or `loop_heartbeat_missing`): the internal ticker has not fired for more than 17s.
  - `500`, `reason=sync_stalled`: a sync is running and has made no progress (no connection step, no response, no body data, no file operation) for more than `2 × HTTP_TIMEOUT + 10s` (70s with the default). Because `HTTP_TIMEOUT` aborts stalled network operations, this only happens if the sync hangs, for example on a blocked file system. Long downloads that keep receiving data stay healthy.

- `/readyz` (Readiness): "is the synced file current?" It depends only on recent sync results, not on uptime or lifetime counters.
  - `503 Service Unavailable`, `reason=initial_sync_pending`: no sync has finished yet.
  - `500`, `reason=resource_not_accessible`: no sync has succeeded yet, and at least one has failed.
  - `500`, `reason=resource_recently_unavailable`: the last 3 syncs failed in a row. With the automatic retries this happens roughly 35s into an outage.
  - `200 OK`: otherwise; in particular immediately after the next successful sync.

### Examples

Poll every 10 seconds and trigger via webhook on port 9000:

```sh
RESOURCE_URL=https://cdn.example.com/config.yaml \
OUTPUT_PATH=/etc/myapp/config.yaml \
POLL_INTERVAL=10s \
WEBHOOK_ADDR=:9000 \
./websyncd
```

Use SSE for push-driven updates with a 5-minute polling fallback:

```sh
RESOURCE_URL=https://api.example.com/data.json \
OUTPUT_PATH=/tmp/data.json \
POLL_INTERVAL=5m \
RESOURCE_EVENT_URL=https://api.example.com/events \
./websyncd
```

Trigger an immediate sync manually (when webhook is enabled):

```sh
curl -X POST http://localhost:8080/
```

Heartbeat endpoint check (when enabled):

```sh
curl http://127.0.0.1:8081/healthz
```

Readiness endpoint check (when enabled):

```sh
curl http://127.0.0.1:8081/readyz
```

## Design Decisions

### HEAD-before-GET
Every sync cycle starts with a `HEAD` request. After the first download, websyncd remembers the `ETag` and `Last-Modified` validators and sends them on later `HEAD` requests as `If-None-Match` / `If-Modified-Since`. If the server answers `304 Not Modified` or returns the same validators, the cycle ends there. Otherwise (resource changed, no validators, `HEAD` unsupported or failing) an unconditional `GET` downloads the body. This avoids transferring the full body on every poll tick. Validators live in memory only, so the first sync after a restart downloads the resource; an identical download does not replace the local file.

### Atomic writes
The downloaded body is written to a temporary file (`.websyncd-*`) in the same directory as the target, then moved into place with `os.Rename`. Because rename is atomic on POSIX systems (same filesystem), consumers reading the file will always see either the old complete version or the new complete version — never a partial write.

When `OUTPUT_FILE_ATTRIBUTES` is not configured, replacement files inherit owner/group/permissions from the existing target file. On first write (no existing target), default process owner/group are used and permissions default to `0644` (`ugo+r`).

Missing parent directories of `OUTPUT_PATH` are created one by one. Their permissions are derived from the file mode so that everyone who may read the file can also reach it: the owner always gets `rwx`, group and others get `r-x` where the file is readable for them (file `0644` → directories `0755`, `0640` → `0750`, `0600` → `0700`; without `OUTPUT_FILE_ATTRIBUTES` the file default `0644` applies). The mode is set explicitly, independent of the process umask. With `OUTPUT_FILE_ATTRIBUTES`, created directories also get its owner and group. Directories that already exist are never changed. Which permissions websyncd needs, and how it checks them before syncing, is described in [File permissions](#file-permissions).

### Trigger coalescing
All sync sources (poll timer, webhook, SSE) feed into a single buffered channel of capacity 1. If multiple triggers arrive while a sync is already in progress, they collapse into a single pending re-check, preventing redundant back-to-back fetches.

### Retries after failed syncs
A failed sync (network or DNS not ready, upstream error, timeout) is retried automatically instead of waiting for the next `POLL_INTERVAL`: after about 5s, 10s, 20s, … (randomized by up to −50 %), capped at 5 minutes and at `POLL_INTERVAL`. If the server answered with a `Retry-After` header (typically with `429 Too Many Requests` or `503 Service Unavailable`), the retry waits at least that long, but not longer than `POLL_INTERVAL`. Each failure is logged with the time of the next attempt. A successful sync, whatever triggered it, cancels the pending retry and resets the sequence. Retries use the same coalescing trigger channel as polls, webhooks and events, so they never run in parallel with another sync.

### Event stream (SSE)
websyncd subscribes to `RESOURCE_EVENT_URL` with `Accept: text/event-stream`:

- Only a `200 OK` response with `Content-Type: text/event-stream` is accepted. Error pages and other documents are never parsed as events.
- A sync is triggered for every dispatched event that contains a `data:` or `event:` field. Comment lines such as `: ping` and empty blocks (keep-alives) do not trigger a sync. Event content is not interpreted; an event only means "check the resource now".
- Lines may be up to 1 MiB long; longer lines drop the connection.
- After a failed attempt or a closed stream, websyncd reconnects after 2s, 4s, 8s, … up to 5 minutes (randomized by up to −50 % to spread load). The delay starts again at 2s after a connection that lasted at least one minute. A `retry:` field or a `Retry-After` header can raise the delay (capped at 5 minutes).
- Events that occur while disconnected are not replayed; the regular `POLL_INTERVAL` polling remains the safety net.

### Log output
By default (`LOG_LEVEL=info`) websyncd logs one sentence per sync that says what started it, what the server reported, what happened to which file, and when the next scheduled check runs:

```text
Startup check: downloaded 2.5 MiB from raw.githubusercontent.com in 179ms (HTTP/2) and created /data/hosts.txt. Next scheduled check in 3h (at 17:54:16).
Scheduled check: the server reports no change since the last download (HTTP/2, 24ms); kept /data/hosts.txt. Next scheduled check in 3h (at 20:54:16).
Check requested by webhook: downloaded 2.6 MiB from raw.githubusercontent.com in 95ms (HTTP/3) and replaced /data/hosts.txt (previous version: 2.5 MiB, change: +12.3 KiB). Next scheduled check in 1h12m (at 20:54:16).
```

A failed sync is logged with its error and when it is retried. The error and any advice appear in full the first time; while the same error repeats, each retry adds one short line, and the next success says how long the problem lasted:

```text
Startup check failed: cannot create files in /data: permission denied. Next attempt in 5s.
  running as: uid=65532 gid=65532 groups=65532
  ...
Retry 1 failed again with the same error. Next attempt in 9.6s.
Retry 2: downloaded 2.5 MiB from raw.githubusercontent.com in 92ms (HTTP/2) and created /data/hosts.txt. Recovered after 2 failed attempts over 16s. Next scheduled check in 3h (at 17:54:16).
```

Failures are explained in plain words, followed by the technical detail and what to check. This covers unknown host names and unreachable DNS servers, refused, unreachable and timed-out connections, untrusted, expired and mismatched TLS certificates (including the local time, in case the clock is wrong), servers that do not speak TLS on the port, HTTP/3 problems, timeouts, refused https-to-http redirects, error statuses such as 401, 403, 404, 429 and 5xx, downloads over `MAX_DOWNLOAD_BYTES`, and file permission problems (see [File permissions](#file-permissions)):

```text
Startup check failed: the TLS certificate of files.example.com is not trusted: it is signed by an unknown authority. Next attempt in 4.4s.
  technical detail: Get "https://files.example.com/list.txt": tls: failed to verify certificate: x509: certificate signed by unknown authority
  if the server uses a private or self-signed certificate authority, make its certificate available and set SSL_CERT_FILE (or SSL_CERT_DIR) to it (mount the file into the container)
  a proxy or firewall that intercepts TLS causes the same error
```

Startup lines name the version, what is synced to where, and the enabled options; endpoints and the event stream log when they listen, connect, or lose their connection.

With `LOG_LEVEL=debug`, websyncd additionally logs every step of each sync: queued and coalesced triggers, the HEAD and GET responses with protocol and TLS version and the decision taken, download progress, and a report with transfer metrics, size delta and the age difference from `Last-Modified`. Use it to investigate unexpected downloads or replacements.

### Instance locking
The lock file path is derived from a SHA-256 digest of `RESOURCE_URL + "|" + OUTPUT_PATH`. This allows multiple websyncd instances to run concurrently for different resource/output combinations on the same host, while still preventing duplicate instances for the same pair.

The lock is an advisory `flock(2)` held for the lifetime of the process. A second instance fails immediately with "another instance is already syncing this resource", however long the first one has been running. When the holder exits for any reason, the kernel drops the lock, so a crashed instance never blocks its own restart; a leftover lock file is harmless. Instances only exclude each other if they see the same lock file, i.e. run on the same host (or in the same container) with the same `$TMPDIR`.

### Redirects
Redirects are followed up to 10 hops. A redirect from `https` to plain `http` (anywhere in the chain) is refused with an error, because following it would silently download the resource without TLS although the configured URL uses `https`. Redirects from `http` to `https` and between `https` URLs work as usual.

### HTTP/3 Auto-Upgrade (Alt-Svc)
HTTP/3 is enabled by default. The mechanism is based on the server-advertised `Alt-Svc` HTTP response header:

1. The first request to an origin always goes over TCP (HTTP/1.1 or HTTP/2).
2. If the response includes an `Alt-Svc` header with an `h3` token (e.g. `h3=":443"; ma=86400`), the origin is promoted in an in-memory cache. The `ma` (max-age) parameter controls how long the entry is valid; if absent a default TTL of 24 hours is used.
3. All subsequent requests to that origin use HTTP/3 (QUIC) directly, connecting to the advertised UDP port on the same host. The port may differ from the TCP port (for example `h3=":8443"` on a site served on TCP 443); the TLS server name and certificate check still use the original host.
   Alternatives on a *different* host (e.g. `h3="alt.example.com:443"`) are ignored; such origins keep using TCP.
4. If an HTTP/3 attempt fails, a 7-minute cooldown is recorded for that origin so that UDP-blocked networks are not flooded with failing QUIC attempts.

Set `ENABLE_HTTP3=false` to disable the feature entirely and always use TCP.

## License

See [LICENSE](LICENSE).
