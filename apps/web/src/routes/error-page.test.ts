import { beforeEach, describe, expect, it, vi } from 'vitest';
import { render, screen } from '@testing-library/svelte';
import { writable } from 'svelte/store';

/**
 * P-21: root +error.svelte.
 *
 * Without this file SvelteKit renders its built-in error page — English,
 * technical, and with no way back into the product. These tests pin the
 * replacement: plain Indonesian, 404 distinguished from other failures, a
 * clear action home (and retry for non-404), and never the raw error
 * message, which can carry internals a visitor should not see.
 *
 * `$app/stores` only exists inside a running SvelteKit router, so the page
 * store is mocked the same way audit-page.test.ts mocks it.
 */

const pageHolder = vi.hoisted(() => ({ store: null as ReturnType<typeof writable> | null }));

vi.mock('$app/stores', () => {
	const store = writable({
		url: new URL('http://localhost/tidak-ada'),
		params: {} as Record<string, string>,
		status: 404,
		error: { message: 'Not Found' }
	});
	pageHolder.store = store;
	return { page: store };
});

const ErrorPage = (await import('./+error.svelte')).default;

function setStatus(status: number, message: string) {
	pageHolder.store?.set({
		url: new URL('http://localhost/tidak-ada'),
		params: {},
		status,
		error: { message }
	});
}

beforeEach(() => {
	document.body.innerHTML = '';
});

describe('root error page (P-21)', () => {
	it('404 says the page was not found, in plain Indonesian, with a way home', () => {
		setStatus(404, 'Not Found');
		render(ErrorPage);

		expect(screen.getByRole('heading', { level: 1 }).textContent).toContain(
			'Halaman tidak ditemukan'
		);
		expect(screen.getByRole('link', { name: /kembali ke beranda/i }).getAttribute('href')).toBe(
			'/'
		);
		// The framework's English message must not reach the visitor.
		expect(document.body.textContent).not.toContain('Not Found');
	});

	it('500 says something went wrong on our side and offers retry plus home', () => {
		setStatus(500, 'Internal Error: database connection refused at 10.0.0.1');
		render(ErrorPage);

		expect(screen.getByRole('heading', { level: 1 }).textContent).toContain(
			'Ada gangguan di layanan kami'
		);
		expect(screen.getByRole('button', { name: /coba lagi/i })).toBeTruthy();
		expect(screen.getByRole('link', { name: /kembali ke beranda/i }).getAttribute('href')).toBe(
			'/'
		);
		// Internals from the raw error message must never be rendered.
		expect(document.body.textContent).not.toContain('database connection refused');
		expect(document.body.textContent).not.toContain('Internal Error');
	});

	it('other statuses get the generic plain message, not the raw one', () => {
		setStatus(403, 'Forbidden');
		render(ErrorPage);

		expect(screen.getByRole('heading', { level: 1 }).textContent).toContain(
			'Halaman tidak dapat dibuka'
		);
		expect(document.body.textContent).not.toContain('Forbidden');
		expect(screen.getByRole('link', { name: /kembali ke beranda/i })).toBeTruthy();
	});
});
