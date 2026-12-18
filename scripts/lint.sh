#!/bin/sh
set -eu

unset BASH_ENV 2>/dev/null || true

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)"
ROOT_DIR="$(CDPATH='' cd -- "$SCRIPT_DIR/.." && pwd)"
cd "$ROOT_DIR"

if locale -a 2>/dev/null | grep -qi '^C\.UTF-8$'; then
  LC_ALL=C.UTF-8
  export LC_ALL
elif locale -a 2>/dev/null | grep -qi '^en_US\.UTF-8$'; then
  LC_ALL=en_US.UTF-8
  export LC_ALL
fi

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/tone-lint.XXXXXX")"
trap 'rm -rf "$TMP_DIR"' EXIT INT TERM

FAIL=0

report_fail() {
  printf '[LINT FAIL] %s: %s\n' "$1" "$2" >&2
  FAIL=1
}

# Pre-collect repository paths (excluding .git, .cache, raw ./ds-bot, node_modules, build dirs)
find . \
  \( -path './.git' \
  -o -path './.cache' \
  -o -path './ds-bot' \
  -o -path './bin' \
  -o -path './web/dist' \
  -o -path './ui/dist' \
  -o -path './cmd/toneapp/build' \
  -o -path './cmd/toneapp/assets' \
  -o -path './deploy/.work' \
  -o -path './deploy/dsbot-dist' \
  -o -path '*/node_modules' \
  -o -name 'node_modules' \) -prune \
  -o \( -type d -o -type f \) -print > "$TMP_DIR/all_paths"

find . \
  \( -path './.git' \
  -o -path './.cache' \
  -o -path './ds-bot' \
  -o -path './bin' \
  -o -path './web/dist' \
  -o -path './ui/dist' \
  -o -path './cmd/toneapp/build' \
  -o -path './cmd/toneapp/assets' \
  -o -path './deploy/.work' \
  -o -path './deploy/dsbot-dist' \
  -o -path '*/node_modules' \
  -o -name 'node_modules' \) -prune \
  -o -type f \
  ! -name 'go.sum' \
  ! -name 'package-lock.json' \
  ! -name 'pnpm-lock.yaml' \
  ! -name 'yarn.lock' \
  -print > "$TMP_DIR/repo_files"

# ==============================================================================
# Gate 1: Global banned words, <=20-char filename/dirname limit, internal/ set
# ==============================================================================
GLOBAL_BANNED_RE='FastBrain|SlowBrain|DualMode|DualBackup|DualTrack|AntiHallucination|HardDict|SpatialDict|DynamicMirror|ZeroJitter|CircuitBreaker|Watermark48Bit|NoSlop|ZeroLeak|Manager|ServiceImpl|Helper|Wrapper|dshconf|AIwaihu|vLLM|Qwen3\.5'

while IFS= read -r f; do
  [ -n "$f" ] || continue
  if [ "$f" = "./GEMINI.md" ] || [ "$f" = "./scripts/lint.sh" ]; then
    continue
  fi
  if printf '%s\n' "$f" | grep -qiE "$GLOBAL_BANNED_RE"; then
    report_fail "Gate-1(GlobalBannedPath)" "$f"
  fi
  if hits="$(grep -nHIiE "$GLOBAL_BANNED_RE" "$f" 2>/dev/null)"; then
    report_fail "Gate-1(GlobalBannedWord)" "$hits"
  fi
done < "$TMP_DIR/repo_files"

while IFS= read -r p; do
  [ -n "$p" ] || continue
  [ "$p" = "." ] && continue
  base="$(basename -- "$p")"
  if [ -f "$p" ]; then
    case "$base" in
      ?*.*) stem="${base%.*}" ;;
      *) stem="$base" ;;
    esac
  else
    stem="$base"
  fi
  char_len="$(printf '%s' "$stem" | wc -m | tr -d '[:space:]')"
  if [ "$char_len" -gt 20 ]; then
    report_fail "Gate-1(NameLength>20)" "$p (base='$stem', len=$char_len > 20)"
  fi
done < "$TMP_DIR/all_paths"

