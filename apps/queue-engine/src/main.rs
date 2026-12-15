use sqlx::PgPool;
use tonic::transport::{Certificate, Identity, Server, ServerTlsConfig};

pub mod queue_engine {
    tonic::include_proto!("sigap.queue_engine");
}

pub mod engine;

use queue_engine::queue_engine_server::{QueueEngine, QueueEngineServer};
use queue_engine::{GenerateQueueRequest, GenerateQueueResponse};

pub struct SigapQueueEngine {
    pool: PgPool,
    signing_secret: Vec<u8>,
}

impl SigapQueueEngine {
    pub fn new(pool: PgPool, signing_secret: Vec<u8>) -> Self {
        Self {
            pool,
            signing_secret,
        }
    }
}

#[tonic::async_trait]
impl QueueEngine for SigapQueueEngine {
    async fn generate_queue_number(
        &self,
        request: tonic::Request<GenerateQueueRequest>,
    ) -> Result<tonic::Response<GenerateQueueResponse>, tonic::Status> {
        let req = request.into_inner();
        let resp =
            engine::queue::generate_queue_number_tx(&self.pool, req, &self.signing_secret)
                .await?;
        Ok(tonic::Response::new(resp))
    }
}

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error + Send + Sync>> {
    let database_url =
        std::env::var("DATABASE_URL").expect("DATABASE_URL environment variable is required");

    // The record-integrity checksum is HMAC-SHA256 with this secret. The
    // engine refuses to start without it: a missing secret must never
    // silently downgrade signing to an unkeyed hash. Generate one with
    // `openssl rand -hex 32` and set it in .env (see .env.example).
    let signing_secret = std::env::var("SIGAP_SIGNING_SECRET")
        .ok()
        .map(|s| s.trim().to_string())
        .filter(|s| !s.is_empty())
        .expect(
            "SIGAP_SIGNING_SECRET environment variable is required \
             (generate with: openssl rand -hex 32)",
        );

    // Internal mTLS (Fase 3 slice 6): resolved BEFORE connecting or
    // binding, so a production deploy with missing/broken certificates
    // fails closed instead of serving plaintext gRPC that carries
    // patient name/phone.
    let tls = internal_tls_config()?;

    let pool = PgPool::connect(&database_url).await?;

    let addr = "0.0.0.0:50051".parse()?;
    let engine = SigapQueueEngine::new(pool, signing_secret.into_bytes());

    println!(
        "sigap-queue-engine (real tx + atomic upsert) gRPC listening on {} (mTLS: {})",
        addr,
        tls.is_some()
    );

    let mut builder = Server::builder();
    if let Some(tls) = tls {
        builder = builder.tls_config(tls)?;
    }
    builder
        .add_service(QueueEngineServer::new(engine))
        .serve(addr)
        .await?;

    Ok(())
}

/// Internal transport TLS for the api -> engine gRPC path (Fase 3 slice 6,
/// docs/operations/internal-tls.md). One internal CA issues the engine
/// leaf; the engine presents it and REQUIRES a client certificate chaining
/// to the same CA, so only the api (the sole holder of an api leaf) can
/// call GenerateQueueNumber. Before this slice the server had no TLS at
/// all and the Go client's SIGAP_GRPC_TLS opt-in could only break the dial.
///
/// Env contract (same three files every service reads):
///   SIGAP_INTERNAL_TLS_CA_FILE / _CERT_FILE / _KEY_FILE
/// All three set -> mTLS. None set + explicit non-local SIGAP_ENV ->
/// refuse to start. None set + local/unset -> plaintext dev, loudly.
/// Partially set -> refuse in every environment: half-configured TLS is
/// a typo, not a mode. Unreadable files refuse; there is no fallback.
fn internal_tls_config() -> Result<Option<ServerTlsConfig>, Box<dyn std::error::Error + Send + Sync>>
{
    let get = |k: &str| {
        std::env::var(k)
            .ok()
            .map(|v| v.trim().to_string())
            .filter(|v| !v.is_empty())
    };
    let ca = get("SIGAP_INTERNAL_TLS_CA_FILE");
    let cert = get("SIGAP_INTERNAL_TLS_CERT_FILE");
    let key = get("SIGAP_INTERNAL_TLS_KEY_FILE");
    let env = get("SIGAP_ENV").unwrap_or_default();
    let explicit_non_local = !env.is_empty() && !env.eq_ignore_ascii_case("local");

    match (ca, cert, key) {
        (Some(ca), Some(cert), Some(key)) => {
            let identity = Identity::from_pem(std::fs::read(&cert)?, std::fs::read(&key)?);
            let client_ca = Certificate::from_pem(std::fs::read(&ca)?);
            Ok(Some(
                ServerTlsConfig::new()
                    .identity(identity)
                    .client_ca_root(client_ca)
                    .client_auth_optional(false),
            ))
        }
        (None, None, None) => {
            if explicit_non_local {
                return Err(format!(
                    "SIGAP_INTERNAL_TLS_CA_FILE, SIGAP_INTERNAL_TLS_CERT_FILE and \
                     SIGAP_INTERNAL_TLS_KEY_FILE must be set in {env} environment; \
                     refusing plaintext gRPC (docs/operations/internal-tls.md)"
                )
                .into());
            }
            eprintln!(
                "WARNING: gRPC serving PLAINTEXT (local dev only); set the \
                 SIGAP_INTERNAL_TLS_* files for mTLS"
            );
            Ok(None)
        }
        _ => Err(
            "internal TLS partially configured: set all of SIGAP_INTERNAL_TLS_CA_FILE, \
             SIGAP_INTERNAL_TLS_CERT_FILE, SIGAP_INTERNAL_TLS_KEY_FILE or none of them"
                .into(),
        ),
    }
}

