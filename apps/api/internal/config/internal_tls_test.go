package config

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeTestCerts creates a throwaway CA + leaf pair in dir and returns the
// three file paths GuardInternalTLS reads. The leaf carries both server and
// client EKU, mirroring scripts/ops/gen-internal-certs.sh output for the
// api/engine services.
func writeTestCerts(t *testing.T, dir string) (caFile, certFile, keyFile string) {
	t.Helper()
	caKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	caTpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "sigap-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTpl, caTpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	leafTpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "api"},
		DNSNames:     []string{"api", "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTpl, caTpl, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caFile = filepath.Join(dir, "ca.crt")
	certFile = filepath.Join(dir, "cert.pem")
	keyFile = filepath.Join(dir, "key.pem")
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER}), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(leafKey)}), 0o600); err != nil {
		t.Fatal(err)
	}
	return caFile, certFile, keyFile
}

func clearInternalTLSEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"SIGAP_ENV", "SIGAP_GRPC_TLS", "SIGAP_DATABASE_URL",
		"SIGAP_INTERNAL_TLS_CA_FILE", "SIGAP_INTERNAL_TLS_CERT_FILE", "SIGAP_INTERNAL_TLS_KEY_FILE",
	} {
		t.Setenv(k, "")
	}
}

// Fase 3 slice 6: internal transport TLS is fail-closed outside local.
// A production deploy that lost its certificates, forgot SIGAP_GRPC_TLS, or
// points at Postgres with sslmode=require (encrypt, never verify) must
// refuse to start instead of silently serving patient data in plaintext or
// to an unverified peer.
func TestGuardInternalTLS(t *testing.T) {
	dir := t.TempDir()
	caFile, certFile, keyFile := writeTestCerts(t, dir)

	prodOK := map[string]string{
		"SIGAP_ENV":                    "production",
		"SIGAP_GRPC_TLS":               "true",
		"SIGAP_INTERNAL_TLS_CA_FILE":   caFile,
		"SIGAP_INTERNAL_TLS_CERT_FILE": certFile,
		"SIGAP_INTERNAL_TLS_KEY_FILE":  keyFile,
		"SIGAP_DATABASE_URL":           "postgres://sigap@postgres:5432/sigap?sslmode=verify-full&sslrootcert=" + caFile,
	}
	mutate := func(base map[string]string, k, v string) map[string]string {
		out := map[string]string{}
		for key, val := range base {
			out[key] = val
		}
		out[k] = v
		return out
	}

	tests := []struct {
		name    string
		env     map[string]string
		wantErr string
	}{
		{name: "local without certs is dev plaintext", env: map[string]string{"SIGAP_ENV": "local"}},
		{name: "unset env skips like GuardTLS", env: map[string]string{}},
		{name: "production fully wired", env: prodOK},
		{name: "production without certs refuses", env: map[string]string{"SIGAP_ENV": "production", "SIGAP_GRPC_TLS": "true"}, wantErr: "SIGAP_INTERNAL_TLS_CERT_FILE"},
		{name: "production cert file missing refuses", env: mutate(prodOK, "SIGAP_INTERNAL_TLS_CERT_FILE", filepath.Join(dir, "nope.pem")), wantErr: "internal TLS"},
		{name: "production CA missing refuses", env: mutate(prodOK, "SIGAP_INTERNAL_TLS_CA_FILE", filepath.Join(dir, "nope-ca.pem")), wantErr: "internal TLS"},
		{name: "production grpc tls off refuses", env: mutate(prodOK, "SIGAP_GRPC_TLS", ""), wantErr: "SIGAP_GRPC_TLS"},
		{name: "production db sslmode require refuses", env: mutate(prodOK, "SIGAP_DATABASE_URL", "postgres://sigap@postgres:5432/sigap?sslmode=require"), wantErr: "verify-full"},
		{name: "production db sslmode disable refuses", env: mutate(prodOK, "SIGAP_DATABASE_URL", "postgres://sigap@postgres:5432/sigap?sslmode=disable"), wantErr: "verify-full"},
		{name: "partial cert config refuses even in local", env: map[string]string{"SIGAP_ENV": "local", "SIGAP_INTERNAL_TLS_CERT_FILE": certFile}, wantErr: "SIGAP_INTERNAL_TLS_KEY_FILE"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clearInternalTLSEnv(t)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			err := GuardInternalTLS()
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("GuardInternalTLS() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("GuardInternalTLS() = nil, want error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %q, want containing %q", err.Error(), tt.wantErr)
			}
		})
	}
}
