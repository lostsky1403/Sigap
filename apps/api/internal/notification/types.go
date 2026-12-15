// Package notification implements the Sigap notification outbox
// foundation. It is privacy-first by construction:
//
//   - The raw patient contact is consumed transiently by Enqueue, used to
//     compute a deterministic keyed HMAC hash (field-key notify subkey,
//     Fase 3 slice 2) and a masked representation,
//     and then discarded. The raw contact is never persisted, never
//     returned to callers, and never logged.
//   - The masked representation is the only contact-shape field stored
//     in notification_outbox and is the only contact field returned by
//     the admin API.
//   - Subjects and bodies are checked against a denylist that rejects
//     raw-phone-like digit sequences. The same check is also enforced
//     at the database layer (CHECK constraints) for defence in depth.
//   - All audit events are written through audit.Service.SanitizeMetadata
//     with keys that do not include phone, name, email, address, or
//     patient display fields.
//
// The only delivery provider shipped in this package is DevProvider, an
// offline, deterministic simulator. Real vendor providers (Twilio,
// WhatsApp Cloud API, SMTP, SendGrid, …) are intentionally NOT shipped
// and are deferred to a later phase.
package notification

import (
	"errors"
	"time"

	"github.com/google/uuid"
)

// Channel is the transport channel for a notification. The only
// production-meaningful value in this milestone is ChannelDev; the
// others exist as enum members so that future providers can be wired
// without a database migration.
type Channel string

const (
	ChannelDev      Channel = "dev"
	ChannelSMS      Channel = "sms"
	ChannelWhatsApp Channel = "whatsapp"
	ChannelEmail    Channel = "email"
)

// Valid returns true if c is one of the four declared channels.
func (c Channel) Valid() bool {
	switch c {
	case ChannelDev, ChannelSMS, ChannelWhatsApp, ChannelEmail:
		return true
	}
	return false
}

// Status is the lifecycle of an outbox row. Transitions:
//
//	pending → processing → delivered
//	pending → processing → failed → pending (retry)
//	pending → cancelled
//	failed  → cancelled
type Status string

const (
	StatusPending    Status = "pending"
	StatusProcessing Status = "processing"
	StatusDelivered  Status = "delivered"
	StatusFailed     Status = "failed"
	StatusCancelled  Status = "cancelled"
)

// Valid returns true if s is one of the five declared statuses.
func (s Status) Valid() bool {
	switch s {
	case StatusPending, StatusProcessing, StatusDelivered, StatusFailed, StatusCancelled:
		return true
	}
	return false
}

// AllStatuses returns the canonical list of all Status values. It is
// used by the admin handler to validate the ?status= query parameter
// against a fixed allow-list — unknown values are rejected with 400.
// The returned slice is in declaration order.
func AllStatuses() []string {
	return []string{
		string(StatusPending),
		string(StatusProcessing),
		string(StatusDelivered),
		string(StatusFailed),
		string(StatusCancelled),
	}
}

// AllChannels returns the canonical list of all Channel values. It is
// used by the admin handler to validate the ?channel= query parameter
// against a fixed allow-list — unknown values are rejected with 400.
// The returned slice is in declaration order.
func AllChannels() []string {
	return []string{
		string(ChannelDev),
		string(ChannelSMS),
		string(ChannelWhatsApp),
		string(ChannelEmail),
	}
}

// RecipientType is who the notification is for.
type RecipientType string

const (
	RecipientPatient       RecipientType = "patient"
	RecipientStaff         RecipientType = "staff"
	RecipientFacilityAdmin RecipientType = "facility_admin"
)

// Valid returns true if t is one of the three declared recipient types.
func (t RecipientType) Valid() bool {
	switch t {
	case RecipientPatient, RecipientStaff, RecipientFacilityAdmin:
		return true
	}
	return false
}

// EnqueueInput is the only input the service accepts. RecipientContact
// is the raw contact (e.g. `+6281234567890`); the service computes the
// mask and the hash and discards the raw value before returning.
type EnqueueInput struct {
	FacilityID          *uuid.UUID
	Channel             Channel
	TemplateKey         string
	Subject             string
	BodyTemplate       string
	TemplateVars       map[string]string // allow-listed vars for RenderTemplate; e.g. {"queue_number": "RSK-0001"}
	RecipientType       RecipientType
	RecipientContact    string // raw; transient; never persisted or returned
	RelatedResourceType string // e.g. "appointment" (audit-only metadata)
	RelatedResourceID   string // opaque ID string for the related resource
}

// OutboxRow is the post-mask, post-hash view of a notification_outbox
// row. It deliberately omits RecipientContactHash: the hash is an
// internal dedup key and is never returned to API callers.
type OutboxRow struct {
	ID                     uuid.UUID     `json:"id"`
	FacilityID             *uuid.UUID    `json:"facility_id,omitempty"`
	Channel                Channel       `json:"channel"`
	TemplateKey            string        `json:"template_key"`
	Subject                string        `json:"subject"`
	BodyTemplate           string        `json:"body_template"`
	RecipientType          RecipientType `json:"recipient_type"`
	RecipientContactMasked string        `json:"recipient_contact_masked"`
	Status                 Status        `json:"status"`
	AttemptCount           int           `json:"attempt_count"`
	NextAttemptAt          time.Time     `json:"next_attempt_at"`
	LastErrorCode          *string       `json:"last_error_code,omitempty"`
	RelatedResourceType    *string       `json:"related_resource_type,omitempty"`
	RelatedResourceID      *string       `json:"related_resource_id,omitempty"`
	CreatedAt              time.Time     `json:"created_at"`
	UpdatedAt              time.Time     `json:"updated_at"`
}

