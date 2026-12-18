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
  printf '\n[GATE 21] === %s ===\n' "$1"
}

pass() {
  printf '[GATE 21 PASS] %s\n' "$1"
}

fail() {
  printf '[GATE 21 FAIL] %s\n' "$1" >&2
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

# Check 1/10: Static lint (5/5), clean ds-bot at 9f5c1ee, and zero patch filenames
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

# Check 2/10: PG17 migrations 001..012, 24/24/24 forced RLS, local_omni cred round-trip, and CheckLocalOmniURL
step "Check 2/10: PG17 migrations 001..012, 24/24/24 forced RLS, local_omni cred round-trip, and CheckLocalOmniURL"
if [ -z "${TONE_TEST_PG_DSN:-}" ]; then
  fail "Check 2/10: TONE_TEST_PG_DSN not set and local PG17 (127.0.0.1:5432) not reachable"
fi
if [ ! -f migrations/012_omni_tone.sql ]; then
  fail "Check 2/10: migrations/012_omni_tone.sql missing"
fi
if ! grep -q "'local_omni'" migrations/012_omni_tone.sql; then
  fail "Check 2/10: local_omni missing from migrations/012_omni_tone.sql"
fi
run_required_tests "Check 2/10" "./internal/store/..." '^(TestDeptQueuesMigration24TablesForcedRLS|TestProviderCredLocalOmniRoundTrip)$'
go test -race -count=1 ./internal/store/...
run_required_tests "Check 2/10" "./internal/seal/..." '^TestNetPolicyCheckLocalOmniURLAndDialControl$'
go test -race -count=1 ./internal/seal/...
pass "Check 2/10: PG17 migrations 001..012, 24/24/24 forced RLS, local_omni cred round-trip, and CheckLocalOmniURL passed"

# Check 3/10: Local omni LAN sniff (:8007 + :8000 omni models) and dual-transport ProbeSpeech
step "Check 3/10: SniffLocal local_omni discovery and ProbeSpeech ws_realtime/http_audio"
run_required_tests "Check 3/10" "./internal/llm/..." '^TestSniffLocal_DiscoversLocalOmniPortAndStrataOmniModels$'
go test -race -count=1 ./internal/llm/...
run_required_tests "Check 3/10" "./internal/speech/..." '^TestProbeSpeech_'
pass "Check 3/10: SniffLocal local_omni discovery and ProbeSpeech ws_realtime/http_audio passed"

# Check 4/10: DriverLocalOmni ws_realtime duplex + <15ms barge-in + zero-ASR onprem router
step "Check 4/10: DriverLocalOmni ws_realtime duplex, <15ms barge-in, and zero-ASR onprem TenantSpeechRouter"
run_required_tests "Check 4/10" "./internal/speech/..." '^(TestLocalOmniWSRealtimeDuplexAndBargeIn15ms|TestTenantSpeechRouter_)'
pass "Check 4/10: DriverLocalOmni ws_realtime duplex, <15ms barge-in, and zero-ASR onprem router passed"

# Check 5/10: DriverLocalOmni http_audio zero-ASR + hybrid_tts + shared TTSEmitter
step "Check 5/10: DriverLocalOmni http_audio zero-ASR, hybrid_tts, and TTSEmitter scrub/dispatch/cancel"
run_required_tests "Check 5/10" "./internal/speech/..." '^(TestLocalOmniHTTPAudioZeroASRAndHybridTTS|TestTTSEmitterCrossChunkIdentityScrub|TestTTSEmitterMultiEngineDispatch|TestTTSEmitterCancelWithin15ms)$'
go test -race -count=1 ./internal/speech/...
pass "Check 5/10: DriverLocalOmni http_audio zero-ASR, hybrid_tts, and TTSEmitter passed"

# Check 6/10: Live PG17 media_ws zero-ASR local_omni ch1+ch0 utterances, check_record_evidence(), 51-bit BCH watermark
step "Check 6/10: Live PG17 media_ws zero-ASR local_omni ch1/ch0 evidence lock and 51-bit BCH watermark"
run_required_tests "Check 6/10" "./cmd/toned/..." '^TestMediaWSOnPremLocalOmniZeroASREvidenceAndWatermarkPG$'
pass "Check 6/10: Live PG17 media_ws zero-ASR local_omni evidence lock and 51-bit BCH watermark passed"

# Check 7/10: Live PG17 media_ws mid-call local_omni -> local_cascade failover + audit
step "Check 7/10: Live PG17 media_ws mid-call local_omni -> local_cascade failover and audit"
run_required_tests "Check 7/10" "./cmd/toned/..." '^TestMediaWSLocalOmniMidCallFallbackToCascadePG$'
pass "Check 7/10: Live PG17 media_ws mid-call local_omni -> local_cascade failover and audit passed"

# Check 8/10: Gateway zero-ASR readiness, diag/ops voice_engine_mode, Tone brand metadata, and toneapp
step "Check 8/10: Gateway vault/readiness/diag/ops_tenants, Tone brand metadata, and cmd/toneapp -race"
run_required_tests "Check 8/10" "./internal/api/..." '^(TestWave15LocalOmniVaultPolicyAndProbePG|TestWave15ZeroASRReadinessDiagAndOpsTenantsPG|TestWave9MetaProvidersAndPublicCA)$'
go test -race -count=1 ./internal/api/...
go test -race -count=1 ./cmd/toneapp/...
pass "Check 8/10: Gateway local_omni readiness/diag/ops_tenants, Tone brand metadata, and toneapp passed"

# Check 9/10: UI typecheck, Vitest (75+ tests incl. omni-tone.test.tsx), and 5D De-AI scan on Wave 15 UI
step "Check 9/10: UI typecheck, Vitest (75+ tests), and 5D De-AI scan on Wave 15 UI"
if [ ! -f ui/src/tests/omni-tone.test.tsx ]; then
  fail "Check 9/10: ui/src/tests/omni-tone.test.tsx missing"
fi

STATIC_TONE_IMPORTS="$(grep -rnE 'tone-mark|dot-check|tone-aura' ui/src/main.tsx ui/src/App.tsx ui/src/lib/store.tsx ui/src/lib/bridge.ts 2>/dev/null || true)"
if [ -n "$STATIC_TONE_IMPORTS" ]; then
  printf '%s\n' "$STATIC_TONE_IMPORTS" >&2
  fail "Check 9/10: Tone UI primitives must not be statically imported in first-screen entry chain"
fi

TONE_WEBGL2_LEAK="$(grep -rnE 'webgl2|GlassSurface' ui/src/components/tone-mark.tsx ui/src/components/dot-check.tsx ui/src/components/tone-aura.tsx 2>/dev/null || true)"
if [ -n "$TONE_WEBGL2_LEAK" ]; then
  printf '%s\n' "$TONE_WEBGL2_LEAK" >&2
  fail "Check 9/10: Tone UI primitives must not create WebGL2 contexts or GlassSurface instances"
fi

CURRENCY_LEAK="$(grep -rnE '微元|\bUSD\b' \
  ui/src/pages/ops/tenants.tsx \
  ui/src/pages/admin/calls.tsx \
  ui/src/pages/admin/speech.tsx \
  ui/src/pages/admin/diag.tsx 2>/dev/null || true)"
if [ -n "$CURRENCY_LEAK" ]; then
  printf '%s\n' "$CURRENCY_LEAK" >&2
  fail "Check 9/10: forbidden currency token (USD / 微元) found in Wave 15 UI files"
fi

npm --prefix ui run typecheck

VITEST_OUT="$(CI=1 npm --prefix ui test 2>&1)" || {
  printf '%s\n' "$VITEST_OUT" >&2
  fail "Check 9/10: Vitest failed"
}
printf '%s\n' "$VITEST_OUT"

PASSED_TESTS="$(printf '%s\n' "$VITEST_OUT" | node -e 'const s = require("node:fs").readFileSync(0,"utf8").replace(/\x1b\[[0-9;]*m/g,""); const m = s.match(/Tests\s+(\d+)\s+passed/); process.stdout.write(m ? m[1] : "");')"
if [ -z "$PASSED_TESTS" ] || [ "$PASSED_TESTS" -lt 75 ]; then
  fail "Check 9/10: expected >= 75 passed Vitest tests, got '${PASSED_TESTS:-0}'"
fi
pass "Check 9/10: UI typecheck, Vitest (${PASSED_TESTS} tests passed), and 5D De-AI scan passed"

# Check 10/10: Full gate20_depts.sh cascade (20 -> 19 -> 18 -> 17) + VITE_TARGET=web budgets
step "Check 10/10: Full gate20_depts.sh cascade and VITE_TARGET=web budgets"
./scripts/gate20_depts.sh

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
const entryLimit = 81920;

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

pass "Check 10/10: gate20/19/18/17 cascade, web JS budgets, 0 *.map, and zero softphone in Web chunk passed"

printf '\n[GATE 21 PASS] ALL 10 CHECKS PASSED.\n'
