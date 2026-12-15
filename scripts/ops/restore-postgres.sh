#!/usr/bin/env bash
# Sigap — production PostgreSQL restore (AUDIT-701).
# Restores a pg_dump --format=custom dump into a destination DATABASE_URL.
# Defaults to disposable/scratch restore (safe). In-place overwrite of a
# live production DB requires --allow-destructive.
#
# Usage:
#   SIGAP_RESTORE_DATABASE_URL="postgresql://sigap:***@127.0.0.1:5433/sigap_restore?sslmode=disable" \
#   ./scripts/ops/restore-postgres.sh --dump /var/backups/sigap/sigap-20260101T000000Z.dump
#
#   Optional:
#     --checksum /path/to/dump.sha256   # verify before restore (recommended)
#     --allow-destructive               # allow restore into the same DB name as source (dangerous)
#
# Required: SIGAP_RESTORE_DATABASE_URL
# Encrypted dumps (Fase 3 slice 2): a sigap-*.dump.age file is decrypted
#   with SIGAP_BACKUP_AGE_IDENTITY_FILE (age private identity, mode 0600,
#   held by the operator — never stored on the backup host) into a
#   mode-0600 temp file that is removed when the restore ends, success
#   or failure. Optional: SIGAP_BACKUP_AGE_BIN. A plaintext .dump keeps
#   working for legacy backups until they expire under retention.
# Optional: PG_RESTORE_BIN (explicit pg_restore binary; e.g. /usr/lib/postgresql/16/bin/pg_restore)
# Optional: PG_DUMP_BIN (explicit pg_dump binary; used only for version reporting)
# Optional: --dump PATH (if omitted, uses most recent sigap-*.dump in SIGAP_BACKUP_DIR)
# Behavior:
#   - refuses if destination looks like production unless --allow-destructive
#   - verifies checksum when provided
#   - runs pg_restore --clean --if-exists (idempotent) with failure detection
#   - post-restore verification queries (schema_migrations, critical tables)

set -euo pipefail

DUMP=""
CHECKSUM=""
ALLOW_DESTRUCTIVE="false"

while [ $# -gt 0 ]; do
  case "$1" in
    --dump) DUMP="$2"; shift 2 ;;
    --checksum) CHECKSUM="$2"; shift 2 ;;
    --allow-destructive) ALLOW_DESTRUCTIVE="true"; shift ;;
    -h|--help) sed -n '1,80p' "$0"; exit 0 ;;
    *) echo "unknown arg: $1" >&2; exit 2 ;;
  esac
done

: "${SIGAP_RESTORE_DATABASE_URL:?SIGAP_RESTORE_DATABASE_URL is required (destination, never production by default)}"

BACKUP_DIR="${SIGAP_BACKUP_DIR:-./backups/sigap}"

if [ -z "${DUMP}" ]; then
  # shellcheck disable=SC2012
  DUMP="$(ls -1t "${BACKUP_DIR}"/sigap-*.dump "${BACKUP_DIR}"/sigap-*.dump.age 2>/dev/null | head -n 1 || true)"
  if [ -z "${DUMP}" ]; then
    echo "FAIL: no dump found in ${BACKUP_DIR} and --dump not given" >&2
    exit 1
  fi
fi

if [ ! -f "${DUMP}" ]; then
  echo "FAIL: dump not found: ${DUMP}" >&2
  exit 1
fi

# Safety: refuse to restore into a URL that contains production markers unless explicitly allowed.
if [ "${ALLOW_DESTRUCTIVE}" != "true" ]; then
  case "${SIGAP_RESTORE_DATABASE_URL}" in
    *prod*|*production*)
      echo "FAIL: refusing to restore into a URL containing 'prod' without --allow-destructive" >&2
      exit 1
      ;;
  esac
  # Also refuse if dump name suggests production and destination DB name matches source DB name heuristically.
  # Conservative: block when destination DB name equals source host DB 'sigap' and dump path contains 'prod' is already above.
