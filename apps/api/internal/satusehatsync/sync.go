package satusehatsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/fieldcrypto"
	"github.com/sigap/sigap/apps/api/internal/satusehat"
)

// Sync statuses (migration 0028). awaiting_diagnosis is deliberately
// distinct from sent: the Encounter exists on SATUSEHAT as 'arrived'
// but is not finished, because SIGAP records no diagnosis and the
// sandbox requires a stored Condition to finish. Calling that "sent"
// would claim a completed sync that did not happen.
const (
	StatusPending           = "pending"
	StatusSent              = "sent"
	StatusAwaitingDiagnosis = "awaiting_diagnosis"
	StatusFailed            = "failed"
	StatusSkipped           = "skipped"
	SkipFacilityNotConfig   = "facility_not_configured"
	SkipIdentifierMissing   = "patient_identifier_missing"
	SkipPatientNotLinked    = "patient_not_linked"
	DefaultMaxAttempts      = 5
	workerBatchSize         = 20
)

// Visit is one completed visit as the sync sees it.
type Visit struct {
	SyncID        string
	QueueTicketID string
	AppointmentID string
	FacilityID    string
	PatientID     string
	StartedAt     time.Time
	EndedAt       time.Time
}

// SyncStatus is the admin-visible state of one visit's sync. It
// carries no NIK/IHS value, only ids, status, reason and timing.
type SyncStatus struct {
	ID             string     `json:"id"`
	QueueTicketID  *string    `json:"queue_ticket_id,omitempty"`
	AppointmentID  *string    `json:"appointment_id,omitempty"`
	FacilityID     string     `json:"facility_id"`
	PatientID      *string    `json:"patient_id,omitempty"`
	Status         string     `json:"status"`
	SkipReason     *string    `json:"skip_reason,omitempty"`
	EncounterID    *string    `json:"encounter_id,omitempty"`
	Attempts       int        `json:"attempts"`
	LastErrorCode  *string    `json:"last_error_code,omitempty"`
	VisitStartedAt time.Time  `json:"visit_started_at"`
	VisitEndedAt   *time.Time `json:"visit_ended_at,omitempty"`
	SentAt         *time.Time `json:"sent_at,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	UpdatedAt      time.Time  `json:"updated_at"`
}

// EnqueueCompletedTicket records the sync row for a queue ticket that
// just reached 'completed' (in_service -> completed: the one point
// both walk-ins and checked-in appointments pass through, since
// check-in mints the ticket). Best-effort by contract: the caller
// (queue status handler) has already committed the visit, and a sync
// enqueue failure must never fail the queue. Errors are returned for
// logging only.
func (s *Service) EnqueueCompletedTicket(ctx context.Context, ticketID string) error {
	var facilityID, patientID string
	var registeredAt time.Time
	var completedAt *time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT facility_id::text, patient_id::text, registered_at, completed_at
		  FROM queue_tickets WHERE id=$1`, ticketID).
		Scan(&facilityID, &patientID, &registeredAt, &completedAt)
	if err != nil {
		return fmt.Errorf("satusehatsync: load completed ticket: %w", err)
	}
	// Link the appointment that minted this ticket, if any, so the
	// appointment completion point converges on the same row.
	var appointmentID *string
	_ = s.pool.QueryRow(ctx, `
		SELECT id::text FROM appointments WHERE queue_ticket_id=$1
		 ORDER BY created_at LIMIT 1`, ticketID).Scan(&appointmentID)
	return s.enqueue(ctx, enqueueInput{
		queueTicketID: &ticketID,
		appointmentID: appointmentID,
		facilityID:    facilityID,
		patientID:     &patientID,
		startedAt:     registeredAt,
		endedAt:       completedAt,
	})
}

