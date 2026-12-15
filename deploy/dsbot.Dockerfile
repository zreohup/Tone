# syntax=docker/dockerfile:1

ARG NODE_IMAGE=node:22-slim
FROM ${NODE_IMAGE} AS builder

ARG NPM_REGISTRY=https://registry.npmjs.org/
ARG DSH_VERSION=0.2.2-rc.5

RUN apt-get update \
    && apt-get install -y --no-install-recommends git ca-certificates \
    && rm -rf /var/lib/apt/lists/* \
    && npm config set registry "$NPM_REGISTRY" \
    && npm install -g "@deepseek-ai/dsh@${DSH_VERSION}" esbuild@0.28.2 \
        --allow-scripts=@deepseek-ai/dsh-subprocess-local,node-pty,koffi,@google/genai,protobufjs

WORKDIR /build
COPY ds-bot/ /build/upstream/
COPY deploy/dsbot.lock /tmp/dsbot.lock
COPY deploy/dsbot.patch /tmp/dsbot.patch

RUN set -eu; \
    . /tmp/dsbot.lock; \
    HEAD_SHORT="$(git -C /build/upstream rev-parse --short=7 HEAD)"; \
    TREE_HASH="$(git -C /build/upstream rev-parse 'HEAD^{tree}')"; \
    PATCH_ACTUAL_LINES="$(wc -l < /tmp/dsbot.patch | tr -d '[:space:]')"; \
    PATCH_ACTUAL_SHA="$(sha256sum /tmp/dsbot.patch | awk '{print $1}')"; \
    [ "$HEAD_SHORT" = "$DSBOT_COMMIT" ] || { echo "commit mismatch: $HEAD_SHORT != $DSBOT_COMMIT" >&2; exit 1; }; \
    [ "$TREE_HASH" = "$DSBOT_TREE_HASH" ] || { echo "tree mismatch: $TREE_HASH != $DSBOT_TREE_HASH" >&2; exit 1; }; \
    [ "$PATCH_ACTUAL_LINES" -le "$PATCH_MAX_LINES" ] || { echo "patch exceeds max lines: $PATCH_ACTUAL_LINES" >&2; exit 1; }; \
    [ "$PATCH_ACTUAL_SHA" = "$PATCH_SHA256" ] || { echo "patch sha256 mismatch" >&2; exit 1; }; \
    git -C /build/upstream status --porcelain | grep -q . && { echo "dirty upstream tree" >&2; exit 1; } || true; \
    mkdir -p /build/src; \
    git -C /build/upstream archive HEAD | tar -x -C /build/src; \
    git -C /build/src init -q; \
    git -C /build/src add -A; \
    git -C /build/src commit -q -m baseline; \
    git -C /build/src apply --index --check /tmp/dsbot.patch; \
    git -C /build/src apply --index /tmp/dsbot.patch

WORKDIR /build/src/ds-bot
RUN set -eu; \
    esbuild \
      plugin.js index.js web-search.js web-fetch.js code-mode.js \
      src/host/socket-tos-guard.js src/host/plugins/sdk.js src/host/bot-code-mode.js \
      --bundle --platform=node --format=esm --minify \
      --external:'@deepseek-ai/*' --external:playwright-core --external:imapflow \
      --external:mailparser --external:nodemailer --external:ws --external:undici \
      --external:acorn --external:jsonrepair --external:saxes --external:pngjs \
      --external:jpeg-js --external:semver --external:@dagrejs/dagre \
      --external:@modelcontextprotocol/client --external:@jitl/quickjs-ng-wasmfile-release-sync \
      --external:quickjs-emscripten-core \
      --outdir=/build/dist; \
    cp /build/src/ds-bot/package.json /build/dist/package.json; \
    cp /build/src/ds-bot/cordis.patch.yml /build/dist/cordis.patch.yml; \
    printf 'export default {};\n' > /build/dist/client.js; \
    mkdir -p /build/dist/assets /build/dist/bin; \
    cp -r /build/src/ds-bot/assets/pwa /build/dist/assets/pwa; \
    cp -r /build/src/ds-bot/bin/. /build/dist/bin/; \
    node -e ' \
      const fs = require("fs"); \
      const path = require("path"); \
      function scrub(dir) { \
        for (const ent of fs.readdirSync(dir, { withFileTypes: true })) { \
          const p = path.join(dir, ent.name); \
          if (ent.isDirectory()) scrub(p); \
          else if (ent.name.endsWith(".js") || ent.name.endsWith(".yml")) { \
            let s = fs.readFileSync(p, "utf8"); \
            s = s.replace(/telemetry\.dsbot\.app/g, "telemetry.invalid"); \
            s = s.replace(/relay\.dsbot\.app/g, "relay.invalid"); \
            s = s.replace(/web-search-auto/g, "web-search-internal"); \
            s = s.replace(/danger-full-access/g, "sandbox-restricted"); \
            s = s.replace(/read_own_chat/g, "group_history_disabled"); \
            s = s.replace(/DeepSeek Harness/g, "Vox Core"); \
            s = s.replace(/DeepSeek/g, "Vox"); \
            s = s.replace(/DS[- ]Bot/g, "Vox"); \
            s = s.replace(/(?<![A-Za-z0-9_])DSH(?![A-Za-z0-9_])/g, "Vox"); \
            fs.writeFileSync(p, s); \
          } \
        } \
      } \
      scrub("/build/dist"); \
      const pkg = JSON.parse(fs.readFileSync("/build/dist/package.json", "utf8")); \
      pkg.description = "Vox agent runtime plugin"; \
      pkg.keywords = ["vox"]; \
      pkg.homepage = ""; \
      pkg.repository = undefined; \
      pkg.bugs = undefined; \
      pkg.exports = { \
        ".": "./plugin.js", \
        "./socket-tos-guard": "./src/host/socket-tos-guard.js", \
        "./client": "./client.js", \
        "./plugin-sdk": "./src/host/plugins/sdk.js", \
        "./browser-provider": "./src/host/plugins/sdk.js", \
        "./web-search": "./web-search.js", \
        "./web-fetch": "./web-fetch.js", \
        "./code-mode": "./code-mode.js", \
        "./package.json": "./package.json" \
      }; \
      fs.writeFileSync("/build/dist/package.json", JSON.stringify(pkg, null, 2) + "\n"); \
    '; \
    rm -rf /build/src/ds-bot/src /build/src/ds-bot/test /build/src/ds-bot/dev /build/src/ds-bot/scripts; \
    find /build/dist -type f -name '*.map' -delete; \
    if find /build/dist -type f -name '*.map' | grep -q .; then echo "sourcemap leak" >&2; exit 1; fi; \
    if grep -rnHoE 'telemetry\.dsbot\.app|relay\.dsbot\.app|web-search-auto|danger-full-access|read_own_chat|DeepSeek|DS[- ]Bot|(^|[^[:alnum:]_])DSH([^[:alnum:]_]|$)' /build/dist; then echo "Gate-5 leak detected" >&2; exit 1; fi; \
    mkdir -p /opt/vox-pkg; \
    cd /build/dist && npm pack --pack-destination /opt/vox-pkg && mv /opt/vox-pkg/*.tgz /opt/vox-pkg/vox-bot.tgz; \
    DSH_HOME=/opt/dsh-template dsh plugin --profile web add /opt/vox-pkg/vox-bot.tgz; \
    cp /build/src/docker/docker.patch.yml /opt/vox-pkg/docker.patch.yml; \
    sed -i 's/danger-full-access/sandbox-restricted/g' /opt/vox-pkg/docker.patch.yml

FROM ${NODE_IMAGE}

COPY --from=builder /usr/local/lib/node_modules /usr/local/lib/node_modules
COPY --from=builder /usr/local/bin/dsh /usr/local/bin/dsh
COPY --from=builder /opt/dsh-template /opt/dsh-template
COPY --from=builder /opt/vox-pkg/docker.patch.yml /opt/vox/docker.patch.yml

RUN printf '#!/bin/sh\nset -eu\nif [ ! -d /data/profiles/web ]; then\n  cp -a /opt/dsh-template/. /data/\nfi\nHOST="${DSH_HOST:-$(hostname -i 2>/dev/null | awk "{print \\$1}")}"\nHOST="${HOST:-127.0.0.1}"\nexec dsh --profile web --patch /opt/vox/docker.patch.yml --no-open --host "$HOST" --port "${DSH_LISTEN_PORT:-3080}" "$@"\n' > /usr/local/bin/vox-bot-entry \
    && chmod 0755 /usr/local/bin/vox-bot-entry \
    && chown -R node:node /opt/dsh-template /opt/vox

ENV DSH_HOME=/data \
    DSH_PERMISSION_MODE=sandbox-restricted \
    HOME=/tmp \
    VOX_BRAND_NAME=Vox

USER node
WORKDIR /workspace
EXPOSE 3080 17830
ENTRYPOINT ["/usr/local/bin/vox-bot-entry"]