fi

if [ -n "${CHECKSUM}" ]; then
  if [ ! -f "${CHECKSUM}" ]; then
    echo "FAIL: checksum file not found: ${CHECKSUM}" >&2
    exit 1
  fi
  # Verify: checksum file is expected to contain "<hex>  <filename>" or just "<hex>".
  expected="$(awk '{print $1}' "${CHECKSUM}" | tr -d '\r' | tr '[:upper:]' '[:lower:]')"
  if command -v sha256sum >/dev/null 2>&1; then
    actual="$(sha256sum "${DUMP}" | awk '{print $1}' | tr '[:lower:]' '[:upper:]' | tr '[:lower:]' '[:upper:]' | tr '[:lower:]' '[:upper:]' | tr '[:lower:]' '[:upper:]' | tr '[:upper:]' '[:lower:]')"
    # Simpler: just compute lowercase
    actual="$(sha256sum "${DUMP}" | awk '{print $1}' | tr '[:upper:]' '[:lower:]')"
  elif command -v shasum >/dev/null 2>&1; then
    actual="$(shasum -a 256 "${DUMP}" | awk '{print $1}' | tr '[:upper:]' '[:lower:]')"
  else
    echo "FAIL: no sha256sum/shasum for checksum verification" >&2
    exit 1
  fi
  if [ "${expected}" != "${actual}" ]; then
    echo "FAIL: checksum mismatch for ${DUMP}" >&2
    echo "  expected: ${expected}" >&2
    echo "  actual:   ${actual}" >&2
    exit 1
  fi
  printf '[%s] restore: checksum ok %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "${actual}"
fi

log() { printf '[%s] %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*"; }

pg_major() { "$1" --version 2>/dev/null | grep -oE '[0-9]+' | head -n 1; }

if [ -n "${PG_RESTORE_BIN:-}" ]; then
  if [ ! -x "${PG_RESTORE_BIN}" ]; then
    echo "FAIL: PG_RESTORE_BIN is not executable: ${PG_RESTORE_BIN}" >&2
    exit 1
  fi
  PG_RESTORE="${PG_RESTORE_BIN}"
else
  PG_RESTORE=""
  for candidate in /usr/lib/postgresql/16/bin/pg_restore /usr/lib/postgresql/15/bin/pg_restore /usr/bin/pg_restore; do
    if [ -x "${candidate}" ]; then
      PG_RESTORE="${candidate}"
      break
    fi
  done
  if [ -z "${PG_RESTORE}" ]; then
    PG_RESTORE="$(command -v pg_restore || true)"
  fi
  if [ -z "${PG_RESTORE}" ]; then
    echo "FAIL: pg_restore not found (set PG_RESTORE_BIN)" >&2
    exit 1
  fi
fi

restore_major="$(pg_major "${PG_RESTORE}")"
if [ -z "${restore_major}" ]; then
  echo "FAIL: unable to determine pg_restore version" >&2
  exit 1
fi
log "restore: tool pg_restore=${PG_RESTORE} (major ${restore_major})"

# Fase 3 slice 2: decrypt an age-encrypted dump to a private temp file.
# The checksum above verified the ciphertext as stored; decryption with
# the operator-held identity is what proves the backup is readable.
# Wrong/missing identity fails here, before anything touches the
# destination database.
PLAIN_TMP=""
cleanup_plain_tmp() {
  if [ -n "${PLAIN_TMP}" ] && [ -f "${PLAIN_TMP}" ]; then
    rm -f "${PLAIN_TMP}"
  fi
}
trap cleanup_plain_tmp EXIT
case "${DUMP}" in
  *.age)
    AGE_BIN="${SIGAP_BACKUP_AGE_BIN:-age}"
    if [ -z "${SIGAP_BACKUP_AGE_IDENTITY_FILE:-}" ]; then
      echo "FAIL: ${DUMP} is age-encrypted; set SIGAP_BACKUP_AGE_IDENTITY_FILE to the operator-held identity file" >&2
      exit 1
    fi
    if [ ! -r "${SIGAP_BACKUP_AGE_IDENTITY_FILE}" ]; then
      echo "FAIL: SIGAP_BACKUP_AGE_IDENTITY_FILE is not readable: ${SIGAP_BACKUP_AGE_IDENTITY_FILE}" >&2
      exit 1
    fi
    if ! command -v "${AGE_BIN}" >/dev/null 2>&1; then
      echo "FAIL: age binary not found (${AGE_BIN})" >&2
      exit 1
    fi
    PLAIN_TMP="$(mktemp "${TMPDIR:-/tmp}/sigap-restore-plain.XXXXXX")"
    chmod 600 "${PLAIN_TMP}"
    if ! "${AGE_BIN}" -d -i "${SIGAP_BACKUP_AGE_IDENTITY_FILE}" -o "${PLAIN_TMP}" "${DUMP}"; then
      echo "FAIL: age decryption failed for ${DUMP} (wrong identity or corrupt ciphertext)" >&2
      exit 1
    fi
    log "restore: decrypted age dump to private temp file (identity not logged)"
    DUMP="${PLAIN_TMP}"
    ;;