// DeliveryAttemptRow is the append-only audit of one delivery attempt.
type DeliveryAttemptRow struct {
	ID                      uuid.UUID `json:"id"`
	OutboxID                uuid.UUID `json:"outbox_id"`
	AttemptNumber           int       `json:"attempt_number"`
	Channel                 Channel   `json:"channel"`
	Status                  Status    `json:"status"`
	ProviderResponseExcerpt *string   `json:"provider_response_excerpt,omitempty"`
	ErrorCode               *string   `json:"error_code,omitempty"`
	AttemptedAt             time.Time `json:"attempted_at"`
	DurationMs              *int      `json:"duration_ms,omitempty"`
}

// ListParams is the input contract for Service.List. The zero value of
// every field is treated as "no filter" — the SQL is built to use the
// empty / zero value as a pass-through, so callers do not need to
// distinguish "not provided" from "explicitly empty".
//
// The string fields (Status, Channel, TemplateKey) are validated by the
// HTTP handler against the AllStatuses / AllChannels allow-lists (or
// passed through verbatim for TemplateKey, which is a primary-key
// equality match via pgx parameter binding). The time fields use the
// zero value to mean "no bound" — the SQL casts them to timestamptz and
// the IS NULL guard is checked before comparison.
type ListParams struct {
	FacilityIDs  []uuid.UUID
	Unrestricted bool
	Limit        int
	Status       string
	Channel      string
	TemplateKey  string
	CreatedFrom  time.Time
	CreatedTo    time.Time
}

type SummaryParams struct {
	FacilityIDs  []uuid.UUID
	Unrestricted bool
}

// SummaryItem is one row of the aggregated per-status count returned by
// Service.Summary. The HTTP layer flattens these into a
// map[string]int (status -> count) keyed by Status.
type SummaryItem struct {
	Status string
	Count  int
}

// RunResult summarises one RunOnce invocation. It is the structured
// counter set returned to callers and the slog layer. The dry-run /
// preview mode populates only InspectedPending; the other fields
// remain exactly zero in that mode.
//
// Semantics per field:
//
//   - InspectedPending: eligible pending rows seen before any
//     mutation. In real mode this equals the number of rows returned
//     by claim(). In preview mode this is the total number of rows
//     matching the eligibility WHERE clause (status='pending' AND
//     next_attempt_at <= NOW()).
//
//   - Claimed: rows transitioned to status='processing' by claim().
//     Always 0 in preview / dry-run mode (claim is not invoked).
//
//   - Delivered: rows for which the provider reported StatusDelivered.
//     Always 0 in preview / dry-run mode (provider.Deliver is not
//     invoked).
//
//   - Failed: rows for which the provider reported StatusFailed.
//     Always 0 in preview / dry-run mode.
//
//   - Retried: rows that failed but were rescheduled for retry
//     (i.e. attempt < MaxAttempts). Always 0 in preview / dry-run mode.
//
//   - Skipped: rows intentionally skipped between claim and process.
//     Always 0 in the current code; reserved for future eligibility
//     filters (e.g. stale-row detection). The field exists so the
//     log line shape is stable when such filters are added.
//
// Dry-run invariants: when RunOnce is called with preview=true, only
// InspectedPending is populated; Claimed, Delivered, Failed, Retried,
// and Skipped are always exactly zero. This is a load-bearing
// property — see TestWorker_PreviewMode_DoesNotCallClaim and the
// Ops Runbook's dry-run sample output.
type RunResult struct {
	InspectedPending int
	Claimed          int
	Delivered        int
	Failed           int
	Retried          int
	Skipped          int
}

// Domain-level errors. The HTTP handler maps these to status codes.
var (
	ErrEmptySubject          = errors.New("notification: empty subject")
	ErrEmptyBodyTemplate     = errors.New("notification: empty body_template")
	ErrEmptyTemplateKey      = errors.New("notification: empty template_key")
	ErrInvalidChannel        = errors.New("notification: invalid channel")
	ErrInvalidStatus         = errors.New("notification: invalid status")
	ErrInvalidRecipientType  = errors.New("notification: invalid recipient_type")
	ErrEmptyRecipientContact = errors.New("notification: empty recipient contact")
	ErrSubjectLeakPhone      = errors.New("notification: subject contains raw-phone-like digits")
	ErrBodyLeakPhone         = errors.New("notification: body_template contains raw-phone-like digits")
	ErrInvalidState          = errors.New("notification: operation not allowed in current state")
	ErrNotFound              = errors.New("notification: not found")
	// ErrConsentWithdrawn is returned by Enqueue when the appointment the
	// send is about has a withdrawn booking consent (P-18, finding #4
	// L5.2). A withdrawn consent refuses the send; it is not retried as
	// a transient failure.
	ErrConsentWithdrawn = errors.New("notification: consent withdrawn for this appointment")
	// ErrConsentExpired is returned by Enqueue when the booking consent
	// for the appointment has lapsed (Fase 3 slice 5: expires_at =
	// appointment + 30 days on new rows). Like a withdrawal it refuses
	// the send and is not retried; legacy rows with expires_at NULL
	// never expire by this gate.
	ErrConsentExpired = errors.New("notification: consent expired for this appointment")
)
