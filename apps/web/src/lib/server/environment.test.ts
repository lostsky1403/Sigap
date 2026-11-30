import { describe, expect, it, beforeEach, afterEach } from 'vitest';
import { isLocalEnvironment } from './environment';

/**
 * The `SIGAP_ENV=local` gate the admin dev banner (and, by the same
 * comparison, the local E2E actor selector in `auth.ts`) depends on.
 *
 * Each case is a statement about what an operator must see: only a
 * process that is actually running as `local` may present itself as a
 * development preview. Anything else — production, staging, unset,
 * blank — must fail closed to "not local", because the banner's claim
 * ("this is a development preview running as a test identity") is
 * false there, and in production it is false in front of a real
 * operator.
 */

const ORIGINAL_ENV = { ...process.env };

function setEnv(env: Record<string, string | undefined>) {
	for (const [key, value] of Object.entries(env)) {
		if (value === undefined) delete process.env[key];
		else process.env[key] = value;
	}
}

beforeEach(() => {
	setEnv({ SIGAP_ENV: undefined });
});

afterEach(() => {
	setEnv(ORIGINAL_ENV);
});

describe('isLocalEnvironment', () => {
	it('is local when SIGAP_ENV=local', () => {
		setEnv({ SIGAP_ENV: 'local' });
		expect(isLocalEnvironment()).toBe(true);
	});

	it('matches case-insensitively, like the actor selector in auth.ts', () => {
		setEnv({ SIGAP_ENV: 'LOCAL' });
		expect(isLocalEnvironment()).toBe(true);
		setEnv({ SIGAP_ENV: 'Local' });
		expect(isLocalEnvironment()).toBe(true);
	});

	it('is not local in production', () => {
		setEnv({ SIGAP_ENV: 'production' });
		expect(isLocalEnvironment()).toBe(false);
	});

	it('is not local in staging', () => {
		setEnv({ SIGAP_ENV: 'staging' });
		expect(isLocalEnvironment()).toBe(false);
	});

	it('is not local when SIGAP_ENV is unset — fail closed, never default to local', () => {
		setEnv({ SIGAP_ENV: undefined });
		expect(isLocalEnvironment()).toBe(false);
	});

	it('is not local when SIGAP_ENV is blank', () => {
		setEnv({ SIGAP_ENV: '' });
		expect(isLocalEnvironment()).toBe(false);
	});

	it('does not trim, so it agrees with the actor selector on every value', () => {
		// auth.ts compares the raw lowercased value; a padded value arms
		// neither the selector nor the banner.
		setEnv({ SIGAP_ENV: ' local ' });
		expect(isLocalEnvironment()).toBe(false);
	});
});
