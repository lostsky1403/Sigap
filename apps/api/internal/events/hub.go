package events

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"
)

// Hub is a minimal in-memory broadcaster for Server-Sent Events.
//
// It carries two event types, both named in the frame so a subscriber can
// tell them apart without parsing the payload first:
//
//   - queue_updated: a queue was generated (payload: facility_id, action).
//     Published from the queue handler; bed counts do not change on it.
//   - bed_updated: an operator changed a facility's bed counts (payload:
//     facility_id, available_beds, total_beds, beds_updated_at). Published
//     from the admin facility update path, only when the bed fields change.
//
// Bed counts are operator-maintained values: there is no sync from SIMRS or
// any other system. The hub only broadcasts what an operator typed.
type Hub struct {
	mu        sync.RWMutex
	clients   map[chan Frame]struct{}
	broadcast chan Frame
}

// Frame is one SSE event: its name plus the JSON payload.
type Frame struct {
	Event string
	Data  string
}

func NewHub() *Hub {
	h := &Hub{
		clients:   make(map[chan Frame]struct{}),
		broadcast: make(chan Frame, 32),
	}
	go h.run()
	return h
}

func (h *Hub) run() {
	for msg := range h.broadcast {
		h.mu.RLock()
		for c := range h.clients {
			select {
			case c <- msg:
			default:
				// slow client, drop
			}
		}
		h.mu.RUnlock()
	}
}

func (h *Hub) publish(event, data string) {
	select {
	case h.broadcast <- Frame{Event: event, Data: data}:
	default:
	}
}

// Publish broadcasts a queue event to SSE subscribers. Kept for the queue
// handler, which has no bed data to attach.
func (h *Hub) Publish(msg string) {
	h.publish("queue_updated", msg)
}

// bedUpdatedPayload is the JSON body of a bed_updated event. beds_updated_at
// is the facilities.last_updated value the database holds after the update,
// so a subscriber that applies the payload shows exactly what the server
// stored — not a client-side clock reading.
type bedUpdatedPayload struct {
	FacilityID    string `json:"facility_id"`
	AvailableBeds int    `json:"available_beds"`
	TotalBeds     int    `json:"total_beds"`
	BedsUpdatedAt string `json:"beds_updated_at"`
}

// PublishBedUpdated broadcasts that a facility's bed counts changed. A
// marshal failure is impossible for this struct (all fields are plain
// values), so a nil error is never expected — but a failed marshal must
// never crash the update path, so it is swallowed here.
func (h *Hub) PublishBedUpdated(facilityID string, availableBeds, totalBeds int, updatedAt time.Time) {
	payload, err := json.Marshal(bedUpdatedPayload{
		FacilityID:    facilityID,
		AvailableBeds: availableBeds,
		TotalBeds:     totalBeds,
		BedsUpdatedAt: updatedAt.UTC().Format(time.RFC3339),
	})
	if err != nil {
		return
	}
	h.publish("bed_updated", string(payload))
}

// Subscribe returns a channel that will receive frames.
// Caller must unregister when done.
func (h *Hub) Subscribe() chan Frame {
	c := make(chan Frame, 8)
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	return c
}

func (h *Hub) Unsubscribe(c chan Frame) {
	h.mu.Lock()
	delete(h.clients, c)
	close(c)
	h.mu.Unlock()
}

// ServeSSE is a http.HandlerFunc that streams events to the client.
func (h *Hub) ServeSSE(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}

	c := h.Subscribe()
	defer h.Unsubscribe(c)

	// send a comment to keep connection alive in some proxies
	fmt.Fprintf(w, ": connected to Sigap queue events\n\n")
	flusher.Flush()

	for {
		select {
		case <-r.Context().Done():
			return
		case msg, ok := <-c:
			if !ok {
				return
			}
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", msg.Event, msg.Data)
			flusher.Flush()
		}
	}
}

// Bus is the default global hub for simplicity in this scaffold.
// In a larger app you would inject the hub.
var Bus = NewHub()
