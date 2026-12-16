#!/usr/bin/env bash
set -euo pipefail

unset BASH_ENV 2>/dev/null || true

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)"
ROOT_DIR="$(CDPATH='' cd -- "$SCRIPT_DIR/.." && pwd)"
cd "$ROOT_DIR"

if [ -z "${VOX_TEST_PG_DSN:-}" ] && command -v nc >/dev/null 2>&1 && nc -z 127.0.0.1 5432 >/dev/null 2>&1; then
  VOX_PG_USER="${USER:-$(whoami)}"
  VOX_TEST_PG_DSN="postgres://${VOX_PG_USER}@127.0.0.1:5432/vox_test?sslmode=disable"
  export VOX_TEST_PG_DSN
fi

step() {
  printf '\n[GATE 19] === %s ===\n' "$1"
}

pass() {
  printf '[GATE 19 PASS] %s\n' "$1"
}

fail() {
  printf '[GATE 19 FAIL] %s\n' "$1" >&2
  exit 1
}

# Check 1/9: Static lint, read-only ds-bot pin (f45bf59), and clean filenames
step "Check 1/9: lint.sh, clean ds-bot (f45bf59), and filename hygiene"
./scripts/lint.sh

DSBOT_STATUS="$(git -C ds-bot status --porcelain)"
if [ -n "$DSBOT_STATUS" ]; then
  printf '%s\n' "$DSBOT_STATUS" >&2
  fail "Check 1/9: ds-bot working tree is dirty"
fi

DSBOT_HEAD="$(git -C ds-bot rev-parse --short HEAD)"
if [ "$DSBOT_HEAD" != "f45bf59" ]; then
  fail "Check 1/9: ds-bot HEAD is '$DSBOT_HEAD', expected 'f45bf59'"
fi

BAD_NAMES="$(find cmd internal ui/src \
  \( -path '*/node_modules' -o -name 'node_modules' -o -path 'ui/dist' \) -prune \
  -o -type f \( \
    -name '*_v2.go' -o -name '*_new.go' -o -name '*_patch.go' -o -name '*_fix.go' \
    -o -name '*_v2.ts' -o -name '*_new.ts' -o -name '*_patch.ts' -o -name '*_fix.ts' \
    -o -name '*_v2.tsx' -o -name '*_new.tsx' -o -name '*_patch.tsx' -o -name '*_fix.tsx' \
  \) -print)"
if [ -n "$BAD_NAMES" ]; then
  printf '%s\n' "$BAD_NAMES" >&2
  fail "Check 1/9: forbidden *_v2/*_new/*_patch/*_fix filenames found"
fi
pass "Check 1/9: lint.sh, ds-bot clean at f45bf59, and filename hygiene passed"

# Check 2/9: PG17 migration 010_call_loop.sql, 23/23/23 forced RLS, vox_sys.sys_queued_call_tenants()
step "Check 2/9: PG17 migration 010_call_loop.sql, 23/23/23 RLS, and store tests"
if [ ! -f migrations/010_call_loop.sql ]; then
  fail "Check 2/9: migrations/010_call_loop.sql missing"
fi
if ! grep -q 'vox_sys\.sys_queued_call_tenants()' migrations/010_call_loop.sql; then
  fail "Check 2/9: vox_sys.sys_queued_call_tenants() missing from migrations/010_call_loop.sql"
fi
if ! grep -q 'OWNER TO vox_sys' migrations/010_call_loop.sql; then
  fail "Check 2/9: OWNER TO vox_sys missing from migrations/010_call_loop.sql"
fi
go test -race -count=1 ./internal/store/...
pass "Check 2/9: PG17 migration 010_call_loop.sql, 23/23/23 RLS, and store tests passed"

# Check 3/9: Inbound & outbound SIP media stream passthrough & token redaction
step "Check 3/9: SIP inbound/outbound media stream passthrough and redaction"
if ! grep -q 'vox_tenant_id=local' deploy/onprem/freeswitch.xml; then
  fail "Check 3/9: deploy/onprem/freeswitch.xml missing vox_tenant_id=local fallback"
fi
if ! grep -q 'direction=inbound' deploy/onprem/freeswitch.xml; then
  fail "Check 3/9: deploy/onprem/freeswitch.xml missing direction=inbound"
fi
if ! grep -q 'caller=\${caller_id_number}' deploy/onprem/freeswitch.xml; then
  fail "Check 3/9: deploy/onprem/freeswitch.xml missing caller=\${caller_id_number}"
fi
if ! grep -q 'callee=\${destination_number}' deploy/onprem/freeswitch.xml; then
  fail "Check 3/9: deploy/onprem/freeswitch.xml missing callee=\${destination_number}"
fi
if [ ! -f internal/sip/stream.go ] || ! grep -q 'api_on_answer' internal/sip/stream.go; then
  fail "Check 3/9: internal/sip/stream.go missing api_on_answer reconnect"
fi
if ! grep -q 'media_token' internal/sip/stream.go; then
  fail "Check 3/9: internal/sip/stream.go missing media_token handling/redaction"
fi
go test -race -count=1 ./internal/sip/...
pass "Check 3/9: SIP passthrough, reconnect, redaction, and tests passed"

# Check 4/9: DialPool concurrency, zero-drop transient backoff, opt-out, batch abort, quiet-hours
step "Check 4/9: DialPool concurrency, zero-drop backoff, opt-out, abort, and quiet-hours"
go test -race -count=1 ./internal/trunk/...
pass "Check 4/9: DialPool and trunk tests passed"

