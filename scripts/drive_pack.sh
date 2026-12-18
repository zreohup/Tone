#!/bin/sh
set -eu

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)"
ROOT_DIR="$(CDPATH='' cd -- "$SCRIPT_DIR/.." && pwd)"
cd "$ROOT_DIR"

OUT_DIR="${1:-$ROOT_DIR/.cache/drive-sync}"
mkdir -p "$OUT_DIR/bundles" "$OUT_DIR/readable" "$OUT_DIR/inbox-from-gemini"

HEAD_SHA="$(git rev-parse --short=7 HEAD)"
HEAD_FULL="$(git rev-parse HEAD)"
BRANCH_NAME="$(git rev-parse --abbrev-ref HEAD)"
EXPORT_TS="$(date -u '+%Y-%m-%dT%H:%M:%SZ')"

rm -f "$OUT_DIR/bundles/"*.bundle "$OUT_DIR/bundles/"*.tar.gz "$OUT_DIR/readable/"*.txt

git bundle create "$OUT_DIR/bundles/tone-${HEAD_SHA}.bundle" --all
git archive --format=tar.gz -o "$OUT_DIR/bundles/tone-${HEAD_SHA}-src.tar.gz" HEAD

python3 - "$ROOT_DIR" "$OUT_DIR" "$HEAD_SHA" "$HEAD_FULL" "$BRANCH_NAME" "$EXPORT_TS" << 'PY'
import hashlib
import os
import subprocess
import sys

root_dir, out_dir, head_sha, head_full, branch_name, export_ts = sys.argv[1:7]

raw = subprocess.check_output(["git", "-C", root_dir, "ls-files", "-z"])
files = sorted(p.decode("utf-8") for p in raw.split(b"\x00") if p)

BINARY_EXTS = {
    ".png", ".jpg", ".jpeg", ".gif", ".webp", ".ico", ".icns",
    ".woff", ".woff2", ".ttf", ".eot", ".otf",
    ".wav", ".pcm", ".mp3", ".ogg", ".pdf", ".zip", ".gz", ".tar",
}

def bucket_for(path: str) -> str:
    if "/" not in path or path.startswith("specs/") or path.startswith("docs/"):
        return "01-root-and-specs.txt"
    if path.startswith("ui/src/tests/"):
        return "04-ui-tests.txt"
    if path.startswith("ui/src/pages/admin/") or path.startswith("ui/src/ops/") or path.startswith("ui/src/guide/") or path.startswith("ui/src/vault/") or path.startswith("ui/src/rtc/") or path.startswith("ui/src/dsbot-bridge/"):
        return "03-ui-admin-and-ops.txt"
    if path.startswith("ui/"):
        return "02-ui-core-and-auth.txt"
    if path.startswith("cmd/") or path.startswith("migrations/") or path.startswith("deploy/") or path.startswith("packs/") or path.startswith("scripts/"):
        return "05-cmd-migrations-deploy-packs.txt"
    if path.startswith("internal/api/") or path.startswith("internal/auth/") or path.startswith("internal/store/") or path.startswith("internal/tenant/") or path.startswith("internal/seed/"):
        return "06-internal-api-auth-store.txt"
    if path.startswith("internal/speech/") or path.startswith("internal/audio/") or path.startswith("internal/sip/") or path.startswith("internal/llm/") or path.startswith("internal/trunk/"):
        return "07-internal-speech-audio-sip-llm.txt"
    return "08-internal-mcp-outbox-kb-seal.txt"

volumes = {}
index_lines = [
    f"Tone (tone) Repository File Manifest",
    f"Branch: {branch_name}",
    f"Base-Commit: {head_sha} ({head_full})",
    f"Exported-At: {export_ts}",
    f"Total-Tracked-Files: {len(files)}",
    "",
    "Format: <volume> | <bytes> | <sha256_12> | <path>",
    "",
]

for rel in files:
    abs_p = os.path.join(root_dir, rel)
    data = open(abs_p, "rb").read()
    digest = hashlib.sha256(data).hexdigest()[:12]
    vol = bucket_for(rel)
    index_lines.append(f"{vol} | {len(data):>8d} | {digest} | {rel}")

    ext = os.path.splitext(rel)[1].lower()
    is_bin = ext in BINARY_EXTS or (b"\x00" in data[:4096])
    buf = volumes.setdefault(vol, [
        f"# Tone Source Volume: {vol}",
        f"# Base-Commit: {head_sha} ({head_full}) | Exported-At: {export_ts}",
        "",
    ])
    buf.append(f"================================================================================")
    buf.append(f"=== FILE: {rel} (bytes={len(data)}, sha256={digest}) ===")
    buf.append(f"================================================================================")
    if is_bin:
        buf.append(f"[BINARY ASSET OMITTED IN TEXT VOLUME; AVAILABLE IN bundles/tone-{head_sha}-src.tar.gz]")
    else:
        text = data.decode("utf-8", errors="replace")
        if rel == "go.sum" and len(text.splitlines()) > 120:
            lines = text.splitlines()
            buf.append("\n".join(lines[:60]))
            buf.append(f"... [{len(lines) - 60} additional go.sum checksum lines in bundles/tone-{head_sha}-src.tar.gz] ...")
        else:
            buf.append(text.rstrip("\n"))
    buf.append("")

