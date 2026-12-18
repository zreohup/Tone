#!/bin/sh
set -eu

SCRIPT_DIR="$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)"
ROOT_DIR="$(CDPATH='' cd -- "${SCRIPT_DIR}/../.." && pwd)"
TONE_STATE_DIR="${TONE_STATE_DIR:-/var/lib/tone}"
COMPOSE_FILE="${SCRIPT_DIR}/compose.yaml"

mkdir -p "${TONE_STATE_DIR}/secrets" "${TONE_STATE_DIR}/tls" "${TONE_STATE_DIR}/recordings"
chmod 0700 "${TONE_STATE_DIR}" "${TONE_STATE_DIR}/secrets"

gen_secret() {
  target="$1"
  bytes="$2"
  if [ ! -f "${target}" ]; then
    umask 077
    od -An -tx1 -N"${bytes}" /dev/urandom | tr -d ' \n' > "${target}"
    chmod 0600 "${target}"
  fi
}

gen_secret "${TONE_STATE_DIR}/secrets/pg_pass" 24
gen_secret "${TONE_STATE_DIR}/secrets/pg_migrator_pass" 24
gen_secret "${TONE_STATE_DIR}/secrets/pg_definer_pass" 24
gen_secret "${TONE_STATE_DIR}/secrets/pg_sys_pass" 24
gen_secret "${TONE_STATE_DIR}/secrets/pg_app_pass" 24
gen_secret "${TONE_STATE_DIR}/secrets/runner_secret" 32
gen_secret "${TONE_STATE_DIR}/secrets/sip_secret" 32
gen_secret "${TONE_STATE_DIR}/secrets/seal_secret" 32
gen_secret "${TONE_STATE_DIR}/bootstrap.token" 32

PG_MIGRATOR_PASS="$(cat "${TONE_STATE_DIR}/secrets/pg_migrator_pass")"
PG_DEFINER_PASS="$(cat "${TONE_STATE_DIR}/secrets/pg_definer_pass")"
PG_SYS_PASS="$(cat "${TONE_STATE_DIR}/secrets/pg_sys_pass")"
TONE_PG_APP_PASSWORD="$(cat "${TONE_STATE_DIR}/secrets/pg_app_pass")"
TONE_RUNNER_SECRET="$(cat "${TONE_STATE_DIR}/secrets/runner_secret")"
TONE_SIP_SECRET="$(cat "${TONE_STATE_DIR}/secrets/sip_secret")"
TONE_SEAL_KEY="$(cat "${TONE_STATE_DIR}/secrets/seal_secret")"
export TONE_STATE_DIR TONE_PG_APP_PASSWORD TONE_RUNNER_SECRET TONE_SIP_SECRET TONE_SEAL_KEY

hash_sha256_stdin() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 | awk '{print $1}'
  else
    openssl dgst -sha256 | awk '{print $NF}'
  fi
}

detect_lan_ipv4() {
  if command -v ip >/dev/null 2>&1; then
    lan_ip="$(ip -4 -o addr show scope global 2>/dev/null | awk '
      $2 !~ /^(lo|docker|br-|veth|cni|virbr|flannel|calico|kube)/ {
        split($4, parts, "/")
        ip = parts[1]
        if (ip ~ /^(10\.|192\.168\.|172\.(1[6-9]|2[0-9]|3[0-1])\.)/) {
          print ip
          exit
        }
      }
    ')"
    if [ -n "${lan_ip}" ]; then
      printf '%s\n' "${lan_ip}"
      return 0
    fi
    lan_ip="$(ip -4 -o addr show scope global 2>/dev/null | awk '
      $2 !~ /^(lo|docker|br-|veth|cni|virbr|flannel|calico|kube)/ {
        split($4, parts, "/")
        print parts[1]
        exit
      }
    ')"
    if [ -n "${lan_ip}" ]; then
      printf '%s\n' "${lan_ip}"
      return 0
    fi
    lan_ip="$(ip -4 route get 1.1.1.1 2>/dev/null | awk '{for(i=1;i<=NF;i++) if($i=="src"){print $(i+1); exit}}')"
    if [ -n "${lan_ip}" ]; then
      printf '%s\n' "${lan_ip}"
      return 0
    fi
  fi
  if command -v hostname >/dev/null 2>&1; then
    lan_ip="$(hostname -I 2>/dev/null | awk '{
      for (i = 1; i <= NF; i++) {
        if ($i ~ /^(10\.|192\.168\.|172\.(1[6-9]|2[0-9]|3[0-1])\.)/) {
          print $i
          exit
        }
      }
    }')"
    if [ -n "${lan_ip}" ]; then
      printf '%s\n' "${lan_ip}"
      return 0
    fi
  fi
  printf '127.0.0.1\n'
}

