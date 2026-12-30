package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/sigap/sigap/apps/api/internal/audit"
	"github.com/sigap/sigap/apps/api/internal/identity"
)

// AuditHandler exposes the read side of the append-only audit log.
//
// P-18 (F-28): until this handler, audit_events was write-only — the API
// wrote hash-chained events on every security-relevant action and no
// endpoint or page ever read them back. The permission key audit.read
// existed (granted to super_admin since migration 0017) but was dead:
// no route carried it, so it gated nothing.
//
// Endpoints:
//
//	GET /api/v1/admin/audit-events -> ListAuditEvents
//
// Authorization is the router Registry's RequiredPolicy ("audit.read"),
// enforced by the RequirePermission middleware before this handler runs;
// the handler does no second authz check. That is deliberate and
// documented: audit.read is granted only to super_admin (unrestricted)
// today, so there is no facility scope to intersect. If audit.read is
// ever granted to a facility-scoped role, this endpoint MUST gain the
// same read-set intersection the notifications list applies — a scoped
// reader must never see another facility's rows.
//
// Privacy: the response carries NO raw PII. Metadata is stored sanitized
// (audit.Service strips PII keys at write time); actor identity is the
// app_users email only; IP and user-agent are stored hashed and are never
// serialised. The event hash is included so a reader can verify the chain
// offline; it is not sensitive.
type AuditHandler struct {
	pool  *pgxpool.Pool
	audit *audit.Service
}

// NewAuditHandler constructs the handler bound to the given pool. A nil
// pool is tolerated (the routing test constructs one to assert mux ⊆
// Registry); ListAuditEvents fails on it, exactly like the other
// handlers' nil-pool behaviour. Production always passes a real pool:
// main() only constructs this handler when dbPool != nil.
func NewAuditHandler(pool *pgxpool.Pool) *AuditHandler {
	return &AuditHandler{pool: pool}
}

// WithAudit attaches an optional audit service so reads of the log are
// themselves audited (action audit.list). A read that writes its own audit
// row is not a loop: the new row appears on the NEXT list, never in the
// response being built.
func (h *AuditHandler) WithAudit(a *audit.Service) *AuditHandler {
	h.audit = a
	return h
}

// AuditEventRow is one audit event as the admin reader sees it. The
// action_label is the human-readable Indonesian rendering of the action;
// unknown actions render as their raw action string, never blank, so a
// new action added by a later PR stays readable without a redeploy of
// this map.
// Seq/HashVersion/PreviousHash expose the v2 chain position so a reader
// can verify ordering and linkage without trusting the server. Seq is
// absent on pre-0022 legacy rows (hash_version 1), which are unverified
// history — see docs/operations/audit-chain.md.
type AuditEventRow struct {
	ID           string         `json:"id"`
	Seq          *int64         `json:"seq,omitempty"`
	HashVersion  int            `json:"hash_version"`
	PreviousHash *string        `json:"previous_hash,omitempty"`
	OccurredAt   time.Time      `json:"occurred_at"`
	ActorType    string         `json:"actor_type"`
	ActorEmail   *string        `json:"actor_email,omitempty"`
	Action       string         `json:"action"`
	ActionLabel  string         `json:"action_label"`
	ResourceType string         `json:"resource_type"`
	ResourceID   *string        `json:"resource_id,omitempty"`
	FacilityID   *string        `json:"facility_id,omitempty"`
	FacilityName *string        `json:"facility_name,omitempty"`
	RequestID    *string        `json:"request_id,omitempty"`
	Metadata     map[string]any `json:"metadata"`
	EventHash    *string        `json:"event_hash,omitempty"`
}

