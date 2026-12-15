import { describe, expect, it } from 'vitest';
import { assertDatabaseTls } from './db';

/**
 * Fase 3 slice 6: web -> Postgres carries Better Auth identity/session
 * data. Outside local only sslmode=verify-full (verified peer) is
 * acceptable; sslmode=require encrypts to whoever answers.
 */
describe('assertDatabaseTls', () => {
	it('refuses sslmode=require in production', () => {
		expect(() =>
			assertDatabaseTls('postgres://sigap@postgres:5432/sigap?sslmode=require', 'production')
		).toThrow(/verify-full/);
	});

	it('refuses sslmode=disable in production', () => {
		expect(() =>
			assertDatabaseTls('postgres://sigap@postgres:5432/sigap?sslmode=disable', 'production')
		).toThrow(/verify-full/);
	});

	it('accepts sslmode=verify-full in production', () => {
		expect(() =>
			assertDatabaseTls(
				'postgres://sigap@postgres:5432/sigap?sslmode=verify-full&sslrootcert=/run/sigap-certs/ca.crt',
				'production'
			)
		).not.toThrow();
	});

	it('keeps local dev relaxed', () => {
		expect(() =>
			assertDatabaseTls('postgres://sigap@127.0.0.1:5433/sigap?sslmode=require', 'local')
		).not.toThrow();
	});
});
