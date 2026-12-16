# syntax=docker/dockerfile:1.7

FROM node:22-alpine AS ui-builder
WORKDIR /src/ui
COPY ui/package.json ui/package-lock.json ./
RUN npm ci
COPY ui/ ./
RUN VITE_TARGET=web npm run build && find dist -type f -name '*.map' -delete

FROM golang:1.25-bookworm AS go-builder
ARG EDITION=onprem
ARG VERSION=dev
ARG RELEASE_SEED=""
ARG HARDEN_PKGS=vox/internal/auth,vox/internal/seed
WORKDIR /src
RUN apt-get update && apt-get install -y --no-install-recommends git ca-certificates gcc libc6-dev \
    && rm -rf /var/lib/apt/lists/*
RUN go install mvdan.cc/garble@latest
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY migrations/ ./migrations/
COPY packs/ ./packs/
RUN set -eu; \
    SEED="${RELEASE_SEED}"; \
    if [ -z "${SEED}" ]; then SEED="$(printf '%s' "${VERSION}" | sha256sum | cut -c1-22)"; fi; \
    CGO_ENABLED=1 GOOS=linux EDITION="${EDITION}" GOGARBLE="${HARDEN_PKGS}" \
      garble -literals -seed="${SEED}" build -trimpath \
      -ldflags "-s -w -X main.version=${VERSION} -X main.defaultEdition=${EDITION}" \
      -o /out/voxd ./cmd/voxd

FROM caddy:2-alpine AS web
COPY --from=ui-builder /src/ui/dist /srv/vox/web

FROM debian:bookworm-slim AS runtime
ARG TARGETARCH
ARG ORT_VERSION=1.20.1
RUN set -eu; \
    apt-get update && apt-get install -y --no-install-recommends ca-certificates tzdata curl tar \
    && rm -rf /var/lib/apt/lists/*; \
    case "${TARGETARCH}" in \
      amd64) ORT_ARCH="x64" ;; \
      arm64) ORT_ARCH="aarch64" ;; \
      *) echo "unsupported TARGETARCH: ${TARGETARCH}" >&2; exit 1 ;; \
    esac; \
    ORT_TGZ="onnxruntime-linux-${ORT_ARCH}-${ORT_VERSION}.tgz"; \
    curl -fsSL "https://github.com/microsoft/onnxruntime/releases/download/v${ORT_VERSION}/${ORT_TGZ}" -o "/tmp/${ORT_TGZ}"; \
    tar -xzf "/tmp/${ORT_TGZ}" -C /tmp; \
    cp -a /tmp/onnxruntime-linux-${ORT_ARCH}-${ORT_VERSION}/lib/libonnxruntime.so* /usr/local/lib/; \
    if [ ! -e /usr/local/lib/libonnxruntime.so ]; then \
      ln -sf "/usr/local/lib/libonnxruntime.so.${ORT_VERSION}" /usr/local/lib/libonnxruntime.so; \
    fi; \
    rm -rf "/tmp/${ORT_TGZ}" "/tmp/onnxruntime-linux-${ORT_ARCH}-${ORT_VERSION}"; \
    ldconfig; \
    apt-get purge -y --auto-remove curl; \
    rm -rf /var/lib/apt/lists/*; \
    groupadd --system vox; \
    useradd --system --gid vox --home-dir /var/lib/vox --shell /usr/sbin/nologin vox; \
    mkdir -p /var/lib/vox /var/lib/vox/recordings /usr/share/vox/web /usr/share/vox/packs /etc/vox/migrations; \
    chown -R vox:vox /var/lib/vox
COPY --from=go-builder /out/voxd /usr/local/bin/voxd
COPY --from=ui-builder /src/ui/dist /usr/share/vox/web
COPY --from=go-builder /src/packs /usr/share/vox/packs
COPY migrations/ /etc/vox/migrations/
ENV VOX_ORT_LIB=/usr/local/lib/libonnxruntime.so
USER vox
EXPOSE 8080 8081 8090 18080
ENTRYPOINT ["/usr/local/bin/voxd"]
