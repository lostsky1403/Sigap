import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { beforeEach, describe, expect, it, vi } from 'vitest';
import { fireEvent, render, screen, waitFor } from '@testing-library/svelte';

/**
 * Forgot-password and reset-password presentation.
 *
 * Companion to `auth-presentation.test.ts`: the same rules, for the two pages
 * P-07 added. The server actions own every decision (whether mail can be
 * delivered, whether the token is valid); these pages only render what the
 * load function and the action decided. The load-bearing assertions are
 * therefore about the states the pages must distinguish — unavailable auth,
 * undeliverable mail, invalid token, sent link, field mismatch — and about
 * the field names the actions read.
 *
 * The pages take `form` and `data` props directly, so no `$app/stores` mock
 * is needed here: the load function already turned the URL into `data`.
 */

const Forgot = (await import('./lupa-kata-sandi/+page.svelte')).default;
const Reset = (await import('./atur-ulang-kata-sandi/+page.svelte')).default;

/**
 * Fields the root layout contributes to every page's data (`+layout.server.ts`
 * merges them into `PageData`). The pages under test do not read them, but
 * svelte-check requires the full shape.
 */
const baseData = { userEmail: null, hasSession: false };

const webRoot = resolve(process.cwd());

function scriptOf(relativePath: string): string {
	const source = readFileSync(resolve(webRoot, relativePath), 'utf8');
	const blocks = [...source.matchAll(/<script[^>]*>([\s\S]*?)<\/script>/g)].map((m) => m[1]);
	const code = blocks.join('\n')
		.replace(/\/\*[\s\S]*?\*\//g, ' ')
		.replace(/(^|[^:])\/\/.*$/gm, '$1');
	return code;
}

beforeEach(() => {
	document.body.innerHTML = '';
});

describe('forgot-password page states', () => {
	it('withholds the form when auth is unconfigured', async () => {
		render(Forgot, {
			data: { ...baseData, authConfigured: false, mailAvailable: false, isLocal: false }
		});
		await waitFor(() => expect(screen.getByTestId('auth-unavailable')).toBeTruthy());
		expect(screen.queryByTestId('forgot-form')).toBeNull();
		expect(screen.queryByTestId('mail-unavailable')).toBeNull();
	});

	it('withholds the form and says so when mail cannot be delivered', async () => {
		render(Forgot, {
			data: { ...baseData, authConfigured: true, mailAvailable: false, isLocal: false }
		});
		await waitFor(() => expect(screen.getByTestId('mail-unavailable')).toBeTruthy());
		expect(screen.getByTestId('mail-unavailable').textContent).toContain(
			'belum tersedia'
		);
		expect(screen.queryByTestId('forgot-form')).toBeNull();
	});

	it('renders the form when mail can be delivered', async () => {
		render(Forgot, {
			data: { ...baseData, authConfigured: true, mailAvailable: true, isLocal: false }
		});
		await waitFor(() => expect(screen.getByTestId('forgot-form')).toBeTruthy());
		const email = document.querySelector('input[name="email"]') as HTMLInputElement;
		expect(email).toBeTruthy();
		expect(email.type).toBe('email');
		expect(email.autocomplete).toBe('email');
		expect(screen.getByRole('button', { name: /Kirim tautan atur ulang/ })).toBeTruthy();
	});

	it('confirms the request without saying whether the address exists', async () => {
		render(Forgot, {
			data: { ...baseData, authConfigured: true, mailAvailable: true, isLocal: false },
			form: { sent: true }
		});
		await waitFor(() => expect(screen.getByTestId('forgot-sent')).toBeTruthy());
		const text = screen.getByTestId('forgot-sent').textContent ?? '';
		expect(text).toContain('Jika alamat email ini terdaftar');
		expect(screen.getByTestId('forgot-sent').getAttribute('role')).toBe('status');
		expect(screen.queryByTestId('forgot-form')).toBeNull();
	});

	it('says the capture file is the delivery in a local environment', async () => {
		render(Forgot, {
			data: { ...baseData, authConfigured: true, mailAvailable: true, isLocal: true }
		});
		await waitFor(() => expect(screen.getByTestId('forgot-form')).toBeTruthy());
		expect(document.body.textContent).toContain('.local-preview/mail.log');
	});

	it('has exactly one h1', async () => {
		render(Forgot, {
			data: { ...baseData, authConfigured: true, mailAvailable: true, isLocal: false }
		});
		await waitFor(() => expect(document.querySelector('h1')).toBeTruthy());
		expect(document.querySelectorAll('h1')).toHaveLength(1);
		expect(document.querySelector('h1')?.textContent).toContain('Lupa kata sandi');
	});
});

describe('reset-password page states', () => {
	it('withholds the form when auth is unconfigured', async () => {
		render(Reset, {
			data: { ...baseData, authConfigured: false, token: '', invalid: true }
		});
		await waitFor(() => expect(screen.getByTestId('auth-unavailable')).toBeTruthy());
		expect(screen.queryByTestId('reset-form')).toBeNull();
	});

	it('shows the invalid-link state without a token, and how to get a new one', async () => {
		render(Reset, {
			data: { ...baseData, authConfigured: true, token: '', invalid: true }
		});
		await waitFor(() => expect(screen.getByTestId('reset-invalid')).toBeTruthy());
		const text = screen.getByTestId('reset-invalid').textContent ?? '';
		expect(text).toContain('tidak valid atau sudah kedaluwarsa');
		expect(screen.getByTestId('reset-invalid').getAttribute('role')).toBe('alert');
		expect(screen.getByRole('link', { name: /minta tautan baru/ }).getAttribute('href')).toBe(
			'/auth/lupa-kata-sandi'
		);
		expect(screen.queryByTestId('reset-form')).toBeNull();
	});

	it('renders the form with the token carried as a hidden field', async () => {
		render(Reset, {
			data: { ...baseData, authConfigured: true, token: 'abc123token', invalid: false }
		});
		await waitFor(() => expect(screen.getByTestId('reset-form')).toBeTruthy());
		const token = document.querySelector('input[name="token"]') as HTMLInputElement;
		expect(token).toBeTruthy();
		expect(token.type).toBe('hidden');
		expect(token.value).toBe('abc123token');
		for (const name of ['password', 'confirm']) {
			const input = document.querySelector(`input[name="${name}"]`) as HTMLInputElement;
			expect(input, `${name} input must be named ${name}`).toBeTruthy();
			expect(input.autocomplete).toBe('new-password');
			expect(input.type).toBe('password');
		}
	});

	it('attributes a confirmation mismatch to the confirm field, not a banner', async () => {
		render(Reset, {
			data: { ...baseData, authConfigured: true, token: 'abc123token', invalid: false },
			form: { message: 'Konfirmasi kata sandi tidak sama.' }
		});
		await waitFor(() =>
			expect(document.querySelector('input[name="confirm"]')?.getAttribute('aria-invalid')).toBe(
				'true'
			)
		);
		expect(screen.queryByTestId('auth-error')).toBeNull();
		const confirm = document.querySelector('input[name="confirm"]') as HTMLInputElement;
		const describedBy = confirm.getAttribute('aria-describedby') ?? '';
		expect(describedBy).toBeTruthy();
		const target = document.getElementById(describedBy);
		expect(target?.textContent).toContain('Konfirmasi kata sandi tidak sama.');
	});

	it('shows any other message as a banner', async () => {
		render(Reset, {
			data: { ...baseData, authConfigured: true, token: 'abc123token', invalid: false },
			form: { message: 'Layanan sedang bermasalah. Silakan coba lagi.' }
		});
		await waitFor(() => expect(screen.getByTestId('auth-error')).toBeTruthy());
		expect(screen.getByTestId('auth-error').textContent).toContain('Layanan sedang bermasalah');
	});

	it('toggles the password visibility without changing the value', async () => {
		render(Reset, {
			data: { ...baseData, authConfigured: true, token: 'abc123token', invalid: false }
		});
		await waitFor(() => expect(screen.getByTestId('reset-form')).toBeTruthy());
		const password = document.querySelector('input[name="password"]') as HTMLInputElement;
		const confirm = document.querySelector('input[name="confirm"]') as HTMLInputElement;
		// Two toggles share the label (password + confirm); the first is the
		// password field's.
		const toggle = screen.getAllByLabelText('Tampilkan sandi')[0];
		await fireEvent.click(toggle);
		expect(password.type).toBe('text');
		expect(confirm.type).toBe('password');
		expect(screen.getByLabelText('Sembunyikan sandi')).toBeTruthy();
		await fireEvent.click(screen.getByLabelText('Sembunyikan sandi'));
		expect(password.type).toBe('password');
	});

	it('has exactly one h1', async () => {
		render(Reset, {
			data: { ...baseData, authConfigured: true, token: 'abc123token', invalid: false }
		});
		await waitFor(() => expect(document.querySelector('h1')).toBeTruthy());
		expect(document.querySelectorAll('h1')).toHaveLength(1);
		expect(document.querySelector('h1')?.textContent).toContain('Atur ulang kata sandi');
	});

	it('points every aria-describedby at an element that exists', async () => {
		render(Reset, {
			data: { ...baseData, authConfigured: true, token: 'abc123token', invalid: false },
			form: { message: 'Konfirmasi kata sandi tidak sama.' }
		});
		await waitFor(() => expect(document.querySelector('form')).toBeTruthy());
		for (const control of Array.from(document.querySelectorAll('[aria-describedby]'))) {
			const describedBy = control.getAttribute('aria-describedby') ?? '';
			expect(describedBy).toBeTruthy();
			for (const id of describedBy.split(/\s+/)) {
				expect(document.getElementById(id), `aria-describedby points at a missing element: ${id}`).toBeTruthy();
			}
		}
	});
});

describe('presentation only: the new pages are not an authorization authority', () => {
	const FILES = [
		'src/routes/auth/lupa-kata-sandi/+page.svelte',
		'src/routes/auth/lupa-kata-sandi/+page.server.ts',
		'src/routes/auth/atur-ulang-kata-sandi/+page.svelte',
		'src/routes/auth/atur-ulang-kata-sandi/+page.server.ts'
	];

	it.each([
		['role', /\brole\b/i],
		['permission', /\bpermission/i],
		['super_admin', /super[_]?admin/i],
		['bearer token', /bearer|jwt/i]
	])('never references %s', (_label, pattern) => {
		for (const file of FILES) {
			expect(scriptOf(file), `${file} must not reference ${_label}`).not.toMatch(pattern);
		}
	});

	it('posts to the route action rather than calling an API directly', () => {
		// The whole file, not just the script: a server file has no <script>
		// block, and a fetch in the markup would be the same violation.
		for (const file of FILES) {
			const code = readFileSync(resolve(webRoot, file), 'utf8');
			expect(code, `${file} must not fetch`).not.toMatch(/\bfetch\s*\(/);
			expect(code, `${file} must not import supabase`).not.toMatch(/supabase/i);
			expect(code, `${file} must not import apiFetch`).not.toMatch(/apiFetch/);
		}
	});
});