compute_hw_fingerprint() {
  raw_id=""
  for src_file in /sys/class/dmi/id/product_uuid /etc/machine-id /var/lib/dbus/machine-id; do
    if [ -r "${src_file}" ]; then
      raw_id="$(tr -d ' \r\n' < "${src_file}")"
      if [ -n "${raw_id}" ]; then
        break
      fi
    fi
  done
  if [ -z "${raw_id}" ]; then
    raw_id="$(hostname -f 2>/dev/null || hostname 2>/dev/null || echo tone-onprem)"
  fi
  printf '%s' "${raw_id}" | hash_sha256_stdin
}

TONE_HOST_DNS="${TONE_HOST_DNS:-$(hostname -s 2>/dev/null || echo tone-onprem)}"
TONE_HOST_IP="${TONE_HOST_IP:-$(detect_lan_ipv4)}"
if [ -z "${TONE_HOST_IP}" ]; then
  TONE_HOST_IP="127.0.0.1"
fi

if [ ! -f "${TONE_STATE_DIR}/tls/ca.crt" ] || [ ! -f "${TONE_STATE_DIR}/tls/ca.key" ]; then
  echo "Generating internal Root CA certificate..."
  umask 077
  openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 \
    -sha256 -days 3650 -nodes \
    -subj "/CN=Tone Internal Root CA" \
    -addext "basicConstraints=critical,CA:TRUE,pathlen:0" \
    -addext "keyUsage=critical,keyCertSign,cRLSign" \
    -keyout "${TONE_STATE_DIR}/tls/ca.key" \
    -out "${TONE_STATE_DIR}/tls/ca.crt" >/dev/null 2>&1
  chmod 0600 "${TONE_STATE_DIR}/tls/ca.key"
  chmod 0644 "${TONE_STATE_DIR}/tls/ca.crt"
fi

PREV_LEAF_PIN=""
NEED_LEAF_ISSUE=0
if [ ! -f "${TONE_STATE_DIR}/tls/server.crt" ] || [ ! -f "${TONE_STATE_DIR}/tls/server.key" ]; then
  NEED_LEAF_ISSUE=1
elif ! openssl x509 -checkend 2592000 -noout -in "${TONE_STATE_DIR}/tls/server.crt" >/dev/null 2>&1; then
  PREV_LEAF_PIN="$(openssl x509 -in "${TONE_STATE_DIR}/tls/server.crt" -outform DER | openssl dgst -sha256 | awk '{print $NF}')"
  echo "Existing server certificate expires within 30 days; renewing with dual-pin transition..."
  NEED_LEAF_ISSUE=1
fi

if [ "${NEED_LEAF_ISSUE}" -eq 1 ]; then
  echo "Generating TLS 1.3 IP-SAN certificate (825d) for ${TONE_HOST_DNS} (${TONE_HOST_IP})..."
  umask 077
  SAN_EXT="subjectAltName=DNS:tone.local,DNS:localhost,DNS:${TONE_HOST_DNS},IP:127.0.0.1"
  if [ "${TONE_HOST_IP}" != "127.0.0.1" ]; then
    SAN_EXT="${SAN_EXT},IP:${TONE_HOST_IP}"
  fi
  EXT_FILE="$(mktemp "${TONE_STATE_DIR}/tls/.ext.XXXXXX")"
  CSR_FILE="$(mktemp "${TONE_STATE_DIR}/tls/.csr.XXXXXX")"
  cat > "${EXT_FILE}" <<EOF
