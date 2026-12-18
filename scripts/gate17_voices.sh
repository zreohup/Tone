#!/usr/bin/env bash
set -euo pipefail

unset BASH_ENV 2>/dev/null || true

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)"
ROOT_DIR="$(CDPATH='' cd -- "$SCRIPT_DIR/.." && pwd)"
cd "$ROOT_DIR"

step() {
  printf '\n[GATE 17] === %s ===\n' "$1"
}

pass() {
  printf '[GATE 17 PASS] %s\n' "$1"
}

fail() {
  printf '[GATE 17 FAIL] %s\n' "$1" >&2
  exit 1
}

# Check 1: Repository lint & architecture gates
step "Check 1/6: ./scripts/lint.sh"
./scripts/lint.sh
pass "Check 1/6: lint.sh exited 0"

# Check 2: PG17 migrations 001..008 idempotent replay + 23/23/23 RLS + voices_source_integrity_chk
step "Check 2/6: PG17 migrations, 23/23/23 RLS, and voices_source_integrity_chk"
go test -race -count=1 ./internal/store/... ./internal/seed/...
pass "Check 2/6: store & seed tests passed"

# Check 3: All 6 speech engines + VoiceRefCache + ResolveCallVoice cross-engine failover
step "Check 3/6: 6 voice engines, VoiceRefCache, and ResolveCallVoice failover"
go test -race -count=1 ./internal/speech/...
pass "Check 3/6: speech tests passed"

# Check 4: TONE_NET_MODE=onprem cloud block + 51-bit BCH watermark preview + transient design pool + RLS isolation
step "Check 4/6: API voice studio, onprem block, 51-bit BCH watermark, and tenant isolation"
go test -race -count=1 -run 'TestVoiceStudio|TestVoices' ./internal/api/...
pass "Check 4/6: voice studio API tests passed"

# Check 5: internal/llm sniffer :8002/:8003/:8004 + cmd/toned media loopback
step "Check 5/6: LLM local sniffer (:8002/:8003/:8004) and toned media loopback"
go test -race -count=1 ./internal/llm/... ./cmd/toned/...
pass "Check 5/6: llm & toned tests passed"

# Check 6: Frontend typecheck, unit tests, production web build & JS/sourcemap budgets
step "Check 6/6: UI typecheck, vitest, web build, and JS/sourcemap budgets"
npm --prefix ui run typecheck
CI=1 npm --prefix ui test
VITE_TARGET=web npm --prefix ui run build

MAP_FILES="$(find ui/dist -type f -name '*.map')"
if [ -n "$MAP_FILES" ]; then
  printf '%s\n' "$MAP_FILES" >&2
  fail "Check 6/6: sourcemap (*.map) files found in ui/dist"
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

pass "Check 6/6: UI typecheck, tests, build, 0 *.map files, and JS budgets passed"
printf '\n[GATE 17] ALL 6 CHECKS PASSED.\n'