// auditActionLabels renders audit actions in plain Indonesian. The map
// covers every action the codebase emits today (see the audit grep in the
// P-18 PR body); the fallback is the raw action, so an action added later
// degrades to its machine name instead of an empty cell.
var auditActionLabels = map[string]string{
	"appointment.created":        "Janji temu dibuat",
	"appointment.cancelled":      "Janji temu dibatalkan",
	"appointment.cancel.denied":  "Pembatalan janji temu ditolak",
	"appointment.checked_in":     "Check-in janji temu",
	"appointment.claimed":        "Janji temu ditautkan ke akun",
	"appointment.claim.denied":   "Penautan janji temu ditolak",
	"appointment.status_updated": "Status janji temu diubah",
	"appointment.list":           "Daftar janji temu dilihat",
	"appointment.options":        "Pilihan janji temu dilihat",
	"consent.granted":            "Persetujuan diberikan",
	"consent.withdrawn":          "Persetujuan ditarik",
	"consent.withdraw.denied":    "Penarikan persetujuan ditolak",
	"facility.created":           "Fasilitas dibuat",
	"facility.updated":           "Fasilitas diubah",
	"facility.deactivated":       "Fasilitas dinonaktifkan",
	"facility.reactivated":       "Fasilitas diaktifkan kembali",
	"facility.deleted":           "Fasilitas dihapus",
	"facility.get":               "Detail fasilitas dilihat",
	"facility.list":              "Daftar fasilitas dilihat",
	"queue.generate":             "Nomor antrean dibuat",
	"queue_created":              "Nomor antrean dibuat",
	"queue.status_updated":       "Status antrean diubah",
	"queue.list":                 "Daftar antrean dilihat",
	"queue.read":                 "Detail antrean dilihat",
	"schedule.created":           "Jadwal dibuat",
	"schedule.updated":           "Jadwal diubah",
	"schedule.get":               "Detail jadwal dilihat",
	"schedule.list":              "Daftar jadwal dilihat",
	"schedule.options":           "Pilihan jadwal dilihat",
	"service_unit.created":       "Unit layanan dibuat",
	"service_unit.updated":       "Unit layanan diubah",
	"service_unit.get":           "Detail unit layanan dilihat",
	"service_unit.list":          "Daftar unit layanan dilihat",
	"practitioner.created":       "Praktisi dibuat",
	"practitioner.updated":       "Praktisi diubah",
	"practitioner.get":           "Detail praktisi dilihat",
	"practitioner.list":          "Daftar praktisi dilihat",
	"practitioner.options":       "Pilihan praktisi dilihat",
	"organization.created":       "Organisasi dibuat",
	"organization.updated":       "Organisasi diubah",
	"organization.get":           "Detail organisasi dilihat",
	"organization.list":          "Daftar organisasi dilihat",
	"user.list":                  "Daftar pengguna dilihat",
	"user.get":                   "Detail pengguna dilihat",
	"user.disabled":              "Pengguna dinonaktifkan",
	"user.enabled":               "Pengguna diaktifkan kembali",
	"user.role.granted":          "Peran diberikan",
	"user.role.revoked":          "Peran dicabut",
	"user.roles.update":          "Peran pengguna diubah",
	"role.list":                  "Daftar peran dilihat",
	"notification.list":          "Daftar notifikasi dilihat",
	"notification.get":           "Detail notifikasi dilihat",
	"notification.summary":       "Ringkasan notifikasi dilihat",
	"notification.retry":         "Pengiriman notifikasi diulang",
	"notification.cancel":        "Notifikasi dibatalkan",
	"patient.identifier.recorded":      "Nomor identitas pasien dicatat",
	"satusehat.encounter.synced":       "Kunjungan tersinkron ke SATUSEHAT",
	"satusehat.encounter.sync_failed":  "Sinkronisasi SATUSEHAT gagal",
	"satusehat.encounter.sync_skipped": "Sinkronisasi SATUSEHAT dilewati",
	"authz.denied":               "Akses ditolak (otorisasi)",
	"request_id.proof":           "Jejak permintaan diverifikasi",
	"request_id.proof_sync":      "Jejak permintaan disinkronkan",
	"audit.list":                 "Log audit dibaca",
	"audit.chain.genesis":        "Rantai audit v2 dimulai",
}

// AuditLabel renders one action in plain Indonesian, falling back to the
// raw action when the map has no entry.
func AuditLabel(action string) string {
	if label, ok := auditActionLabels[action]; ok {
		return label
	}
	return action
}

// ListAuditEvents handles GET /api/v1/admin/audit-events.
//
// Filters (all optional): action, actor_type, actor_user_id, facility_id,
// resource_type, request_id, from, to (RFC3339). Pagination: limit
// (default 100, max 500) and offset (default 0). Rows are newest-first,
// ordered by occurred_at DESC, id DESC so pagination is stable. The
// response carries the total count for the same filter set.
func (h *AuditHandler) ListAuditEvents(w http.ResponseWriter, r *http.Request) {
	actor := identity.ActorFromContext(r.Context())

	limit := 100
	if v := r.URL.Query().Get("limit"); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	offset := 0
	if v := r.URL.Query().Get("offset"); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n >= 0 {
			offset = n
		}
	}

	where, args, err := auditListWhere(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		h.log(actor, "audit.list", "error", err.Error())
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	var total int
	countSQL := `SELECT COUNT(*) FROM audit_events ae ` + where
	if err := h.pool.QueryRow(ctx, countSQL, args...).Scan(&total); err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil log audit.")
		h.log(actor, "audit.list", "error", err.Error())
		return
	}

	listSQL := `
		SELECT ae.id, ae.seq, ae.hash_version, ae.previous_hash,
		       ae.occurred_at, ae.actor_type,
		       COALESCE(u.email, ae.actor_label), ae.action,
		       ae.resource_type, ae.resource_id, ae.facility_id,
		       COALESCE(f.name, ae.facility_label),
		       ae.request_id, ae.metadata, ae.event_hash
		  FROM audit_events ae
		  LEFT JOIN app_users u ON u.id = ae.actor_user_id
		  LEFT JOIN facilities f ON f.id = ae.facility_id
		` + where + `
		 ORDER BY ae.occurred_at DESC, ae.id DESC
		 LIMIT $` + fmt.Sprintf("%d", len(args)+1) + ` OFFSET $` + fmt.Sprintf("%d", len(args)+2)
	rows, err := h.pool.Query(ctx, listSQL, append(append([]any{}, args...), limit, offset)...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil log audit.")
		h.log(actor, "audit.list", "error", err.Error())
		return
	}
	defer rows.Close()

	events := []AuditEventRow{}
	for rows.Next() {
		var row AuditEventRow
		var meta []byte
		if err := rows.Scan(&row.ID, &row.Seq, &row.HashVersion, &row.PreviousHash,
			&row.OccurredAt, &row.ActorType, &row.ActorEmail,
			&row.Action, &row.ResourceType, &row.ResourceID, &row.FacilityID,
			&row.FacilityName, &row.RequestID, &meta, &row.EventHash); err != nil {
			writeError(w, http.StatusInternalServerError, "Gagal mengambil log audit.")
			h.log(actor, "audit.list", "error", err.Error())
			return
		}
		row.ActionLabel = AuditLabel(row.Action)
		row.Metadata = map[string]any{}
		if len(meta) > 0 {
			_ = json.Unmarshal(meta, &row.Metadata)
		}
		events = append(events, row)
	}
	if err := rows.Err(); err != nil {
		writeError(w, http.StatusInternalServerError, "Gagal mengambil log audit.")
		h.log(actor, "audit.list", "error", err.Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"data":    events,
		"total":   total,
		"limit":   limit,
		"offset":  offset,
	})
	h.log(actor, "audit.list", "ok", fmt.Sprintf("count=%d total=%d", len(events), total))
}

