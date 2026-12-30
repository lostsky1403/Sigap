#!/bin/sh
# check-migration-inventory.sh — fail-closed migration inventory guard with four explicit branch contexts.
#
# Contexts (the ONLY supported interpretations; any other shape fails closed):
#   A  historical design release  — design/ui-ux-overhaul, anchor d7705f09, 0006 hardening + 0011
#   B  ordinary hotfix/other      — no migration change relative to origin/main,
#                                  except an added migration in the declared
#                                  hotfix set (EXPECTED_HOTFIX below). The
#                                  regional set is NOT an ordinary-branch
#                                  allowance: contexts C/D require it exactly.
#   C  regional development       — feat/sigap-selfhosted-auth, baseline 4813de64, exactly 0012-0014 added
#   D  future dedicated release   — release/sigap-regional-v1, baseline 4813de64, exactly 0012-0014 added
#   E  explicit stacked child     — PR #98 child of C: parent validated against the
#                                  canonical baseline, child must change zero migrations.
#                                  Active ONLY on a real pull_request event whose
#                                  base/head/repository match the declared contract.
#
# A feature branch is NEVER a release branch: forcing context D on the regional
# development branch, or overriding the release branch name to it, is a violation.
# No branch, tag, file or ref is modified by this script.
#
# Usage:
#   sh scripts/ops/check-migration-inventory.sh [--branch NAME] [--baseline SHA] [--context A|B|C|D|E]
# Exit: 0 pass | 1 inventory/context violation | 2 fail-closed (missing prerequisite / bad config)

set -u
fail() { printf 'MIGRATION-GUARD FAIL: %s\n' "$1"; exit 1; }
stop() { printf 'MIGRATION-GUARD STOP (fail-closed): %s\n' "$1"; exit 2; }
ok()   { printf 'ok: %s\n' "$1"; }

HIST_ANCHOR=d7705f09
HIST_RELEASE_BRANCH=design/ui-ux-overhaul
REGIONAL_BASE=4813de64fcbac89ae9ce419f003a9120177c6867
REGIONAL_DEV_BRANCH=feat/sigap-selfhosted-auth
REGIONAL_RELEASE_BRANCH=release/sigap-regional-v1
# Context E is bound to EXACTLY this stacked child and its parent. These are
# constants, not environment-supplied declarations: an arbitrary base/head in
# the environment can never select the stacked exemption.
STACKED_CHILD_BRANCH=feat/sigap-identity-deactivation
STACKED_BASE_BRANCH=feat/sigap-selfhosted-auth
EXPECTED_REPOSITORY=lostsky1403/Sigap
MIG_DIR=packages/db/migrations
EXPECTED_REGIONAL="packages/db/migrations/0012_service_day_wib.sql packages/db/migrations/0013_organizations.sql packages/db/migrations/0014_patient_account.sql"
EXPECTED_SHA256="0012_service_day_wib.sql:618154620aa57c9b044b2a19423ff24358ec050bd1a8d7a220076e7646157663 0013_organizations.sql:6bf14b56079e4a252bc366e57977b1b3daed5399dbd68c34371479a660c4d5b1 0014_patient_account.sql:001e7784b420649732970f963df2f24eca388b0e5d64cc83fd505ed925e21624"

