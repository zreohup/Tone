#!/bin/sh
set -eu

MODEL_ID="${1:-Qwen4-35B-A3B}"
PORT="${STRATA_PORT:-8000}"

if ! command -v strata >/dev/null 2>&1; then
  echo "strata binary not found (install Niko1221/Strata >= v0.2.26)" >&2
  exit 1
fi

echo "Launching Strata local inference for ${MODEL_ID} on lan:${PORT}..."
exec strata launch \
  --model "${MODEL_ID}" \
  --access lan \
  --port "${PORT}"
