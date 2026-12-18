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
  printf '\n[GATE 20] === %s ===\n' "$1"
}

pass() {
  printf '[GATE 20 PASS] %s\n' "$1"
}

fail() {
  printf '[GATE 20 FAIL] %s\n' "$1" >&2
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

# Check 1/10: Static lint (5/5 gates), read-only ds-bot pin (9f5c1ee), and zero patch filenames
step "Check 1/10: lint.sh (5/5 gates), clean ds-bot (9f5c1ee), and filename hygiene"
./scripts/lint.sh

DSBOT_STATUS="$(git -C ds-bot status --porcelain)"
if [ -n "$DSBOT_STATUS" ]; then
  printf '%s\n' "$DSBOT_STATUS" >&2
  fail "Check 1/10: ds-bot working tree is dirty"
fi

DSBOT_HEAD="$(git -C ds-bot rev-parse --short HEAD)"
if [ "$DSBOT_HEAD" != "9f5c1ee" ]; then
  fail "Check 1/10: ds-bot HEAD is '$DSBOT_HEAD', expected '9f5c1ee'"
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
  fail "Check 1/10: forbidden *_v2/*_new/*_patch/*_fix filenames found"
fi
pass "Check 1/10: lint.sh (5/5), ds-bot clean at 9f5c1ee, and zero patch filenames passed"

# Check 2/10: PG17 migrations 001..011, 24/24/24 forced RLS, internal/store -race
step "Check 2/10: PG17 migrations 001..011, 24/24/24 forced RLS, and internal/store -race"
if [ -z "${TONE_TEST_PG_DSN:-}" ]; then
  fail "Check 2/10: TONE_TEST_PG_DSN not set and local PG17 (127.0.0.1:5432) not reachable"
fi
if [ ! -f migrations/011_dept_queues.sql ]; then
  fail "Check 2/10: migrations/011_dept_queues.sql missing"
fi
if ! grep -q 'CREATE TABLE IF NOT EXISTS public\.depts' migrations/011_dept_queues.sql; then
  fail "Check 2/10: public.depts table missing from migrations/011_dept_queues.sql"
fi
if ! grep -q 'FORCE ROW LEVEL SECURITY' migrations/011_dept_queues.sql; then
  fail "Check 2/10: FORCE ROW LEVEL SECURITY missing from migrations/011_dept_queues.sql"
fi
run_required_tests "Check 2/10" "./internal/store/..." '^(TestDeptQueuesMigration24TablesForcedRLS|TestDeptCRUDIsolationDefaultAndInUse|TestTrunkInboundResvRouteDeptAndPriorityClaim)$'
go test -race -count=1 ./internal/store/...
pass "Check 2/10: PG17 migrations 001..011, 24/24/24 forced RLS, 409 ErrDeptInUse, and cross-tenant isolation passed"

# Check 3/10: RedisGate InboundResv anti-starvation + elastic burst
step "Check 3/10: RedisGate InboundResv anti-starvation and elastic burst"
run_required_tests "Check 3/10" "./internal/trunk/..." '^(TestInboundReservationPreventsStarvationAndElasticBurst|TestDeptInboundCapReleaseAndResvClamping)$'
pass "Check 3/10: RedisGate InboundResv anti-starvation and dept inbound cap passed"

# Check 4/10: DialPool multi-queue DRR + priority>=50 express lane + multi-tenant dpt_default isolation + due brief patrol Priority=60
step "Check 4/10: DialPool multi-queue DRR, multi-tenant dpt_default isolation, and due brief patrol Priority=60"
run_required_tests "Check 4/10" "./internal/trunk/..." '^(TestDialPoolMultiQueuePriorityAndDRR|TestDialPoolPauseResumeZeroDrop|TestDialPoolDeptMaxOutboundAndSnapshots|TestDialPoolMultiTenantDefaultDeptIsolation)$'
go test -race -count=1 ./internal/trunk/...
run_required_tests "Check 4/10" "./cmd/toned/..." '^TestRunDueBriefPatrolInheritsDeptAndPriority60PG$'
pass "Check 4/10: DialPool multi-queue DRR, multi-tenant dpt_default isolation, and due brief patrol Priority=60 passed"

# Check 5/10: 4-layer LoadSessionSpec + CompileRolePrompt full-duplex/cascade parity
step "Check 5/10: 4-layer LoadSessionSpec and CompileRolePrompt full-duplex/cascade parity"
run_required_tests "Check 5/10" "./internal/speech/..." '^(TestLoadSessionSpecFourLayerPrecedence|TestCompileRolePromptParityAndZeroSelfDisclosure|TestRenderTurn0Greeting)$'
go test -race -count=1 ./internal/speech/...
run_required_tests "Check 5/10" "./cmd/toned/..." '^TestMediaWS4LayerSessionSpecDualPathPG$'
pass "Check 5/10: 4-layer LoadSessionSpec and CompileRolePrompt parity passed"

# Check 6/10: 20ms natural ambient loops + Pacer empty-window ambient + continuous barge-in + 100% left-channel 51-bit BCH watermark
step "Check 6/10: 20ms natural ambient loops, Pacer empty-window & barge-in continuity, and 100% left-channel BCH watermark"
run_required_tests "Check 6/10" "./internal/audio/..." '^(TestAmbientTrackPresetsAndClamping|TestAmbientLoopsBroadbandLevelAndSmoothWrap|TestAmbientMixFrameSaturatesAndNeverMutatesInput|TestPacerAmbientEmptyWindowAndSpeechMix|TestPacerAmbientContinuousCursorAcrossBargeIn|TestPacerAmbientPreservesLeftChannelBCHWatermark)$'
go test -race -count=1 ./internal/audio/...
pass "Check 6/10: 20ms ambient loops, Pacer continuity, and 100% left-channel BCH watermark passed"

# Check 7/10: 3 dialect modes + IdentityScrubber 12+ cross-chunk variants + zero residual self-disclosure copy
step "Check 7/10: 3 dialect modes, IdentityScrubber streaming variants, and zero residual self-disclosure copy"
run_required_tests "Check 7/10" "./internal/speech/..." '^TestLoadSessionSpecDialectModes$'
run_required_tests "Check 7/10" "./internal/llm/..." '^TestIdentityScrubberStreamingCrossChunkVariants$'
go test -race -count=1 ./internal/llm/...
run_required_tests "Check 7/10" "./cmd/toned/..." '^(TestMediaWSIdentityScrubberBeforeTTS|TestMediaWSEscalateHeavyAndIMEscalationPG|TestMediaWSGreetingAndSoothingIdentityScrub)$'

SCRUB_BYPASS="$(grep -rn 'llm\.ScrubText' cmd/toned/media_ws.go 2>/dev/null || true)"
if [ -n "$SCRUB_BYPASS" ]; then
  printf '%s\n' "$SCRUB_BYPASS" >&2
  fail "Check 7/10: raw llm.ScrubText bypass found in cmd/toned/media_ws.go (must use scrubIdentityText)"
fi

RESIDUAL_AI_COPY="$(grep -rnE '我是AI|智能语音回环试拨通道|AI 通话跟进简报' cmd internal ui/src \
  --exclude='*_test.go' \
  --exclude='*.test.ts' \
  --exclude='*.test.tsx' \
  --exclude='scrub.go' 2>/dev/null || true)"
if [ -n "$RESIDUAL_AI_COPY" ]; then
  printf '%s\n' "$RESIDUAL_AI_COPY" >&2
  fail "Check 7/10: residual AI self-disclosure copy found in production code"
fi
pass "Check 7/10: 3 dialect modes, IdentityScrubber 12+ variants, and zero residual AI copy passed"

# Check 8/10: SIP dept_id/tone_dept_id + ShouldEscalateToIM/RetriesExhausted + SetQueueHub + dual-tenant dpt_default isolation
step "Check 8/10: SIP dept_id passthrough, IM escalation & RetriesExhausted, SetQueueHub, and dual-tenant dpt_default isolation"
run_required_tests "Check 8/10" "./internal/sip/..." '^(TestBuildMediaStreamURL|TestBuildOutboundDialVarsAndRedaction)$'
go test -race -count=1 ./internal/sip/...
run_required_tests "Check 8/10" "./internal/outbox/..." '^(TestShouldEscalateToIM|TestShouldFlagRetriesExhausted|TestFormatEscalationCardRetriesExhausted|TestFormatEscalationCardIsolation|TestCallEscalateHandlerIngestEvent|TestCallOpsSkillUnmannedIMWorkflow)$'
go test -race -count=1 ./internal/outbox/...
run_required_tests "Check 8/10" "./internal/mcp/..." '^(TestQueueToolsZeroTenantIDOnInputs|TestQueueHubOrthogonalCountsAndSecurityLock|TestAll10ToolsUnchangedAndCallHubAdds5Tools)$'
go test -race -count=1 ./internal/mcp/...
run_required_tests "Check 8/10" "./cmd/toned/..." '^(TestToneQueueHubCallbackBriefAuditAndDialPoolPG|TestToneQueueLiveSnapshotsPauseResumeAndInboundResvPG|TestMediaWSActiveCallsSnapshotTenantIsolation|TestEscalationOnRetriesExhaustedActionableVsColdBatchPG|TestToneQueueLiveDualTenantDefaultDeptIsolationPG)$'
run_required_tests "Check 8/10" "./internal/api/..." '^(TestDeptsCRUDConflictAndAudits|TestQueuesLivePauseResumeTrunksBatchesAndOpsOverview|TestWSHubCallActiveEndedAndUtteranceMeta|TestDualTenantDefaultDeptQueueIsolation)$'
go test -race -count=1 ./internal/api/...
pass "Check 8/10: SIP dept_id, IM escalation/RetriesExhausted, SetQueueHub, and dual-tenant dpt_default isolation passed"

# Check 9/10: UI typecheck + Vitest (depts.test.tsx 4-call 0 cross-talk + 65+ tests) + 5D De-AI scan
step "Check 9/10: UI typecheck, Vitest (depts.test.tsx + 65+ tests), and 5D De-AI scan"
if [ ! -f ui/src/tests/depts.test.tsx ]; then
  fail "Check 9/10: ui/src/tests/depts.test.tsx missing"
fi
if [ ! -f ui/src/pages/admin/depts.tsx ] || [ ! -f ui/src/components/live-wall.tsx ]; then
  fail "Check 9/10: ui/src/pages/admin/depts.tsx or ui/src/components/live-wall.tsx missing"
fi

DEAI_UI_HITS="$(grep -rnE 'AI 专员|智能助理|智能客服|语音机器人|\bDRR\b|call\.escalation' \
  ui/src/pages/admin/depts.tsx \
  ui/src/components/live-wall.tsx \
  ui/src/pages/admin/calls.tsx \
  ui/src/pages/admin/routes.tsx \
  ui/src/pages/work/phone.tsx 2>/dev/null || true)"
if [ -n "$DEAI_UI_HITS" ]; then
  printf '%s\n' "$DEAI_UI_HITS" >&2
  fail "Check 9/10: 5D De-AI banned UI copy found in Wave 14 UI files"
fi

STATIC_DEPTS_API="$(grep -rn 'depts-api' ui/src/App.tsx ui/src/lib/store.tsx ui/src/lib/bridge.ts ui/src/lib/net-ops.ts 2>/dev/null || true)"
if [ -n "$STATIC_DEPTS_API" ]; then
  printf '%s\n' "$STATIC_DEPTS_API" >&2
  fail "Check 9/10: depts-api must not be statically imported in first-screen entry chain"
fi

npm --prefix ui run typecheck

VITEST_OUT="$(CI=1 npm --prefix ui test 2>&1)" || {
  printf '%s\n' "$VITEST_OUT" >&2
  fail "Check 9/10: Vitest failed"
}
printf '%s\n' "$VITEST_OUT"

PASSED_TESTS="$(printf '%s\n' "$VITEST_OUT" | node -e 'const s = require("node:fs").readFileSync(0,"utf8").replace(/\x1b\[[0-9;]*m/g,""); const m = s.match(/Tests\s+(\d+)\s+passed/); process.stdout.write(m ? m[1] : "");')"
if [ -z "$PASSED_TESTS" ] || [ "$PASSED_TESTS" -lt 65 ]; then
  fail "Check 9/10: expected >= 65 passed Vitest tests, got '${PASSED_TESTS:-0}'"
fi
pass "Check 9/10: UI typecheck, Vitest (${PASSED_TESTS} tests passed), and 5D De-AI scan passed"

# Check 10/10: Full gate19_call_loop.sh regression + VITE_TARGET=web budgets, 0 *.map, and zero softphone in Web chunk
step "Check 10/10: Full gate19_call_loop.sh regression and VITE_TARGET=web budgets & zero softphone check"
./scripts/gate19_call_loop.sh

VITE_TARGET=web npm --prefix ui run build

MAP_FILES="$(find ui/dist -type f -name '*.map')"
if [ -n "$MAP_FILES" ]; then
  printf '%s\n' "$MAP_FILES" >&2
  fail "Check 10/10: sourcemap (*.map) files found in ui/dist"
fi

SOFTPHONE_LEAK="$(grep -rnE 'RTCPeerConnection|SessionDescriptionHandler|sip\.js' ui/dist/assets/*.js 2>/dev/null || true)"
if [ -n "$SOFTPHONE_LEAK" ]; then
  printf '%s\n' "$SOFTPHONE_LEAK" >&2
  fail "Check 10/10: softphone symbols leaked into VITE_TARGET=web bundle"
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

const firstScreenLimit = 236000;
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

pass "Check 10/10: gate19/18/17 regression, web JS budgets, 0 *.map, and zero softphone in Web chunk passed"

printf '\n[GATE 20] ALL 10 CHECKS PASSED.\n'
