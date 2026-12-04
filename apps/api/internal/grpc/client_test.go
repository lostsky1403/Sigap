package grpc

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/sigap/sigap/apps/api/internal/service"
)

// mapEngineError must translate the engine's NotFound "Fasilitas tidak
// aktif" into the typed sentinel (handlers answer 409), while every other
// engine failure stays a wrapped "rust engine error" for a 500. The
// status survives fmt.Errorf %w wrapping, which is how the generated stub
// hands the error up — so the mapping is tested through a wrapped error,
// not a bare status.
func TestMapEngineError_InactiveFacility_ReturnsSentinel(t *testing.T) {
	err := fmt.Errorf("transport: %w", status.Error(codes.NotFound, "Fasilitas tidak aktif"))
	mapped := mapEngineError(err)
	if !errors.Is(mapped, service.ErrFacilityInactive) {
		t.Fatalf("expected errors.Is(mapped, ErrFacilityInactive), got %v", mapped)
	}
}

func TestMapEngineError_OtherNotFound_StaysWrapped(t *testing.T) {
	err := status.Error(codes.NotFound, "Fasilitas tidak ditemukan")
	mapped := mapEngineError(err)
	if errors.Is(mapped, service.ErrFacilityInactive) {
		t.Fatalf("a different NotFound message must not map to ErrFacilityInactive, got %v", mapped)
	}
	if !strings.HasPrefix(mapped.Error(), "rust engine error: ") {
		t.Errorf("expected wrapped rust engine error, got %v", mapped)
	}
}

func TestMapEngineError_OtherCodes_StayWrapped(t *testing.T) {
	err := status.Error(codes.Unavailable, "engine down")
	mapped := mapEngineError(err)
	if errors.Is(mapped, service.ErrFacilityInactive) {
		t.Fatalf("Unavailable must not map to ErrFacilityInactive, got %v", mapped)
	}
	if !strings.HasPrefix(mapped.Error(), "rust engine error: ") {
		t.Errorf("expected wrapped rust engine error, got %v", mapped)
	}
}
