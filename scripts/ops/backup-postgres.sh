#!/usr/bin/env bash
# Sigap — production PostgreSQL backup (AUDIT-701).
# Creates a timestamped pg_dump --format=custom dump, validates it,
# computes a SHA-256 checksum, and optionally uploads both files to an
# off-host S3-compatible bucket. Designed for systemd timer execution.
#
# Exit non-zero on any failure so the systemd unit/scheduler detects it.
#
# Required: DATABASE_URL
# Optional: PG_DUMP_BIN (explicit pg_dump binary; e.g. /usr/lib/postgresql/16/bin/pg_dump)
# Optional: PG_RESTORE_BIN (explicit pg_restore binary; defaults to pg_restore next to PG_DUMP_BIN)
# Optional: SIGAP_BACKUP_DIR (default ./backups relative to script, or /var/backups/sigap)
# Optional: SIGAP_BACKUP_S3_* (off-host upload; see BACKUP_RESTORE.md)
#   SIGAP_BACKUP_S3_ENDPOINT, SIGAP_BACKUP_BUCKET, SIGAP_BACKUP_ACCESS_KEY,
#   SIGAP_BACKUP_SECRET_KEY, SIGAP_BACKUP_S3_REGION
# Optional: SIGAP_BACKUP_RETENTION_DAYS (default 7; files older are deleted from local dir and, if S3, listed for manual review)
# Optional: SIGAP_BACKUP_AGE_RECIPIENT (age public recipient, age1...) or
#   SIGAP_BACKUP_AGE_RECIPIENT_FILE (file with one recipient per line).
#   Fase 3 slice 2: when set, the dump is age-encrypted client-side
#   BEFORE it is stored or uploaded, and only sigap-<stamp>.dump.age
#   (plus its checksum) remains. The private identity never lives on
#   the backup host — that asymmetry is why age, not a symmetric key
#   file next to the backups. Optional: SIGAP_BACKUP_AGE_BIN.
# Optional: SIGAP_BACKUP_REQUIRE_ENCRYPTION=1 — fail instead of writing
#   a plaintext dump when no age recipient is configured (production
#   posture once the recipient is installed; see BACKUP_RESTORE.md).
#
# Usage (Linux/VPS):
#   DATABASE_URL="postgresql://sigap:***@postgres:5432/sigap?sslmode=require" \
#   SIGAP_BACKUP_DIR=/var/backups/sigap ./scripts/ops/backup-postgres.sh
#
# For Windows dev verification: run under Git Bash or WSL.

set -euo pipefail

: "${DATABASE_URL:?DATABASE_URL is required (never log its value)}"

BACKUP_DIR="${SIGAP_BACKUP_DIR:-./backups/sigap}"
RETENTION_DAYS="${SIGAP_BACKUP_RETENTION_DAYS:-7}"
STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
DUMP_NAME="sigap-${STAMP}.dump"
DUMP_TMP="${BACKUP_DIR}/.${DUMP_NAME}.tmp"
DUMP_FINAL="${BACKUP_DIR}/${DUMP_NAME}"
CHECKSUM_FINAL="${DUMP_FINAL}.sha256"

# Fase 3 slice 2: client-side encryption decision, made before any
# dump exists. AGE_RECIPIENT_ARGS is empty only in the legacy
# plaintext mode, which is loud (and fatal under
# SIGAP_BACKUP_REQUIRE_ENCRYPTION=1) rather than silent.
AGE_BIN="${SIGAP_BACKUP_AGE_BIN:-age}"
AGE_RECIPIENT_ARGS=()
if [ -n "${SIGAP_BACKUP_AGE_RECIPIENT:-}" ]; then
  AGE_RECIPIENT_ARGS=(-r "${SIGAP_BACKUP_AGE_RECIPIENT}")
elif [ -n "${SIGAP_BACKUP_AGE_RECIPIENT_FILE:-}" ]; then
  if [ ! -r "${SIGAP_BACKUP_AGE_RECIPIENT_FILE}" ]; then
    printf 'backup: FAIL SIGAP_BACKUP_AGE_RECIPIENT_FILE is not readable: %s\n' "${SIGAP_BACKUP_AGE_RECIPIENT_FILE}" >&2
    exit 1
  fi
  AGE_RECIPIENT_ARGS=(-R "${SIGAP_BACKUP_AGE_RECIPIENT_FILE}")
