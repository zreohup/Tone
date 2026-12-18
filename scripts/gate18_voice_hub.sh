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
step "Check 1/8: lint.sh, clean ds-bot (9f5c1ee), filename hygiene, and zero nginx in deploy/"
./scripts/lint.sh

DSBOT_STATUS="$(git -C ds-bot status --porcelain)"
if [ -n "$DSBOT_STATUS" ]; then
  printf '%s\n' "$DSBOT_STATUS" >&2
  fail "Check 1/8: ds-bot working tree is dirty"
fi

DSBOT_HEAD="$(git -C ds-bot rev-parse --short HEAD)"
if [ "$DSBOT_HEAD" != "9f5c1ee" ]; then
  fail "Check 1/8: ds-bot HEAD is '$DSBOT_HEAD', expected '9f5c1ee'"
fi

BAD_NAMES="$(find cmd internal ui/src \
  \( -path '*/node_modules' -o -name 'node_modules' -o -path 'ui/dist' \) -prune \
  -o -type f \( \
    -name '*_v2.go' -o -name '*_new.go' -o -name '*_patch.go' -o -name '*_fix.go' \
    -name '*_v2.ts' -o -name '*_new.ts' -o -name '*_patch.ts' -o -name '*_fix.ts' \
    -name '*_v2.tsx' -o -name '*_new.tsx' -o -name '*_patch.tsx' -o -name '*_fix.tsx' \
  \) -print)"
if [ -n "$BAD_NAMES" ]; then
  printf '%s\n' "$BAD_NAMES" >&2
  fail "Check 1/8: forbidden *_v2/*_new/*_patch/*_fix Go/TS filenames found"
fi

NGINX_HITS="$(find deploy \
  \( -path 'deploy/.work' -o -path 'deploy/dsbot-dist' \) -prune \
  -o -type f -print0 | xargs -0 grep -nHIi 'nginx' 2>/dev/null || true)"
if [ -n "$NGINX_HITS" ]; then
  printf '%s\n' "$NGINX_HITS" >&2
  fail "Check 1/8: forbidden nginx reference found in deploy/"
fi

pass "Check 1/8: lint.sh, ds-bot clean at 9f5c1ee, filename hygiene, and deploy/ zero-nginx passed"

# Check 2: PG17 migrations 001..009 + 23/23/23 RLS + 10 voices.engine_kind & 14 provider_creds.protocol
step "Check 2/8: PG17 migrations 001..009, 23/23/23 RLS, 10 voice engines, and 14 provider protocols"
go test -race -count=1 ./internal/store/... ./internal/seed/...
pass "Check 2/8: store & seed tests passed"

# Check 3: Acoustic Resample24K & CleanNoise + VoxCPM2 + Ming-3.0 + MiniMax + OpenAI TTS + TestCascadeHub dynamic vault routing
step "Check 3/8: Resample24K, CleanNoise, VoxCPM2, Ming-3.0, MiniMax, OpenAI TTS, and TestCascadeHub"
go test -v -race -count=1 -run TestCascadeHub ./internal/speech/...
go test -race -count=1 ./internal/speech/...
pass "Check 3/8: speech & TestCascadeHub tests passed"

# Check 4: 6-port sniffer (:8002~:8006, :17493) + MCP voice tools (UntrustedTurn block + All10Tools) + toned skill sync
step "Check 4/8: 6-port sniffer, MCP voice tools isolation, and cmd/toned skill sync"
go test -race -count=1 ./internal/llm/... ./internal/mcp/... ./cmd/toned/...
pass "Check 4/8: llm, mcp & toned tests passed"

# Check 5: Ops drilldown /api/v1/ops/tenants/{tid}/voices + vault new protocols + 409 revoke protection
step "Check 5/8: Ops voices drilldown, 51-bit BCH watermark preview, vault protocols, and 409 revoke guard"
go test -race -count=1 ./internal/api/...
pass "Check 5/8: api tests passed"

# Check 6: UI 5D De-AI banned copy scan
step "Check 6/8: UI 5D De-AI banned copy scan (0 hits required)"
UI_DEAI_HITS="$(grep -rnE '实时语音通道[一二三ABC]|AI 设计|AI 定制音色|选择 AI 坐席声音' ui/src 2>/dev/null || true)"
if [ -n "$UI_DEAI_HITS" ]; then
  printf '%s\n' "$UI_DEAI_HITS" >&2
  fail "Check 6/8: banned mechanical/AI copy found in ui/src"
fi
pass "Check 6/8: UI 5D De-AI banned copy scan returned 0 hits"

# Check 7: Embedded voice-studio skill and Docker container provisioning
step "Check 7/8: packs/embed.go, deploy/toned.Dockerfile, and deploy/dsbot.Dockerfile skill & MCP provisioning"
if [ ! -f packs/embed.go ] || ! grep -q 'voice-studio/SKILL.md' packs/embed.go; then
  fail "Check 7/8: packs/embed.go must embed voice-studio/SKILL.md"
fi
if ! grep -qE 'COPY[[:space:]]+.*packs' deploy/toned.Dockerfile; then
  fail "Check 7/8: deploy/toned.Dockerfile must copy packs"
fi
if ! grep -q '/opt/dsh-template/skills/voice-studio/SKILL.md' deploy/dsbot.Dockerfile; then
  fail "Check 7/8: deploy/dsbot.Dockerfile must include /opt/dsh-template/skills/voice-studio/SKILL.md"
fi
if ! grep -q 'init-caps.js' deploy/dsbot.Dockerfile; then
  fail "Check 7/8: deploy/dsbot.Dockerfile must include init-caps.js"
fi
pass "Check 7/8: embedded skill and Docker provisioning verified"

# Check 8: Regression ./scripts/gate17_voices.sh (UI typecheck, vitest, web build, 0 *.map, JS budgets)
step "Check 8/8: Regression ./scripts/gate17_voices.sh"
./scripts/gate17_voices.sh
pass "Check 8/8: gate17_voices.sh regression passed"

printf '\n[GATE 18] ALL 8 CHECKS PASSED.\n'
