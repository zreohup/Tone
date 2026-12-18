#!/usr/bin/env bash
set -euo pipefail

unset BASH_ENV 2>/dev/null || true

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)"
ROOT_DIR="$(CDPATH='' cd -- "$SCRIPT_DIR/.." && pwd)"
cd "$ROOT_DIR"

if [ -z "${TONE_TEST_PG_DSN:-}" ] && command -v nc >/dev/null 2>&1 && nc -z 127.0.0.1 5432 >/dev/null 2>&1; then
  TONE_PG_USER="${USER:-$(whoami)}"
  TONE_TEST_PG_DSN="postgres://${TONE_PG_USER}@127.0.0.1:5432/tone_test?sslmode=disable"
  export TONE_TEST_PG_DSN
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

run_required_tests() {
  local label="$1"
  local pkg="$2"
  local pattern="$3"
  local out
  if ! out="$(go test -race -count=1 -v -run "$pattern" "$pkg" 2>&1)"; then
    printf '%s\n' "$out" >&2
    fail "$label: required test suite failed ($pkg / $pattern)"
  fi
  printf '%s\n' "$out"
  if printf '%s\n' "$out" | grep -q -- '--- SKIP:'; then
    fail "$label: required test was skipped ($pkg / $pattern); ensure live PG17 TONE_TEST_PG_DSN is active"
  fi
  if ! printf '%s\n' "$out" | grep -q -- '--- PASS:'; then
    fail "$label: no matching tests ran ($pkg / $pattern)"
  fi
}

# Check 1/9: Static lint, read-only ds-bot pin (9f5c1ee), and clean filenames
step "Check 1/9: lint.sh, clean ds-bot (9f5c1ee), and filename hygiene"
./scripts/lint.sh

DSBOT_STATUS="$(git -C ds-bot status --porcelain)"
if [ -n "$DSBOT_STATUS" ]; then
  printf '%s\n' "$DSBOT_STATUS" >&2
  fail "Check 1/9: ds-bot working tree is dirty"
fi

DSBOT_HEAD="$(git -C ds-bot rev-parse --short HEAD)"
if [ "$DSBOT_HEAD" != "9f5c1ee" ]; then
  fail "Check 1/9: ds-bot HEAD is '$DSBOT_HEAD', expected '9f5c1ee'"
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
pass "Check 1/9: lint.sh, ds-bot clean at 9f5c1ee, and filename hygiene passed"

# Check 2/9: PG17 migrations 001..010, 23/23/23 forced RLS, EnqueueOutboundCall/ClaimCallForDial CAS, route retries, >1000-row SQL stats
step "Check 2/9: PG17 migrations 001..010, 23/23/23 forced RLS, CAS dial claim, route retries, and SQL stats"
if [ -z "${TONE_TEST_PG_DSN:-}" ]; then
  fail "Check 2/9: TONE_TEST_PG_DSN not set and local PG17 (127.0.0.1:5432) not reachable"
fi
if [ ! -f migrations/010_call_loop.sql ]; then
  fail "Check 2/9: migrations/010_call_loop.sql missing"
fi
if ! grep -q 'tone_sys\.sys_queued_call_tenants()' migrations/010_call_loop.sql; then
  fail "Check 2/9: tone_sys.sys_queued_call_tenants() missing from migrations/010_call_loop.sql"
fi
if ! grep -q 'OWNER TO tone_sys' migrations/010_call_loop.sql; then
  fail "Check 2/9: OWNER TO tone_sys missing from migrations/010_call_loop.sql"
fi
run_required_tests "Check 2/9" "./internal/store/..." '^(TestCallLoopMigrationAndRLSInvariants|TestEnqueueOutboundCallAndConcurrentClaimCAS|TestRouteRetryPolicyRoundTripAndClamping|TestGetCallStatsSQLAggregationOver1000Rows)$'
go test -race -count=1 ./internal/store/...
pass "Check 2/9: PG17 migrations 001..010, 23/23/23 RLS, CAS claim, route retries, and >1000-row SQL stats passed"

