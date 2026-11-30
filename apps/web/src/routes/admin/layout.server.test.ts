import { describe, expect, it, beforeEach, afterEach } from 'vitest';
import { load } from './+layout.server';

/**
 * The admin layout's server load: it hands the layout exactly one
 * boolean — whether the development-preview banner may render.
 *
 * The load is thin on purpose (the predicate lives in
 * `$lib/server/environment.ts` and is covered there); these cases pin
 * the wiring, so a future edit cannot silently drop the field or
 * invert it and put the banner back on every production admin page.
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

describe('admin layout load', () => {
	it('shows the dev banner when SIGAP_ENV=local', () => {
		setEnv({ SIGAP_ENV: 'local' });
		expect(load({} as never)).toEqual({ showDevBanner: true });
	});

	it('hides the dev banner in production', () => {
		setEnv({ SIGAP_ENV: 'production' });
		expect(load({} as never)).toEqual({ showDevBanner: false });
	});

	it('hides the dev banner in staging', () => {
		setEnv({ SIGAP_ENV: 'staging' });
		expect(load({} as never)).toEqual({ showDevBanner: false });
	});

	it('hides the dev banner when SIGAP_ENV is unset', () => {
		setEnv({ SIGAP_ENV: undefined });
		expect(load({} as never)).toEqual({ showDevBanner: false });
	});
});
