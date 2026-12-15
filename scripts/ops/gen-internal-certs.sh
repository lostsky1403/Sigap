#!/bin/sh
# gen-internal-certs.sh — internal CA + per-service leaves for Fase 3 slice 6
# (docs/operations/internal-tls.md).
#
# Run BY THE OPERATOR ON THE HOST (VPS), never in CI and never with keys
# passing through chat/git. Creates:
#
#   <dir>/ca.crt                  internal CA (public; bundle old+new on rotation)
#   <dir>/ca.key                  CA private key, mode 0600 — keep OFFLINE if
#                                 possible; it is only needed to issue leaves
#   <dir>/api/{ca.crt,cert.pem,key.pem}       SAN api,localhost,127.0.0.1
#   <dir>/engine/{ca.crt,cert.pem,key.pem}    SAN rust-engine,localhost,127.0.0.1
#   <dir>/postgres/{ca.crt,cert.pem,key.pem}  SAN postgres,localhost,127.0.0.1
#   <dir>/web/ca.crt              CA only — web verifies the api, holds no key
#
# Each service directory is bind-mounted read-only into exactly one
# container by docker-compose.prod-tls.yml, so a compromised container
# cannot read another service's key. Leaves carry server+client EKU
# (api/engine act as both); postgres is server-only.
#
# Usage: sh scripts/ops/gen-internal-certs.sh /path/to/certs-dir
# Refuses to overwrite a non-empty directory: rotation generates a NEW
# directory and swaps mounts (see the ops doc), never edits in place.
set -eu

dir=${1:-}
if [ -z "$dir" ]; then
  echo "usage: $0 <certs-dir>" >&2
  exit 2
fi
if [ -e "$dir" ] && [ -n "$(ls -A "$dir" 2>/dev/null)" ]; then
  echo "FAIL: $dir exists and is not empty — refusing to overwrite certificates." >&2
  echo "Rotation: generate into a new directory and swap SIGAP_CERTS_DIR (docs/operations/internal-tls.md)." >&2
  exit 1
fi
command -v openssl >/dev/null || { echo "FAIL: openssl is required" >&2; exit 1; }

mkdir -p "$dir/api" "$dir/engine" "$dir/postgres" "$dir/web"
chmod 700 "$dir" "$dir/api" "$dir/engine" "$dir/postgres" "$dir/web"

# Internal CA: 5 years. Leaf rotation (yearly) does not need the CA key
# online between issuances; store ca.key with the age identity / password
# manager and delete the host copy if your threat model allows re-issuing
# from backup.
openssl req -x509 -newkey rsa:3072 -nodes \
  -keyout "$dir/ca.key" -out "$dir/ca.crt" -days 1825 \
  -subj "/CN=sigap-internal-ca" \
  -addext "basicConstraints=critical,CA:TRUE" \
  -addext "keyUsage=critical,keyCertSign,cRLSign" >/dev/null 2>&1
chmod 600 "$dir/ca.key"
chmod 644 "$dir/ca.crt"

issue() { # service-dir, cn, san-dns, eku
  svc=$1; cn=$2; san=$3; eku=$4
  openssl req -newkey rsa:2048 -nodes \
    -keyout "$dir/$svc/key.pem" -out "$dir/$svc/leaf.csr" \
    -subj "/CN=$cn" >/dev/null 2>&1
  ext=$(mktemp)
  {
    printf 'subjectAltName=DNS:%s,DNS:localhost,IP:127.0.0.1\n' "$san"
    printf 'extendedKeyUsage=%s\n' "$eku"
    printf 'basicConstraints=critical,CA:FALSE\n'
  } > "$ext"
  openssl x509 -req -in "$dir/$svc/leaf.csr" \
    -CA "$dir/ca.crt" -CAkey "$dir/ca.key" -CAcreateserial \
    -out "$dir/$svc/cert.pem" -days 365 -extfile "$ext" >/dev/null 2>&1
  rm -f "$ext" "$dir/$svc/leaf.csr"
  cp "$dir/ca.crt" "$dir/$svc/ca.crt"
  chmod 600 "$dir/$svc/key.pem"
  chmod 644 "$dir/$svc/cert.pem" "$dir/$svc/ca.crt"
}

issue api      api         api         serverAuth,clientAuth
issue engine   rust-engine rust-engine serverAuth,clientAuth
issue postgres postgres    postgres    serverAuth
cp "$dir/ca.crt" "$dir/web/ca.crt"
chmod 644 "$dir/web/ca.crt"
rm -f "$dir/ca.srl"

echo "Internal CA + leaves written to $dir"
echo "Next: point SIGAP_CERTS_DIR at this directory, add docker-compose.prod-tls.yml"
echo "to the compose invocation, and follow docs/operations/internal-tls.md."
echo "Postgres runs as uid 70 in its container: if it cannot read its key, run"
echo "  sudo chown 70:70 $dir/postgres/key.pem && sudo chmod 600 $dir/postgres/key.pem"
echo "Keep $dir/ca.key offline (password manager / age identity location)."