# Check 3/9: DialPool 20/20 zero-drop, opt-out skip, batch abort, concurrent single-dial CAS, and unanswered auto-retry scheduling
step "Check 3/9: DialPool 20/20 zero-drop, opt-out, batch abort, single-dial CAS, and unanswered auto-retry"
go test -race -count=1 ./internal/trunk/...
run_required_tests "Check 3/9" "./cmd/toned/..." '^(TestConcurrentCallQueueAndRecoverQueuedCallsSingleDialPG|TestUnansweredOutboundAutoRetrySchedulingPG)$'
pass "Check 3/9: DialPool 20/20 zero-drop, single-dial CAS, and unanswered auto-retry scheduling passed"

# Check 4/9: SIP inbound answer+park+media_token, compose 127.0.0.1:8090+TONE_MEDIA_TOKEN, outbound reconnect, dynamic ESLProvider
step "Check 4/9: SIP inbound answer+park, compose media auth, outbound reconnect, and dynamic ESLProvider"
if ! grep -q '<action application="answer"/>' deploy/onprem/freeswitch.xml; then
  fail "Check 4/9: deploy/onprem/freeswitch.xml missing <action application=\"answer\"/>"
fi
if ! grep -q '<action application="park"/>' deploy/onprem/freeswitch.xml; then
  fail "Check 4/9: deploy/onprem/freeswitch.xml missing <action application=\"park\"/>"
fi
if ! grep -q 'tone_tenant_id=local' deploy/onprem/freeswitch.xml; then
  fail "Check 4/9: deploy/onprem/freeswitch.xml missing tone_tenant_id=local fallback"
fi
if ! grep -q 'direction=inbound' deploy/onprem/freeswitch.xml; then
  fail "Check 4/9: deploy/onprem/freeswitch.xml missing direction=inbound"
fi
if ! grep -q 'caller=\${caller_id_number}' deploy/onprem/freeswitch.xml; then
  fail "Check 4/9: deploy/onprem/freeswitch.xml missing caller=\${caller_id_number}"
fi
if ! grep -q 'callee=\${destination_number}' deploy/onprem/freeswitch.xml; then
  fail "Check 4/9: deploy/onprem/freeswitch.xml missing callee=\${destination_number}"
fi
if ! grep -q 'media_token=' deploy/onprem/freeswitch.xml; then
  fail "Check 4/9: deploy/onprem/freeswitch.xml missing media_token passthrough"
fi
if ! grep -q '127\.0\.0\.1:8090:8090' deploy/onprem/compose.yaml; then
  fail "Check 4/9: deploy/onprem/compose.yaml missing 127.0.0.1:8090:8090 binding"
fi
if ! grep -q 'TONE_MEDIA_TOKEN' deploy/onprem/compose.yaml; then
  fail "Check 4/9: deploy/onprem/compose.yaml missing TONE_MEDIA_TOKEN passthrough"
fi
if [ ! -f internal/sip/stream.go ] || ! grep -q 'api_on_answer' internal/sip/stream.go; then
  fail "Check 4/9: internal/sip/stream.go missing api_on_answer reconnect"
fi
if ! grep -q 'media_token' internal/sip/stream.go; then
  fail "Check 4/9: internal/sip/stream.go missing media_token handling/redaction"
fi
run_required_tests "Check 4/9" "./internal/sip/..." '^TestOverflowBridgeDynamicESLProviderReconnect$'
go test -race -count=1 ./internal/sip/...
pass "Check 4/9: SIP inbound answer+park, compose media auth, outbound reconnect, and dynamic ESLProvider passed"

# Check 5/9: CallContext rendering, cascade multi-turn memory & steer_call directive, dual-ID ResolveSwitchUUID
step "Check 5/9: CallContext, cascade multi-turn memory & steer directive, and dual-ID resolution"
run_required_tests "Check 5/9" "./internal/speech/..." '^(TestCascadeDriverMultiTurnMemoryAndSteerDirective|TestCascadeHubWarmMemoryAndSteerDirective)$'
go test -race -count=1 ./internal/speech/...
run_required_tests "Check 5/9" "./cmd/toned/..." '^(TestCascadeResponderMultiTurnAndSteerDirective|TestResolveSwitchUUIDDualIDAndTenantIsolation)$'
pass "Check 5/9: CallContext, cascade multi-turn memory & steer directive, and dual-ID resolution passed"