#[cfg(test)]
mod tls_tests {
    use super::internal_tls_config;
    use std::sync::Mutex;

    // Env mutation is process-global; serialise these tests.
    static LOCK: Mutex<()> = Mutex::new(());

    fn set_env(pairs: &[(&str, Option<&str>)]) {
        for (k, v) in pairs {
            match v {
                Some(v) => std::env::set_var(k, v),
                None => std::env::remove_var(k),
            }
        }
    }

    const KEYS: [&str; 4] = [
        "SIGAP_ENV",
        "SIGAP_INTERNAL_TLS_CA_FILE",
        "SIGAP_INTERNAL_TLS_CERT_FILE",
        "SIGAP_INTERNAL_TLS_KEY_FILE",
    ];

    #[test]
    fn production_without_certs_refuses() {
        let _g = LOCK.lock().unwrap();
        set_env(&KEYS.map(|k| (k, None)));
        set_env(&[("SIGAP_ENV", Some("production"))]);
        assert!(internal_tls_config().is_err());
    }

    #[test]
    fn local_without_certs_is_plaintext_dev() {
        let _g = LOCK.lock().unwrap();
        set_env(&KEYS.map(|k| (k, None)));
        set_env(&[("SIGAP_ENV", Some("local"))]);
        assert!(matches!(internal_tls_config(), Ok(None)));
    }

    #[test]
    fn partial_config_refuses_even_in_local() {
        let _g = LOCK.lock().unwrap();
        set_env(&KEYS.map(|k| (k, None)));
        set_env(&[
            ("SIGAP_ENV", Some("local")),
            ("SIGAP_INTERNAL_TLS_CERT_FILE", Some("/tmp/cert.pem")),
        ]);
        assert!(internal_tls_config().is_err());
    }

    #[test]
    fn missing_files_refuse() {
        let _g = LOCK.lock().unwrap();
        set_env(&[
            ("SIGAP_ENV", Some("production")),
            ("SIGAP_INTERNAL_TLS_CA_FILE", Some("/nonexistent/ca.crt")),
            ("SIGAP_INTERNAL_TLS_CERT_FILE", Some("/nonexistent/cert.pem")),
            ("SIGAP_INTERNAL_TLS_KEY_FILE", Some("/nonexistent/key.pem")),
        ]);
        assert!(internal_tls_config().is_err());
    }

    #[test]
    fn valid_files_build_mtls_config() {
        let _g = LOCK.lock().unwrap();
        // Throwaway CA + leaf via openssl (present on CI ubuntu runners
        // and dev machines); skip only where openssl is truly absent.
        let dir = std::env::temp_dir().join(format!("sigap-engine-tls-test-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let run = |args: &[&str]| {
            std::process::Command::new("openssl")
                .args(args)
                .current_dir(&dir)
                .output()
        };
        let ca = run(&[
            "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-keyout", "ca.key",
            "-out", "ca.crt", "-days", "1", "-subj", "/CN=sigap-test-ca",
            "-addext", "basicConstraints=critical,CA:TRUE",
        ]);
        match ca {
            Ok(out) if out.status.success() => {}
            _ => {
                eprintln!("openssl unavailable; skipping valid-files mTLS test");
                return;
            }
        }
        let leaf = run(&[
            "req", "-newkey", "rsa:2048", "-nodes", "-keyout", "key.pem",
            "-out", "leaf.csr", "-subj", "/CN=rust-engine",
        ])
        .unwrap();
        assert!(leaf.status.success());
        let sign = run(&[
            "x509", "-req", "-in", "leaf.csr", "-CA", "ca.crt", "-CAkey", "ca.key",
            "-CAcreateserial", "-out", "cert.pem", "-days", "1",
        ])
        .unwrap();
        assert!(sign.status.success());
        set_env(&[
            ("SIGAP_ENV", Some("production")),
            (
                "SIGAP_INTERNAL_TLS_CA_FILE",
                Some(dir.join("ca.crt").to_str().unwrap()),
            ),
            (
                "SIGAP_INTERNAL_TLS_CERT_FILE",
                Some(dir.join("cert.pem").to_str().unwrap()),
            ),
            (
                "SIGAP_INTERNAL_TLS_KEY_FILE",
                Some(dir.join("key.pem").to_str().unwrap()),
            ),
        ]);
        assert!(matches!(internal_tls_config(), Ok(Some(_))));
        let _ = std::fs::remove_dir_all(&dir);
    }
}
