package grpc

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"

	pb "github.com/sigap/sigap/apps/api/internal/pb/queueenginepb"
)

// Fase 3 slice 6: api -> engine gRPC carries plaintext patient name/phone
// (plus the sealed envelopes), so outside local it must be mTLS with peer
// verification, and a wrong CA or a missing client certificate must be
// rejected — never a silent downgrade to insecure.

type testCA struct {
	cert *x509.Certificate
	key  *rsa.PrivateKey
	pem  []byte
}

func makeCA(t *testing.T, cn string) testCA {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber:          big.NewInt(time.Now().UnixNano()),
		Subject:               pkix.Name{CommonName: cn},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return testCA{cert: parsed, key: key, pem: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

func (ca testCA) leaf(t *testing.T, cn string) (certPEM, keyPEM []byte) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano() + 1),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     []string{cn, "localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

type stubEngine struct {
	pb.UnimplementedQueueEngineServer
}

// startMTLSEngine runs a gRPC server that requires a client certificate
// chaining to ca, mirroring the Rust engine's slice-6 posture.
func startMTLSEngine(t *testing.T, ca testCA) string {
	t.Helper()
	certPEM, keyPEM := ca.leaf(t, "rust-engine")
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca.pem) {
		t.Fatal("append CA")
	}
	creds := credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{pair},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    pool,
		MinVersion:   tls.VersionTLS12,
	})
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.Creds(creds))
	pb.RegisterQueueEngineServer(srv, stubEngine{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	return lis.Addr().String()
}

func writeClientFiles(t *testing.T, ca testCA) (caFile, certFile, keyFile string) {
	t.Helper()
	dir := t.TempDir()
	certPEM, keyPEM := ca.leaf(t, "api")
	caFile = filepath.Join(dir, "ca.crt")
	certFile = filepath.Join(dir, "cert.pem")
	keyFile = filepath.Join(dir, "key.pem")
	for path, data := range map[string][]byte{caFile: ca.pem, certFile: certPEM, keyFile: keyPEM} {
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return caFile, certFile, keyFile
}

func setTLSEnv(t *testing.T, caFile, certFile, keyFile string) {
	t.Helper()
	t.Setenv("SIGAP_ENV", "production")
	t.Setenv("SIGAP_GRPC_TLS", "true")
	t.Setenv("SIGAP_INTERNAL_TLS_CA_FILE", caFile)
	t.Setenv("SIGAP_INTERNAL_TLS_CERT_FILE", certFile)
	t.Setenv("SIGAP_INTERNAL_TLS_KEY_FILE", keyFile)
}

func TestGRPCMTLS_CorrectPeerAccepted(t *testing.T) {
	ca := makeCA(t, "sigap-internal-ca")
	addr := startMTLSEngine(t, ca)
	caF, certF, keyF := writeClientFiles(t, ca)
	setTLSEnv(t, caF, certF, keyF)
	svc, err := NewGRPCQueueService(addr)
	if err != nil {
		t.Fatalf("NewGRPCQueueService: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := svc.Probe(ctx); err != nil {
		t.Fatalf("Probe against mTLS engine with correct CA+client cert: %v", err)
	}
}

func TestGRPCMTLS_WrongCARejected(t *testing.T) {
	ca := makeCA(t, "sigap-internal-ca")
	other := makeCA(t, "attacker-ca")
	addr := startMTLSEngine(t, ca)
	// Client trusts (and presents a cert from) a different CA: the server
	// certificate must fail verification and the connection never readies.
	caF, certF, keyF := writeClientFiles(t, other)
	setTLSEnv(t, caF, certF, keyF)
	svc, err := NewGRPCQueueService(addr)
	if err != nil {
		t.Fatalf("NewGRPCQueueService: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := svc.Probe(ctx); err == nil {
		t.Fatal("Probe succeeded against engine whose cert chains to an untrusted CA")
	}
}

func TestGRPCMTLS_MissingCertFilesFailClosed(t *testing.T) {
	t.Setenv("SIGAP_ENV", "production")
	t.Setenv("SIGAP_GRPC_TLS", "true")
	t.Setenv("SIGAP_INTERNAL_TLS_CA_FILE", filepath.Join(t.TempDir(), "missing-ca.crt"))
	t.Setenv("SIGAP_INTERNAL_TLS_CERT_FILE", filepath.Join(t.TempDir(), "missing-cert.pem"))
	t.Setenv("SIGAP_INTERNAL_TLS_KEY_FILE", filepath.Join(t.TempDir(), "missing-key.pem"))
	if _, err := NewGRPCQueueService("127.0.0.1:50051"); err == nil {
		t.Fatal("NewGRPCQueueService succeeded with missing TLS files in production")
	}
}

func TestGRPC_ProductionWithoutTLSRefused(t *testing.T) {
	t.Setenv("SIGAP_ENV", "production")
	t.Setenv("SIGAP_GRPC_TLS", "")
	if _, err := NewGRPCQueueService("127.0.0.1:50051"); err == nil {
		t.Fatal("NewGRPCQueueService allowed insecure gRPC in production")
	}
}
