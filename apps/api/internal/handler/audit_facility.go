package handler

import "github.com/google/uuid"

// facilityIDString renders a facility UUID pointer as the string the audit
// writer threads into audit_events.facility_id, or "" when the pointer is
// nil or zero. audit.Service stores NULL for "", so call sites pass "" when
// no single facility is known (multi-facility lists, events that fail before
// the facility is resolved, and facility-less resources like users and
// organizations). Only a real facilities(id) UUID may ever be passed here —
// never a schedule, appointment, or practitioner id.
func facilityIDString(id *uuid.UUID) string {
	if id == nil || *id == uuid.Nil {
		return ""
	}
	return id.String()
}