# Declared hotfix migrations: the ONLY migrations an ordinary branch (context B)
# may add relative to origin/main. This set is separate from the regional set
# above — the regional batch (0012-0014) stays the exact set for contexts C/D
# and must not be repurposed as an ordinary-branch allowance. 0015 is the
# queue-counter atomicity fix; 0016 is the facilities geo/demo columns for
# data honesty (Fase 1); 0017 codifies the RBAC role->permission grants that
# were previously only in the dev-only seed (a fresh production database had
# zero grants and every admin route 403'd). 0018 codifies the user/org
# permission keys (P-11): without it the organization directory 403'd for
# everyone in production, including super_admin, because the org keys
# lived only in the dev-only regional seed. 0019 codifies the
# practitioner.read / practitioner.manage keys (P-12): without it the
# practitioner catalog routes would 403 for every actor for the same
# reason — the RBAC resolver joins the permissions table, and a key with
# no row can never be granted. Neither is part of the regional release.
# 0020 is the booking consent ledger (P-18, finding #4 L5.1): one new
# table, no permission keys, no grant changes — it only needs the
# inventory entry so an ordinary branch may carry it. 0021 is the
# user-disable evidence column (app_users.disabled_at, offboarding
# petugas): one nullable column plus a bounded backfill, no permission
# keys, no grant changes. 0022 is audit chain v2 (Fase 1): seq/hash_version/
# label columns, genesis row, append-only triggers, mutating FKs dropped;
# no permission keys, no grant changes. 0023 is the Fase 2 node seal:
# one append-only audit_checkpoints table for signed chain-head
# checkpoints; no permission keys, no grant changes, no audit action.
# 0024 is Fase 3 slice 1 field-level encryption: ciphertext + blind
# index columns on patients/appointments/patient_consents, plaintext
# nullable for the operator backfill transition, uniqueness moved to
# blind indexes; no permission keys, no grant changes, no audit action.
# 0025 is Fase 3 slice 2: medical_records patient_phone sealed + blind
# index, notification_outbox contact hash keyed (kid column, NULL =
# legacy plain SHA-256); no permission keys, no grant changes, no
# audit action. 0026 is Fase 3 slice 3 patient identity unification:
# nullable patient_id FK to patients(id) on appointments /
# medical_records / patient_consents (NULL = unproven, never guessed;
# backfill links exact-one blind-index matches only); no permission
# keys, no grant changes, no audit action. 0027 is Fase 3 slices 4+5:
# external_identifiers (sealed NIK/IHS mapping, created empty, no
# write path, NIK not collected) plus consent text_hash/grantee/
# expires_at (legacy rows keep NULL hash/expiry, grantee backfilled
# from the appointment facility); no permission keys, no grant
# changes, no audit action. 0028 is the Fase 4 SATUSEHAT wiring:
# patient.identifier.manage + satusehat.sync.read keys (super_admin +
# facility_admin) and the satusehat_encounter_sync outbox, empty until
# the flag is turned on for a configured facility.
EXPECTED_HOTFIX="packages/db/migrations/0015_queue_ticket_service_date_unique.sql packages/db/migrations/0016_facilities_geo_demo.sql packages/db/migrations/0017_rbac_role_permissions.sql packages/db/migrations/0018_user_org_permissions.sql packages/db/migrations/0019_practitioner_permissions.sql packages/db/migrations/0020_patient_consents.sql packages/db/migrations/0021_user_disabled_at.sql packages/db/migrations/0022_audit_chain_v2.sql packages/db/migrations/0023_audit_checkpoints.sql packages/db/migrations/0024_field_encryption.sql packages/db/migrations/0025_medical_records_encryption.sql packages/db/migrations/0026_patient_identity.sql packages/db/migrations/0027_external_identifiers_consent.sql packages/db/migrations/0028_satusehat_sync.sql"
EXPECTED_HOTFIX_SHA256="0015_queue_ticket_service_date_unique.sql:926e98e136ec0aa86168637576379d84371b77a7dd53b22636cea31fd3558dad 0016_facilities_geo_demo.sql:ccf4dab5587512f482e2e1f10f531a9fb2f210384a9dc7994c30824a282c3206 0017_rbac_role_permissions.sql:a8da97bf87cc2a5449dfa8fadd67ab84b76bbf392e5cc8c4bb2afeb2c8832ce7 0018_user_org_permissions.sql:65423ed282c60e4ee05e58d53460df71df772bc0881e70f7e112a7551a433ee4 0019_practitioner_permissions.sql:7e9cbcdeb6e87673401da8acfa06e14db013cf11ce534186e4ac5d367d7c47fa 0020_patient_consents.sql:1233c5a0a34b7334467bed69a76f48a97b60bc891ca11e3af021ff73f85cd388 0021_user_disabled_at.sql:2796e3591ab405646e9e47d69949afa97da1c27adbd85aa88fd13b87b47a4 0022_audit_chain_v2.sql:442b877794ed3516cf9b9b67f335a138c32bf63dfcbe270116064bcccf7edc1c 0023_audit_checkpoints.sql:956d9ea74c3117a66e5672bde4dd1af52eaeb7dd1e35f215fcd70acc4b6ee1f4 0024_field_encryption.sql:471ba6aea0ea14a1179f49daaf130105b4b0efd8c90418f5773dae3ebda620b4 0025_medical_records_encryption.sql:9017d075e4287ecf728594834a025b4c30d1df010292a800513a33fc8800fc76 0026_patient_identity.sql:22a86210fc7e801c59b94c9fe3c6bc4c19fe0f437cafc62c0db006c8469190a6 0027_external_identifiers_consent.sql:308d6cc84bf8cfa4aea4d7753b1d0fe8996eeb186bf95718559a4397e4c3cfb3 0028_satusehat_sync.sql:7481db49bc963763e71f6801d56dd04b8a96893c45f275e3df076925289b6027"

