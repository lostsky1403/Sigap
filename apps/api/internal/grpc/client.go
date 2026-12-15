package grpc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	pb "github.com/sigap/sigap/apps/api/internal/pb/queueenginepb"

	"github.com/sigap/sigap/apps/api/internal/fieldcrypto"
	"github.com/sigap/sigap/apps/api/internal/service"
)

// grpcQueueService is the real implementation of QueueService that talks to the
// Rust engine over gRPC. It provides full "micro-second traceability" by
// surfacing the processing_time from the engine.
type grpcQueueService struct {
	client pb.QueueEngineClient
	conn   *grpc.ClientConn
}

// NewGRPCQueueService dials the Rust engine (e.g. "localhost:50051" or from env).
// Supports TLS via SIGAP_GRPC_TLS env var; defaults to insecure for local dev
// with a loud warning. Production MUST set SIGAP_GRPC_TLS=true and provide certs.
func NewGRPCQueueService(addr string) (service.QueueService, error) {
	var creds credentials.TransportCredentials
	if os.Getenv("SIGAP_GRPC_TLS") == "true" {
		// Production TLS: load system CA certs or custom cert paths.
		// TODO: add client cert + CA path flags when mTLS is wired.
		var err error
		creds, err = credentials.NewClientTLSFromFile("/etc/sigap/certs/ca.crt", "")
		if err != nil {
			return nil, fmt.Errorf("load TLS credentials: %w", err)
		}
	} else {
		slog.Warn("gRPC using insecure transport (dev only); set SIGAP_GRPC_TLS=true in production",
			"addr", addr)
		creds = insecure.NewCredentials()
	}
	conn, err := grpc.Dial(addr, grpc.WithTransportCredentials(creds))
	if err != nil {
		return nil, fmt.Errorf("dial rust engine at %s: %w", addr, err)
	}
	// NOTE: conn is intentionally not closed here for scaffold simplicity.
	// In real deployment use a managed connection or grpc.NewClient with proper lifecycle.
	return &grpcQueueService{client: pb.NewQueueEngineClient(conn), conn: conn}, nil
}

