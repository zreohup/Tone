#!/bin/sh
set -eu

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)"
VOX_STATE_DIR="${VOX_STATE_DIR:-/var/lib/vox}"

mkdir -p "${VOX_STATE_DIR}/secrets" "${VOX_STATE_DIR}/tls" "${VOX_STATE_DIR}/recordings"
chmod 0700 "${VOX_STATE_DIR}" "${VOX_STATE_DIR}/secrets"

if [ ! -f "${VOX_STATE_DIR}/secrets/pg_pass" ]; then
  umask 077
  od -An -tx1 -N24 /dev/urandom | tr -d ' \n' > "${VOX_STATE_DIR}/secrets/pg_pass"
fi

if [ ! -f "${VOX_STATE_DIR}/bootstrap.token" ]; then
  umask 077
  od -An -tx1 -N32 /dev/urandom | tr -d ' \n' > "${VOX_STATE_DIR}/bootstrap.token"
  chmod 0600 "${VOX_STATE_DIR}/bootstrap.token"
fi

echo "Bringing up dual-bridge airgap_core + lan_edge stack..."
docker compose -f "${SCRIPT_DIR}/compose.yaml" up -d --build
echo "Vox on-premise stack started. Bootstrap token written to ${VOX_STATE_DIR}/bootstrap.token (0600)."