branch='' baseline='' context=''
while [ $# -gt 0 ]; do
  case "$1" in
    --branch)   branch=${2:-}; shift 2 ;;
    --baseline) baseline=${2:-}; shift 2 ;;
    --context)  context=${2:-}; shift 2 ;;
    *) stop "unknown argument: $1" ;;
  esac
done

git rev-parse --is-inside-work-tree >/dev/null 2>&1 || stop 'not inside a git work tree'
[ -d "$MIG_DIR" ] || stop "$MIG_DIR is missing"
[ -f docs/operations/DEPLOYMENT_RUNBOOK.md ] || stop 'deployment runbook is missing'

if [ -z "$branch" ]; then
  branch=${GITHUB_HEAD_REF:-${GITHUB_REF_NAME:-$(git rev-parse --abbrev-ref HEAD 2>/dev/null || echo '')}}
fi
[ -n "$branch" ] || stop 'cannot determine branch context'

# An override that renames the development branch into a release branch is forbidden.
override=${SIGAP_RELEASE_BRANCH:-}
if [ -n "$override" ] && { [ "$override" = "$REGIONAL_DEV_BRANCH" ] || [ "$override" = 'main' ]; }; then
  fail "unauthorized branch-name override: '$override' cannot be declared a release branch"
fi

if [ -z "$context" ]; then
  if [ "$branch" = "$HIST_RELEASE_BRANCH" ] || [ "$branch" = "$override" ] && [ -n "$override" ]; then context=A
  elif [ "$branch" = "$REGIONAL_DEV_BRANCH" ]; then context=C
  elif [ "$branch" = "$REGIONAL_RELEASE_BRANCH" ]; then context=D
  else context=B
  fi
fi

# Never allow the feature branch to be relabelled as the release branch.
if [ "$branch" = "$REGIONAL_DEV_BRANCH" ] && [ "$context" = 'D' ]; then
  fail "context D (release) cannot be applied to the development branch '$REGIONAL_DEV_BRANCH'"