fi
ENCRYPTED="false"
if [ "${#AGE_RECIPIENT_ARGS[@]}" -gt 0 ]; then
  if ! command -v "${AGE_BIN}" >/dev/null 2>&1; then
    printf 'backup: FAIL age recipient configured but age binary not found (%s); refusing to fall back to plaintext\n' "${AGE_BIN}" >&2
    exit 1
  fi
  ENCRYPTED="true"
  DUMP_NAME="${DUMP_NAME}.age"
  DUMP_FINAL="${BACKUP_DIR}/${DUMP_NAME}"
  CHECKSUM_FINAL="${DUMP_FINAL}.sha256"
elif [ "${SIGAP_BACKUP_REQUIRE_ENCRYPTION:-}" = "1" ]; then
  printf 'backup: FAIL SIGAP_BACKUP_REQUIRE_ENCRYPTION=1 but no SIGAP_BACKUP_AGE_RECIPIENT(_FILE) configured; refusing plaintext dump\n' >&2
  exit 1
fi

mkdir -p "${BACKUP_DIR}"

log() { printf '[%s] %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*"; }

pg_major() { "$1" --version 2>/dev/null | grep -oE '[0-9]+' | head -n 1; }

resolve_pg_tools() {
  if [ -n "${PG_DUMP_BIN:-}" ]; then
    if [ ! -x "${PG_DUMP_BIN}" ]; then
      log "backup: FAIL PG_DUMP_BIN is not executable: ${PG_DUMP_BIN}"
      exit 1
    fi
    PG_DUMP="${PG_DUMP_BIN}"
  else
    PG_DUMP=""
    for candidate in /usr/lib/postgresql/16/bin/pg_dump /usr/lib/postgresql/15/bin/pg_dump /usr/bin/pg_dump; do
      if [ -x "${candidate}" ]; then
        PG_DUMP="${candidate}"
        break
      fi
    done
    if [ -z "${PG_DUMP}" ]; then
      PG_DUMP="$(command -v pg_dump || true)"
    fi
    if [ -z "${PG_DUMP}" ]; then
      log "backup: FAIL pg_dump not found (set PG_DUMP_BIN)"
      exit 1
    fi
  fi

  if [ -n "${PG_RESTORE_BIN:-}" ]; then
    if [ ! -x "${PG_RESTORE_BIN}" ]; then
      log "backup: FAIL PG_RESTORE_BIN is not executable: ${PG_RESTORE_BIN}"
      exit 1
    fi
    PG_RESTORE="${PG_RESTORE_BIN}"
  else
    dump_dir="$(dirname "${PG_DUMP}")"
    if [ -x "${dump_dir}/pg_restore" ]; then
      PG_RESTORE="${dump_dir}/pg_restore"
    else
      PG_RESTORE="$(command -v pg_restore || true)"
    fi
    if [ -z "${PG_RESTORE}" ]; then
      log "backup: FAIL pg_restore not found (set PG_RESTORE_BIN)"
      exit 1
    fi
  fi

  dump_major="$(pg_major "${PG_DUMP}")"
  restore_major="$(pg_major "${PG_RESTORE}")"
  if [ -z "${dump_major}" ] || [ -z "${restore_major}" ]; then
    log "backup: FAIL unable to determine pg_dump/pg_restore version"
    exit 1
  fi
  if [ "${restore_major}" -lt "${dump_major}" ]; then
    log "backup: FAIL pg_restore major ${restore_major} is older than pg_dump major ${dump_major}"
    exit 1
  fi
  server_major=""
  psql_bin=""
  if [ -x "$(dirname "${PG_DUMP}")/psql" ]; then
    psql_bin="$(dirname "${PG_DUMP}")/psql"
  elif [ -n "${PG_DUMP_BIN:-}" ] && [ -x "$(dirname "${PG_DUMP_BIN}")/psql" ]; then
    psql_bin="$(dirname "${PG_DUMP_BIN}")/psql"
  elif command -v psql >/dev/null 2>&1; then
    psql_bin="$(command -v psql)"
  fi
  if [ -n "${psql_bin}" ]; then
    server_num="$("${psql_bin}" "${DATABASE_URL}" -tAX -c "SELECT current_setting('server_version_num');" 2>/dev/null || true)"
    server_num="$(printf '%s' "${server_num}" | tr -cd '0-9')"
    if [ -n "${server_num}" ]; then
      server_major="$(( server_num / 10000 ))"
    fi
  fi
  if [ -n "${server_major}" ] && [ "${dump_major}" -lt "${server_major}" ]; then
    log "backup: FAIL pg_dump major ${dump_major} is older than server major ${server_major} (tool=${PG_DUMP}; install a matching client or set PG_DUMP_BIN)"
    exit 1
  fi
  if [ -n "${server_major}" ]; then
    log "backup: tools pg_dump=${PG_DUMP} (major ${dump_major}) pg_restore=${PG_RESTORE} (major ${restore_major}) server_major=${server_major}"
  else
    log "backup: tools pg_dump=${PG_DUMP} (major ${dump_major}) pg_restore=${PG_RESTORE} (major ${restore_major})"
  fi
}

resolve_pg_tools

log "backup: starting (dir=${BACKUP_DIR}, retention=${RETENTION_DAYS}d, stamp=${STAMP}, encrypted=${ENCRYPTED})"
if [ "${ENCRYPTED}" != "true" ]; then
  log "backup: WARN no age recipient configured — writing PLAINTEXT dump (legacy mode; set SIGAP_BACKUP_AGE_RECIPIENT and SIGAP_BACKUP_REQUIRE_ENCRYPTION=1, see BACKUP_RESTORE.md)"
fi

start_ts="$(date +%s)"

# Atomic write: pg_dump to temp file, then rename. --format=custom enables pg_restore flex restore.
# Never log DATABASE_URL. PG_DUMP is resolved above; never silently use an incompatible client.
if ! "${PG_DUMP}" --format=custom --no-owner --no-acl --verbose --file="${DUMP_TMP}" "${DATABASE_URL}" 2>&1 | sed 's/postgresql:\/\/[^ ]*/postgresql:\/\/***REDACTED***/g'; then
  rm -f "${DUMP_TMP}"
  log "backup: FAIL pg_dump"
  exit 1
fi

# Validate: non-empty, pg_restore --list must succeed (proves custom-format integrity).
if [ ! -s "${DUMP_TMP}" ]; then
  rm -f "${DUMP_TMP}"
  log "backup: FAIL dump is empty"
  exit 1
fi

if ! "${PG_RESTORE}" --list "${DUMP_TMP}" >/dev/null 2>&1; then
  rm -f "${DUMP_TMP}"
  log "backup: FAIL pg_restore --list validation failed (tool=${PG_RESTORE})"
  exit 1
fi

if [ "${ENCRYPTED}" = "true" ]; then
  # Encrypt the validated plaintext dump, then remove the plaintext.
  # Validation above ran on the plaintext (pg_restore --list) because
  # the backup host holds no private identity and cannot decrypt —
  # by design. The age header check below proves the output is an age
  # file; restore drills prove the identity opens it.
  ENC_TMP="${BACKUP_DIR}/.${DUMP_NAME}.tmp"
  if ! "${AGE_BIN}" "${AGE_RECIPIENT_ARGS[@]}" -o "${ENC_TMP}" "${DUMP_TMP}"; then
    rm -f "${DUMP_TMP}" "${ENC_TMP}"
    log "backup: FAIL age encryption"
    exit 1
  fi
  if ! head -c 21 "${ENC_TMP}" | grep -q 'age-encryption.org'; then
    rm -f "${DUMP_TMP}" "${ENC_TMP}"
    log "backup: FAIL encrypted output is not an age file"
    exit 1
  fi
  rm -f "${DUMP_TMP}"
  mv -f "${ENC_TMP}" "${DUMP_FINAL}"
else
  mv -f "${DUMP_TMP}" "${DUMP_FINAL}"
fi

# SHA-256 checksum (hex lowercase, no path leak).
if command -v sha256sum >/dev/null 2>&1; then
  (cd "${BACKUP_DIR}" && sha256sum "${DUMP_NAME}" > "${DUMP_NAME}.sha256")
elif command -v shasum >/dev/null 2>&1; then
  (cd "${BACKUP_DIR}" && shasum -a 256 "${DUMP_NAME}" > "${DUMP_NAME}.sha256")
else
  log "backup: WARN no sha256sum/shasum found; checksum skipped"
fi

size_bytes="$(wc -c < "${DUMP_FINAL}" | tr -d ' ')"
end_ts="$(date +%s)"
duration="$(( end_ts - start_ts ))"
log "backup: created ${DUMP_FINAL} (${size_bytes} bytes, ${duration}s)"
if [ -f "${CHECKSUM_FINAL}" ]; then
  log "backup: checksum $(cat "${CHECKSUM_FINAL}")"
fi

# Off-host upload if S3 env is configured. Upload both dump and checksum. Requires aws cli or rclone/aws.
if [ -n "${SIGAP_BACKUP_BUCKET:-}" ] && [ -n "${SIGAP_BACKUP_ACCESS_KEY:-}" ] && [ -n "${SIGAP_BACKUP_SECRET_KEY:-}" ]; then
  endpoint="${SIGAP_BACKUP_S3_ENDPOINT:-}"
  region="${SIGAP_BACKUP_S3_REGION:-auto}"
  log "backup: uploading to s3 bucket=${SIGAP_BACKUP_BUCKET} endpoint=${endpoint:-aws} region=${region}"
  export AWS_ACCESS_KEY_ID="${SIGAP_BACKUP_ACCESS_KEY}"
  export AWS_SECRET_ACCESS_KEY="${SIGAP_BACKUP_SECRET_KEY}"
  # shellcheck disable=SC2034
  export AWS_DEFAULT_REGION="${region}"
  # Prefer aws cli v2 if available.
  # PYTHONNOUSERSITE avoids a broken user-site urllib3 shadowing the distro one.
  if command -v aws >/dev/null 2>&1; then
    aws_args=()
    if [ -n "${endpoint}" ]; then aws_args+=(--endpoint-url "${endpoint}"); fi
    aws_args+=(--region "${region}")
    if ! PYTHONNOUSERSITE=1 aws s3 cp "${DUMP_FINAL}" "s3://${SIGAP_BACKUP_BUCKET}/${DUMP_NAME}" "${aws_args[@]}"; then
      log "backup: FAIL aws s3 cp dump"
      exit 1
    fi
    if [ -f "${CHECKSUM_FINAL}" ]; then
      if ! PYTHONNOUSERSITE=1 aws s3 cp "${CHECKSUM_FINAL}" "s3://${SIGAP_BACKUP_BUCKET}/${DUMP_NAME}.sha256" "${aws_args[@]}"; then
        log "backup: FAIL aws s3 cp checksum"
        exit 1
      fi
    fi
    log "backup: uploaded to s3://${SIGAP_BACKUP_BUCKET}/${DUMP_NAME}"
  elif command -v rclone >/dev/null 2>&1; then
    # rclone requires a remote; use env-provided via RCLONE_CONFIG_* is out of scope here.
    log "backup: FAIL rclone path not configured (use aws cli)"
    exit 1
  else
    log "backup: FAIL SIGAP_BACKUP_BUCKET is set but neither 'aws' nor compatible uploader is available"
    exit 1
  fi
  # Unset to avoid leaking in ps aux / env dumps in logs below (still in shell, but not exported further).
  unset AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_DEFAULT_REGION
else
  if [ -n "${SIGAP_BACKUP_BUCKET:-}" ]; then
    log "backup: WARN SIGAP_BACKUP_BUCKET set but ACCESS_KEY/SECRET_KEY missing — skipping upload (local-only backup is NOT off-host; audit PARTIAL)"
  else
    log "backup: no S3 bucket configured — local-only backup (audit PARTIAL until off-host storage is configured; see BACKUP_RESTORE.md)"
  fi
fi

# Retention: delete local files older than RETENTION_DAYS, only inside BACKUP_DIR and only sigap-*.dump[.age] / their checksums. Legacy plaintext dumps expire under exactly the same rule — enabling encryption does not extend their life.
if [ "${RETENTION_DAYS}" -gt 0 ] 2>/dev/null; then
  # shellcheck disable=SC2016
  deleted="$(find "${BACKUP_DIR}" -maxdepth 1 -type f \( -name 'sigap-*.dump' -o -name 'sigap-*.dump.age' -o -name 'sigap-*.dump.sha256' -o -name 'sigap-*.dump.age.sha256' \) -mtime +"${RETENTION_DAYS}" -print -delete 2>/dev/null | wc -l | tr -d ' ')"
  if [ "${deleted}" != "0" ]; then
    log "backup: retention pruned ${deleted} file(s) older than ${RETENTION_DAYS}d"
  fi
fi

log "backup: done"
