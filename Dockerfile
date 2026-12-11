FROM alpine:3.25
RUN apk add --no-cache ca-certificates

ARG TARGETARCH
ARG TARGETVARIANT

COPY dist/ /opt/websyncd-dist/
RUN set -eux; \
    case "${TARGETARCH}${TARGETVARIANT}" in \
      amd64) BIN="websyncd-linux-amd64" ;; \
      arm64) BIN="websyncd-linux-arm64" ;; \
      armv7) BIN="websyncd-linux-armv7" ;; \
      armv6) BIN="websyncd-linux-armv6" ;; \
      *) echo "Unsupported platform: ${TARGETARCH}${TARGETVARIANT}" >&2; exit 1 ;; \
    esac; \
    cp "/opt/websyncd-dist/${BIN}" /usr/local/bin/websyncd; \
    chmod 0755 /usr/local/bin/websyncd; \
    rm -rf /opt/websyncd-dist; \
    mkdir -p /data; \
    chown 65532:65532 /data

# Probe endpoints inside the container; used by the HEALTHCHECK below. Set
# HEARTBEAT_ADDR to an empty value to disable them (the check then passes).
ENV HEARTBEAT_ADDR=:8081

# Tells websyncd to phrase permission diagnostics for containers (host paths,
# the container user).
ENV WEBSYNCD_IN_CONTAINER=1

# Run unprivileged by default. /data is owned by this user, so named volumes
# mounted there are writable. OUTPUT_FILE_ATTRIBUTES (chown) needs root:
# run with --user 0:0 in that case.
USER 65532:65532

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/usr/local/bin/websyncd", "healthcheck"]

ENTRYPOINT ["/usr/local/bin/websyncd"]