with open(os.path.join(out_dir, "01-FILE-INDEX.txt"), "w", encoding="utf-8") as fh:
    fh.write("\n".join(index_lines) + "\n")

for vol_name, lines in sorted(volumes.items()):
    with open(os.path.join(out_dir, "readable", vol_name), "w", encoding="utf-8") as fh:
        fh.write("\n".join(lines) + "\n")

readme = f"""# Tone (tone) Google Drive <-> Local Git Collaboration Workspace

- **Active Branch**: `{branch_name}`
- **Base Commit**: `{head_sha}` (`{head_full}`)
- **Exported At (UTC)**: `{export_ts}`
- **Tracked Files**: `{len(files)}` (excludes `.env`, private keys, `node_modules`, build caches, and read-only `ds-bot` tree)

## 1. Directory Layout in `Tone-Repo-Sync`

1. `00-AGENT-README.md` — Collaboration protocol and base commit anchor.
2. `01-FILE-INDEX.txt` — Complete list of all {len(files)} tracked files, byte sizes, SHA-256 prefixes, and volume mapping.
3. `readable/` — 8 plain-text UTF-8 source volumes covering the entire repository for instant `drive:read_file_content` and `fullText contains` search in Gemini App:
   - `01-root-and-specs.txt`: Root docs (`GEMINI.md`, `SPEC.md`, `COUNCIL.md`, `AUDIT.md`, `HANDOFF.md`) + all `specs/*.md`
   - `02-ui-core-and-auth.txt`: `ui/` config, `App.tsx`, `components/`, `lib/`, `pages/auth/`, `pages/desk/`
   - `03-ui-admin-and-ops.txt`: `ui/src/pages/admin/`, `ops/`, `guide/`, `vault/`, `rtc/`, `dsbot-bridge/`
   - `04-ui-tests.txt`: `ui/src/tests/` frontend Vitest suite
   - `05-cmd-migrations-deploy-packs.txt`: `cmd/toned`, `cmd/toneapp`, `migrations/`, `deploy/`, `packs/`, `scripts/`
   - `06-internal-api-auth-store.txt`: `internal/api`, `internal/auth`, `internal/store`, `internal/tenant`, `internal/seed`
   - `07-internal-speech-audio-sip-llm.txt`: `internal/speech`, `internal/audio`, `internal/sip`, `internal/llm`, `internal/trunk`
   - `08-internal-mcp-outbox-kb-seal.txt`: `internal/mcp`, `internal/outbox`, `internal/kb`, `internal/seal`
4. `bundles/` — Full Git repository bundle and clean source tarball for sandbox execution:
   - `tone-{head_sha}.bundle`: Cloneable full Git history (`git clone tone-{head_sha}.bundle tone`)
   - `tone-{head_sha}-src.tar.gz`: Clean `git archive` snapshot of `HEAD`
5. `inbox-from-gemini/` — Write-back dropbox for Gemini App agents.

## 2. Protocol for Gemini App Agents (Read & Write Rules)

- **Reading Code**:
  - If you have sandbox/VM execution (`drive:download_file_content`), download `bundles/tone-{head_sha}.bundle` and run `git clone tone-{head_sha}.bundle tone` to inspect, build, test, and generate patches with full Git history.
  - If you only have Google Drive text reading (`drive:search_files` + `drive:read_file_content`), read `01-FILE-INDEX.txt` first to locate which volume in `readable/` holds the target file, then read that volume.
- **Writing Changes Back (Zero-Conflict Rule)**:
  - **NEVER** overwrite `readable/` or `bundles/` directly; the local Mac Git repository is the single source of truth.
  - Save all code edits into `inbox-from-gemini/` using `drive:create_file` (`mime_type: "text/plain"`), named `<YYYYMMDD-HHMM>-{head_sha}-<topic>.patch` (standard `git diff` / `git format-patch` against Base-Commit `{head_sha}`).
  - Include a header comment at the top of the patch or companion `.md` note stating `Base-Commit: {head_sha}` and the summary of modified files.

## 3. Protocol for Local Mac (`git` Merge & Refresh)

- **Applying a patch from `inbox-from-gemini/` with 3-way Git merge** (safe even when local Mac has newer commits!):
  ```bash
  git apply --3way --check /path/to/downloaded.patch
  git apply --3way /path/to/downloaded.patch
  ./scripts/lint.sh
  ```
- **Refreshing sync artifacts after local Mac commits**:
  ```bash
  ./scripts/drive_pack.sh
  ```
"""

with open(os.path.join(out_dir, "00-AGENT-README.md"), "w", encoding="utf-8") as fh:
    fh.write(readme)
PY

ls -lh "$OUT_DIR" "$OUT_DIR/bundles" "$OUT_DIR/readable"