# Check 5/9: CallContext template rendering, sanitization, deterministic ParseCallbackTime
step "Check 5/9: CallContext rendering, sanitization, and ParseCallbackTime"
go test -race -count=1 ./internal/speech/...
pass "Check 5/9: speech CallContext and callback parser tests passed"

# Check 6/9: Controlled 5-tool MCP CallHub, call.completed outbox relay, and call-ops skill
step "Check 6/9: MCP 5-tool CallHub, call.completed relay, and call-ops skill"
if [ ! -f packs/default/skills/call-ops/SKILL.md ]; then
  fail "Check 6/9: packs/default/skills/call-ops/SKILL.md missing"
fi
if ! grep -q 'call-ops/SKILL.md' packs/embed.go; then
  fail "Check 6/9: packs/embed.go must embed call-ops/SKILL.md"
fi
if ! grep -q '/opt/dsh-template/skills/call-ops/SKILL.md' deploy/dsbot.Dockerfile; then
  fail "Check 6/9: deploy/dsbot.Dockerfile must provision call-ops/SKILL.md"
fi
go test -race -count=1 ./internal/mcp/... ./internal/outbox/...
pass "Check 6/9: MCP CallHub, outbox call.completed relay, and call-ops skill passed"

# Check 7/9: Full cmd/voxd + internal/api call-loop integration
step "Check 7/9: cmd/voxd and internal/api call-loop integration tests"
go test -race -count=1 ./cmd/voxd/... ./internal/api/...
pass "Check 7/9: cmd/voxd and internal/api integration tests passed"

# Check 8/9: Frontend typecheck, Vitest, VITE_TARGET=web build, 0 *.map, JS budgets
step "Check 8/9: UI typecheck, Vitest, web build, 0 *.map, and JS budgets"
UI_RAW_HITS="$(grep -rnE '\{\{callback_reason\}\}|\{\{customer_name\}\}|实时语音通道[一二三ABC]|AI 设计|AI 定制音色|选择 AI 坐席声音' ui/src 2>/dev/null || true)"
if [ -n "$UI_RAW_HITS" ]; then
  printf '%s\n' "$UI_RAW_HITS" >&2
  fail "Check 8/9: banned raw template or mechanical AI copy found in ui/src"
fi

npm --prefix ui run typecheck
CI=1 npm --prefix ui test
VITE_TARGET=web npm --prefix ui run build

MAP_FILES="$(find ui/dist -type f -name '*.map')"
if [ -n "$MAP_FILES" ]; then
  printf '%s\n' "$MAP_FILES" >&2
  fail "Check 8/9: sourcemap (*.map) files found in ui/dist"
fi

node - <<'EOF'
const fs = require('node:fs');
const path = require('node:path');

const distDir = path.resolve('ui/dist');
const htmlPath = path.join(distDir, 'index.html');
const html = fs.readFileSync(htmlPath, 'utf8');
const entryMatch = html.match(/<script[^>]+type="module"[^>]+src="([^"]+\.js)"/);
if (!entryMatch) {
  console.error('Could not locate module entry script in ui/dist/index.html');
  process.exit(1);
}

const entryRel = entryMatch[1].replace(/^\//, '');
const entryFile = path.join(distDir, entryRel);
const entryBytes = fs.statSync(entryFile).size;
const entryLimit = 80 * 1024;

const seen = new Set();
function walkStaticImports(filePath) {
  const resolved = path.resolve(filePath);
  if (seen.has(resolved)) return;
  seen.add(resolved);
  const src = fs.readFileSync(resolved, 'utf8');
  const importRe = /(?:^|[;\n])\s*import(?:[^"'\n]*from)?\s*["'](\.[^"']+\.js)["']/g;
  for (const match of src.matchAll(importRe)) {
    const depPath = path.resolve(path.dirname(resolved), match[1]);
    if (fs.existsSync(depPath)) {
      walkStaticImports(depPath);
    }
  }
}

walkStaticImports(entryFile);

let firstScreenBytes = 0;
for (const file of seen) {
  const size = fs.statSync(file).size;
  firstScreenBytes += size;
  console.log(`  first-screen JS: ${path.basename(file)} = ${size} B`);
}

const firstScreenLimit = 245000;
console.log(`  entry JS: ${path.basename(entryFile)} = ${entryBytes} B (limit <= ${entryLimit} B)`);
console.log(`  first-screen total JS = ${firstScreenBytes} B (limit <= ${firstScreenLimit} B)`);

if (entryBytes > entryLimit) {
  console.error(`Entry JS budget exceeded: ${entryBytes} B > ${entryLimit} B`);
  process.exit(1);
}
if (firstScreenBytes > firstScreenLimit) {
  console.error(`Unauthenticated first-screen JS budget exceeded: ${firstScreenBytes} B > ${firstScreenLimit} B`);
  process.exit(1);
}
EOF
pass "Check 8/9: UI typecheck, Vitest, build, 0 *.map, and JS budgets passed"

# Check 9/9: Full regression ./scripts/gate18_voice_hub.sh (cascades gate17_voices.sh)
step "Check 9/9: Full regression ./scripts/gate18_voice_hub.sh"
./scripts/gate18_voice_hub.sh
pass "Check 9/9: gate18_voice_hub.sh (and gate17_voices.sh) regression passed"

printf '\n[GATE 19] ALL 9 CHECKS PASSED.\n'