// EnqueueCompletedAppointment records the sync row for an appointment
// that just reached 'completed' (queued -> completed). When the
// appointment has a queue ticket the row keys on the ticket, so an
// operator completing both records produces one sync, not two.
func (s *Service) EnqueueCompletedAppointment(ctx context.Context, appointmentID string) error {
	var facilityID string
	var patientID, ticketID *string
	var checkinAt, completedAt *time.Time
	var appointmentTime time.Time
	err := s.pool.QueryRow(ctx, `
		SELECT facility_id::text, patient_id::text, queue_ticket_id::text,
		       checkin_at, completed_at, appointment_time
		  FROM appointments WHERE id=$1`, appointmentID).
		Scan(&facilityID, &patientID, &ticketID, &checkinAt, &completedAt, &appointmentTime)
	if err != nil {
		return fmt.Errorf("satusehatsync: load completed appointment: %w", err)
	}
	started := appointmentTime
	if checkinAt != nil {
		started = *checkinAt
	}
	if patientID == nil && ticketID != nil {
		// Legacy appointment without patient_id (pre-0026 shape): the
		// ticket knows the patient.
		var ticketPatient string
		if err := s.pool.QueryRow(ctx, `
			SELECT patient_id::text FROM queue_tickets WHERE id=$1`, *ticketID).
			Scan(&ticketPatient); err == nil {
			patientID = &ticketPatient
		}
	}
	return s.enqueue(ctx, enqueueInput{
		queueTicketID: ticketID,
		appointmentID: &appointmentID,
		facilityID:    facilityID,
		patientID:     patientID,
		startedAt:     started,
		endedAt:       completedAt,
	})
}

type enqueueInput struct {
	queueTicketID *string
	appointmentID *string
	facilityID    string
	patientID     *string
	startedAt     time.Time
	endedAt       *time.Time
}

// enqueue writes the outbox row, or a skipped row naming the missing
// precondition. It is only ever called when the flag is on (main
// wires the hooks only then); flag-off visits leave no trace here.
func (s *Service) enqueue(ctx context.Context, in enqueueInput) error {
	status := StatusPending
	var skipReason *string
	switch {
	case !s.registry.Configured(in.facilityID):
		status, skipReason = StatusSkipped, strPtr(SkipFacilityNotConfig)
	case in.patientID == nil:
		status, skipReason = StatusSkipped, strPtr(SkipPatientNotLinked)
	default:
		has, err := s.hasLiveIdentifier(ctx, *in.patientID)
		if err != nil {
			return err
		}
		if !has {
			status, skipReason = StatusSkipped, strPtr(SkipIdentifierMissing)
		}
	}
	ended := in.endedAt
	if ended != nil && ended.Before(in.startedAt) {
		ended = &in.startedAt
	}
	var nextAttempt *time.Time
	if status == StatusPending {
		now := s.now()
		nextAttempt = &now
	}
	_, err := s.pool.Exec(ctx, `
		INSERT INTO satusehat_encounter_sync
			(queue_ticket_id, appointment_id, facility_id, patient_id,
			 status, skip_reason, next_attempt_at,
			 visit_started_at, visit_ended_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT DO NOTHING`,
		in.queueTicketID, in.appointmentID, in.facilityID, in.patientID,
		status, skipReason, nextAttempt, in.startedAt, ended)
	if err != nil {
		return fmt.Errorf("satusehatsync: enqueue: %w", err)
	}
	if status == StatusSkipped {
		s.logSyncSkipped(ctx, in.facilityID, map[string]any{
			"status": StatusSkipped,
			"reason": *skipReason,
		})
	}
	return nil
}

func strPtr(v string) *string { return &v }

