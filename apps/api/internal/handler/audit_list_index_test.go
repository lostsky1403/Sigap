package handler

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// ---------------------------------------------------------------------------
// DEFECT 2 (8 Dec 2026): /admin/audit never loaded and the admin lists
// took 30-40 s. The diagnosis blamed pool starvation + missing
// timeouts, not the audit query — but that claim has to be pinned, not
// trusted. This test seeds a realistic audit volume and proves the
// exact list query the handler runs (audit.go ListAuditEvents) is
// served by the idx_audit_events_occurred_at index, in both its
// unfiltered and facility-filtered shapes, instead of a sequential
// scan that would grow linearly with the append-only log.
//
// If this test ever fails, the fix is a migration adding the index the
// planner needs — not a bigger pool. (At the time of writing, 60k
// seeded rows in the throwaway DB answer the list in <1 ms via the
// index and the filtered COUNT in ~5 ms via the facility bitmap;
// COUNT(*) unfiltered still seq-scans, 12 ms at 60k rows, which is
// inherent to counting the whole table and not the defect.)
// ---------------------------------------------------------------------------

func TestAuditList_UsesOccurredAtIndex(t *testing.T) {
	pool, cleanup := newScopeTestPool(t)
	defer cleanup()
	ctx := context.Background()

	facilityID := "11111111-1111-1111-1111-111111111111"
	if _, err := pool.Exec(ctx, `
		INSERT INTO facilities (id, name, type, address, kecamatan, kabupaten_kota, provinsi, phone, short_code)
		VALUES ($1, 'Faskes EXPLAIN', 'puskesmas', 'Jl EXPLAIN', 'Kec', 'Kota', 'Prov', '0800', 'EX')`,
		facilityID); err != nil {
		t.Fatalf("seed facility: %v", err)
	}

	// Enough rows that a sequential scan is a real alternative the
	// planner could choose: with a handful of rows every plan is a
	// seq scan and the test would prove nothing.
	const rows = 10000
	if _, err := pool.Exec(ctx, `
		INSERT INTO audit_events (actor_type, action, resource_type, resource_id, facility_id, request_id, occurred_at)
		SELECT 'user',
		       (ARRAY['facility.list','appointment.list','audit.list','queue.list','schedule.list'])[1 + (i % 5)],
		       'facility', 'res-' || i,
		       CASE WHEN i % 3 = 0 THEN $1::uuid ELSE NULL END,
		       'req_' || i,
		       NOW() - (i || ' minutes')::interval
		  FROM generate_series(1, $2) AS i`,
		facilityID, rows); err != nil {
		t.Fatalf("seed audit events: %v", err)
	}
	if _, err := pool.Exec(ctx, `ANALYZE audit_events`); err != nil {
		t.Fatalf("analyze: %v", err)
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
		%s
		 ORDER BY ae.occurred_at DESC, ae.id DESC
		 LIMIT 100 OFFSET 0`

	explain := func(t *testing.T, where string, args ...any) string {
		t.Helper()
		query := fmt.Sprintf(listSQL, where)
		rows, err := pool.Query(ctx, "EXPLAIN "+query, args...)
		if err != nil {
			t.Fatalf("explain: %v", err)
		}
		defer rows.Close()
		var plan strings.Builder
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatalf("scan explain: %v", err)
			}
			plan.WriteString(line)
			plan.WriteString("\n")
		}
		if err := rows.Err(); err != nil {
			t.Fatalf("explain rows: %v", err)
		}
		return plan.String()
	}

	for _, tc := range []struct {
		name  string
		where string
		args  []any
	}{
		{"unfiltered", "", nil},
		{"facility-filtered", "WHERE ae.facility_id = $1", []any{facilityID}},
		{"action-filtered", "WHERE ae.action = $1", []any{"audit.list"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := explain(t, tc.where, tc.args...)
			if !strings.Contains(plan, "Index Scan using idx_audit_events_occurred_at") {
				t.Fatalf("audit list plan does not use idx_audit_events_occurred_at:\n%s", plan)
			}
			if strings.Contains(plan, "Seq Scan on audit_events") {
				t.Fatalf("audit list falls back to a sequential scan:\n%s", plan)
			}
		})
	}
}
