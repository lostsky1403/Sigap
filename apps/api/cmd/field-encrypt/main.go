// Command field-encrypt operates Fase 3 slice 1 field-level
// encryption: key generation, the legacy-plaintext backfill, and
// post-backfill verification.
//
// Usage:
//
//	field-encrypt keygen -out /path/field.key
//	    Create a field master key. Written mode 0600, never printed;
//	    stdout carries only the kid. Refuses to overwrite.
//
//	field-encrypt backfill [-reencrypt]
//	    Seal legacy plaintext in patients / appointments /
//	    medical_records / patient_consents and null it, row by row,
//	    only after each ciphertext is verified decryptable, rehash
//	    legacy plain-SHA-256 notification contact hashes where a
//	    source contact provably survives, then link patient_id
//	    (0026) on appointments / medical_records / patient_consents
//	    rows whose phone blind index matches exactly one patient —
//	    ambiguous and no-match rows stay NULL, counted, never
//	    guessed. Idempotent and resumable.
//	    -reencrypt also re-seals rows under a retired kid onto the
//	    active key and rewrites their blind indexes (rotation).
//	    Needs DATABASE_URL (or SIGAP_DATABASE_URL) and
//	    SIGAP_FIELD_KEY_FILE (+ SIGAP_FIELD_RETIRED_KEY_FILES).
//
//	field-encrypt verify
//	    Prove the database is safe to serve: zero plaintext remaining,
//	    every envelope decrypts, every blind index matches its value
//	    (external_identifiers rows included, 0027). Also reports,
//	    without blocking: the patient_id link state (linked /
//	    ambiguous / no-match / no-blind per table), external
//	    identifier counts by system/status (expected zero until
//	    SATUSEHAT onboarding), and legacy consent rows whose
//	    text_hash/expires_at were never recorded (pre-0027).
//	    Exit 1 when any blocking check fails. Run before starting
//	    the new API.
//
// Exit codes: 0 ok, 1 verification failed, 2 usage/connection error.
// Key material and patient values are never printed or logged; reports
// carry counts, kids and row ids only.
// See docs/operations/field-encryption.md.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/sigap/sigap/apps/api/internal/fieldcrypto"
	"github.com/sigap/sigap/apps/api/internal/notification"
)

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "usage: field-encrypt <keygen|backfill|verify> [flags]")
		return 2
	}
	switch args[0] {
	case "keygen":
		return cmdKeygen(args[1:], stdout, stderr)
	case "backfill":
		return cmdBackfill(args[1:], stdout, stderr)
	case "verify":
		return cmdVerify(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "field-encrypt: unknown command %q\n", args[0])
		return 2
	}
}

func cmdKeygen(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("out", "", "path for the new field key file (mode 0600, must not exist)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *out == "" {
		fmt.Fprintln(stderr, "field-encrypt keygen: -out is required")
		return 2
	}
	master, err := fieldcrypto.GenerateMasterKey()
	if err != nil {
		fmt.Fprintf(stderr, "field-encrypt keygen: %v\n", err)
		return 2
	}
	if err := fieldcrypto.WriteKeyFile(*out, master); err != nil {
		fmt.Fprintf(stderr, "field-encrypt keygen: %v\n", err)
		return 2
	}
	kid, err := fieldcrypto.KIDForMaster(master)
	if err != nil {
		fmt.Fprintf(stderr, "field-encrypt keygen: %v\n", err)
		return 2
	}
	// Only the kid is printed. The key exists solely in the file.
	fmt.Fprintf(stdout, "kid %s\n", kid)
	fmt.Fprintf(stderr, "field key written to %s (mode 0600); keep it outside the database and out of chat/tickets\n", *out)
	return 0
}

func connect(ctx context.Context, stderr io.Writer) (*pgxpool.Pool, int) {
	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = os.Getenv("SIGAP_DATABASE_URL")
	}
	if dbURL == "" {
		fmt.Fprintln(stderr, "field-encrypt: DATABASE_URL is required")
		return nil, 2
	}
	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		fmt.Fprintf(stderr, "field-encrypt: connect: %v\n", err)
		return nil, 2
	}
	return pool, 0
}

func loadRing(stderr io.Writer) (*fieldcrypto.Keyring, int) {
	ring, err := fieldcrypto.LoadFromEnv()
	if err != nil {
		fmt.Fprintf(stderr, "field-encrypt: %v\n", err)
		return nil, 2
	}
	return ring, 0
}

