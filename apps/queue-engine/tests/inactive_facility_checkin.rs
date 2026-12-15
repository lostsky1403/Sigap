//! P-15: check-in of a pre-existing appointment must still mint a queue
//! number when the facility was deactivated after the appointment was made,
//! while generation for an inactive facility stays refused for every other
//! caller (new bookings, walk-ins — those never carry the check-in flag).
//!
//! Run with: `cargo test --test inactive_facility_checkin`
//!
//! Requires a running PostgreSQL with the sigap schema; DATABASE_URL must
//! be set. Skips cleanly when it is not set or the database is unreachable,
//! like the other engine integration tests.

use std::env;

use sigap_queue_engine::queue_engine::{GenerateQueueRequest, PatientInfo};

/// Deterministic facility UUID for this test. The INSERT uses
/// ON CONFLICT DO NOTHING so repeated runs are idempotent; the UPDATE below
/// (re-)deactivates it on every run so a previous run's state cannot leak.
const TEST_FACILITY_ID: &str = "c2eebc99-9c0b-4ef8-bb6d-6bb9bd380a13";

/// Signing secret for the HMAC record-integrity checksum in these tests.
/// The engine takes the secret as an argument, so tests supply their own.
/// Never use this value outside tests.
const TEST_SIGNING_SECRET: &[u8] = b"test-signing-secret-for-p15-checkin";

async fn test_pool() -> Option<sqlx::PgPool> {
    let database_url = match env::var("DATABASE_URL") {
        Ok(url) => url,
        Err(_) => {
            eprintln!("SKIP: DATABASE_URL not set; inactive-facility check-in requires a database connection");
            return None;
        }
    };
    match sqlx::PgPool::connect(&database_url).await {
        Ok(p) => Some(p),
        Err(e) => {
            eprintln!(
                "SKIP: DB unreachable ({}); inactive-facility check-in cannot run without DB",
                e
            );
            None
        }
    }
}

async fn seed_inactive_facility(pool: &sqlx::PgPool) {
    sqlx::query(
        "INSERT INTO facilities (id, name, type, address, kecamatan, kabupaten_kota, provinsi, phone, total_beds, available_beds, is_active, short_code)
         VALUES ($1, 'Test Facility P15 Inactive', 'puskesmas', 'Jl. Test No. 1', 'TestKec', 'TestKota', 'TestProv', '021-000000', 10, 5, true, 'P15')
         ON CONFLICT (id) DO NOTHING",
    )
    .bind(uuid::Uuid::parse_str(TEST_FACILITY_ID).expect("valid UUID"))
    .execute(pool)
    .await
    .expect("failed to seed test facility");
    // Deactivate AFTER the "appointment was made": the facility starts
    // active (as when the appointment was booked) and is deactivated here.
    sqlx::query("UPDATE facilities SET is_active = false WHERE id = $1")
        .bind(uuid::Uuid::parse_str(TEST_FACILITY_ID).expect("valid UUID"))
        .execute(pool)
        .await
        .expect("failed to deactivate test facility");
}

fn request(check_in_existing_appointment: bool) -> GenerateQueueRequest {
    GenerateQueueRequest {
        facility_id: TEST_FACILITY_ID.to_string(),
        patient: Some(PatientInfo {
            full_name: "Pasien P15".to_string(),
            phone: "081234567899".to_string(),
            gender: Some("L".to_string()),
            date_of_birth: Some("1990-01-01".to_string()),
            full_name_enc: None,
            phone_enc: None,
            phone_blind: None,
            medical_phone_enc: None,
            medical_phone_blind: None,
        }),
        check_in_existing_appointment,
    }
}

#[tokio::test]
async fn inactive_facility_refuses_generation_without_check_in_flag() {
    let Some(pool) = test_pool().await else {
        return;
    };
    seed_inactive_facility(&pool).await;

    let err = sigap_queue_engine::engine::queue::generate_queue_number_tx(
        &pool,
        request(false),
        TEST_SIGNING_SECRET,
    )
    .await
    .expect_err("generation for an inactive facility without the check-in flag must fail");

    assert_eq!(err.code(), tonic::Code::NotFound);
    assert_eq!(err.message(), "Fasilitas tidak aktif");
}

#[tokio::test]
async fn inactive_facility_allows_check_in_of_existing_appointment() {
    let Some(pool) = test_pool().await else {
        return;
    };
    seed_inactive_facility(&pool).await;

    let resp = sigap_queue_engine::engine::queue::generate_queue_number_tx(
        &pool,
        request(true),
        TEST_SIGNING_SECRET,
    )
    .await
    .expect("check-in of an existing appointment at an inactive facility must succeed");

    assert!(
        resp.formatted_number.starts_with("P15-"),
        "expected a P15-prefixed queue number, got {}",
        resp.formatted_number
    );
    assert_eq!(resp.status, "waiting");
}