basicConstraints=CA:FALSE
keyUsage=critical,digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
${SAN_EXT}
EOF
  openssl req -new -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 \
    -nodes \
    -subj "/CN=${TONE_HOST_DNS}" \
    -keyout "${TONE_STATE_DIR}/tls/server.key" \
    -out "${CSR_FILE}" >/dev/null 2>&1
  openssl x509 -req -in "${CSR_FILE}" \
    -CA "${TONE_STATE_DIR}/tls/ca.crt" \
    -CAkey "${TONE_STATE_DIR}/tls/ca.key" \
    -CAcreateserial \
    -sha256 -days 825 \
    -extfile "${EXT_FILE}" \
    -out "${TONE_STATE_DIR}/tls/server.crt" >/dev/null 2>&1
  rm -f "${EXT_FILE}" "${CSR_FILE}"
  chmod 0600 "${TONE_STATE_DIR}/tls/server.key"
  chmod 0644 "${TONE_STATE_DIR}/tls/server.crt"
fi

LEAF_PIN="$(openssl x509 -in "${TONE_STATE_DIR}/tls/server.crt" -outform DER | openssl dgst -sha256 | awk '{print $NF}')"
CA_PIN="$(openssl x509 -in "${TONE_STATE_DIR}/tls/ca.crt" -outform DER | openssl dgst -sha256 | awk '{print $NF}')"
TONE_TLS_CERT_SHA256="${LEAF_PIN}"
export TONE_TLS_CERT_SHA256

ENV_FILE="${TONE_STATE_DIR}/tone.env"
umask 077
cat > "${ENV_FILE}" <<EOF
TONE_STATE_DIR=${TONE_STATE_DIR}
TONE_PG_APP_PASSWORD=${TONE_PG_APP_PASSWORD}
TONE_RUNNER_SECRET=${TONE_RUNNER_SECRET}
TONE_SIP_SECRET=${TONE_SIP_SECRET}
TONE_SEAL_KEY=${TONE_SEAL_KEY}
TONE_TLS_CERT_SHA256=${TONE_TLS_CERT_SHA256}
EOF
chmod 0600 "${ENV_FILE}"

if [ -n "${PREV_LEAF_PIN}" ] && [ "${PREV_LEAF_PIN}" != "${LEAF_PIN}" ] && [ "${PREV_LEAF_PIN}" != "${CA_PIN}" ]; then
  PIN_LIST="[\"${LEAF_PIN}\", \"${PREV_LEAF_PIN}\", \"${CA_PIN}\"]"
elif [ "${LEAF_PIN}" = "${CA_PIN}" ]; then
  PIN_LIST="[\"${LEAF_PIN}\"]"
else
  PIN_LIST="[\"${LEAF_PIN}\", \"${CA_PIN}\"]"
fi
cat > "${TONE_STATE_DIR}/endpoint.json" <<EOF
{
  "url": "https://${TONE_HOST_IP}:8443",
  "tenant_code": "local",
  "ca_sha256": "${LEAF_PIN}",
  "ca_sha256_pins": ${PIN_LIST}
}
EOF
chmod 0644 "${TONE_STATE_DIR}/endpoint.json"

echo "Starting PostgreSQL 17 for idempotent schema and four-role initialization..."
docker compose --env-file "${ENV_FILE}" -f "${COMPOSE_FILE}" up -d postgres

i=0
until docker compose -f "${COMPOSE_FILE}" exec -T postgres pg_isready -U postgres -d tone >/dev/null 2>&1; do
  i=$((i + 1))
  if [ "$i" -ge 30 ]; then
    echo "PostgreSQL failed to become ready within 60s" >&2
    exit 1
  fi
  sleep 2
done

echo "Ensuring tone_parts.schema_migrations and applying lexical migrations..."
docker compose -f "${COMPOSE_FILE}" exec -T postgres psql -v ON_ERROR_STOP=1 -U postgres -d tone <<'SQL'
DO $$
BEGIN
    IF NOT EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'tone_migrator') THEN
        CREATE ROLE tone_migrator NOLOGIN;
    END IF;
