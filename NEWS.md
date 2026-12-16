# What's new in websyncd

New and changed features of each feature release (`vA.B`), newest first. Bug-fix
releases (`vA.B.C`) are not listed here; see the
[GitHub releases](https://github.com/TomTonic/websyncd/releases) for those.

## v1.0

Compared with v0.2. The first stable release makes websyncd recover from
problems on its own, tell you clearly what went wrong, and run without root.

### Before you upgrade from v0.2

- **The container no longer needs root.** websyncd downloads files from the
  internet, and it can now do that without any special privileges: if something
  ever goes wrong, far less is at risk. It runs as user and group `65532`, the ID
  that many minimal container images use for "nonroot". It is far above the IDs
  of normal user accounts, so it is unlikely to clash with one on your host.

  Moving over is quick, because websyncd can simply fetch its files again:
  - **Directory on the host:** delete the old output files and hand over the
    directory with `sudo chown 65532:65532 <directory>`.
  - **Named volume that holds only synced files:** delete the volume. Docker
    creates it again with the right owner.

  websyncd downloads the files again as soon as it starts. If other programs need
  them without interruption, keep the files and `chown` them too. You can still
  run the container as root (`user: "0:0"`), for example to set a different file
  owner with `OUTPUT_FILE_ATTRIBUTES`. See
  [File permissions](README.md#file-permissions).
- **`curl` is no longer in the image, and you no longer need it.** If your compose
  file has a `healthcheck:` block that calls `curl`, as our v0.2 example did,
  delete the whole block. That is all: the image now checks its own health, and
  `docker ps` shows the result. If you prefer to keep the block, for example for
  your own intervals, change its test to
  `test: ["CMD", "websyncd", "healthcheck"]`. See
  [Health check command](README.md#health-check-command).
- **Invalid settings stop the start.** A typo such as `POLL_INTERVAL=30` (unit
  missing) used to be ignored silently in favor of the default. websyncd now exits
  and names the variables to fix.
- **`LOCK_TTL` no longer has any effect.** You can remove it.
- **Log messages have new wording.** Adjust any scripts or alerts that search the
  logs for specific text.

### New

- **Automatic retries.** A failed sync is retried after about 5 seconds, then at
  growing intervals of up to 5 minutes, instead of waiting for the next scheduled
  check. If the server asks for a pause (`Retry-After`), websyncd respects it.
- **Errors explained in plain words.** When a sync fails, the log says what
  happened and what to check, for example for DNS, connection, certificate,
  timeout, permission and HTTP status problems.
- **Permission check at startup.** websyncd verifies that it can write the output
  file before it downloads anything. If it cannot, it exits and tells you which
  file or directory is the problem and how to fix it.
- **Built-in health check.** The container image reports its health to Docker
  without any configuration. `websyncd healthcheck` runs the same check by hand.
- **Version information.** `websyncd --version` shows what you are running. The
  version also appears in the startup log and in the `User-Agent` header sent to
  servers.
- **Size units.** `MAX_DOWNLOAD_BYTES` accepts values such as `10MB` or `10MiB`.
- **Image tags to follow.** Use `1` or `1.0` to receive updates within a major or
  minor version. Pre-releases never move these tags or `latest`.
- **Verifiable downloads.** Releases include checksums and signed build
  provenance, and the container image includes a software bill of materials. See
  [Versions and tags](README.md#versions-and-tags) for how to verify a download.

### Changed

- **Readable logs.** Each sync is logged as one sentence: what started it, what
  happened to the file, and when the next check is due. Set the new option
  `LOG_LEVEL=debug` to see every step.
- **Large downloads and slow connections.** `HTTP_TIMEOUT` now limits how long
  websyncd waits without progress, not the total duration. A long download is no
  longer cut off while data keeps arriving, and event streams stay connected.
- **More accurate health status.** `/readyz` reports a problem after three failed
  syncs in a row and recovers with the next success. `/healthz` also detects a
  sync that hangs.
- **Fewer unnecessary downloads.** Unchanged files are now recognized on servers
  that previously caused a full download at every check, such as
  `raw.githubusercontent.com`.
- **More reliable event streams.** Keep-alive messages and error pages no longer
  trigger syncs, and reconnection attempts slow down while the server is
  unavailable.
- **Immediate restart after a crash.** A crashed or killed instance no longer
  blocks its own restart, and a second instance can no longer take over from a
  running one.
- **Occupied ports are reported.** websyncd exits with an error if it cannot open
  the webhook or health check port, instead of running without it.
- **Readable output directories.** Directories that websyncd creates can be
  accessed by everyone who may read the output file.
- **HTTP/3 on other ports.** HTTP/3 now also works when the server offers it on a
  different port.

### Security

- **Secrets stay out of the logs.** Passwords and query values in URLs, such as
  access tokens, are hidden in logs, error messages and health check responses.
- **No silent loss of encryption.** Redirects from `https` to `http` are refused.
