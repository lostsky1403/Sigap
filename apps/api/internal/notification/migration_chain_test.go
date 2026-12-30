package notification

// Fresh-chain migration tests. The historical 0011 transition tests in
// migration_transition_test.go deliberately stage only 0001..0011; these tests
// cover the CURRENT 0001..0028 chain through the real runner, its version-only
// ledger, checksum recording, ordering and idempotency.
//
// Requires DATABASE_URL (a server connection with CREATEDB); skips when unset.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/sigap/sigap/apps/api/internal/migrate"
)

// expectedAppliedChecksums are the SHA-256 values of migrations 0001..0011 as
// shipped on canonical main. They are pinned here so a silent edit to an
// already-applied migration fails this suite even if the runner (which is
// version-only) would skip it on an existing database.
var expectedAppliedChecksums = map[string]string{
	"0001_init.sql":                                  "1481fe8af216b2512c4d4b047a7b0e7741c0801ac8c6e8149354fe0baf756dad",
	"0002_medical_records.sql":                       "bf7dc24edab9c01e3787cffa59e080451460f66aa900a10e420d92989b7a8d03",
	"0003_identity_rbac.sql":                         "17296851b6b9be15308c679518e93a4083152da68e6ee653c82879d187d7d2c2",
	"0004_audit_events.sql":                          "97880eb1f40c476061e3c4d296a0910fc2819b8a13084773b0dbbd8525727483",
	"0005_appointments.sql":                          "a9e2bf2e2fc5f18bfc88fb6c0dd97bde5e03f78fc5290b1e57587a8263682fc1",
	"0006_notifications.sql":                         "1389698344dff1f868c3ccea16f2f3c3fb6807a033699670994b03d2bf627119",
	"0007_checkin_constraints.sql":                   "cbd9865c4c1d3e2e389893aa449b244d55395691befbfe6cb421c3b63ab46e8d",
	"0008_identity_subject.sql":                      "016c9092b868cff0fae6062ff117598da7194f1218af930ef99192efdbed7f03",
	"0009_user_roles_lifecycle.sql":                  "b7b5d0a043ba4499d6bd5a3f80c94d2c8de956c05d8a806e7b83c331642055f6",
	"0010_demo_notes_column.sql":                     "154a433dc6d2e9938d791e694de08118b44352ace0dce7bbe698226a3ac9c881",
	"0011_notification_outbox_phone_constraints.sql": "3568a910fed6a4e73baedeed093924cf8850597dd4bc7c0884fe1c740373d0b2",
}