func cmdBackfill(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("backfill", flag.ContinueOnError)
	fs.SetOutput(stderr)
	reencrypt := fs.Bool("reencrypt", false, "also re-seal retired-kid rows onto the active key and rewrite blind indexes (rotation)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ring, code := loadRing(stderr)
	if code != 0 {
		return code
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	pool, code := connect(ctx, stderr)
	if code != 0 {
		return code
	}
	defer pool.Close()
	report, err := ring.Backfill(ctx, pool, fieldcrypto.BackfillOptions{Reencrypt: *reencrypt})
	if err != nil {
		fmt.Fprintf(stderr, "field-encrypt backfill: %v\n", err)
		fmt.Fprintln(stderr, "rows sealed before the failure stay sealed; fix the cause and re-run (idempotent)")
		return 2
	}
	rehash, err := notification.RehashLegacyContactHashes(ctx, pool, ring)
	if err != nil {
		fmt.Fprintf(stderr, "field-encrypt backfill: %v\n", err)
		fmt.Fprintln(stderr, "sealed rows stay sealed; fix the cause and re-run (idempotent)")
		return 2
	}
	// Slice 3: link patient_id where the phone blind index matches
	// exactly one patient. Runs after sealing so every row that can
	// carry a blind index does; ambiguous/no-match rows stay NULL.
	link, err := fieldcrypto.LinkPatients(ctx, pool)
	if err != nil {
		fmt.Fprintf(stderr, "field-encrypt backfill: %v\n", err)
		fmt.Fprintln(stderr, "sealed/linked rows stay as they are; fix the cause and re-run (idempotent)")
		return 2
	}
	fmt.Fprintf(stdout, "backfill complete: patients=%d appointments=%d medical_records=%d consents=%d reencrypted=%d skipped=%d notify_rehashed=%d notify_legacy_remaining=%d active_kid=%s\n",
		report.PatientsSealed, report.AppointmentsSealed, report.MedicalRecordsSealed, report.ConsentsSealed,
		report.RowsReencrypted, report.RowsSkipped,
		rehash.Rehashed, rehash.LegacyRemaining, ring.ActiveKID())
	printIdentityCounts(stdout, link.After)
	fmt.Fprintf(stdout, "patient_id newly linked: appointments=%d medical_records=%d consents=%d\n",
		link.AppointmentsLinked, link.MedicalRecordsLinked, link.ConsentsLinked)
	if rehash.LegacyRemaining > 0 {
		fmt.Fprintf(stderr, "warning: %d notification row(s) keep a legacy plain-SHA-256 contact hash (no surviving source); they stay guessable from a dump until deleted — see docs/operations/field-encryption.md\n", rehash.LegacyRemaining)
	}
	warnIdentity(stderr, link.After)
	return 0
}

// printIdentityCounts renders the patient_id link state, counts only.
func printIdentityCounts(stdout io.Writer, c fieldcrypto.IdentityCounts) {
	fmt.Fprintf(stdout, "patient_id linked: appointments=%d medical_records=%d consents=%d\n",
		c.Appointments.Linked, c.MedicalRecords.Linked, c.Consents.Linked)
	fmt.Fprintf(stdout, "patient_id unlinked: appointments_linkable=%d appointments_ambiguous=%d appointments_no_match=%d appointments_no_blind=%d medical_records_linkable=%d medical_records_ambiguous=%d medical_records_no_match=%d medical_records_no_blind=%d consents_linkable=%d consents_ambiguous=%d consents_no_match=%d consents_no_blind=%d duplicate_patient_blinds=%d\n",
		c.Appointments.Linkable, c.Appointments.Ambiguous, c.Appointments.NoMatch, c.Appointments.NoBlind,
		c.MedicalRecords.Linkable, c.MedicalRecords.Ambiguous, c.MedicalRecords.NoMatch, c.MedicalRecords.NoBlind,
		c.Consents.Linkable, c.Consents.Ambiguous, c.Consents.NoMatch, c.Consents.NoBlind,
		c.DuplicatePatientBlinds)
}

// warnIdentity states the unlinked residue plainly. It is expected
// state, not failure: ambiguous rows need the operator duplicate
// procedure, no-match rows resolve when the person next books or
// checks in, and neither is ever guessed onto a patient record.
func warnIdentity(stderr io.Writer, c fieldcrypto.IdentityCounts) {
	ambiguous := c.Appointments.Ambiguous + c.MedicalRecords.Ambiguous + c.Consents.Ambiguous
	noMatch := c.Appointments.NoMatch + c.MedicalRecords.NoMatch + c.Consents.NoMatch
	noBlind := c.Appointments.NoBlind + c.MedicalRecords.NoBlind + c.Consents.NoBlind
	if ambiguous > 0 || c.DuplicatePatientBlinds > 0 {
		fmt.Fprintf(stderr, "warning: %d row(s) match more than one patient by phone blind index (%d duplicate patient blind index(es)); left patient_id NULL — resolve via the duplicate procedure in docs/operations/field-encryption.md, never by guessing\n", ambiguous, c.DuplicatePatientBlinds)
	}
	if noMatch > 0 {
		fmt.Fprintf(stderr, "note: %d row(s) match no patient by phone blind index; left patient_id NULL until the person books/checks in/claims through a write path that mints and links the patient\n", noMatch)
	}
	linkable := c.Appointments.Linkable + c.MedicalRecords.Linkable + c.Consents.Linkable
	if linkable > 0 {
		fmt.Fprintf(stderr, "note: %d row(s) match exactly one patient but are not linked yet; run field-encrypt backfill to link them\n", linkable)
	}
	if noBlind > 0 {
		fmt.Fprintf(stderr, "warning: %d row(s) carry no phone blind index; the seal backfill has not reached them — re-run backfill before trusting the link counts\n", noBlind)
	}
}

// printExternalConsentCounts renders slice 4/5 verify state, counts
// only: external identifiers by system/status and the legacy consent
// residue. Neither blocks; undecryptable identifier rows already
// counted into undecryptable/blind_mismatch above.
func printExternalConsentCounts(stdout io.Writer, report fieldcrypto.VerifyReport) {
	ext := report.ExternalIdentifiers
	fmt.Fprintf(stdout, "external_identifiers: total=%d nik=%d ihs_number=%d unverified=%d verified=%d rejected=%d\n",
		ext.Total, ext.NIK, ext.IHSNumber, ext.Unverified, ext.Verified, ext.Rejected)
	con := report.ConsentLegacy
	fmt.Fprintf(stdout, "consents: total=%d with_text_hash=%d legacy_no_text_hash=%d legacy_no_expiry=%d no_grantee=%d expired=%d withdrawn=%d\n",
		con.Total, con.WithTextHash, con.NoTextHash, con.NoExpiry, con.NoGrantee, con.Expired, con.Withdrawn)
}

func cmdVerify(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	if err := fs.Parse(args); err != nil {
		return 2
	}
	ring, code := loadRing(stderr)
	if code != 0 {
		return code
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancel()
	pool, code := connect(ctx, stderr)
	if code != 0 {
		return code
	}
	defer pool.Close()
	report, err := ring.Verify(ctx, pool)
	if err != nil {
		fmt.Fprintf(stderr, "field-encrypt verify: %v\n", err)
		return 2
	}
	cols := make([]string, 0, len(report.PlaintextRemaining))
	for col := range report.PlaintextRemaining {
		cols = append(cols, col)
	}
	sort.Strings(cols)
	for _, col := range cols {
		fmt.Fprintf(stdout, "plaintext %s = %d\n", col, report.PlaintextRemaining[col])
	}
	fmt.Fprintf(stdout, "rows_checked=%d undecryptable=%d blind_mismatch=%d legacy_notify_hashes=%d active_kid=%s\n",
		report.RowsChecked, report.Undecryptable, report.BlindMismatch, report.LegacyNotifyHashes, ring.ActiveKID())
	printIdentityCounts(stdout, report.Identity)
	warnIdentity(stderr, report.Identity)
	printExternalConsentCounts(stdout, report)
	if report.ConsentLegacy.NoTextHash > 0 {
		fmt.Fprintf(stderr, "note: %d consent row(s) are legacy (text_hash never recorded, pre-0027); declared legacy, not reconstructed — see docs/operations/field-encryption.md\n", report.ConsentLegacy.NoTextHash)
	}
	if report.LegacyNotifyHashes > 0 {
		fmt.Fprintf(stderr, "warning: %d notification row(s) keep a legacy plain-SHA-256 contact hash (no surviving source); reported, not blocking — see docs/operations/field-encryption.md\n", report.LegacyNotifyHashes)
	}
	if !report.OK() {
		fmt.Fprintln(stderr, "field-encrypt verify: FAILED — do not start the new API against this database yet")
		return 1
	}
	fmt.Fprintln(stdout, "verify OK: no plaintext remaining, every envelope decrypts, every blind index matches")
	return 0
}