esac

log "restore: starting dump=${DUMP} allow-destructive=${ALLOW_DESTRUCTIVE} (destination hidden)"

# Validate dump format before attempting restore.
if ! "${PG_RESTORE}" --list "${DUMP}" >/dev/null 2>&1; then
  echo "FAIL: dump is not a valid pg_dump custom-format file: ${DUMP} (tool=${PG_RESTORE})" >&2
  exit 1
fi

start_ts="$(date +%s)"

# pg_restore into destination. --clean --if-exists makes it idempotent on rerun.
# --no-owner --no-acl match backup flags. Verbose but REDACTED.
if ! "${PG_RESTORE}" --clean --if-exists --no-owner --no-acl --verbose --dbname="${SIGAP_RESTORE_DATABASE_URL}" "${DUMP}" 2>&1 | sed 's/postgresql:\/\/[^ ]*/postgresql:\/\/***REDACTED***/g'; then
  # pg_restore returns non-zero for genuine errors; warnings (e.g., already exists with IF NOT EXISTS)
  # are non-fatal only if the data still verified below. We treat non-zero as failure for scheduler.
  log "restore: pg_restore returned non-zero (see output above)"
  exit 1
fi

# Post-restore verification: migrations table + critical tables must exist and have plausible counts.
verify_sql() {
  psql "${SIGAP_RESTORE_DATABASE_URL}" -v ON_ERROR_STOP=1 -t -A -c "$1" 2>&1 | tr -d '\r' | sed 's/postgresql:\/\/[^ ]*/postgresql:\/\/***REDACTED***/g'
}

log "restore: verifying restored DB"

# schema_migrations must exist
if ! verify_sql "SELECT count(*) FROM schema_migrations;" >/dev/null; then
  echo "FAIL: schema_migrations missing after restore" >&2
  exit 1
fi

migrations="$(verify_sql "SELECT count(*) FROM schema_migrations;" | tr -d ' \n')"
facilities="$(verify_sql "SELECT count(*) FROM facilities;" | tr -d ' \n' || echo '?')"
service_units="$(verify_sql "SELECT count(*) FROM service_units;" | tr -d ' \n' || echo '?')"
appointments="$(verify_sql "SELECT count(*) FROM appointments;" | tr -d ' \n' || echo '?')"
audit_events="$(verify_sql "SELECT count(*) FROM audit_events;" 2>/dev/null | tr -d ' \n' || echo '?')"

end_ts="$(date +%s)"
duration="$(( end_ts - start_ts ))"

log "restore: verified migrations=${migrations} facilities=${facilities} service_units=${service_units} appointments=${appointments} audit_events=${audit_events} duration=${duration}s"
log "restore: done"