fi
# --- Context E helpers: stacked child of the verified regional dev branch ---
# Verify the checksums of the declared 0012-0014 at an arbitrary git ref, not
# just in the working tree, so inherited content is validated at the parent.
check_regional_checksums_at() {
  ref=$1
  for pair in $EXPECTED_SHA256; do
    file=${pair%%:*}; want=${pair#*:}
    actual=$(git show "$ref:$MIG_DIR/$file" 2>/dev/null | sha256sum | awk '{print $1}')
    [ -n "$actual" ] || fail "E: declared migration missing at $ref: $file"
    [ "$actual" = "$want" ] || fail "E: checksum drift at $ref for $file: $actual"
  done
  ok "E: declared 0012-0014 checksums match at $ref"
}

validate_stacked_context() {
  # All identity inputs are constants checked against the GitHub event; an
  # arbitrary environment-supplied base/head can never select this exemption.
  [ "${GITHUB_EVENT_NAME:-}" = "pull_request" ] || stop "E: requires pull_request event"
  [ "${GITHUB_BASE_REF:-}" = "$STACKED_BASE_BRANCH" ] || stop "E: base ref must be $STACKED_BASE_BRANCH"
  [ "${GITHUB_HEAD_REF:-}" = "$STACKED_CHILD_BRANCH" ] || stop "E: head ref must be $STACKED_CHILD_BRANCH"
  [ "${GITHUB_REPOSITORY:-}" = "$EXPECTED_REPOSITORY" ] || stop "E: repository must be $EXPECTED_REPOSITORY"
  # HEAD must be the PR merge commit: exactly two parents, parent = base tip,
  # second parent = head tip, and the base must be an ancestor of the head.
  np=$(git rev-list --parents -n 1 HEAD | awk '{print NF-1}')
  [ "$np" -eq 2 ] || stop "E: HEAD must be a PR merge commit with 2 parents (got $np)"
  parent=$(git rev-parse --verify --quiet "HEAD^1^{commit}") || stop "E: parent commit (HEAD^1) unavailable"
  child=$(git rev-parse --verify --quiet "HEAD^2^{commit}") || stop "E: child commit (HEAD^2) unavailable"
  git merge-base --is-ancestor "$parent" "$child" || fail "E: verified parent is not an ancestor of the child"
  # Cross-check the merge parents against the fetched branch refs when present.
  if git rev-parse --verify --quiet "origin/$STACKED_BASE_BRANCH^{commit}" >/dev/null 2>&1; then
    [ "$(git rev-parse "origin/$STACKED_BASE_BRANCH")" = "$parent" ] \
      || fail "E: merge parent does not match origin/$STACKED_BASE_BRANCH"
  fi
  if git rev-parse --verify --quiet "origin/$STACKED_CHILD_BRANCH^{commit}" >/dev/null 2>&1; then
    [ "$(git rev-parse "origin/$STACKED_CHILD_BRANCH")" = "$child" ] \
      || fail "E: merge second parent does not match origin/$STACKED_CHILD_BRANCH"
  fi
  ok "E: PR event/base/head/repository and merge ancestry verified"
}

validate_stacked_parent() {
  # The parent must carry EXACTLY the authorized regional migration set
  # relative to the canonical baseline, with unchanged applied history.
  p_ns=$(git diff --name-status "$base".."$parent" -- "$MIG_DIR")
  p_added=$(printf '%s\n' "$p_ns" | awk '$1=="A"{print $2}' | sort)
  p_destroyed=$(printf '%s\n' "$p_ns" | awk '$1=="D"||$1~/^R/{print $0}')
  p_modified=$(printf '%s\n' "$p_ns" | awk '$1=="M"{print $2}')
  [ -z "$p_destroyed" ] || fail "E: parent deletes/renames an applied migration: $(printf '%s' "$p_destroyed" | tr '\n' ' ')"
  [ -z "$p_modified" ] || fail "E: parent modifies an applied migration: $(printf '%s' "$p_modified" | tr '\n' ' ')"
  [ "$(printf '%s' "$p_added" | tr '\n' ' ' | sed 's/ $//')" = "$EXPECTED_REGIONAL" ] \
    || fail "E: parent inventory mismatch (got: $(printf '%s' "$p_added" | tr '\n' ' '))"
  reg=$base
  reg_ns=$(git diff --name-status "$reg".."$parent" -- "$MIG_DIR")
  reg_added=$(printf '%s\n' "$reg_ns" | awk '$1=="A"{print $2}' | sort)
  [ "$(printf '%s' "$reg_added" | tr '\n' ' ' | sed 's/ $//')" = "$EXPECTED_REGIONAL" ] \
    || fail "E: parent inventory vs canonical regional baseline mismatch"
  check_regional_checksums_at "$parent"
  ok "E: parent carries exactly declared 0012-0014 vs $base"
}

validate_stacked_child() {
  # The child must change ZERO migrations relative to the verified parent.
  c_ns=$(git diff --name-status "$parent".."$child" -- "$MIG_DIR")
  [ -z "$c_ns" ] || fail "E: child changes migrations vs parent: $(printf '%s' "$c_ns" | tr '\n' ' ')"
  # Also verify the actual tree content the run will use (defence in depth).
  c_work=$(git diff --name-status "$parent"..HEAD -- "$MIG_DIR")
  [ -z "$c_work" ] || fail "E: checkout tree changes migrations vs parent"
  check_regional_checksums_at "$child"
  check_forward_order
  ok "E: child changes zero migrations vs verified parent"
}

case "$context" in
  A|B|C|D|E) ;;
  *) stop "unknown context '$context'" ;;
esac

# Each context is bound to its branch; a mismatched context is a violation, never a pass.
case "$context" in
  A) [ "$branch" = "$HIST_RELEASE_BRANCH" ] || [ -n "$override" ] \
       || fail "A: historical release context requires '$HIST_RELEASE_BRANCH' (got '$branch')" ;;
  B) case "$branch" in
       "$HIST_RELEASE_BRANCH"|"$REGIONAL_DEV_BRANCH"|"$REGIONAL_RELEASE_BRANCH")
         fail "B: ordinary-branch context cannot be used on '$branch'" ;;
     esac ;;
  C) [ "$branch" = "$REGIONAL_DEV_BRANCH" ] \
       || fail "C: development context requires '$REGIONAL_DEV_BRANCH' (got '$branch')" ;;
  D) [ "$branch" = "$REGIONAL_RELEASE_BRANCH" ] \
       || fail "D: release context requires '$REGIONAL_RELEASE_BRANCH' (got '$branch')" ;;
   E) [ "$branch" = "$STACKED_CHILD_BRANCH" ] \
        || fail "E: stacked-child context requires '$STACKED_CHILD_BRANCH' (got '$branch')" ;;