# Check 6/9: Spoken callback patrol -> outbox.Relay -> DialPool -> ESL Originate E2E with real UUIDv7 call_id
step "Check 6/9: RunDueBriefPatrolOnce -> outbox.Relay -> DialPool -> ESL Originate E2E (real PG17)"
run_required_tests "Check 6/9" "./cmd/toned/..." '^TestDueBriefPatrolToDialPoolOriginateE2EPG$'
pass "Check 6/9: RunDueBriefPatrolOnce to DialPool ESL Originate E2E passed"

# Check 7/9: call.completed salted envelope outbox relay and call-ops skill provisioning
step "Check 7/9: outbox call.completed salted envelope and call-ops skill provisioning"
if [ ! -f packs/default/skills/call-ops/SKILL.md ]; then
  fail "Check 7/9: packs/default/skills/call-ops/SKILL.md missing"
fi
if ! grep -q 'call-ops/SKILL.md' packs/embed.go; then
  fail "Check 7/9: packs/embed.go must embed call-ops/SKILL.md"
fi
if ! grep -q '/opt/dsh-template/skills/call-ops/SKILL.md' deploy/dsbot.Dockerfile; then
  fail "Check 7/9: deploy/dsbot.Dockerfile must provision call-ops/SKILL.md"
fi
go test -race -count=1 ./internal/outbox/...
pass "Check 7/9: outbox call.completed salted envelope and call-ops skill provisioning passed"

# Check 8/9: MCP 10+5 tools & untrusted lock on all 5 tools, ESLSupervisor dual-ID transfer, API 3-source batches/routes/stats/claim
step "Check 8/9: MCP 5-tool untrusted lock, ESLSupervisor dual-ID transfer, and API Wave 13.1 integration"
run_required_tests "Check 8/9" "./internal/mcp/..." '^(TestAll10ToolsUnchangedAndCallHubAdds5Tools|TestCallToolsUntrustedTurnSecurityLocks)$'
go test -race -count=1 ./internal/mcp/...
run_required_tests "Check 8/9" "./cmd/toned/..." '^TestTransferCallESLSupervisorDualIDSeatAndDutyPhonePG$'
go test -race -count=1 ./cmd/toned/...
run_required_tests "Check 8/9" "./internal/api/..." '^TestWave131BatchesRoutesStatsAndClaim$'
go test -race -count=1 ./internal/api/...
pass "Check 8/9: MCP 5-tool lock, ESLSupervisor dual-ID transfer, and API integration passed"

# Check 9/9: UI typecheck, Vitest (incl. call-loop.test.tsx), 5D De-AI scan, VITE_TARGET=web budgets, 0 *.map, and gate18/gate17 regression
step "Check 9/9: UI typecheck, Vitest, 5D De-AI scan, web budgets, 0 *.map, and gate18/gate17 regression"
if [ ! -f ui/src/tests/call-loop.test.tsx ]; then
  fail "Check 9/9: ui/src/tests/call-loop.test.tsx missing"
fi
UI_RAW_HITS="$(grep -rnE '\{\{callback_reason\}\}|\{\{customer_name\}\}|实时语音通道[一二三ABC]|AI 设计|AI 定制音色|选择 AI 坐席声音' ui/src 2>/dev/null || true)"
if [ -n "$UI_RAW_HITS" ]; then
  printf '%s\n' "$UI_RAW_HITS" >&2
  fail "Check 9/9: banned raw template or mechanical AI copy found in ui/src"
fi

npm --prefix ui run typecheck
CI=1 npm --prefix ui test
VITE_TARGET=web npm --prefix ui run build

MAP_FILES="$(find ui/dist -type f -name '*.map')"
if [ -n "$MAP_FILES" ]; then
  printf '%s\n' "$MAP_FILES" >&2
  fail "Check 9/9: sourcemap (*.map) files found in ui/dist"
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

./scripts/gate18_voice_hub.sh
pass "Check 9/9: UI typecheck, Vitest, 5D De-AI scan, web budgets, 0 *.map, and gate18/gate17 regression passed"

printf '\n[GATE 19] ALL 9 CHECKS PASSED.\n'
