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
gen_secret "${VOX_STATE_DIR}/secrets/runner_secret" 32
gen_secret "${VOX_STATE_DIR}/secrets/sip_secret" 32
gen_secret "${VOX_STATE_DIR}/secrets/seal_secret" 32
gen_secret "${VOX_STATE_DIR}/bootstrap.token" 32

PG_MIGRATOR_PASS="$(cat "${VOX_STATE_DIR}/secrets/pg_migrator_pass")"
PG_DEFINER_PASS="$(cat "${VOX_STATE_DIR}/secrets/pg_definer_pass")"
PG_SYS_PASS="$(cat "${VOX_STATE_DIR}/secrets/pg_sys_pass")"
VOX_PG_APP_PASSWORD="$(cat "${VOX_STATE_DIR}/secrets/pg_app_pass")"
VOX_RUNNER_SECRET="$(cat "${VOX_STATE_DIR}/secrets/runner_secret")"
VOX_SIP_SECRET="$(cat "${VOX_STATE_DIR}/secrets/sip_secret")"
VOX_SEAL_SECRET="$(cat "${VOX_STATE_DIR}/secrets/seal_secret")"
export VOX_STATE_DIR VOX_PG_APP_PASSWORD VOX_RUNNER_SECRET VOX_SIP_SECRET VOX_SEAL_SECRET

VOX_HOST_DNS="${VOX_HOST_DNS:-$(hostname -s 2>/dev/null || echo vox-onprem)}"
VOX_HOST_IP="${VOX_HOST_IP:-$(hostname -I 2>/dev/null | awk '{print $1}' || true)}"
if [ -z "${VOX_HOST_IP}" ]; then
  VOX_HOST_IP="127.0.0.1"
fi

if [ ! -f "${VOX_STATE_DIR}/tls/server.crt" ] || [ ! -f "${VOX_STATE_DIR}/tls/server.key" ]; then
  echo "Generating TLS 1.3 self-signed certificate for ${VOX_HOST_DNS} (${VOX_HOST_IP})..."
  umask 077
  SAN_EXT="subjectAltName=DNS:localhost,DNS:${VOX_HOST_DNS},IP:127.0.0.1"
  if [ "${VOX_HOST_IP}" != "127.0.0.1" ]; then
    SAN_EXT="${SAN_EXT},IP:${VOX_HOST_IP}"
  fi
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 \
    -sha256 -days 3650 -nodes \
    -subj "/CN=${VOX_HOST_DNS}" \
    -addext "${SAN_EXT}" \
    -keyout "${VOX_STATE_DIR}/tls/server.key" \
    -out "${VOX_STATE_DIR}/tls/server.crt" >/dev/null 2>&1
  chmod 0600 "${VOX_STATE_DIR}/tls/server.key"
  chmod 0644 "${VOX_STATE_DIR}/tls/server.crt"
fi

CA_PIN="$(openssl x509 -in "${VOX_STATE_DIR}/tls/server.crt" -outform DER | openssl dgst -sha256 | awk '{print $NF}')"
cat > "${VOX_STATE_DIR}/endpoint.json" <<EOF
{
  "url": "https://${VOX_HOST_IP}:8443",
  "tenant_code": "local",
  "ca_sha256": "${CA_PIN}",
  "ca_sha256_pins": ["${CA_PIN}"]
}
EOF
chmod 0644 "${VOX_STATE_DIR}/endpoint.json"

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

echo "Ensuring vox_parts.schema_migrations and applying lexical migrations..."
docker compose -f "${COMPOSE_FILE}" exec -T postgres psql -v ON_ERROR_STOP=1 -U postgres -d vox <<'SQL'
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'vox_migrator') THEN
        CREATE ROLE vox_migrator NOLOGIN;
    END IF;
END
$$;
CREATE SCHEMA IF NOT EXISTS vox_parts AUTHORIZATION vox_migrator;
ALTER SCHEMA vox_parts OWNER TO vox_migrator;
CREATE TABLE IF NOT EXISTS vox_parts.schema_migrations (
    version    TEXT PRIMARY KEY,
    sha256     TEXT NOT NULL,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
ALTER TABLE vox_parts.schema_migrations OWNER TO vox_migrator;
SQL

for mig_file in "${ROOT_DIR}"/migrations/[0-9][0-9][0-9]_*.sql; do
  [ -f "${mig_file}" ] || continue
  mig_ver="$(basename -- "${mig_file}")"
  if command -v sha256sum >/dev/null 2>&1; then
    mig_sha="$(sha256sum "${mig_file}" | awk '{print $1}')"
  else
    mig_sha="$(shasum -a 256 "${mig_file}" | awk '{print $1}')"
  fi
  recorded_sha="$(docker compose -f "${COMPOSE_FILE}" exec -T postgres psql -U postgres -d vox -tAc \
    "SELECT sha256 FROM vox_parts.schema_migrations WHERE version = '${mig_ver}';")"
  if [ -n "${recorded_sha}" ]; then
    if [ "${recorded_sha}" != "${mig_sha}" ]; then
      echo "Migration ${mig_ver} SHA-256 mismatch (recorded=${recorded_sha}, actual=${mig_sha})" >&2
      exit 1
    fi
    continue
  fi
  echo "Applying migrations/${mig_ver}..."
  docker compose -f "${COMPOSE_FILE}" exec -T postgres psql -v ON_ERROR_STOP=1 -U postgres -d vox < "${mig_file}"
  docker compose -f "${COMPOSE_FILE}" exec -T postgres psql -v ON_ERROR_STOP=1 -U postgres -d vox \
    -c "INSERT INTO vox_parts.schema_migrations (version, sha256) VALUES ('${mig_ver}', '${mig_sha}');"
done

docker compose -f "${COMPOSE_FILE}" exec -T postgres psql -v ON_ERROR_STOP=1 -U postgres -d vox <<'SQL'
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'vox_migrator') THEN
        ALTER TABLE vox_parts.schema_migrations OWNER TO vox_migrator;
    END IF;
END
$$;
SQL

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
echo "Vox on-premise stack started. Bootstrap token: ${VOX_STATE_DIR}/bootstrap.token (0600), P0 endpoint config: ${VOX_STATE_DIR}/endpoint.json."