esac

case "$context" in
  A) base=$HIST_ANCHOR ;;
  B) base=origin/main ;;
  C|D|E) base=${baseline:-$REGIONAL_BASE} ;;
esac

git rev-parse --verify --quiet "$base^{commit}" >/dev/null 2>&1 || stop "baseline '$base' is not available in this checkout — fetch full history"
git rev-parse --verify --quiet HEAD^{commit} >/dev/null 2>&1 || stop 'HEAD is not a commit'

name_status=$(git diff --name-status "$base"..HEAD -- "$MIG_DIR")
added=$(printf '%s\n' "$name_status" | awk '$1=="A"{print $2}' | sort)
destroyed=$(printf '%s\n' "$name_status" | awk '$1=="D"||$1~/^R/{print $0}')
modified=$(printf '%s\n' "$name_status" | awk '$1=="M"{print $2}')

check_forward_order() {
  versions=$(find "$MIG_DIR" -maxdepth 1 -type f -name '[0-9][0-9][0-9][0-9]_*.sql' -printf '%f\n' 2>/dev/null \
    | sed 's/^\([0-9]*\).*/\1/' | sort -n)
  [ -n "$versions" ] || fail 'no ordered migrations found'
  expected=1
  for v in $versions; do
    [ "$v" -eq "$expected" ] || fail "incorrect migration order/version: expected $expected, found $v"
    expected=$((expected + 1))
  done
  ok "forward-only migration versions 1..$((expected - 1))"
}