func (g *grpcQueueService) Generate(ctx context.Context, input service.GenerateInput) (service.GenerateResult, error) {
	// Fase 3 slice 1: seal the patient name/phone here, in the only
	// process that holds the field key. The engine stores the
	// envelopes + blind index opaque and writes no plaintext patient
	// columns. A missing/broken key fails generation closed — the
	// alternative (engine writes plaintext) is exactly what this
	// slice removes.
	ring, err := fieldcrypto.FromEnv()
	if err != nil {
		return service.GenerateResult{}, fmt.Errorf("field encryption unavailable: %w", err)
	}
	canonicalPhone, err := fieldcrypto.NormalizePhoneID(input.Patient.Phone)
	if err != nil {
		return service.GenerateResult{}, fmt.Errorf("patient phone cannot be canonicalised for blind index: %w", err)
	}
	nameEnc, err := ring.Encrypt("patients", "full_name", input.Patient.FullName)
	if err != nil {
		return service.GenerateResult{}, err
	}
	phoneEnc, err := ring.Encrypt("patients", "phone", canonicalPhone)
	if err != nil {
		return service.GenerateResult{}, err
	}
	phoneBlind := ring.Blind(fieldcrypto.DomainPhone, canonicalPhone)
	// Fase 3 slice 2: the medical_records row seals under its own AAD
	// (medical_records|patient_phone); the blind index is the shared
	// phone-domain index, identical to the patient row's.
	medicalPhoneEnc, err := ring.Encrypt("medical_records", "patient_phone", canonicalPhone)
	if err != nil {
		return service.GenerateResult{}, err
	}
	req := &pb.GenerateQueueRequest{
		FacilityId:                 input.FacilityID,
		CheckInExistingAppointment: input.CheckInExistingAppointment,
		Patient: &pb.PatientInfo{
			FullName:          input.Patient.FullName,
			Phone:             input.Patient.Phone,
			FullNameEnc:       &nameEnc,
			PhoneEnc:          &phoneEnc,
			PhoneBlind:        &phoneBlind,
			MedicalPhoneEnc:   &medicalPhoneEnc,
			MedicalPhoneBlind: &phoneBlind,
		},
	}

	// Handle optional fields (proto3 optional -> *string in Go)
	if input.Patient.Gender != "" {
		g := input.Patient.Gender
		req.Patient.Gender = &g
	}
	if input.Patient.DateOfBirth != "" {
		d := input.Patient.DateOfBirth
		req.Patient.DateOfBirth = &d
	}

	resp, err := g.client.GenerateQueueNumber(ctx, req)
	if err != nil {
		// The Rust engine returns clean tonic::Status; map the one
		// rejection callers can act on (inactive facility) to the typed
		// sentinel so handlers answer 409, not a generic 500. Every other
		// engine failure stays a wrapped error for the handler to treat
		// as a 500.
		return service.GenerateResult{}, mapEngineError(err)
	}

	// The engine reports -1 when it cannot compute an estimate from real
	// queue data. The wire contract is nil ("no estimate", omitted) rather
	// than a negative number.
	var estimatedWait *int
	if resp.EstimatedWaitMinutes >= 0 {
		v := int(resp.EstimatedWaitMinutes)
		estimatedWait = &v
	}

	return service.GenerateResult{
		TicketID:             resp.TicketId,
		FormattedNumber:      resp.FormattedNumber,
		Status:               resp.Status,
		RegisteredAt:         resp.RegisteredAt,
		EstimatedWaitMinutes: estimatedWait,
		ProcessingTime:       fmt.Sprintf("%dµs", resp.ProcessingTimeMicros),
		Signature:            resp.Signature,
	}, nil
}

// mapEngineError translates an engine rejection into the error the handler
// should see. The engine refuses queue generation for an inactive facility
// with NotFound "Fasilitas tidak aktif" (unless the request is a check-in of
// a pre-existing appointment); that is a state the caller can understand,
// so it becomes the typed service.ErrFacilityInactive sentinel (handlers
// answer 409). The status is found with errors.As, not status.FromError:
// FromError only inspects the top-level error, so a wrapped status (e.g.
// from a future retry layer) would otherwise slip through as a 500. Any
// other engine failure is returned wrapped as before, for the handler to
// treat as a 500.
func mapEngineError(err error) error {
	var gs interface{ GRPCStatus() *status.Status }
	if errors.As(err, &gs) {
		if st := gs.GRPCStatus(); st != nil && st.Code() == codes.NotFound && st.Message() == "Fasilitas tidak aktif" {
			return fmt.Errorf("%w: %s", service.ErrFacilityInactive, st.Message())
		}
	}
	return fmt.Errorf("rust engine error: %w", err)
}

// Probe checks gRPC connectivity by verifying the connection state and
// performing a lightweight grpc.Ping (if supported) or state check.
func (g *grpcQueueService) Probe(ctx context.Context) error {
	if g.conn == nil {
		return fmt.Errorf("grpc connection not initialized")
	}
	if g.conn.GetState() == connectivity.Ready {
		return nil
	}
	// IDLE is the normal lazy-dial / post-idle state and must not be treated
	// as unavailable without first attempting (re)connection. Without an
	// explicit Connect, WaitForStateChange below would time out on a healthy
	// but idle backend and flap readyz to 503.
	g.conn.Connect()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for {
		state := g.conn.GetState()
		if state == connectivity.Ready {
			return nil
		}
		if state == connectivity.Shutdown {
			return fmt.Errorf("grpc connection shutdown")
		}
		if !g.conn.WaitForStateChange(ctx, state) {
			return fmt.Errorf("grpc connection state %s (timeout)", g.conn.GetState())
		}
	}
}
