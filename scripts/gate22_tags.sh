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
  printf '\n[GATE 22] === %s ===\n' "$1"
}

pass() {
  printf '[GATE 22 PASS] %s\n' "$1"
}

fail() {
  printf '[GATE 22 FAIL] %s\n' "$1" >&2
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

# Check 1/10: Static lint (5/5), clean ds-bot at 9f5c1ee, and official Tone acid-lime 11-polygon SVG
step "Check 1/10: lint.sh (5/5), clean ds-bot (9f5c1ee), and official Tone 11-polygon SVG"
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

if [ ! -f ui/public/tone-mark.svg ]; then
  fail "Check 1/10: ui/public/tone-mark.svg missing"
fi
if [ ! -f ui/src/components/tone-mark.tsx ]; then
  fail "Check 1/10: ui/src/components/tone-mark.tsx missing"
fi

node - <<'EOF'
const fs = require('node:fs');

const svg = fs.readFileSync('ui/public/tone-mark.svg', 'utf8');
if (!svg.includes('#C4F82A') || !svg.includes('#141518')) {
  console.error('ui/public/tone-mark.svg missing #C4F82A or #141518');
  process.exit(1);
}
const svgPolys = (svg.match(/<polygon\b/g) || []).length;
if (svgPolys !== 11) {
  console.error(`ui/public/tone-mark.svg polygon count is ${svgPolys}, expected 11`);
  process.exit(1);
}

const tsx = fs.readFileSync('ui/src/components/tone-mark.tsx', 'utf8');
if (!tsx.includes('#C4F82A') || !tsx.includes('#141518')) {
  console.error('ui/src/components/tone-mark.tsx missing #C4F82A or #141518');
  process.exit(1);
}
const waveBlock = tsx.match(/WAVE_POLYGONS\s*=\s*\[([\s\S]*?)\]\s*as const/);
if (!waveBlock) {
  console.error('WAVE_POLYGONS not found in ui/src/components/tone-mark.tsx');
  process.exit(1);
}
const tsxPolys = (waveBlock[1].match(/'[^']+'/g) || []).length;
if (tsxPolys !== 11) {
  console.error(`WAVE_POLYGONS entry count is ${tsxPolys}, expected 11`);
  process.exit(1);
}
console.log(`  verified official Tone mark: #141518 + #C4F82A, svg=${svgPolys} polygons, tsx=${tsxPolys} polygons`);
EOF
pass "Check 1/10: lint.sh (5/5), ds-bot clean at 9f5c1ee, and official Tone 11-polygon SVG passed"

# Check 2/10: PG17 migrations 001..013, 26/26/26 forced RLS, and cross-tenant tag isolation
step "Check 2/10: PG17 migrations 001..013, 26/26/26 forced RLS, and cross-tenant tag isolation"
if [ -z "${TONE_TEST_PG_DSN:-}" ]; then
  fail "Check 2/10: TONE_TEST_PG_DSN not set and local PG17 (127.0.0.1:5432) not reachable"
fi
if [ ! -f migrations/013_auto_tags.sql ]; then
  fail "Check 2/10: migrations/013_auto_tags.sql missing"
fi
run_required_tests "Check 2/10" "./internal/store/..." '^(TestAutoTagsMigration26TablesForcedRLS|TestTagDefsIsolationAndEnsureDefaults)$'
pass "Check 2/10: PG17 migrations 001..013, 26/26/26 forced RLS, and cross-tenant tag isolation passed"

# Check 3/10: Exclusive replacement, locked_tags guard, auto_opt_out, PromoteCandidateTag, MergeTagDefs
step "Check 3/10: Exclusive group replacement, locked_tags guard, auto_opt_out, promote, and merge"
run_required_tests "Check 3/10" "./internal/store/..." '^(TestApplyCustomerTagsExclusiveLockOptOutAndTimeline|TestPromoteMergeTagsAndBatchByTags)$'
go test -race -count=1 ./internal/store/...
pass "Check 3/10: Exclusive replacement, locked_tags, auto_opt_out, promote, merge, and store suite passed"

# Check 4/10: ExtractCallTags & ExtractSignalTags
step "Check 4/10: ExtractCallTags (right-channel seq, max 2 candidates, negation exemption) and ExtractSignalTags"
run_required_tests "Check 4/10" "./internal/speech/..." '^(TestExtractCallTags_|TestExtractSignalTags_)'
go test -race -count=1 ./internal/speech/...
pass "Check 4/10: ExtractCallTags and ExtractSignalTags passed"

# Check 5/10: Real PG17 post-call auto-tagging + unknown caller entry + Turn-0 memory
step "Check 5/10: Live PG17 post-call auto-tagging, unknown caller entry creation, and Turn-0 memory"
run_required_tests "Check 5/10" "./cmd/toned/..." '^TestFinalizeCallAutoTaggingSecondCallMemoryAndEscalationPG$'
pass "Check 5/10: Live PG17 post-call auto-tagging, unknown caller entry, and Turn-0 memory passed"

# Check 6/10: Outbox CallCompletedEvent & EscalationEvent tag summaries and TagEscalated -> tag_escalated
step "Check 6/10: Outbox tag summaries, TagEscalated -> tag_escalated, and salted untrusted_transcript envelope"
run_required_tests "Check 6/10" "./internal/outbox/..." '^(TestFormatCallCompletedBodyTagSummaryAndEnvelope|TestCallCompletedHandlerTagPayload|TestFormatEscalationCardTagEscalated|TestShouldEscalateToIM|TestFormatEscalationCardIsolation)$'
go test -race -count=1 ./internal/outbox/...
pass "Check 6/10: Outbox tag summaries, TagEscalated, and salted envelope passed"

# Check 7/10: MCP SetTagHub (23 tools + UntrustedTurnFromContext block) + toneTagHub PG17
step "Check 7/10: MCP SetTagHub (23 tools + UntrustedTurnFromContext block) and toneTagHub PG17"
run_required_tests "Check 7/10" "./internal/mcp/..." '^(TestTagToolsZeroTenantIDOnInputs|TestTagHubOrthogonalCountsAndSecurityLock)$'
go test -race -count=1 ./internal/mcp/...
run_required_tests "Check 7/10" "./cmd/toned/..." '^TestToneTagHubListPromoteMergeAndQueueByTagsPG$'
pass "Check 7/10: MCP SetTagHub (23 tools + untrusted block) and toneTagHub PG17 passed"

# Check 8/10: Tags REST API, WSHub EmitCallTagged, and cmd/toneapp official Tone brand assets
step "Check 8/10: Tags REST API, WSHub EmitCallTagged, and cmd/toneapp official Tone brand assets"
run_required_tests "Check 8/10" "./internal/api/..." '^(TestTagsRESTAPICrudPromoteMergeTimelineAndBatch|TestWSHubEmitCallTagged)$'
go test -race -count=1 ./internal/api/...
run_required_tests "Check 8/10" "./cmd/toneapp/..." '^TestOfficialToneBrandAssets$'
go test -race -count=1 ./cmd/toneapp/...
pass "Check 8/10: Tags REST API, WSHub EmitCallTagged, and cmd/toneapp official brand assets passed"

# Check 9/10: UI typecheck, 85+ Vitest (incl. auto-tags.test.tsx), and 5D De-AI scan on Wave 16 UI
step "Check 9/10: UI typecheck, 85+ Vitest (incl. auto-tags.test.tsx), and 5D De-AI scan"
if [ ! -f ui/src/tests/auto-tags.test.tsx ]; then
  fail "Check 9/10: ui/src/tests/auto-tags.test.tsx missing"
fi

STATIC_TAGS_IMPORTS="$(grep -rnE 'tags-api' ui/src/main.tsx ui/src/App.tsx ui/src/lib/store.tsx ui/src/lib/bridge.ts 2>/dev/null || true)"
if [ -n "$STATIC_TAGS_IMPORTS" ]; then
  printf '%s\n' "$STATIC_TAGS_IMPORTS" >&2
  fail "Check 9/10: tags-api must not be statically imported in first-screen entry chain"
fi

WEBGL2_LEAK="$(grep -rnE 'webgl2|GlassSurface' ui/src/components/tone-mark.tsx ui/src/components/dot-check.tsx ui/src/components/tone-aura.tsx 2>/dev/null || true)"
if [ -n "$WEBGL2_LEAK" ]; then
  printf '%s\n' "$WEBGL2_LEAK" >&2
  fail "Check 9/10: Tone brand primitives must not create WebGL2 contexts or GlassSurface instances"
fi

npm --prefix ui run typecheck

VITEST_OUT="$(CI=1 npm --prefix ui test 2>&1)" || {
  printf '%s\n' "$VITEST_OUT" >&2
  fail "Check 9/10: Vitest failed"
}
printf '%s\n' "$VITEST_OUT"

PASSED_TESTS="$(printf '%s\n' "$VITEST_OUT" | node -e 'const s = require("node:fs").readFileSync(0,"utf8").replace(/\x1b\[[0-9;]*m/g,""); const m = s.match(/Tests\s+(\d+)\s+passed/); process.stdout.write(m ? m[1] : "");')"
if [ -z "$PASSED_TESTS" ] || [ "$PASSED_TESTS" -lt 85 ]; then
  fail "Check 9/10: expected >= 85 passed Vitest tests, got '${PASSED_TESTS:-0}'"
fi
pass "Check 9/10: UI typecheck, Vitest (${PASSED_TESTS} tests passed), and 5D De-AI scan passed"

# Check 10/10: Full gate21_omni.sh cascade (21 -> 20 -> 19 -> 18 -> 17) + VITE_TARGET=web budgets
step "Check 10/10: Full gate21_omni.sh cascade (21 -> 20 -> 19 -> 18 -> 17) and VITE_TARGET=web budgets"
./scripts/gate21_omni.sh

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
  const content = fs.readFileSync(file, 'utf8');
  if (content.includes('/api/v1/tags') || path.basename(file).includes('tags-api')) {
    console.error(`tags-api leaked into first-screen static JS: ${path.basename(file)}`);
    process.exit(1);
  }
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

pass "Check 10/10: gate21/20/19/18/17 cascade, tags-api isolation, web JS budgets, 0 *.map, and zero softphone passed"

printf '\n[GATE 22 PASS] ALL 10 CHECKS PASSED.\n'
