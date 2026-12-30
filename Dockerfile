# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM node:24-alpine AS frontend
WORKDIR /src/web
RUN npm install --global pnpm@9.12.2 --no-audit --no-fund
COPY web/package.json web/pnpm-lock.yaml ./
RUN --mount=type=cache,id=sublane-pnpm,target=/pnpm/store \
    pnpm install --frozen-lockfile --store-dir=/pnpm/store
COPY web/ ./
RUN pnpm build

FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS backend
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY cmd/ cmd/
COPY internal/ internal/
COPY web/*.go web/
COPY --from=frontend /src/web/dist web/dist
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=0.1.0-dev
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -tags production -trimpath -buildvcs=false \
    -ldflags="-s -w -X main.version=${VERSION}" -o /out/sublane ./cmd/sublane

# Prepare architecture-independent runtime files natively; the final stage needs no emulation.
# Keep the existing Alpine service account allocation so existing named volumes stay writable.
FROM --platform=$BUILDPLATFORM alpine:3.23 AS runtime-files
RUN test -s /etc/ssl/certs/ca-certificates.crt \
    && addgroup -S sublane && adduser -S -G sublane sublane \
    && mkdir -m 0700 /data && chown sublane:sublane /data

# Bundle meowx-core (mihomo fork) matching TARGETARCH.
# - Release tags (v*): download the prebuilt asset and verify its SHA-256 digest.
# - 40-char commit SHAs: fetch that exact commit via git (content-addressed SHA verification)
#   and compile statically (CGO_ENABLED=0) with upstream's release build tags.
# Defaults to mmwx-group/meowx-core main @ 9a2e92d (Miu v3, xwan, naive, startup readiness fix);
# override MEOWX_CORE_REPO / MEOWX_CORE_VERSION to pin any release tag, commit SHA, or custom fork.
FROM --platform=$BUILDPLATFORM golang:1.26-alpine AS meowx-core
ARG TARGETARCH
ARG MEOWX_CORE_REPO=mmwx-group/meowx-core
ARG MEOWX_CORE_VERSION=9a2e92d3fc1c10c6e2946a845fe4434391cf4f7b
RUN --mount=type=cache,id=meowx-gomod,target=/go/pkg/mod \
    --mount=type=cache,id=meowx-gobuild,target=/tmp/meowx-gocache \
    set -euo pipefail \
    && mkdir -p /out \
    && if [ "${TARGETARCH}" != "amd64" ] && [ "${TARGETARCH}" != "arm64" ]; then \
         exit 0; \
       fi \
    && case "${MEOWX_CORE_VERSION}" in \
         v*) \
           apk add --no-cache curl gzip ca-certificates \
           && BASE="https://github.com/${MEOWX_CORE_REPO}/releases/download/${MEOWX_CORE_VERSION}" \
           && ASSET="meowx-core-linux-${TARGETARCH}.gz" \
           && curl -fsSL "${BASE}/${ASSET}" -o "/tmp/${ASSET}" \
           && curl -fsSL "${BASE}/sha256sums.txt" -o /tmp/sha256sums.txt \
           && MATCH="$(grep -E " [ *]?(\./)?${ASSET}\$" /tmp/sha256sums.txt || true)" \
           && test -n "${MATCH}" \
           && (cd /tmp && printf '%s\n' "${MATCH}" | sed 's| \./| |' | sha256sum -c -) \
           && gzip -dc "/tmp/${ASSET}" > /out/meowx-core \
           && chmod 0755 /out/meowx-core \
           ;; \
         *) \
           printf '%s' "${MEOWX_CORE_VERSION}" | grep -Eq '^[0-9a-f]{40}$' \
           && apk add --no-cache git ca-certificates \
           && mkdir -p /src/meowx-core \
           && cd /src/meowx-core \
           && git init -q \
           && git remote add origin "https://github.com/${MEOWX_CORE_REPO}.git" \
           && git fetch --depth 1 origin "${MEOWX_CORE_VERSION}" \
           && git checkout -q --detach FETCH_HEAD \
           && test "$(git rev-parse HEAD)" = "${MEOWX_CORE_VERSION}" \
           && BUILD_TIME="$(git log -1 --format=%cI)" \
           && SHORT_SHA="$(printf '%.7s' "${MEOWX_CORE_VERSION}")" \
           && if [ "${TARGETARCH}" = "amd64" ]; then export GOAMD64=v1; fi \
           && GOCACHE=/tmp/meowx-gocache CGO_ENABLED=0 GOOS=linux GOARCH="${TARGETARCH}" \
              go build -trimpath -buildvcs=false \
              -tags "with_gvisor,no_easytier,no_tailscale,no_zerotier" \
              -ldflags "-s -w -buildid= -X github.com/metacubex/mihomo/constant.Version=meowx-main-${SHORT_SHA} -X github.com/metacubex/mihomo/constant.BuildTime=${BUILD_TIME}" \
              -o /out/meowx-core . \
           && chmod 0755 /out/meowx-core \
           && rm -rf /src/meowx-core \
           ;; \
       esac

FROM alpine:3.23 AS runtime
ARG VERSION=0.1.0-dev
ARG REVISION=unknown
ARG SOURCE_URL=https://github.com/murongg/SubLane
LABEL org.opencontainers.image.title="SubLane" \
      org.opencontainers.image.description="A minimal subscription gateway for internal teams" \
      org.opencontainers.image.source="${SOURCE_URL}" \
      org.opencontainers.image.url="${SOURCE_URL}" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}" \
      org.opencontainers.image.licenses="AGPL-3.0-only"
COPY --from=runtime-files /etc/passwd /etc/passwd
COPY --from=runtime-files /etc/group /etc/group
COPY --from=runtime-files /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=runtime-files --chown=sublane:sublane /data /data
WORKDIR /app
COPY --from=backend /out/sublane /usr/local/bin/sublane
COPY --from=meowx-core /out/ /usr/local/bin/
COPY LICENSE THIRD_PARTY_NOTICES.md ./
COPY licenses/ ./licenses/
USER sublane:sublane
ENV SUBLANE_ADDR=0.0.0.0:8080 SUBLANE_DATA_DIR=/data
VOLUME ["/data"]
EXPOSE 8080
STOPSIGNAL SIGTERM
HEALTHCHECK --interval=30s --timeout=3s --start-period=30s --retries=3 \
    CMD ["wget", "-q", "-T", "2", "-O", "/dev/null", "http://127.0.0.1:8080/readyz"]
ENTRYPOINT ["/usr/local/bin/sublane"]