if [ -d "./cmd" ]; then
  find ./cmd -mindepth 1 -maxdepth 1 -type d > "$TMP_DIR/cmd_dirs"
  while IFS= read -r d; do
    [ -n "$d" ] || continue
    pkg="$(basename -- "$d")"
    if [ "$pkg" != "toned" ] && [ "$pkg" != "toneapp" ]; then
      report_fail "Gate-1(CmdTopology)" "unauthorized cmd subpackage '$d' (only cmd/toned and cmd/toneapp allowed)"
    fi
  done < "$TMP_DIR/cmd_dirs"
fi

if [ -d "./internal" ]; then
  find ./internal -mindepth 1 -maxdepth 1 -type d > "$TMP_DIR/internal_dirs"
  while IFS= read -r d; do
    [ -n "$d" ] || continue
    pkg="$(basename -- "$d")"
    case "$pkg" in
      sip|audio|seal|llm|speech|trunk|tenant|store|kb|mcp|outbox|seed|auth|api) ;;
      *)
        report_fail "Gate-1(InternalTopology)" "unauthorized internal subpackage '$d' (allowed: sip audio seal llm speech trunk tenant store kb mcp outbox seed auth api)"
        ;;
    esac
  done < "$TMP_DIR/internal_dirs"

  find ./internal -mindepth 2 -type d > "$TMP_DIR/internal_subdirs"
  while IFS= read -r sub; do
    [ -n "$sub" ] || continue
    if [ "$(basename -- "$sub")" != "testdata" ]; then
      report_fail "Gate-1(InternalNestedPkg)" "unauthorized nested package directory '$sub' under internal/"
    fi
  done < "$TMP_DIR/internal_subdirs"

  find ./internal -mindepth 1 -maxdepth 1 -type f -name '*.go' > "$TMP_DIR/internal_root_go"
  while IFS= read -r top_go; do
    [ -n "$top_go" ] || continue
    report_fail "Gate-1(InternalRootGoFile)" "Go file '$top_go' directly under internal/ is forbidden"
  done < "$TMP_DIR/internal_root_go"
fi

# ==============================================================================
# Gate 2: Vertical-specific words strictly banned in cmd/, internal/, migrations/, web/, ui/
# ==============================================================================
VERTICAL_RE='hospital|clinic|doctor|nurse|patient|triage|waihu|医院|科室|医生|护士|患者'

for dir in ./cmd ./internal ./migrations ./web ./ui; do
  [ -d "$dir" ] || continue
  find "$dir" \
    \( -path './web/dist' -o -path './ui/dist' -o -path '*/node_modules' -o -name 'node_modules' \) -prune \
    -o \( -type d -o -type f \) -print > "$TMP_DIR/vertical_paths"

  while IFS= read -r p; do
    [ -n "$p" ] || continue
    if printf '%s\n' "$p" | grep -qiE "$VERTICAL_RE"; then
      report_fail "Gate-2(VerticalPath)" "$p"
    fi
    if [ -f "$p" ]; then
      if hits="$(grep -nHIiE "$VERTICAL_RE" "$p" 2>/dev/null)"; then
        report_fail "Gate-2(VerticalWord)" "$hits"
      fi
    fi
  done < "$TMP_DIR/vertical_paths"
done

# ==============================================================================
# Gate 3: Zero independent Go-side LLM_* env config in onprem paths
# ==============================================================================
ONPREM_LLM_RE='(Getenv|LookupEnv)[[:space:]]*\([^)]*LLM_|(^|[^[:alnum:]_])LLM_[A-Z0-9_]+'
: > "$TMP_DIR/onprem_files"
if [ -d "./cmd" ]; then
  find ./cmd \( -path '*/node_modules' -o -name 'node_modules' \) -prune -o -type f -print >> "$TMP_DIR/onprem_files"
fi
if [ -f "./internal/llm/dsh.go" ]; then
  printf './internal/llm/dsh.go\n' >> "$TMP_DIR/onprem_files"
fi
if [ -d "./deploy/onprem" ]; then
  find ./deploy/onprem \( -path '*/node_modules' -o -name 'node_modules' \) -prune -o -type f -print >> "$TMP_DIR/onprem_files"
fi

while IFS= read -r f; do
  [ -n "$f" ] || continue
  if hits="$(grep -nHIE "$ONPREM_LLM_RE" "$f" 2>/dev/null)"; then
    report_fail "Gate-3(OnpremLLMConfig)" "$hits"
  fi
done < "$TMP_DIR/onprem_files"

