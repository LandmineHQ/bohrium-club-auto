# syntax=docker/dockerfile:1
# Runtime-only image: the static Go binary and embedded web console are built by
# the ci workflow (native runner smoke) and passed in as build context.
# Building from source locally therefore requires web/dist and dist/linux-<arch>
# first; see docs/BINARY-BUILDS.md.

FROM alpine:3.20

ARG APP_VERSION="dev"
ARG TARGETARCH=amd64

ENV BOHRIUM_VERSION=${APP_VERSION} \
    BOHRIUM_HOST=0.0.0.0 \
    BOHRIUM_PORT=8788 \
    BOHRIUM_DATA_DIR=/data \
    BOHRIUM_RECON_DIR=/data/recon/bohrium-web \
    TZ=Asia/Shanghai

LABEL org.opencontainers.image.title="bohrium-club-auto" \
      org.opencontainers.image.version="${APP_VERSION}" \
      org.opencontainers.image.licenses="MIT"

RUN apk add --no-cache ca-certificates tzdata \
 && addgroup -S -g 10001 bohrium \
 && adduser -S -D -H -u 10001 -G bohrium bohrium \
 && mkdir -p /data \
 && chown -R bohrium:bohrium /data

# The binary reports the release tag read from VERSION beside its own executable,
# so the image shows the published version rather than the ci build label.
COPY VERSION /usr/local/bin/VERSION
COPY dist/linux-x64/bohrium-club-auto /tmp/bohrium-club-auto-amd64
COPY dist/linux-arm64/bohrium-club-auto /tmp/bohrium-club-auto-arm64

RUN case "${TARGETARCH}" in \
      amd64) mv /tmp/bohrium-club-auto-amd64 /usr/local/bin/bohrium-club-auto ;; \
      arm64) mv /tmp/bohrium-club-auto-arm64 /usr/local/bin/bohrium-club-auto ;; \
      *) echo "unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac \
 && rm -f /tmp/bohrium-club-auto-amd64 /tmp/bohrium-club-auto-arm64 \
 && chmod 0755 /usr/local/bin/bohrium-club-auto \
 && chmod 0644 /usr/local/bin/VERSION \
 && /usr/local/bin/bohrium-club-auto version

USER bohrium

VOLUME ["/data"]

EXPOSE 8788

HEALTHCHECK --interval=30s --timeout=5s --start-period=15s --retries=3 \
  CMD wget -q -O /dev/null "http://127.0.0.1:${BOHRIUM_PORT}/healthz" || exit 1

STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/local/bin/bohrium-club-auto"]