END
$$;
CREATE SCHEMA IF NOT EXISTS tone_parts AUTHORIZATION tone_migrator;
ALTER SCHEMA tone_parts OWNER TO tone_migrator;
CREATE TABLE IF NOT EXISTS tone_parts.schema_migrations (
    version    TEXT PRIMARY KEY,
    sha256     TEXT NOT NULL,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
ALTER TABLE tone_parts.schema_migrations OWNER TO tone_migrator;
SQL

for mig_file in "${ROOT_DIR}"/migrations/[0-9][0-9][0-9]_*.sql; do
  [ -f "${mig_file}" ] || continue
  mig_ver="$(basename -- "${mig_file}")"
  if command -v sha256sum >/dev/null 2>&1; then
    mig_sha="$(sha256sum "${mig_file}" | awk '{print $1}')"
  else
    mig_sha="$(shasum -a 256 "${mig_file}" | awk '{print $1}')"
  fi
  recorded_sha="$(docker compose -f "${COMPOSE_FILE}" exec -T postgres psql -U postgres -d tone -tAc \
    "SELECT sha256 FROM tone_parts.schema_migrations WHERE version = '${mig_ver}';")"
  if [ -n "${recorded_sha}" ]; then
    if [ "${recorded_sha}" != "${mig_sha}" ]; then
      echo "Migration ${mig_ver} SHA-256 mismatch (recorded=${recorded_sha}, actual=${mig_sha})" >&2
      exit 1
    fi
    continue
  fi
  echo "Applying migrations/${mig_ver}..."
  docker compose -f "${COMPOSE_FILE}" exec -T postgres psql -v ON_ERROR_STOP=1 -U postgres -d tone < "${mig_file}"
  docker compose -f "${COMPOSE_FILE}" exec -T postgres psql -v ON_ERROR_STOP=1 -U postgres -d tone \
    -c "INSERT INTO tone_parts.schema_migrations (version, sha256) VALUES ('${mig_ver}', '${mig_sha}');"
done

docker compose -f "${COMPOSE_FILE}" exec -T postgres psql -v ON_ERROR_STOP=1 -U postgres -d tone <<'SQL'
DO $$
BEGIN
    IF EXISTS (SELECT 1 FROM pg_catalog.pg_roles WHERE rolname = 'tone_migrator') THEN
        ALTER TABLE tone_parts.schema_migrations OWNER TO tone_migrator;
    END IF;
END
$$;
SQL

echo "Configuring PG17 four-role credentials..."
docker compose -f "${COMPOSE_FILE}" exec -T postgres psql -v ON_ERROR_STOP=1 \
  -v p_mig="${PG_MIGRATOR_PASS}" \
  -v p_def="${PG_DEFINER_PASS}" \
  -v p_sys="${PG_SYS_PASS}" \
  -v p_app="${TONE_PG_APP_PASSWORD}" \
  -U postgres -d tone <<'SQL'
ALTER ROLE tone_migrator WITH PASSWORD :'p_mig';
ALTER ROLE tone_definer WITH PASSWORD :'p_def';
ALTER ROLE tone_sys WITH PASSWORD :'p_sys';
ALTER ROLE tone_app WITH PASSWORD :'p_app';
SQL

echo "Bringing up dual-bridge airgap_core + lan_edge stack..."
docker compose --env-file "${ENV_FILE}" -f "${COMPOSE_FILE}" up -d --build

HW_FINGERPRINT="$(compute_hw_fingerprint)"
SETUP_CODE=""
if [ -r "${TONE_STATE_DIR}/bootstrap.token" ]; then
  SETUP_CODE="$(tr -d ' \r\n' < "${TONE_STATE_DIR}/bootstrap.token")"
fi

cat <<EOF
========================================================================
Tone 私有化节点已就绪
------------------------------------------------------------------------
管理控制台地址 : https://${TONE_HOST_IP}:8443
根证书下载地址 : https://${TONE_HOST_IP}:8443/api/v1/public/ca.crt
本机硬件指纹   : ${HW_FINGERPRINT}
服务端证书指纹 : ${LEAF_PIN}
根证书指纹     : ${CA_PIN}
桌面端配置文件 : ${TONE_STATE_DIR}/endpoint.json
EOF
if [ -n "${SETUP_CODE}" ]; then
  printf '首启一键激活   : https://%s:8443/#/bootstrap?setup_code=%s\n' "${TONE_HOST_IP}" "${SETUP_CODE}"
fi
echo "========================================================================"
