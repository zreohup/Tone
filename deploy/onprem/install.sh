#!/bin/sh
set -eu

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)"
ROOT_DIR="$(CDPATH='' cd -- "${SCRIPT_DIR}/../.." && pwd)"
VOX_STATE_DIR="${VOX_STATE_DIR:-/var/lib/vox}"
COMPOSE_FILE="${SCRIPT_DIR}/compose.yaml"

mkdir -p "${VOX_STATE_DIR}/secrets" "${VOX_STATE_DIR}/tls" "${VOX_STATE_DIR}/recordings"
chmod 0700 "${VOX_STATE_DIR}" "${VOX_STATE_DIR}/secrets"

gen_secret() {
  target="$1"
  bytes="$2"
  if [ ! -f "${target}" ]; then
    umask 077
    od -An -tx1 -N"${bytes}" /dev/urandom | tr -d ' \n' > "${target}"
    chmod 0600 "${target}"
  fi
}

gen_secret "${VOX_STATE_DIR}/secrets/pg_pass" 24
gen_secret "${VOX_STATE_DIR}/secrets/pg_migrator_pass" 24
gen_secret "${VOX_STATE_DIR}/secrets/pg_definer_pass" 24
gen_secret "${VOX_STATE_DIR}/secrets/pg_sys_pass" 24
gen_secret "${VOX_STATE_DIR}/secrets/pg_app_pass" 24
gen_secret "${VOX_STATE_DIR}/bootstrap.token" 32

PG_MIGRATOR_PASS="$(cat "${VOX_STATE_DIR}/secrets/pg_migrator_pass")"
PG_DEFINER_PASS="$(cat "${VOX_STATE_DIR}/secrets/pg_definer_pass")"
PG_SYS_PASS="$(cat "${VOX_STATE_DIR}/secrets/pg_sys_pass")"
VOX_PG_APP_PASSWORD="$(cat "${VOX_STATE_DIR}/secrets/pg_app_pass")"
export VOX_PG_APP_PASSWORD

if [ ! -f "${ROOT_DIR}/ui/dist/index.html" ] && command -v npm >/dev/null 2>&1; then
  echo "Building VITE_TARGET=web UI bundle..."
  VITE_TARGET=web npm --prefix "${ROOT_DIR}/ui" run build
  find "${ROOT_DIR}/ui/dist" -type f -name '*.map' -delete
fi

echo "Starting PostgreSQL 17 for idempotent schema and four-role initialization..."
docker compose -f "${COMPOSE_FILE}" up -d postgres

i=0
until docker compose -f "${COMPOSE_FILE}" exec -T postgres pg_isready -U postgres -d vox >/dev/null 2>&1; do
  i=$((i + 1))
  if [ "$i" -ge 30 ]; then
    echo "PostgreSQL failed to become ready within 60s" >&2
    exit 1
  fi
  sleep 2
done

has_init="$(docker compose -f "${COMPOSE_FILE}" exec -T postgres psql -U postgres -d vox -tAc "SELECT to_regclass('public.tenants') IS NOT NULL;")"
if [ "${has_init}" != "t" ]; then
  echo "Applying migrations/001_init.sql..."
  docker compose -f "${COMPOSE_FILE}" exec -T postgres psql -v ON_ERROR_STOP=1 -U postgres -d vox < "${ROOT_DIR}/migrations/001_init.sql"
fi

has_auth="$(docker compose -f "${COMPOSE_FILE}" exec -T postgres psql -U postgres -d vox -tAc "SELECT to_regclass('public.audits') IS NOT NULL;")"
if [ "${has_auth}" != "t" ]; then
  echo "Applying migrations/002_auth.sql..."
  docker compose -f "${COMPOSE_FILE}" exec -T postgres psql -v ON_ERROR_STOP=1 -U postgres -d vox < "${ROOT_DIR}/migrations/002_auth.sql"
fi

echo "Configuring PG17 four-role credentials..."
docker compose -f "${COMPOSE_FILE}" exec -T postgres psql -v ON_ERROR_STOP=1 \
  -v p_mig="${PG_MIGRATOR_PASS}" \
  -v p_def="${PG_DEFINER_PASS}" \
  -v p_sys="${PG_SYS_PASS}" \
  -v p_app="${VOX_PG_APP_PASSWORD}" \
  -U postgres -d vox <<'SQL'
ALTER ROLE vox_migrator WITH PASSWORD :'p_mig';
ALTER ROLE vox_definer WITH PASSWORD :'p_def';
ALTER ROLE vox_sys WITH PASSWORD :'p_sys';
ALTER ROLE vox_app WITH PASSWORD :'p_app';
SQL

echo "Bringing up dual-bridge airgap_core + lan_edge stack..."
docker compose -f "${COMPOSE_FILE}" up -d --build
echo "Vox on-premise stack started. Bootstrap token written to ${VOX_STATE_DIR}/bootstrap.token (0600)."
