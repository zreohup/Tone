#!/bin/sh
set -eu

CA_CERT="${1:-${TONE_STATE_DIR:-/var/lib/tone}/tls/ca.crt}"

if [ ! -r "${CA_CERT}" ]; then
  echo "Usage: $0 [path/to/ca.crt]" >&2
  echo "Error: CA certificate not readable: ${CA_CERT}" >&2
  exit 1
fi

if command -v openssl >/dev/null 2>&1; then
  if ! openssl x509 -noout -in "${CA_CERT}" >/dev/null 2>&1; then
    echo "Error: invalid X.509 certificate: ${CA_CERT}" >&2
    exit 1
  fi
fi

run_priv() {
  if [ "$(id -u)" -eq 0 ]; then
    "$@"
  elif command -v sudo >/dev/null 2>&1; then
    sudo "$@"
  else
    echo "Error: root privileges or sudo required to install CA trust." >&2
    exit 1
  fi
}

OS_NAME="$(uname -s)"
case "${OS_NAME}" in
  Darwin)
    echo "Importing Tone Root CA into macOS System Keychain..."
    run_priv security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain "${CA_CERT}"
    echo "Tone Root CA trusted on macOS."
    ;;
  Linux)
    if command -v update-ca-certificates >/dev/null 2>&1; then
      echo "Importing Tone Root CA via update-ca-certificates..."
      run_priv install -m 0644 "${CA_CERT}" /usr/local/share/ca-certificates/tone-root-ca.crt
      run_priv update-ca-certificates
      echo "Tone Root CA trusted (Debian/Ubuntu)."
    elif command -v update-ca-trust >/dev/null 2>&1; then
      echo "Importing Tone Root CA via update-ca-trust..."
      run_priv install -m 0644 "${CA_CERT}" /etc/pki/ca-trust/source/anchors/tone-root-ca.crt
      run_priv update-ca-trust extract
      echo "Tone Root CA trusted (RHEL/Fedora)."
    else
      echo "Error: unsupported Linux distribution (neither update-ca-certificates nor update-ca-trust found)." >&2
      exit 1
    fi
    ;;
  *)
    echo "Error: unsupported OS: ${OS_NAME}" >&2
    exit 1
    ;;
esac
