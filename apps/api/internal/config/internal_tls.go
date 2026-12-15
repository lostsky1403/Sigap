package config

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// Internal transport TLS (Fase 3 slice 6, design §3f).
//
// Before this slice the three internal paths that carry patient data were
// plaintext or unverified: web -> api plain HTTP, api -> engine gRPC
// insecure by default (the SIGAP_GRPC_TLS opt-in loaded a CA file for a
// server that had no TLS at all, so enabling it only broke the dial), and
// api/engine -> Postgres sslmode=require against a self-signed certificate
// nobody verified. Encryption without peer verification stops a passive
// reader on the Docker network but not an active impostor container.
//
// One internal CA (scripts/ops/gen-internal-certs.sh, run by the operator
// on the host; private keys never enter the repo or chat) issues one leaf
// per service. Each process reads exactly three files:
//
//	SIGAP_INTERNAL_TLS_CA_FILE    internal CA bundle (PEM; may hold old+new
//	                              CA during rotation)
//	SIGAP_INTERNAL_TLS_CERT_FILE  this service's leaf (server+client EKU)
//	SIGAP_INTERNAL_TLS_KEY_FILE   this service's private key (mode 0600)
//
// The api leaf doubles as its HTTPS server certificate (web -> api) and
// its gRPC client certificate (api -> engine mTLS). Postgres presents its
// own leaf; clients pin sslmode=verify-full + sslrootcert=<CA file>.
//
// Fail-closed rule, same shape as GuardTLS: an explicit non-local
// SIGAP_ENV (staging/production) refuses to start unless every internal
// path is wired for verified TLS. Local dev keeps plaintext so
// `docker compose up` still works out of the box, but a PARTIAL cert
// configuration refuses in every environment — half-configured TLS is a
// typo, not a mode.

const (
	EnvInternalTLSCAFile   = "SIGAP_INTERNAL_TLS_CA_FILE"
	EnvInternalTLSCertFile = "SIGAP_INTERNAL_TLS_CERT_FILE"
	EnvInternalTLSKeyFile  = "SIGAP_INTERNAL_TLS_KEY_FILE"
)

// ExplicitNonLocal reports whether SIGAP_ENV names a non-local environment
// (staging/production/...). Unset is not explicit: the production compose
// overlays and preflight refuse an unset SIGAP_ENV before any container
// starts, and GuardTLS has always skipped the unset case for local tools.
func ExplicitNonLocal() bool {
	env := strings.TrimSpace(os.Getenv("SIGAP_ENV"))
	return env != "" && !strings.EqualFold(env, "local")
}

// InternalTLSFiles returns the three configured file paths (any may be "").
func InternalTLSFiles() (caFile, certFile, keyFile string) {
	return strings.TrimSpace(os.Getenv(EnvInternalTLSCAFile)),
		strings.TrimSpace(os.Getenv(EnvInternalTLSCertFile)),
		strings.TrimSpace(os.Getenv(EnvInternalTLSKeyFile))
}

// LoadInternalTLS builds the verified-TLS config for this process: its own
// leaf for presenting, the internal CA pool for verifying peers. It errors
// on any missing/unreadable/mismatched file; callers must treat that as
// fatal, never as a reason to fall back to plaintext.
func LoadInternalTLS() (*tls.Config, error) {
	caFile, certFile, keyFile := InternalTLSFiles()
	if caFile == "" || certFile == "" || keyFile == "" {
		return nil, fmt.Errorf("internal TLS requires %s, %s and %s to all be set",
			EnvInternalTLSCAFile, EnvInternalTLSCertFile, EnvInternalTLSKeyFile)
	}
	caPEM, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("internal TLS: read CA file: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(caPEM) {
		return nil, fmt.Errorf("internal TLS: CA file %s contains no PEM certificate", caFile)
	}
	pair, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("internal TLS: load cert/key pair: %w", err)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{pair},
		RootCAs:      pool,
		ClientCAs:    pool,
		MinVersion:   tls.VersionTLS12,
	}, nil
}

// GuardInternalTLS is the boot gate for slice 6. Call it early in main(),
// next to GuardTLS, before any listener binds.
func GuardInternalTLS() error {
	caFile, certFile, keyFile := InternalTLSFiles()
	anySet := caFile != "" || certFile != "" || keyFile != ""
	allSet := caFile != "" && certFile != "" && keyFile != ""
	if anySet && !allSet {
		return fmt.Errorf("internal TLS partially configured: set all of %s, %s, %s or none of them",
			EnvInternalTLSCAFile, EnvInternalTLSCertFile, EnvInternalTLSKeyFile)
	}
	if allSet {
		// Even in local, configured-but-broken certificates refuse: the
		// operator asked for TLS and must not silently get plaintext.
		if _, err := LoadInternalTLS(); err != nil {
			return err
		}
	}
	if !ExplicitNonLocal() {
		return nil
	}
	env := strings.TrimSpace(os.Getenv("SIGAP_ENV"))
	if !allSet {
		return fmt.Errorf("%s, %s and %s must be set in %s environment; "+
			"internal paths carry patient data and require verified TLS "+
			"(docs/operations/internal-tls.md)",
			EnvInternalTLSCAFile, EnvInternalTLSCertFile, EnvInternalTLSKeyFile, env)
	}
	if !strings.EqualFold(os.Getenv("SIGAP_GRPC_TLS"), "true") {
		return fmt.Errorf("SIGAP_GRPC_TLS must be set to true in %s environment; "+
			"the api -> engine gRPC path carries patient name/phone", env)
	}
	if dbURL := strings.TrimSpace(os.Getenv("SIGAP_DATABASE_URL")); dbURL != "" {
		if err := requireVerifyFull(dbURL); err != nil {
			return err
		}
	}
	return nil
}

// requireVerifyFull refuses a Postgres URL whose sslmode is anything but
// verify-full. sslmode=require encrypts to whoever answers; only
// verify-full checks the answerer holds a certificate for the expected
// host chaining to the internal CA (sslrootcert).
func requireVerifyFull(dbURL string) error {
	u, err := url.Parse(dbURL)
	if err != nil {
		return fmt.Errorf("SIGAP_DATABASE_URL is not a parseable URL; refusing to guess its TLS mode")
	}
	if mode := u.Query().Get("sslmode"); mode != "verify-full" {
		return fmt.Errorf("SIGAP_DATABASE_URL must use sslmode=verify-full with sslrootcert=<internal CA> "+
			"outside local (got sslmode=%q); sslmode=require encrypts without verifying the Postgres peer", mode)
	}
	if u.Query().Get("sslrootcert") == "" {
		return fmt.Errorf("SIGAP_DATABASE_URL uses sslmode=verify-full but no sslrootcert; " +
			"point sslrootcert at the internal CA file so the Postgres peer is actually verified")
	}
	return nil
}