# ==============================================================================
# Gate 4: Non-test anti-slop / stub / sleep / ignored-err + web/ slash titles
# ==============================================================================
SLOP_WORD_RE='(^|[^[:alnum:]_])(TODO|FIXME|HACK)([^[:alnum:]_]|$)|mock|stub|dummy|placeholder'
SLEEP_ERR_NIL_RE='(^|[^[:alnum:]_])time\.Sleep[[:space:]]*\(|(^|[^[:alnum:]_])_[[:space:]]*=[[:space:]]*err([^[:alnum:]_]|$)|\{[[:space:]]*return[[:space:]]+nil[[:space:]]*;?[[:space:]]*\}'
DEAI_CODE_RE='Default[A-Z][A-Za-z]*Gate|UnifiedStore|INITIAL_(USERS|CALLS|BATCHES|AUDITS|BRIEFS|UTTERANCES|TENANTS|DEVICES|TRUNKS|ROUTES)'
DEAI_ADAPTER_RE='Adapter'
UI_JARGON_RE='状态舱|保护幕布|折射窗|波形仪|叛徒追踪|可用微元|冻结微元|预估微元|秒跳|秒冻'

while IFS= read -r f; do
  [ -n "$f" ] || continue
  case "$f" in
    ./GEMINI.md|./HANDOFF.md|./scripts/lint.sh|./docs/*) continue ;;
    *_test.go|*.test.ts|*.test.tsx|*.test.js|*.spec.ts|*.spec.tsx|*.spec.js) continue ;;
  esac

  if hits="$(grep -nHIiE "$SLOP_WORD_RE" "$f" 2>/dev/null)"; then
    report_fail "Gate-4(SlopOrPlaceholder)" "$hits"
  fi

  if hits="$(grep -nHIE "$SLEEP_ERR_NIL_RE" "$f" 2>/dev/null)"; then
    report_fail "Gate-4(SleepOrEmptyReturnOrIgnoredErr)" "$hits"
  fi

  case "$f" in
    *.go|*.ts|*.tsx|*.js|*.jsx)
      if hits="$(grep -nHE "$DEAI_CODE_RE" "$f" 2>/dev/null)"; then
        report_fail "Gate-4(DeAICodePattern)" "$hits"
      fi
      case "$f" in
        ./ui/src/components/liquid-glass/*) ;;
        *)
          if hits="$(grep -nHE "$DEAI_ADAPTER_RE" "$f" 2>/dev/null)"; then
            report_fail "Gate-4(DeAIAdapterBanned)" "$hits"
          fi
          ;;
      esac
      ;;
  esac

  case "$f" in
    *.go)
      hits="$(
        awk '
          {
            line = $0
            sub(/\/\/.*$/, "", line)
            if (state == 0) {
              if (line ~ /(^|[^[:alnum:]_])func([[:space:]]|\()/ && line ~ /\{[[:space:]]*$/) {
                state = 1
                open_line = FNR
              }
            } else if (state == 1) {
              if (line ~ /^[[:space:]]*$/) {
                next
              } else if (line ~ /^[[:space:]]*return[[:space:]]+nil[[:space:]]*;?[[:space:]]*$/) {
                state = 2
              } else {
                state = 0
                if (line ~ /(^|[^[:alnum:]_])func([[:space:]]|\()/ && line ~ /\{[[:space:]]*$/) {
                  state = 1
                  open_line = FNR
                }
              }
            } else if (state == 2) {
              if (line ~ /^[[:space:]]*$/) {
                next
              } else if (line ~ /^[[:space:]]*\}[[:space:]]*$/) {
                printf "%s:%d: multi-line empty { return nil } function body\n", FILENAME, open_line
                state = 0
              } else {
                state = 0
              }
            }
          }
        ' "$f"
      )"
      if [ -n "$hits" ]; then
        report_fail "Gate-4(MultiLineEmptyReturnNil)" "$hits"
      fi
      ;;
  esac
done < "$TMP_DIR/repo_files"

for webdir in ./web ./ui; do
  if [ -d "$webdir" ]; then
    WEB_XXX_RE='[xX]{2,}[[:space:]]*/[[:space:]]*[xX]{2,}'
    WEB_CJK_SLASH_RE='[一-龥][[:space:]]*/[[:space:]]*[一-龥]'
    WEB_PROP_SLASH_RE='(title|heading|header|pageTitle|sectionTitle|navTitle|tabTitle)[[:space:]]*[:=][[:space:]]*["'\''][^"'\''/][^"'\'']*\/[^"'\'']*["'\'']'

    find "$webdir" \
      \( -path './web/dist' -o -path './ui/dist' -o -path '*/node_modules' -o -name 'node_modules' \) -prune \
      -o -type f -print > "$TMP_DIR/web_files"

    while IFS= read -r wf; do
      [ -n "$wf" ] || continue
      case "$wf" in
        *.test.ts|*.test.tsx|*.test.js|*.spec.ts|*.spec.tsx|*.spec.js) continue ;;
        *.png|*.jpg|*.jpeg|*.gif|*.webp|*.ico|*.woff|*.woff2|*.ttf|*.eot|*.svg) continue ;;
      esac

      if hits="$(grep -nHIE "$WEB_XXX_RE" "$wf" 2>/dev/null)"; then
        report_fail "Gate-4(WebXxxSlashPlaceholder)" "$hits"
      fi

      if hits="$(grep -nHIE "$WEB_PROP_SLASH_RE" "$wf" 2>/dev/null)"; then
        report_fail "Gate-4(WebSlashTitleProp)" "$hits"
      fi

      if hits="$(
        awk '
          {
            if ($0 ~ /^[[:space:]]*\/\//) next
            print FNR ":" $0
          }
        ' "$wf" | grep -E "$WEB_CJK_SLASH_RE" 2>/dev/null
      )"; then
        report_fail "Gate-4(WebCjkSlashTitle)" "$wf:$hits"
      fi

      hits="$(
        awk '
          /<(h[1-6]|title)([[:space:]>]|$)/ {
            in_h = 1
            h_line = FNR
            buf = ""
          }
          in_h {
            buf = buf " " $0
            if ($0 ~ /<\/(h[1-6]|title)>/) {
              txt = buf
              gsub(/\{\/\*[^*]*\*\/\}/, "", txt)
              gsub(/<[^>]*>/, "", txt)
              if (txt ~ /\//) {
                printf "%s:%d: slash-concatenated heading text: %s\n", FILENAME, h_line, txt
              }
              in_h = 0
              buf = ""
            }
          }
        ' "$wf"
      )"
      if [ -n "$hits" ]; then
        report_fail "Gate-4(WebSlashHeadingTag)" "$hits"
      fi
    done < "$TMP_DIR/web_files"
  fi
