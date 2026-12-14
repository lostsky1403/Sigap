package handler

import "testing"

// P-24: the check-in conflict message must never show the raw status enum.
func TestAppointmentStatusLabelID(t *testing.T) {
	cases := map[string]string{
		"scheduled":  "terjadwal",
		"queued":     "sudah antre",
		"checked_in": "sudah check-in",
		"completed":  "selesai",
		"cancelled":  "dibatalkan",
		"no_show":    "tidak hadir",
		"":           "sudah berubah",
		"mystery":    "sudah berubah",
	}
	for status, want := range cases {
		if got := appointmentStatusLabelID(status); got != want {
			t.Errorf("appointmentStatusLabelID(%q) = %q, want %q", status, got, want)
		}
	}
}
