#!/usr/bin/env bash
set -euo pipefail

unset BASH_ENV 2>/dev/null || true

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)"
ROOT_DIR="$(CDPATH='' cd -- "$SCRIPT_DIR/.." && pwd)"
cd "$ROOT_DIR"

step() {
  printf '\n[GATE 18] === %s ===\n' "$1"
}

pass() {
  printf '[GATE 18 PASS] %s\n' "$1"
}

fail() {
  printf '[GATE 18 FAIL] %s\n' "$1" >&2
  exit 1
}

# Check 1: Static lint, read-only ds-bot pin, clean filenames, and zero nginx in deploy/
step "Check 1/6: lint.sh, clean ds-bot (f45bf59), filename hygiene, and zero nginx in deploy/"
./scripts/lint.sh

DSBOT_STATUS="$(git -C ds-bot status --porcelain)"
if [ -n "$DSBOT_STATUS" ]; then
  printf '%s\n' "$DSBOT_STATUS" >&2
  fail "Check 1/6: ds-bot working tree is dirty"
fi

DSBOT_HEAD="$(git -C ds-bot rev-parse --short HEAD)"
if [ "$DSBOT_HEAD" != "f45bf59" ]; then
  fail "Check 1/6: ds-bot HEAD is '$DSBOT_HEAD', expected 'f45bf59'"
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
  fail "Check 1/6: forbidden *_v2/*_new/*_patch/*_fix Go/TS filenames found"
fi

NGINX_HITS="$(find deploy \
  \( -path 'deploy/.work' -o -path 'deploy/dsbot-dist' \) -prune \
  -o -type f -print0 | xargs -0 grep -nHIi 'nginx' 2>/dev/null || true)"
if [ -n "$NGINX_HITS" ]; then
  printf '%s\n' "$NGINX_HITS" >&2
  fail "Check 1/6: forbidden nginx reference found in deploy/"
fi

pass "Check 1/6: lint.sh, ds-bot clean at f45bf59, filename hygiene, and deploy/ zero-nginx passed"

# Check 2: PG17 migrations 001..009 + 23/23/23 RLS + 10 voices.engine_kind & 14 provider_creds.protocol
step "Check 2/6: PG17 migrations 001..009, 23/23/23 RLS, 10 voice engines, and 14 provider protocols"
go test -race -count=1 ./internal/store/... ./internal/seed/...
pass "Check 2/6: store & seed tests passed"

# Check 3: Acoustic Resample24K & CleanNoise + VoxCPM2 + Ming-3.0 + MiniMax + OpenAI TTS + 10-engine failover
step "Check 3/6: Resample24K, CleanNoise, VoxCPM2, Ming-3.0, MiniMax, OpenAI TTS, and 10-engine failover"
go test -race -count=1 ./internal/speech/...
pass "Check 3/6: speech tests passed"

# Check 4: 6-port sniffer (:8002~:8006, :17493) + MCP voice tools (UntrustedTurn block + All10Tools) + voxd skill sync
step "Check 4/6: 6-port sniffer, MCP voice tools isolation, and cmd/voxd skill sync"
go test -race -count=1 ./internal/llm/... ./internal/mcp/... ./cmd/voxd/...
pass "Check 4/6: llm, mcp & voxd tests passed"

# Check 5: Ops drilldown /api/v1/ops/tenants/{tid}/voices + vault new protocols + 409 revoke protection
step "Check 5/6: Ops voices drilldown, 51-bit BCH watermark preview, vault protocols, and 409 revoke guard"
go test -race -count=1 ./internal/api/...
pass "Check 5/6: api tests passed"

# Check 6: Regression ./scripts/gate17_voices.sh (UI typecheck, vitest, web build, 0 *.map, JS budgets)
step "Check 6/6: Regression ./scripts/gate17_voices.sh"
./scripts/gate17_voices.sh
pass "Check 6/6: gate17_voices.sh regression passed"

printf '\n[GATE 18] ALL 6 CHECKS PASSED.\n'