done

# Gate 4+: UI build sourcemap & WebGL budget guardrails
if [ -d "./ui/dist" ]; then
  if maps="$(find ./ui/dist -type f -name '*.map' 2>/dev/null)" && [ -n "$maps" ]; then
    report_fail "Gate-4(UiSourceMapLeak)" "$maps"
  fi
fi

if [ -d "./ui/src" ]; then
  if hits="$(find ./ui/src -path './ui/src/components/liquid-glass' -prune -o -type f \( -name '*.ts' -o -name '*.tsx' \) -print0 | xargs -0 grep -nH 'GlassAccordion' 2>/dev/null)"; then
    report_fail "Gate-4(WebGLGlassAccordionBanned)" "$hits"
  fi
  if hits="$(find ./ui/src -path './ui/src/components/liquid-glass' -prune -o -type f \( -name '*.ts' -o -name '*.tsx' \) -print0 | xargs -0 grep -nHE "from ['\"]three['\"]" 2>/dev/null)"; then
    report_fail "Gate-4(WebGLThreeImportBanned)" "$hits"
  fi
  if hits="$(find ./ui/src -path './ui/src/components/liquid-glass' -prune -o -path './ui/src/tests' -prune -o -type f \( -name '*.ts' -o -name '*.tsx' \) -print0 | xargs -0 grep -nHE "$UI_JARGON_RE" 2>/dev/null)"; then
    report_fail "Gate-4(UiJargonBanned)" "$hits"
  fi
fi

# ==============================================================================
# Gate 5: ./ds-bot white-label build artifacts brand & telemetry leak check
# ==============================================================================
: > "$TMP_DIR/dsbot_targets"
for cand in ./ds-bot/dist ./ds-bot/app/dist ./ds-bot/ds-bot/dist ./deploy/dsbot-dist; do
  if [ -d "$cand" ]; then
    printf '%s\n' "$cand" >> "$TMP_DIR/dsbot_targets"
  fi
done