check_regional_checksums() {
  for pair in $EXPECTED_SHA256; do
    file=${pair%%:*}; want=${pair#*:}
    actual=$(sha256sum "$MIG_DIR/$file" 2>/dev/null | awk '{print $1}')
    [ -n "$actual" ] || fail "declared migration missing or unreadable: $file"
    [ "$actual" = "$want" ] || fail "checksum mismatch for $file: $actual"
  done
  ok 'declared 0012-0014 SHA-256 checksums match'
}

check_hotfix_checksums() {
  # Verify the SHA-256 of every added file that is in the declared hotfix set.
  # Runs in the main shell (for loop, no pipeline) so fail() exits the script.
  for f in $added; do
    case " $EXPECTED_HOTFIX " in
      *" $f "*) ;;
      *) continue ;;
    esac
    file=${f##*/}
    want=
    for pair in $EXPECTED_HOTFIX_SHA256; do
      [ "${pair%%:*}" = "$file" ] && want=${pair#*:}
    done
    [ -n "$want" ] || fail "declared hotfix migration has no recorded checksum: $file"
    actual=$(sha256sum "$MIG_DIR/$file" 2>/dev/null | awk '{print $1}')
    [ -n "$actual" ] || fail "declared hotfix migration missing or unreadable: $file"
    [ "$actual" = "$want" ] || fail "checksum mismatch for $file: $actual"
  done
  ok 'declared hotfix SHA-256 checksums match'
}

check_never_applied_changed() {
  applied=$(git diff --name-only "$base"..HEAD -- "$MIG_DIR/0001_init.sql" "$MIG_DIR/0002_medical_records.sql" \
    "$MIG_DIR/0003_identity_rbac.sql" "$MIG_DIR/0004_audit_events.sql" "$MIG_DIR/0005_appointments.sql" \
    "$MIG_DIR/0006_notifications.sql" "$MIG_DIR/0007_checkin_constraints.sql" "$MIG_DIR/0008_identity_subject.sql" \
    "$MIG_DIR/0009_user_roles_lifecycle.sql" "$MIG_DIR/0010_demo_notes_column.sql" \
    "$MIG_DIR/0011_notification_outbox_phone_constraints.sql")
  [ -z "$applied" ] || fail "applied migrations 0001-0011 changed: $(printf '%s' "$applied" | tr '\n' ' ')"
  ok 'applied migrations 0001-0011 unchanged'
}

case "$context" in
  A)
    if [ -z "$(git rev-parse --verify --quiet "$HIST_ANCHOR^{commit}" 2>/dev/null)" ]; then stop 'historical anchor d7705f09 unavailable'; fi
    want="packages/db/migrations/0006_notifications.sql packages/db/migrations/0011_notification_outbox_phone_constraints.sql"
    got=$(printf '%s\n' "$name_status" | sort | awk '{print $2}' | tr '\n' ' ' | sed 's/ $//')
    [ "$got" = "$want" ] || fail "A: historical release inventory differs from declared set (got: $got)"
    grep -q "$HIST_ANCHOR" docs/operations/DEPLOYMENT_RUNBOOK.md \
      && grep -qi 'non-empty by design' docs/operations/DEPLOYMENT_RUNBOOK.md \
      || fail 'A: runbook does not classify the non-empty historical diff'
    check_forward_order
    ok "A: historical design-release contract preserved (anchor $HIST_ANCHOR)"
    ;;
  B)
    [ -z "$destroyed" ] || fail "B: branch deletes/renames an applied migration: $(printf '%s' "$destroyed" | tr '\n' ' ')"
    [ -z "$modified" ] || fail "B: branch modifies an applied migration: $(printf '%s' "$modified" | tr '\n' ' ')"
    # An ordinary branch may add ONLY a migration in the declared hotfix set;
    # anything else is undeclared. The check collects the undeclared additions
    # (printing only, so the piped loop is safe) and fails on them below.
    undeclared=$(printf '%s\n' "$added" | while IFS= read -r f; do
      [ -n "$f" ] || continue
      case " $EXPECTED_HOTFIX " in
        *" $f "*) ;;
        *) printf '%s\n' "$f" ;;
      esac
    done)
    [ -z "$undeclared" ] || fail "B: undeclared migration added on an ordinary branch: $(printf '%s' "$undeclared" | tr '\n' ' ')"
    check_hotfix_checksums
    check_forward_order
    ok 'B: ordinary branch ships no undeclared migration change'
    ;;
  C)
    [ -z "$destroyed" ] || fail "C: branch deletes/renames an applied migration: $(printf '%s' "$destroyed" | tr '\n' ' ')"
    [ -z "$modified" ] || fail "C: branch modifies an applied migration: $(printf '%s' "$modified" | tr '\n' ' ')"
    [ "$(printf '%s' "$added" | tr '\n' ' ' | sed 's/ $//')" = "$EXPECTED_REGIONAL" ] \
      || fail "C: declared 0012-0014 inventory mismatch (got: $(printf '%s' "$added" | tr '\n' ' '))"
    check_never_applied_changed
    check_forward_order
    check_regional_checksums
    case "$branch" in release/*|hotfix/*) fail "C: development branch relabelled as '$branch'" ;; esac
    ok "C: regional development branch permits ONLY declared 0012-0014 (baseline $base)"
    ;;
  D)
    [ "$branch" = "$REGIONAL_RELEASE_BRANCH" ] || fail "D: only '$REGIONAL_RELEASE_BRANCH' may use the release contract (got '$branch')"
    [ "$base" = "$REGIONAL_BASE" ] || fail "D: release baseline must be $REGIONAL_BASE (got $base)"
    [ -z "$destroyed" ] || fail "D: branch deletes/renames an applied migration"
    [ -z "$modified" ] || fail "D: branch modifies an applied migration"
    [ "$(printf '%s' "$added" | tr '\n' ' ' | sed 's/ $//')" = "$EXPECTED_REGIONAL" ] \
      || fail "D: declared 0012-0014 inventory mismatch"
    check_never_applied_changed
    check_forward_order
    check_regional_checksums
    grep -q "$REGIONAL_BASE" docs/operations/DEPLOYMENT_RUNBOOK.md \
      || fail 'D: regional baseline is not declared in the deployment runbook'
    ok "D: dedicated regional release contract satisfied (baseline $base)"
    ;;
  E)
    validate_stacked_context
    validate_stacked_parent
    validate_stacked_child
    ok "E: stacked child adds zero migrations; parent 0012-0014 inventory and checksums enforced"
    ;;
esac

printf 'PASS: migration inventory context %s on branch %s (baseline %s)\n' "$context" "$branch" "$base"
exit 0