// ListSyncStatuses returns sync rows for the given facilities
// (unrestricted when facilityIDs is nil), newest first.
func (s *Service) ListSyncStatuses(ctx context.Context, facilityIDs []string, unrestricted bool, statusFilter string, limit int) ([]SyncStatus, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	query := `
		SELECT id::text, queue_ticket_id::text, appointment_id::text,
		       facility_id::text, patient_id::text, status, skip_reason,
		       encounter_id, attempts, last_error_code,
		       visit_started_at, visit_ended_at, sent_at,
		       created_at, updated_at
		  FROM satusehat_encounter_sync`
	args := []any{}
	conds := []string{}
	if !unrestricted {
		args = append(args, facilityIDs)
		conds = append(conds, fmt.Sprintf("facility_id = ANY($%d)", len(args)))
	}
	if statusFilter != "" {
		args = append(args, statusFilter)
		conds = append(conds, fmt.Sprintf("status = $%d", len(args)))
	}
	if len(conds) > 0 {
		query += " WHERE " + conds[0]
		for _, c := range conds[1:] {
			query += " AND " + c
		}
	}
	args = append(args, limit)
	query += fmt.Sprintf(" ORDER BY created_at DESC, id DESC LIMIT $%d", len(args))

	rows, err := s.pool.Query(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SyncStatus{}
	for rows.Next() {
		var st SyncStatus
		if err := rows.Scan(&st.ID, &st.QueueTicketID, &st.AppointmentID,
			&st.FacilityID, &st.PatientID, &st.Status, &st.SkipReason,
			&st.EncounterID, &st.Attempts, &st.LastErrorCode,
			&st.VisitStartedAt, &st.VisitEndedAt, &st.SentAt,
			&st.CreatedAt, &st.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, st)
	}
	return out, rows.Err()
}

// Run is the worker loop: poll RunOnce every interval until ctx ends.
// Started by main only when the flag is on.
func (s *Service) Run(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		if _, err := s.RunOnce(ctx); err != nil && ctx.Err() == nil {
			slog.Warn("satusehat sync worker pass failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// RunOnce processes up to one batch of due pending rows and returns
// how many it attempted. Rows are claimed one at a time with
// SELECT ... FOR UPDATE SKIP LOCKED so two API replicas cannot
// double-send a visit; the claim transaction only flips
// next_attempt_at forward (a lease), the SATUSEHAT calls happen
// outside it, and the outcome write is guarded on the row still
// being pending.
func (s *Service) RunOnce(ctx context.Context) (int, error) {
	processed := 0
	for processed < workerBatchSize {
		row, ok, err := s.claimDue(ctx)
		if err != nil {
			return processed, err
		}
		if !ok {
			return processed, nil
		}
		processed++
		s.processRow(ctx, row)
	}
	return processed, nil
}

type syncRow struct {
	id            string
	queueTicketID *string
	appointmentID *string
	facilityID    string
	patientID     *string
	encounterID   *string
	conditionID   *string
	attempts      int
	startedAt     time.Time
	endedAt       *time.Time
}

func (s *Service) claimDue(ctx context.Context) (syncRow, bool, error) {
	var row syncRow
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return row, false, err
	}
	defer tx.Rollback(ctx)
	err = tx.QueryRow(ctx, `
		SELECT id::text, queue_ticket_id::text, appointment_id::text,
		       facility_id::text, patient_id::text, encounter_id,
		       condition_id, attempts, visit_started_at, visit_ended_at
		  FROM satusehat_encounter_sync
		 WHERE status='pending'
		   AND (next_attempt_at IS NULL OR next_attempt_at <= NOW())
		 ORDER BY created_at
		 LIMIT 1
		 FOR UPDATE SKIP LOCKED`).Scan(
		&row.id, &row.queueTicketID, &row.appointmentID, &row.facilityID,
		&row.patientID, &row.encounterID, &row.conditionID, &row.attempts,
		&row.startedAt, &row.endedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return row, false, nil
	}
	if err != nil {
		return row, false, err
	}
	// Lease: push the next attempt out so a crashed worker's row is
	// retried later instead of spinning, and a second worker does
	// not claim it while this one calls SATUSEHAT.
	if _, err := tx.Exec(ctx, `
		UPDATE satusehat_encounter_sync
		   SET next_attempt_at = NOW() + INTERVAL '10 minutes', updated_at = NOW()
		 WHERE id=$1`, row.id); err != nil {
		return row, false, err
	}
	if err := tx.Commit(ctx); err != nil {
		return row, false, err
	}
	return row, true, nil
}

// processRow runs one visit through lookup -> Encounter -> Condition
// -> finished, persisting each resource id as soon as it exists so a
// retry resumes instead of duplicating. Every outcome lands on the
// row; nothing here can fail the visit itself, which already
// completed before the row existed.
func (s *Service) processRow(ctx context.Context, row syncRow) {
	client, fc, configured, err := s.registry.ClientFor(row.facilityID)
	if err != nil {
		s.retryOrFail(ctx, row, "client_config", true)
		return
	}
	if !configured {
		s.markSkipped(ctx, row, SkipFacilityNotConfig)
		return
	}
	if row.patientID == nil {
		s.markSkipped(ctx, row, SkipPatientNotLinked)
		return
	}

	ihs, err := s.resolveIHS(ctx, client, *row.patientID)
	if err != nil {
		s.handleSyncError(ctx, row, err)
		return
	}

	visit := Visit{
		SyncID: row.id, FacilityID: row.facilityID, PatientID: *row.patientID,
		StartedAt: row.startedAt,
	}
	if row.queueTicketID != nil {
		visit.QueueTicketID = *row.queueTicketID
	}
	if row.appointmentID != nil {
		visit.AppointmentID = *row.appointmentID
	}
	if row.endedAt != nil {
		visit.EndedAt = *row.endedAt
	}
	identifierValue := visit.QueueTicketID
	if identifierValue == "" {
		identifierValue = visit.AppointmentID
	}

	encounterID := ""
	if row.encounterID != nil {
		encounterID = *row.encounterID
	}
	if encounterID == "" {
		result, err := client.CreateEncounter(ctx, satusehat.EncounterInput{
			IdentifierValue: identifierValue,
			PatientIHS:      ihs,
			LocationID:      fc.LocationID,
			Status:          satusehat.EncounterArrived,
			StartsAt:        row.startedAt,
		})
		if err != nil {
			s.handleSyncError(ctx, row, err)
			return
		}
		encounterID = result.ID
		if err := s.updateRow(ctx, row.id, `encounter_id=$2`, encounterID); err != nil {
			slog.Warn("satusehat sync: persist encounter id failed", "sync_id", row.id, "err", err)
			s.retryOrFail(ctx, row, "persist", true)
			return
		}
	}

	var diagnosis *Diagnosis
	if s.DiagnosisFor != nil {
		diagnosis, err = s.DiagnosisFor(ctx, visit)
		if err != nil {
			s.retryOrFail(ctx, row, "diagnosis_lookup", true)
			return
		}
	}
	if diagnosis == nil {
		// No recorded diagnosis exists in SIGAP. The Encounter stays
		// 'arrived' on SATUSEHAT; finishing it would require
		// fabricating a Condition, which never happens.
		s.markAwaitingDiagnosis(ctx, row, encounterID)
		return
	}

	conditionID := ""
	if row.conditionID != nil {
		conditionID = *row.conditionID
	}
	if conditionID == "" {
		recorded := diagnosis.RecordedAt
		if recorded.IsZero() {
			recorded = visit.EndedAt
		}
		if recorded.IsZero() {
			recorded = s.now()
		}
		result, err := client.CreateCondition(ctx, satusehat.ConditionInput{
			PatientIHS:  ihs,
			EncounterID: encounterID,
			ICD10Code:   diagnosis.ICD10Code,
			Display:     diagnosis.Display,
			RecordedAt:  recorded,
		})
		if err != nil {
			s.handleSyncError(ctx, row, err)
			return
		}
		conditionID = result.ID
		if err := s.updateRow(ctx, row.id, `condition_id=$2`, conditionID); err != nil {
			slog.Warn("satusehat sync: persist condition id failed", "sync_id", row.id, "err", err)
			s.retryOrFail(ctx, row, "persist", true)
			return
		}
	}

	ended := visit.EndedAt
	if ended.IsZero() {
		ended = s.now()
	}
	if ended.After(s.now()) {
		ended = s.now()
	}
	_, err = client.UpdateEncounter(ctx, encounterID, satusehat.EncounterInput{
		IdentifierValue:      identifierValue,
		PatientIHS:           ihs,
		LocationID:           fc.LocationID,
		Status:               satusehat.EncounterFinished,
		StartsAt:             row.startedAt,
		EndsAt:               ended,
		DiagnosisConditionID: conditionID,
		History: []satusehat.StatusPeriod{
			{Status: satusehat.EncounterArrived, StartsAt: row.startedAt, EndsAt: row.startedAt},
			{Status: satusehat.EncounterInProgress, StartsAt: row.startedAt, EndsAt: ended},
			{Status: satusehat.EncounterFinished, StartsAt: ended, EndsAt: ended},
		},
	})
	if err != nil {
		s.handleSyncError(ctx, row, err)
		return
	}
	s.markSent(ctx, row, encounterID)
}

// resolveIHS returns the patient's IHS number: the stored one when
// present, otherwise an MPI lookup by the stored NIK, persisted
// sealed + verified. Neither value is logged or returned in errors.
func (s *Service) resolveIHS(ctx context.Context, client *satusehat.Client, patientID string) (string, error) {
	if ihs, ok, err := s.liveIdentifier(ctx, patientID, fieldcrypto.SystemIHSNumber); err != nil {
		return "", err
	} else if ok {
		return ihs, nil
	}
	nik, ok, err := s.liveIdentifier(ctx, patientID, fieldcrypto.SystemNIK)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", errIdentifierMissing
	}
	ref, err := client.LookupPatientByNIK(ctx, nik)
	if err != nil {
		return "", err
	}
	if err := s.storeResolvedIHS(ctx, patientID, ref.IHSNumber); err != nil {
		return "", err
	}
	return ref.IHSNumber, nil
}

var errIdentifierMissing = errors.New("satusehatsync: patient has no NIK or IHS recorded")

// handleSyncError classifies a failure: non-retryable answers
// dead-letter immediately with an honest code; transport/5xx/auth
// backoff retry with bounded exponential backoff.
func (s *Service) handleSyncError(ctx context.Context, row syncRow, err error) {
	switch {
	case errors.Is(err, errIdentifierMissing):
		s.markSkipped(ctx, row, SkipIdentifierMissing)
	case errors.Is(err, satusehat.ErrPatientNotFound):
		s.markFailed(ctx, row, "patient_not_found")
	case errors.Is(err, satusehat.ErrAmbiguousPatient):
		s.markFailed(ctx, row, "ambiguous_patient")
	case errors.Is(err, ErrIdentifierConflict):
		s.markFailed(ctx, row, "ihs_conflict")
	case errors.Is(err, satusehat.ErrAuthBackoff):
		s.retryOrFail(ctx, row, "auth_backoff", true)
	case errors.Is(err, satusehat.ErrNotConfigured):
		s.markFailed(ctx, row, "not_configured")
	default:
		var apiErr *satusehat.APIError
		if errors.As(err, &apiErr) {
			code := fmt.Sprintf("http_%d", apiErr.StatusCode)
			if apiErr.StatusCode >= 500 {
				s.retryOrFail(ctx, row, code, true)
			} else {
				// 4xx is a business-rule answer; retrying the same
				// payload cannot change it.
				s.markFailed(ctx, row, code)
			}
			return
		}
		s.retryOrFail(ctx, row, "transport", true)
	}
}

func (s *Service) maxAttempts() int {
	if s.MaxAttempts > 0 {
		return s.MaxAttempts
	}
	return DefaultMaxAttempts
}

// retryBackoff is the bounded exponential schedule between worker
// attempts: 1m, 5m, 15m, 1h, then capped at 1h. The client's own
// in-call retry (transport/5xx, 3 attempts) sits inside each worker
// attempt; this schedule spaces the attempts themselves.
func retryBackoff(attempt int) time.Duration {
	switch attempt {
	case 1:
		return time.Minute
	case 2:
		return 5 * time.Minute
	case 3:
		return 15 * time.Minute
	default:
		return time.Hour
	}
}

func (s *Service) retryOrFail(ctx context.Context, row syncRow, code string, retryable bool) {
	attempts := row.attempts + 1
	if !retryable || attempts >= s.maxAttempts() {
		s.markFailedWithAttempts(ctx, row, code, attempts)
		return
	}
	next := s.now().Add(retryBackoff(attempts))
	if _, err := s.pool.Exec(ctx, `
		UPDATE satusehat_encounter_sync
		   SET attempts=$2, last_error_code=$3, next_attempt_at=$4, updated_at=NOW()
		 WHERE id=$1 AND status='pending'`, row.id, attempts, code, next); err != nil {
		slog.Warn("satusehat sync: schedule retry failed", "sync_id", row.id, "err", err)
	}
}

func (s *Service) markFailed(ctx context.Context, row syncRow, code string) {
	s.markFailedWithAttempts(ctx, row, code, row.attempts+1)
}

func (s *Service) markFailedWithAttempts(ctx context.Context, row syncRow, code string, attempts int) {
	if _, err := s.pool.Exec(ctx, `
		UPDATE satusehat_encounter_sync
		   SET status='failed', attempts=$2, last_error_code=$3,
		       next_attempt_at=NULL, updated_at=NOW()
		 WHERE id=$1 AND status='pending'`, row.id, attempts, code); err != nil {
		slog.Warn("satusehat sync: mark failed failed", "sync_id", row.id, "err", err)
		return
	}
	s.logSyncFailed(ctx, row.facilityID, map[string]any{
		"status":   StatusFailed,
		"reason":   code,
		"attempts": attempts,
	})
}

func (s *Service) markSkipped(ctx context.Context, row syncRow, reason string) {
	if _, err := s.pool.Exec(ctx, `
		UPDATE satusehat_encounter_sync
		   SET status='skipped', skip_reason=$2, next_attempt_at=NULL, updated_at=NOW()
		 WHERE id=$1 AND status='pending'`, row.id, reason); err != nil {
		slog.Warn("satusehat sync: mark skipped failed", "sync_id", row.id, "err", err)
		return
	}
	s.logSyncSkipped(ctx, row.facilityID, map[string]any{
		"status": StatusSkipped,
		"reason": reason,
	})
}

func (s *Service) markAwaitingDiagnosis(ctx context.Context, row syncRow, encounterID string) {
	if _, err := s.pool.Exec(ctx, `
		UPDATE satusehat_encounter_sync
		   SET status='awaiting_diagnosis', encounter_id=$2,
		       attempts=attempts+1, last_error_code=NULL,
		       next_attempt_at=NULL, updated_at=NOW()
		 WHERE id=$1 AND status='pending'`, row.id, encounterID); err != nil {
		slog.Warn("satusehat sync: mark awaiting diagnosis failed", "sync_id", row.id, "err", err)
		return
	}
	s.logSynced(ctx, row.facilityID, map[string]any{
		"status": StatusAwaitingDiagnosis,
	})
}

func (s *Service) markSent(ctx context.Context, row syncRow, encounterID string) {
	if _, err := s.pool.Exec(ctx, `
		UPDATE satusehat_encounter_sync
		   SET status='sent', encounter_id=$2, attempts=attempts+1,
		       last_error_code=NULL, next_attempt_at=NULL,
		       sent_at=NOW(), updated_at=NOW()
		 WHERE id=$1 AND status='pending'`, row.id, encounterID); err != nil {
		slog.Warn("satusehat sync: mark sent failed", "sync_id", row.id, "err", err)
		return
	}
	s.logSynced(ctx, row.facilityID, map[string]any{
		"status": StatusSent,
	})
}

func (s *Service) updateRow(ctx context.Context, id, setClause string, value string) error {
	_, err := s.pool.Exec(ctx,
		`UPDATE satusehat_encounter_sync SET `+setClause+`, updated_at=NOW() WHERE id=$1`,
		id, value)
	return err
}

// The three sync audit helpers. Metadata carries status/reason codes
// only — never an identifier value, never a response body. Each
// action is a literal at its emission site, which is what the audit
// dropdown coverage test derives the emitted set from.
func (s *Service) logSynced(ctx context.Context, facilityID string, metadata map[string]any) {
	if s.audit == nil {
		return
	}
	s.audit.LogEvent(ctx, audit.Event{
		Action:       "satusehat.encounter.synced",
		ResourceType: "satusehat_sync",
		FacilityID:   facilityID,
		ActorType:    "system",
		Metadata:     audit.SanitizeMetadata(metadata),
	})
}

func (s *Service) logSyncFailed(ctx context.Context, facilityID string, metadata map[string]any) {
	if s.audit == nil {
		return
	}
	s.audit.LogEvent(ctx, audit.Event{
		Action:       "satusehat.encounter.sync_failed",
		ResourceType: "satusehat_sync",
		FacilityID:   facilityID,
		ActorType:    "system",
		Metadata:     audit.SanitizeMetadata(metadata),
	})
}

func (s *Service) logSyncSkipped(ctx context.Context, facilityID string, metadata map[string]any) {
	if s.audit == nil {
		return
	}
	s.audit.LogEvent(ctx, audit.Event{
		Action:       "satusehat.encounter.sync_skipped",
		ResourceType: "satusehat_sync",
		FacilityID:   facilityID,
		ActorType:    "system",
		Metadata:     audit.SanitizeMetadata(metadata),
	})
}

// IsUniqueViolation reports a Postgres unique violation (used by
// tests asserting the outbox dedupe indexes).
func IsUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}