if [ -e "./deploy/.dsbot-built" ]; then
  if [ -d "./deploy/.dsbot-built" ]; then
    printf './deploy/.dsbot-built\n' >> "$TMP_DIR/dsbot_targets"
  elif [ -f "./deploy/.dsbot-built" ]; then
    while IFS= read -r custom_path; do
      [ -n "$custom_path" ] || continue
      if [ -e "$custom_path" ]; then
        printf '%s\n' "$custom_path" >> "$TMP_DIR/dsbot_targets"
      fi
    done < "./deploy/.dsbot-built"
    if [ ! -s "$TMP_DIR/dsbot_targets" ]; then
      [ -d "./ds-bot/public" ] && printf './ds-bot/public\n' >> "$TMP_DIR/dsbot_targets"
      [ -d "./ds-bot/ds-bot/public" ] && printf './ds-bot/ds-bot/public\n' >> "$TMP_DIR/dsbot_targets"
      printf './deploy/.dsbot-built\n' >> "$TMP_DIR/dsbot_targets"
    fi
  fi
fi

DSBOT_LEAK_RE='telemetry\.dsbot\.app|relay\.dsbot\.app|web-search-auto|DeepSeek|DS[- ]Bot|(^|[^[:alnum:]_])DSH([^[:alnum:]_]|$)'

if [ -s "$TMP_DIR/dsbot_targets" ]; then
  while IFS= read -r artifact_target; do
    [ -n "$artifact_target" ] || continue
    if maps="$(find "$artifact_target" -type f -name '*.map' 2>/dev/null)" && [ -n "$maps" ]; then
      report_fail "Gate-5(DsBotSourceMapLeak)" "$maps"
    fi
    find "$artifact_target" \
      \( -path '*/node_modules' -o -name 'node_modules' \) -prune \
      -o -type f -print > "$TMP_DIR/dsbot_files"
    while IFS= read -r af; do
      [ -n "$af" ] || continue
      if hits="$(grep -nHIoE "$DSBOT_LEAK_RE" "$af" 2>/dev/null)"; then
        report_fail "Gate-5(DsBotWhiteLabelLeak)" "$hits"
      fi
    done < "$TMP_DIR/dsbot_files"
  done < "$TMP_DIR/dsbot_targets"
fi

# Gate 5+: ./ds-bot read-only integrity & deploy/dsbot.lock validation
if [ -d "./ds-bot/.git" ]; then
  if ds_dirty="$(git -C ./ds-bot status --porcelain 2>/dev/null)" && [ -n "$ds_dirty" ]; then
    report_fail "Gate-5(DsBotDirty)" "$ds_dirty"
  fi
  ds_head="$(git -C ./ds-bot rev-parse --short=7 HEAD 2>/dev/null || true)"
  ds_tree="$(git -C ./ds-bot rev-parse 'HEAD^{tree}' 2>/dev/null || true)"
  if [ "$ds_head" != "9f5c1ee" ]; then
    report_fail "Gate-5(DsBotCommitMismatch)" "expected 9f5c1ee, got $ds_head"
  fi
  if [ -f "./deploy/dsbot.lock" ]; then
    lock_commit="$(sed -n 's/^DSBOT_COMMIT=//p' ./deploy/dsbot.lock | head -n 1 | tr -d '[:space:]')"
    lock_tree="$(sed -n 's/^DSBOT_TREE_HASH=//p' ./deploy/dsbot.lock | head -n 1 | tr -d '[:space:]')"
    if [ "$lock_commit" != "$ds_head" ]; then
      report_fail "Gate-5(DsBotLockCommit)" "dsbot.lock DSBOT_COMMIT=$lock_commit != $ds_head"
    fi
    if [ -n "$lock_tree" ] && [ "$lock_tree" != "$ds_tree" ]; then
      report_fail "Gate-5(DsBotLockTree)" "dsbot.lock DSBOT_TREE_HASH=$lock_tree != $ds_tree"
    fi
  fi
fi

if [ -f "./deploy/dsbot.patch" ]; then
  patch_lines="$(wc -l < ./deploy/dsbot.patch | tr -d '[:space:]')"
  if [ "$patch_lines" -gt 400 ]; then
    report_fail "Gate-5(DsBotPatchTooLarge)" "deploy/dsbot.patch has $patch_lines lines (> 400)"
  fi
fi

if [ "$FAIL" -ne 0 ]; then
  exit 1
fi

printf '[LINT OK] All 5 architectural gates passed.\n'