func sha256File(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// TestFreshMigrationChain_0028 verifies that the real runner applies every
// migration 0001..0028 exactly once in forward order, records the correct
// checksum, is idempotent on re-run, and that the previously applied 0001..0011
// files are byte-for-byte the canonical versions.
func TestFreshMigrationChain_0028(t *testing.T) {
	pool := migPool(t)
	ctx := context.Background()

	dir, err := migrate.MigrateDir()
	if err != nil {
		t.Fatalf("resolve migration dir: %v", err)
	}
	migrations, err := migrate.DiscoverMigrations(dir)
	if err != nil {
		t.Fatalf("discover migrations: %v", err)
	}
	if len(migrations) != 28 {
		t.Fatalf("expected 28 migrations in the chain, got %d", len(migrations))
	}
	for i, m := range migrations {
		if m.Version != i+1 {
			t.Fatalf("migration order/version: position %d has version %d", i+1, m.Version)
		}
	}

	n, err := migrate.Run(ctx, pool, dir)
	if err != nil {
		t.Fatalf("apply full chain: %v", err)
	}
	if n != 28 {
		t.Fatalf("expected 28 newly applied migrations, got %d", n)
	}

	var count int
	var distinct int
	var outOfOrder int
	if err := pool.QueryRow(ctx,
		`SELECT count(*), count(DISTINCT version),
		        count(*) FILTER (WHERE version < 1 OR version > 28)::int
		   FROM schema_migrations`).Scan(&count, &distinct, &outOfOrder); err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	if count != 28 || distinct != 28 || outOfOrder != 0 {
		t.Fatalf("ledger wrong: rows=%d distinct=%d out-of-range=%d", count, distinct, outOfOrder)
	}

	// Ledger checksums equal the SHA-256 of the actual applied files.
	for _, m := range migrations {
		var stored []byte
		if err := pool.QueryRow(ctx, `SELECT checksum FROM schema_migrations WHERE version=$1`, m.Version).Scan(&stored); err != nil {
			t.Fatalf("read checksum for version %d: %v", m.Version, err)
		}
		if got := sha256File(t, filepath.Join(dir, filepath.Base(m.Path))); fmt.Sprintf("%x", stored) != got {
			t.Fatalf("version %d checksum mismatch: ledger=%x file=%s", m.Version, stored, got)
		}
	}

	// Previously applied migrations are unchanged from the canonical baseline.
	for name, want := range expectedAppliedChecksums {
		if got := sha256File(t, filepath.Join(dir, name)); got != want {
			t.Fatalf("applied migration %s was modified: got %s want %s", name, got, want)
		}
	}

	// Idempotency: the runner is version-only, so a re-run applies nothing and
	// does not duplicate or rewrite ledger rows.
	again, err := migrate.Run(ctx, pool, dir)
	if err != nil {
		t.Fatalf("re-run full chain: %v", err)
	}
	if again != 0 {
		t.Fatalf("re-run re-applied %d migrations; version-only behavior broken", again)
	}
	var after int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&after); err != nil {
		t.Fatalf("re-read ledger: %v", err)
	}
	if after != 28 {
		t.Fatalf("ledger changed on re-run: %d rows, want 28", after)
	}

	// Schema compatibility: the objects introduced by 0012..0014 are present,
	// and 0018's four user/org permission keys exist and are granted to
	// super_admin only (12 -> 16 keys; the 403-for-everyone org directory
	// in prod was exactly these rows missing). 0019 adds the two
	// practitioner keys (16 -> 18 keys), granted mirroring the schedule
	// pair: read to all four system roles, manage to super_admin and
	// facility_admin.
	boolProbes := []string{
		`SELECT to_regclass('public.organizations') IS NOT NULL`,
		`SELECT to_regclass('public.uq_active_booking_per_patient_day') IS NOT NULL`,
	}
	for _, probe := range boolProbes {
		var ok bool
		if err := pool.QueryRow(ctx, probe).Scan(&ok); err != nil || !ok {
			t.Fatalf("schema probe %q failed: ok=%v err=%v", probe, ok, err)
		}
	}
	var permCount, permGrants int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM permissions`).Scan(&permCount); err != nil || permCount != 20 {
		t.Fatalf("permissions count probe failed: count=%d err=%v (want 20 after 0028)", permCount, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM role_permissions rp
		  JOIN roles r ON r.id = rp.role_id
		  JOIN permissions p ON p.id = rp.permission_id
		 WHERE r.name = 'super_admin'
		   AND p.key IN ('organization.read', 'organization.manage', 'user.read', 'user.manage')`).Scan(&permGrants); err != nil || permGrants != 4 {
		t.Fatalf("super_admin user/org grants probe failed: count=%d err=%v (want 4 after 0018)", permGrants, err)
	}
	var practitionerManage, practitionerRead int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM role_permissions rp
		  JOIN roles r ON r.id = rp.role_id
		  JOIN permissions p ON p.id = rp.permission_id
		 WHERE p.key = 'practitioner.manage'`).Scan(&practitionerManage); err != nil || practitionerManage != 2 {
		t.Fatalf("practitioner.manage grants probe failed: count=%d err=%v (want 2 roles after 0019)", practitionerManage, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM role_permissions rp
		  JOIN roles r ON r.id = rp.role_id
		  JOIN permissions p ON p.id = rp.permission_id
		 WHERE p.key = 'practitioner.read'`).Scan(&practitionerRead); err != nil || practitionerRead != 4 {
		t.Fatalf("practitioner.read grants probe failed: count=%d err=%v (want 4 roles after 0019)", practitionerRead, err)
	}
	var cols int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_name='appointments' AND column_name='patient_account_id'`).Scan(&cols); err != nil || cols != 1 {
		t.Fatalf("patient_account_id column probe failed: columns=%d err=%v", cols, err)
	}
	// 0020 adds the booking consent ledger (P-18): the table, its
	// appointment FK, and the one-active-consent-per-appointment unique
	// index. It adds no permission keys (permissions stay 18).
	var consentCols int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_name='patient_consents'
		    AND column_name IN ('appointment_id','patient_phone','purpose','text_version','granted_at','withdrawn_at')`).Scan(&consentCols); err != nil || consentCols != 6 {
		t.Fatalf("patient_consents column probe failed: columns=%d err=%v (want 6 after 0020)", consentCols, err)
	}
	// 0021 adds app_users.disabled_at (offboarding evidence). It adds no
	// permission keys and touches no existing row's status.
	var disabledAtCols int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_name='app_users' AND column_name='disabled_at'`).Scan(&disabledAtCols); err != nil || disabledAtCols != 1 {
		t.Fatalf("app_users.disabled_at column probe failed: columns=%d err=%v (want 1 after 0021)", disabledAtCols, err)
	}
	// 0022 starts audit chain v2: seq/hash_version/label columns, the
	// genesis row at seq 1 (fresh chain: zero legacy rows), the
	// append-only triggers, and NO foreign keys left on audit_events
	// (the ON DELETE SET NULL keys that mutated history are dropped).
	var auditCols, genesisRows, auditFKs, auditTriggers int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_name='audit_events'
		    AND column_name IN ('seq','hash_version','actor_label','facility_label')`).Scan(&auditCols); err != nil || auditCols != 4 {
		t.Fatalf("audit_events v2 column probe failed: columns=%d err=%v (want 4 after 0022)", auditCols, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM audit_events
		  WHERE seq = 1 AND hash_version = 2 AND action = 'audit.chain.genesis'
		    AND previous_hash IS NULL AND event_hash IS NOT NULL`).Scan(&genesisRows); err != nil || genesisRows != 1 {
		t.Fatalf("audit genesis probe failed: rows=%d err=%v (want 1 after 0022)", genesisRows, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_constraint
		  WHERE conrelid = 'audit_events'::regclass AND contype = 'f'`).Scan(&auditFKs); err != nil || auditFKs != 0 {
		t.Fatalf("audit_events FK probe failed: fks=%d err=%v (want 0 after 0022)", auditFKs, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_trigger
		  WHERE tgrelid = 'audit_events'::regclass AND NOT tgisinternal`).Scan(&auditTriggers); err != nil || auditTriggers != 2 {
		t.Fatalf("audit_events trigger probe failed: triggers=%d err=%v (want 2 after 0022)", auditTriggers, err)
	}
	// 0023 adds the Fase 2 checkpoint table: append-only triggers, no
	// permission keys, empty on a fresh chain (checkpoints are created
	// by the operator CLI, never by migration).
	var cpCols, cpTriggers, cpRows int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_name='audit_checkpoints'
		    AND column_name IN ('checkpoint_seq','node_id','kid','public_key','head_seq','head_hash','prev_checkpoint_hash','checkpoint_hash','signature')`).Scan(&cpCols); err != nil || cpCols != 9 {
		t.Fatalf("audit_checkpoints column probe failed: columns=%d err=%v (want 9 after 0023)", cpCols, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_trigger
		  WHERE tgrelid = 'audit_checkpoints'::regclass AND NOT tgisinternal`).Scan(&cpTriggers); err != nil || cpTriggers != 2 {
		t.Fatalf("audit_checkpoints trigger probe failed: triggers=%d err=%v (want 2 after 0023)", cpTriggers, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_checkpoints`).Scan(&cpRows); err != nil || cpRows != 0 {
		t.Fatalf("audit_checkpoints must start empty: rows=%d err=%v", cpRows, err)
	}
	// 0024 adds Fase 3 slice 1 field encryption: ciphertext + blind
	// columns on patients/appointments/patient_consents, plaintext
	// columns nullable for the backfill transition, uniqueness moved
	// to the blind indexes. No permission keys.
	var encCols, blindUnique, plaintextNullable int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE (table_name='patients' AND column_name IN ('full_name_enc','phone_enc','phone_blind','gender_enc','date_of_birth_enc'))
		     OR (table_name='appointments' AND column_name IN ('patient_display_name_enc','patient_phone_enc','patient_phone_blind','checkin_code_enc','checkin_code_blind','notes_enc'))
		     OR (table_name='patient_consents' AND column_name IN ('patient_phone_enc','patient_phone_blind'))`).Scan(&encCols); err != nil || encCols != 13 {
		t.Fatalf("field encryption column probe failed: columns=%d err=%v (want 13 after 0024)", encCols, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_indexes
		  WHERE indexname IN ('uq_patients_phone_blind','uq_active_booking_per_patient_day')
		    AND indexdef LIKE '%blind%'`).Scan(&blindUnique); err != nil || blindUnique != 2 {
		t.Fatalf("blind unique index probe failed: indexes=%d err=%v (want 2 after 0024)", blindUnique, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE is_nullable='YES'
		    AND ((table_name='patients' AND column_name IN ('full_name','phone'))
		      OR (table_name='appointments' AND column_name IN ('patient_display_name','patient_phone','checkin_code'))
		      OR (table_name='patient_consents' AND column_name='patient_phone'))`).Scan(&plaintextNullable); err != nil || plaintextNullable != 6 {
		t.Fatalf("plaintext nullable probe failed: columns=%d err=%v (want 6 after 0024)", plaintextNullable, err)
	}
	// 0025 adds Fase 3 slice 2: medical_records sealed phone + blind
	// index (plaintext nullable, plaintext phone index replaced), and
	// the notification hash kid column (NULL = legacy plain SHA-256).
	// No permission keys.
	var mrCols, mrNullable, mrBlindIdx, mrPlainIdx, kidCols int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_name='medical_records'
		    AND column_name IN ('patient_phone_enc','patient_phone_blind')`).Scan(&mrCols); err != nil || mrCols != 2 {
		t.Fatalf("medical_records sealed column probe failed: columns=%d err=%v (want 2 after 0025)", mrCols, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_name='medical_records' AND column_name='patient_phone'
		    AND is_nullable='YES'`).Scan(&mrNullable); err != nil || mrNullable != 1 {
		t.Fatalf("medical_records.patient_phone nullable probe failed: columns=%d err=%v (want 1 after 0025)", mrNullable, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_indexes WHERE indexname='idx_medical_records_phone_blind_time'`).Scan(&mrBlindIdx); err != nil || mrBlindIdx != 1 {
		t.Fatalf("medical blind index probe failed: indexes=%d err=%v (want 1 after 0025)", mrBlindIdx, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_indexes WHERE indexname='idx_medical_records_phone_time'`).Scan(&mrPlainIdx); err != nil || mrPlainIdx != 0 {
		t.Fatalf("medical plaintext index must be gone: indexes=%d err=%v (want 0 after 0025)", mrPlainIdx, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_name='notification_outbox' AND column_name='recipient_contact_hash_kid'`).Scan(&kidCols); err != nil || kidCols != 1 {
		t.Fatalf("notification hash kid column probe failed: columns=%d err=%v (want 1 after 0025)", kidCols, err)
	}
	// 0026 adds Fase 3 slice 3: nullable patient_id FK to patients(id)
	// on appointments / medical_records / patient_consents, one index
	// each, ON DELETE RESTRICT. No permission keys.
	var patientIDCols, patientIDNullable, patientIDFKs, patientIDIdx int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE column_name='patient_id'
		    AND table_name IN ('appointments','medical_records','patient_consents')`).Scan(&patientIDCols); err != nil || patientIDCols != 3 {
		t.Fatalf("patient_id column probe failed: columns=%d err=%v (want 3 after 0026)", patientIDCols, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE column_name='patient_id' AND is_nullable='YES'
		    AND table_name IN ('appointments','medical_records','patient_consents')`).Scan(&patientIDNullable); err != nil || patientIDNullable != 3 {
		t.Fatalf("patient_id nullable probe failed: columns=%d err=%v (want 3 after 0026)", patientIDNullable, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_constraint c
		  JOIN pg_class t ON t.oid = c.conrelid
		  JOIN pg_class rt ON rt.oid = c.confrelid
		  WHERE c.contype='f' AND c.confdeltype='r'
		    AND t.relname IN ('appointments','medical_records','patient_consents')
		    AND rt.relname='patients'`).Scan(&patientIDFKs); err != nil || patientIDFKs != 3 {
		t.Fatalf("patient_id FK probe failed: fks=%d err=%v (want 3 RESTRICT FKs to patients after 0026)", patientIDFKs, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_indexes
		  WHERE indexname IN ('idx_appointments_patient_id','idx_medical_records_patient_id','idx_patient_consents_patient_id')`).Scan(&patientIDIdx); err != nil || patientIDIdx != 3 {
		t.Fatalf("patient_id index probe failed: indexes=%d err=%v (want 3 after 0026)", patientIDIdx, err)
	}
	// 0027 adds Fase 3 slices 4+5: external_identifiers (sealed
	// value + blind, patient FK RESTRICT, partial uniqueness on
	// system+blind and patient+system) and consent
	// text_hash/grantee_type/grantee_id/expires_at, all nullable so
	// legacy rows stay honestly NULL. No permission keys.
	var extCols, extFK, extUniq, consentNewCols, consentNullable int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_name='external_identifiers'
		    AND column_name IN ('id','patient_id','system','value_enc','value_blind','verification_status','verified_at','source','created_at','updated_at')`).Scan(&extCols); err != nil || extCols != 10 {
		t.Fatalf("external_identifiers column probe failed: columns=%d err=%v (want 10 after 0027)", extCols, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_constraint c
		  JOIN pg_class t ON t.oid = c.conrelid
		  JOIN pg_class rt ON rt.oid = c.confrelid
		  WHERE c.contype='f' AND c.confdeltype='r'
		    AND t.relname='external_identifiers' AND rt.relname='patients'`).Scan(&extFK); err != nil || extFK != 1 {
		t.Fatalf("external_identifiers FK probe failed: fks=%d err=%v (want 1 RESTRICT FK to patients after 0027)", extFK, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_indexes
		  WHERE indexname IN ('uq_external_identifiers_system_blind','uq_external_identifiers_patient_system','idx_external_identifiers_patient_id')`).Scan(&extUniq); err != nil || extUniq != 3 {
		t.Fatalf("external_identifiers index probe failed: indexes=%d err=%v (want 3 after 0027)", extUniq, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_name='patient_consents'
		    AND column_name IN ('text_hash','grantee_type','grantee_id','expires_at')`).Scan(&consentNewCols); err != nil || consentNewCols != 4 {
		t.Fatalf("consent slice-5 column probe failed: columns=%d err=%v (want 4 after 0027)", consentNewCols, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_name='patient_consents' AND is_nullable='YES'
		    AND column_name IN ('text_hash','grantee_type','grantee_id','expires_at')`).Scan(&consentNullable); err != nil || consentNullable != 4 {
		t.Fatalf("consent slice-5 nullable probe failed: columns=%d err=%v (want 4 nullable after 0027)", consentNullable, err)
	}
	// 0028 adds Fase 4 SATUSEHAT wiring: patient.identifier.manage +
	// satusehat.sync.read (18 -> 20 keys, super_admin + facility_admin
	// only) and the satusehat_encounter_sync outbox, empty on a fresh
	// chain (rows exist only when the flag is on and a visit completes).
	var identifierManageGrants, syncReadGrants, syncCols, syncRows, syncUniq int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM role_permissions rp
		  JOIN permissions p ON p.id = rp.permission_id
		 WHERE p.key = 'patient.identifier.manage'`).Scan(&identifierManageGrants); err != nil || identifierManageGrants != 2 {
		t.Fatalf("patient.identifier.manage grants probe failed: count=%d err=%v (want 2 roles after 0028)", identifierManageGrants, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM role_permissions rp
		  JOIN permissions p ON p.id = rp.permission_id
		 WHERE p.key = 'satusehat.sync.read'`).Scan(&syncReadGrants); err != nil || syncReadGrants != 2 {
		t.Fatalf("satusehat.sync.read grants probe failed: count=%d err=%v (want 2 roles after 0028)", syncReadGrants, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM information_schema.columns
		  WHERE table_name='satusehat_encounter_sync'
		    AND column_name IN ('id','queue_ticket_id','appointment_id','facility_id','patient_id','status','skip_reason','encounter_id','condition_id','attempts','next_attempt_at','last_error_code','visit_started_at','visit_ended_at','sent_at','created_at','updated_at')`).Scan(&syncCols); err != nil || syncCols != 17 {
		t.Fatalf("satusehat_encounter_sync column probe failed: columns=%d err=%v (want 17 after 0028)", syncCols, err)
	}
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM pg_indexes
		  WHERE indexname IN ('uq_satusehat_sync_queue_ticket','uq_satusehat_sync_appointment','idx_satusehat_sync_due','idx_satusehat_sync_facility_status')`).Scan(&syncUniq); err != nil || syncUniq != 4 {
		t.Fatalf("satusehat_encounter_sync index probe failed: indexes=%d err=%v (want 4 after 0028)", syncUniq, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM satusehat_encounter_sync`).Scan(&syncRows); err != nil || syncRows != 0 {
		t.Fatalf("satusehat_encounter_sync must start empty: rows=%d err=%v", syncRows, err)
	}
}

// TestFreshMigrationChain_HistoricalFixtureIsolation proves the historical
// 0011 fixture is not disturbed by the presence of 0012..0014: staging 0001..0011
// from the same directory still yields exactly 11 discoverable migrations.
func TestFreshMigrationChain_HistoricalFixtureIsolation(t *testing.T) {
	staged := stage0011(t)
	migrations, err := migrate.DiscoverMigrations(staged)
	if err != nil {
		t.Fatalf("discover staged migrations: %v", err)
	}
	if len(migrations) != 11 {
		t.Fatalf("staged 0011 fixture has %d migrations, want 11", len(migrations))
	}
	if migrations[len(migrations)-1].Version != 11 {
		t.Fatalf("staged fixture last version=%d, want 11", migrations[len(migrations)-1].Version)
	}
}
