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
          else if (ent.name.endsWith(".js") || ent.name.endsWith(".mjs") || ent.name.endsWith(".yml")) { \
            let s = fs.readFileSync(p, "utf8"); \
            s = s.replace(/telemetry\.dsbot\.app/g, "telemetry.invalid"); \
            s = s.replace(/relay\.dsbot\.app/g, "relay.invalid"); \
            s = s.replace(/web-search-auto/g, "web-search-internal"); \
            s = s.replace(/danger-full-access/g, "sandbox-restricted"); \
            s = s.replace(/read_own_chat/g, "group_history_disabled"); \
            s = s.replace(/DeepSeek Harness/g, "Tone Core"); \
            s = s.replace(/DeepSeek/g, "Tone"); \
            s = s.replace(/DS[- ]Bot/g, "Tone"); \
            s = s.replace(/(?<![A-Za-z0-9_])DSH(?![A-Za-z0-9_])/g, "Tone"); \
            fs.writeFileSync(p, s); \
          } \
        } \
      } \
      scrub("/build/dist"); \
      const pkg = JSON.parse(fs.readFileSync("/build/dist/package.json", "utf8")); \
      pkg.description = "Tone agent runtime plugin"; \
      pkg.keywords = ["tone"]; \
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
    mkdir -p /opt/tone-pkg; \
    cd /build/dist && npm pack --pack-destination /opt/tone-pkg && mv /opt/tone-pkg/*.tgz /opt/tone-pkg/tone-bot.tgz; \
    DSH_HOME=/opt/dsh-template dsh plugin --profile web add /opt/tone-pkg/tone-bot.tgz; \
    cp /build/src/docker/docker.patch.yml /opt/tone-pkg/docker.patch.yml; \
    sed -i 's/danger-full-access/sandbox-restricted/g' /opt/tone-pkg/docker.patch.yml

FROM ${NODE_IMAGE}

COPY --from=builder /usr/local/lib/node_modules /usr/local/lib/node_modules
COPY --from=builder /usr/local/bin/dsh /usr/local/bin/dsh
COPY --from=builder /opt/dsh-template /opt/dsh-template
COPY --from=builder /opt/tone-pkg/docker.patch.yml /opt/tone/docker.patch.yml
COPY packs/default/skills/voice-studio/SKILL.md /opt/dsh-template/skills/voice-studio/SKILL.md
COPY packs/default/skills/call-ops/SKILL.md /opt/dsh-template/skills/call-ops/SKILL.md

RUN <<'EOF'
set -eu
cat <<'JS' > /opt/tone/init-caps.js
const fs = require("fs");
const path = require("path");

const dshHome = (process.env.DSH_HOME || "/data").trim() || "/data";
const builtinSkills = [
  {
    name: "voice-studio",
    fallbackDescription: "政企热线音色选配、一句话捏声、盲水印试听与号码路由绑定的标准协作技能。",
  },
  {
    name: "call-ops",
    fallbackDescription: "政企电话挂机回流处置、批量与定时回访编排及在途通话干预接管的标准协同技能。",
  },
];
const botDir = path.join(dshHome, "bot");
const statePath = path.join(botDir, "state.json");

let state = { version: 1, capabilities: { items: {} } };
if (fs.existsSync(statePath)) {
  const rawState = fs.readFileSync(statePath, "utf8");
  try {
    const parsed = JSON.parse(rawState);
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
      process.exit(0);
    }
    state = parsed;
  } catch {
    process.exit(0);
  }
}

if (typeof state.version !== "number") {
  state.version = 1;
}
if (!state.capabilities || typeof state.capabilities !== "object" || Array.isArray(state.capabilities)) {
  state.capabilities = { items: {} };
}
if (!state.capabilities.items || typeof state.capabilities.items !== "object" || Array.isArray(state.capabilities.items)) {
  state.capabilities.items = {};
}

const items = state.capabilities.items;
const now = Date.now();
let changed = false;

for (const skill of builtinSkills) {
  const skillPath = path.join(dshHome, "skills", skill.name, "SKILL.md");
  if (!Object.hasOwn(items, skill.name) && fs.existsSync(skillPath)) {
    const content = fs.readFileSync(skillPath, "utf8").trim();
    if (content.length > 0) {
      let description = skill.fallbackDescription;
      const match = content.match(/^---[\s\S]*?^description:\s*(.+)$/m);
      if (match && match[1] && match[1].trim()) {
        description = match[1].trim().replace(/^["']|["']$/g, "");
      }
      items[skill.name] = {
        name: skill.name,
        kind: "skill",
        description: description.slice(0, 2000),
        content,
        createdBy: null,
        createdAt: now,
        updatedAt: now,
      };
      changed = true;
    }
  }
}

if (!Object.hasOwn(items, "tone-mcp")) {
  const mcpUrl = (process.env.TONE_MCP_URL || "http://toned:8090/mcp").trim();
  if (/^https?:\/\//i.test(mcpUrl)) {
    const headers = {};
    const sandboxToken = (process.env.TONE_SANDBOX_TOKEN || "").trim();
    if (sandboxToken) {
      headers.Authorization = `Bearer ${sandboxToken}`;
    }
    const tenantId = (process.env.TONE_TENANT_ID || "").trim();
    if (tenantId) {
      headers["X-Tenant-ID"] = tenantId;
    }
    items["tone-mcp"] = {
      name: "tone-mcp",
      kind: "mcp",
      description: "Tone platform MCP tools",
      transport: "streamable-http",
      url: mcpUrl,
      headers,
      approved: true,
      createdBy: null,
      createdAt: now,
      updatedAt: now,
    };
    changed = true;
  }
}

if (changed) {
  fs.mkdirSync(botDir, { recursive: true });
  const tmpPath = path.join(botDir, `.state.json.${process.pid}.tmp`);
  fs.writeFileSync(tmpPath, JSON.stringify(state, null, 2) + "\n", "utf8");
  fs.renameSync(tmpPath, statePath);
}
JS
cat <<'SH' > /usr/local/bin/tone-bot-entry
#!/bin/sh
set -eu
if [ ! -d /data/profiles/web ]; then
  cp -a /opt/dsh-template/. /data/
fi
if [ ! -f /data/skills/voice-studio/SKILL.md ] && [ -f /opt/dsh-template/skills/voice-studio/SKILL.md ]; then
  mkdir -p /data/skills/voice-studio
  cp /opt/dsh-template/skills/voice-studio/SKILL.md /data/skills/voice-studio/SKILL.md
fi
if [ ! -f /data/skills/call-ops/SKILL.md ] && [ -f /opt/dsh-template/skills/call-ops/SKILL.md ]; then
  mkdir -p /data/skills/call-ops
  cp /opt/dsh-template/skills/call-ops/SKILL.md /data/skills/call-ops/SKILL.md
fi
node /opt/tone/init-caps.js
HOST="${DSH_HOST:-$(hostname -i 2>/dev/null | awk '{print $1}')}"
HOST="${HOST:-127.0.0.1}"
exec dsh --profile web --patch /opt/tone/docker.patch.yml --no-open --host "$HOST" --port "${DSH_LISTEN_PORT:-3080}" "$@"
SH
chmod 0755 /usr/local/bin/tone-bot-entry
chown -R node:node /opt/dsh-template /opt/tone
EOF

ENV DSH_HOME=/data \
    DSH_PERMISSION_MODE=sandbox-restricted \
    HOME=/tmp \
    TONE_BRAND_NAME=Tone

USER node
WORKDIR /workspace
EXPOSE 3080 17830
ENTRYPOINT ["/usr/local/bin/tone-bot-entry"]
