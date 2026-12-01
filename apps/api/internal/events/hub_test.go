package events

import (
	"encoding/json"
	"testing"
	"time"
)

// waitFrame reads one frame or fails the test after a short deadline. The
// hub drops to slow clients instead of blocking the publisher, so a test
// that reads too late can miss a frame it should have seen — the deadline
// keeps that failure loud instead of flaky.
func waitFrame(t *testing.T, c chan Frame) Frame {
	t.Helper()
	select {
	case f := <-c:
		return f
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for a hub frame")
		return Frame{}
	}
}

func TestHub_PublishIsQueueUpdated(t *testing.T) {
	h := NewHub()
	c := h.Subscribe()
	defer h.Unsubscribe(c)

	h.Publish(`{"facility_id":"f1","action":"queue_created"}`)

	f := waitFrame(t, c)
	if f.Event != "queue_updated" {
		t.Errorf("event = %q, want queue_updated", f.Event)
	}
	if f.Data != `{"facility_id":"f1","action":"queue_created"}` {
		t.Errorf("data = %q, want the published payload", f.Data)
	}
}

func TestHub_PublishBedUpdated(t *testing.T) {
	h := NewHub()
	c := h.Subscribe()
	defer h.Unsubscribe(c)

	stamp := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	h.PublishBedUpdated("fac-123", 3, 10, stamp)

	f := waitFrame(t, c)
	if f.Event != "bed_updated" {
		t.Fatalf("event = %q, want bed_updated", f.Event)
	}
	var payload struct {
		FacilityID    string `json:"facility_id"`
		AvailableBeds int    `json:"available_beds"`
		TotalBeds     int    `json:"total_beds"`
		BedsUpdatedAt string `json:"beds_updated_at"`
	}
	if err := json.Unmarshal([]byte(f.Data), &payload); err != nil {
		t.Fatalf("payload is not valid JSON: %v", err)
	}
	if payload.FacilityID != "fac-123" || payload.AvailableBeds != 3 || payload.TotalBeds != 10 {
		t.Errorf("payload = %+v, want fac-123 / 3 / 10", payload)
	}
	if payload.BedsUpdatedAt != "2026-12-01T10:00:00Z" {
		t.Errorf("beds_updated_at = %q, want RFC3339 of the stamp", payload.BedsUpdatedAt)
	}
}

func TestHub_UnsubscribeStopsDelivery(t *testing.T) {
	h := NewHub()
	c := h.Subscribe()
	h.Unsubscribe(c)

	h.Publish("after unsubscribe")
	select {
	case f, ok := <-c:
		if ok {
			t.Errorf("received frame %v after unsubscribe", f)
		}
		// Closed channel: the expected path.
	case <-time.After(200 * time.Millisecond):
		t.Error("channel was not closed after unsubscribe")
	}
}
