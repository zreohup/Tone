# syntax=docker/dockerfile:1.7

FROM node:22-alpine AS ui-builder
WORKDIR /src/ui
COPY ui/package.json ui/package-lock.json ./
RUN npm ci
COPY ui/ ./
RUN VITE_TARGET=web npm run build && find dist -type f -name '*.map' -delete

FROM golang:1.25-alpine AS go-builder
ARG EDITION=onprem
ARG VERSION=dev
WORKDIR /src
RUN apk add --no-cache git ca-certificates
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY migrations/ ./migrations/
COPY packs/ ./packs/
RUN CGO_ENABLED=0 GOOS=linux EDITION=${EDITION} \
    go build -trimpath \
    -ldflags "-s -w -X main.version=${VERSION} -X main.defaultEdition=${EDITION}" \
    -o /out/voxd ./cmd/voxd

FROM nginx:1.27-alpine AS web
COPY --from=ui-builder /src/ui/dist /usr/share/nginx/html

FROM alpine:3.21 AS runtime
RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S vox \
    && adduser -S -G vox vox \
    && mkdir -p /var/lib/vox /usr/share/vox/web /etc/vox/migrations \
    && chown -R vox:vox /var/lib/vox
COPY --from=go-builder /out/voxd /usr/local/bin/voxd
COPY --from=ui-builder /src/ui/dist /usr/share/vox/web
COPY migrations/ /etc/vox/migrations/
USER vox
EXPOSE 8080 8081 8090 18080
ENTRYPOINT ["/usr/local/bin/voxd"]