// auditListWhere builds the WHERE clause (with $1..$n placeholders) and
// the argument list for the list filters. Invalid UUIDs and dates are
// refused with honest messages rather than silently ignored — a filter
// that cannot mean what the caller typed must not return an unfiltered
// list and look like it worked.
func auditListWhere(r *http.Request) (string, []any, error) {
	q := r.URL.Query()
	conds := []string{}
	args := []any{}
	add := func(cond string, v any) {
		args = append(args, v)
		conds = append(conds, fmt.Sprintf(cond, len(args)))
	}

	if v := strings.TrimSpace(q.Get("action")); v != "" {
		if len(v) > 128 {
			return "", nil, fmt.Errorf("Filter aksi terlalu panjang (maks 128 karakter).")
		}
		add("ae.action = $%d", v)
	}
	if v := strings.TrimSpace(q.Get("actor_type")); v != "" {
		if len(v) > 64 {
			return "", nil, fmt.Errorf("Filter jenis aktor terlalu panjang (maks 64 karakter).")
		}
		add("ae.actor_type = $%d", v)
	}
	if v := strings.TrimSpace(q.Get("actor_user_id")); v != "" {
		if _, err := uuid.Parse(v); err != nil {
			return "", nil, fmt.Errorf("ID pengguna tidak valid.")
		}
		add("ae.actor_user_id = $%d", v)
	}
	if v := strings.TrimSpace(q.Get("facility_id")); v != "" {
		if _, err := uuid.Parse(v); err != nil {
			return "", nil, fmt.Errorf("ID fasilitas tidak valid.")
		}
		add("ae.facility_id = $%d", v)
	}
	if v := strings.TrimSpace(q.Get("resource_type")); v != "" {
		if len(v) > 64 {
			return "", nil, fmt.Errorf("Filter jenis sumber daya terlalu panjang (maks 64 karakter).")
		}
		add("ae.resource_type = $%d", v)
	}
	if v := strings.TrimSpace(q.Get("request_id")); v != "" {
		if len(v) > 128 {
			return "", nil, fmt.Errorf("Filter request ID terlalu panjang (maks 128 karakter).")
		}
		add("ae.request_id = $%d", v)
	}
	from, err := parseOptionalTime(r, "from")
	if err != nil {
		return "", nil, err
	}
	if !from.IsZero() {
		add("ae.occurred_at >= $%d", from)
	}
	to, err := parseOptionalTime(r, "to")
	if err != nil {
		return "", nil, err
	}
	if !to.IsZero() {
		add("ae.occurred_at <= $%d", to)
	}

	where := ""
	if len(conds) > 0 {
		where = "WHERE " + strings.Join(conds, " AND ")
	}
	return where, args, nil
}

// AuditRouter dispatches the audit read surface. Only GET on the bare path
// exists today; anything else is a 404, not a silent fall-through to the
// list.
func (h *AuditHandler) AuditRouter(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/api/v1/admin/audit-events" {
		h.ListAuditEvents(w, r)
		return
	}
	writeError(w, http.StatusNotFound, "Rute audit tidak ditemukan.")
}

// log writes one audit event about the read itself (action audit.list).
// Best-effort like every other audit write: a nil service is a no-op.
func (h *AuditHandler) log(actor identity.Actor, action, status, detail string) {
	if h.audit == nil {
		return
	}
	h.audit.LogEvent(context.Background(), audit.Event{
		Action:       action,
		ResourceType: "audit",
		ActorType:    string(actor.Type),
		ActorUserID:  actor.AuditUserID(),
		Metadata: audit.SanitizeMetadata(map[string]any{
			"status": status,
			"detail": detail,
		}),
	})
}
