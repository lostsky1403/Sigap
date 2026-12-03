import { beforeEach, describe, expect, it } from 'vitest';
import { render, screen, within } from '@testing-library/svelte';
import AdminSidebar from './AdminSidebar.svelte';
import AdminShell from './AdminShell.svelte';
import {
	ADMIN_ACCOUNT_HREF,
	ADMIN_DESTINATIONS,
	ADMIN_GROUPS,
	isActiveDestination
} from './navigation';

/**
 * T-3B4-01: the admin shell contract.
 *
 * Three claims are pinned here, and each maps to a way the shell can go wrong
 * that is invisible in a screenshot:
 *
 *  1. Exactly eight destinations, in the frozen order, with exactly ONE
 *     `aria-current="page"` at any path. Two current markers is a screen-reader
 *     user being told they are on two pages at once.
 *
 *     The eighth destination is `Praktisi` (P-12): the practitioner
 *     catalog had no route at all before P-12, and the contract was
 *     extended deliberately in that change, together with this test —
 *     not by drift.
 *  2. Every rail link carries an accessible NAME. At 1024px the visible label is
 *     hidden by CSS, so an `aria-label` is the only thing distinguishing eight
 *     icon-only links. Without it, jsdom cannot catch the regression — the CSS
 *     hides the text but the accessible name is a DOM property, and testing it
 *     directly is the only way to prove the rail is usable.
 *  3. The account area is a STATIC link to Beranda. It must not vary by role,
 *     because the client has no idea what role anyone holds.
 */

beforeEach(() => {
	document.body.innerHTML = '';
});

describe('admin navigation: the frozen eight destinations', () => {
	it('declares exactly eight destinations in the frozen order', () => {
		expect(ADMIN_DESTINATIONS).toHaveLength(8);
		expect(ADMIN_DESTINATIONS.map((d) => d.label)).toEqual([
			'Ringkasan',
			'Antrean',
			'Janji Temu',
			'Jadwal',
			'Fasilitas',
			'Notifikasi',
			'Pengguna',
			'Praktisi'
		]);
		expect(ADMIN_DESTINATIONS.map((d) => d.href)).toEqual([
			'/admin',
			'/admin/queues',
			'/admin/appointments',
			'/admin/schedules',
			'/admin/facilities',
			'/admin/notifications',
			'/admin/users',
			'/admin/practitioners'
		]);
	});

	it('groups the eight destinations exactly as the reference labels them', () => {
		// Two labelled groups: three daily surfaces in Operasional, five
		// set-up surfaces in Konfigurasi (`Praktisi`, P-12, is the fifth).
		// The split is the design's claim about how an operator works —
		// daily surfaces first, set-up surfaces second — so an entry landing
		// in the wrong group is a content defect, not a cosmetic one.
		expect(ADMIN_GROUPS).toEqual(['Operasional', 'Konfigurasi']);
		const expectedPerGroup = { Operasional: 3, Konfigurasi: 5 } as const;
		for (const group of ADMIN_GROUPS) {
			expect(
				ADMIN_DESTINATIONS.filter((d) => d.group === group),
				`${group} must not be empty`
			).toHaveLength(expectedPerGroup[group]);
		}
		// Every destination belongs to a declared group. A group name that exists
		// in one list and not the other would drop destinations from the sidebar
		// silently, which is why both directions are checked.
		for (const destination of ADMIN_DESTINATIONS) {
			expect(ADMIN_GROUPS, `${destination.label} is in an undeclared group`).toContain(
				destination.group
			);
		}
	});

	it('gives every destination a distinct href and an icon', () => {
		const hrefs = new Set(ADMIN_DESTINATIONS.map((d) => d.href));
		expect(hrefs.size, 'two destinations sharing an href would make one unreachable').toBe(8);
		for (const destination of ADMIN_DESTINATIONS) {
			expect(destination.icon, `${destination.label} needs an icon`).toBeTruthy();
		}
	});

	it('links the account area statically to Beranda, with no role detection', () => {
		expect(ADMIN_ACCOUNT_HREF).toBe('/');
		// The account href is a constant, not a function of anything. A shell that
		// computed it from a role claim would make this a function instead, which
		// is exactly the client-side authorization inference that is forbidden.
		expect(typeof ADMIN_ACCOUNT_HREF).toBe('string');
	});
});

describe('isActiveDestination', () => {
	it('matches on exact path, not prefix', () => {
		// The prefix case is the important one: `/admin` is a prefix of every
		// admin route, so a prefix match would mark Ringkasan current on all eight
		// pages simultaneously.
		expect(isActiveDestination('/admin', '/admin')).toBe(true);
		expect(isActiveDestination('/admin', '/admin/queues')).toBe(false);
		expect(isActiveDestination('/admin/queues', '/admin')).toBe(false);
		expect(isActiveDestination('/admin/queues', '/admin/queues')).toBe(true);
	});

	it('treats a trailing slash as the same page', () => {
		// SvelteKit may normalise to a trailing slash, and that names the same
		// page; without this, a redirect would silently clear the current marker.
		expect(isActiveDestination('/admin/queues/', '/admin/queues')).toBe(true);
		expect(isActiveDestination('/admin/', '/admin')).toBe(true);
	});
});

describe('AdminSidebar', () => {
	it('renders exactly nine navigation links', () => {
		// Eight contract destinations plus the hand-authored Organisasi entry,
		// which lives outside ADMIN_DESTINATIONS (see AdminSidebar). The count
		// pins the whole rendered nav, so a destination dropped from either
		// source fails here rather than silently disappearing from the rail.
		render(AdminSidebar, { path: '/admin' });
		const nav = screen.getByRole('navigation', { name: 'Menu operasi' });
		expect(within(nav).getAllByRole('link')).toHaveLength(9);
	});

	it('marks exactly one destination as the current page', () => {
		for (const destination of ADMIN_DESTINATIONS) {
			document.body.innerHTML = '';
			render(AdminSidebar, { path: destination.href });
			const current = document.querySelectorAll('[aria-current="page"]');
			expect(
				current.length,
				`${destination.href} must mark exactly one current destination`
			).toBe(1);
			expect(current[0].getAttribute('href')).toBe(destination.href);
		}
	});

	it('gives every link an accessible name, so the collapsed rail stays usable', () => {
		render(AdminSidebar, { path: '/admin' });
		const nav = screen.getByRole('navigation', { name: 'Menu operasi' });
		// At 1024px CSS hides the visible label, so the aria-label is the ONLY
		// thing left to identify each link. This is the assertion that keeps eight
		// icon-only links from becoming eight anonymous links.
		for (const destination of ADMIN_DESTINATIONS) {
			const link = within(nav).getByRole('link', { name: destination.label });
			expect(link).toBeTruthy();
		}
	});

	it('exposes the eight destinations as a named navigation landmark', () => {
		render(AdminSidebar, { path: '/admin' });
		// A named landmark is what distinguishes this nav from any other on the
		// page; two unlabelled navs are indistinguishable to assistive tech.
		expect(screen.getByRole('complementary', { name: 'Navigasi panel operasi' })).toBeTruthy();
		expect(screen.getByRole('navigation', { name: 'Menu operasi' })).toBeTruthy();
	});

	it('offers a static Beranda link in the account area', () => {
		render(AdminSidebar, { path: '/admin' });
		const account = screen.getByRole('link', { name: 'Beranda' });
		expect(account.getAttribute('href')).toBe('/');
	});
});

describe('AdminShell', () => {
	it('composes the sidebar and renders its content', () => {
		render(AdminShell, { path: '/admin/queues' });
		expect(screen.getByRole('navigation', { name: 'Menu operasi' })).toBeTruthy();
		// Exactly one current marker across the whole shell, not one per region.
		expect(document.querySelectorAll('[aria-current="page"]')).toHaveLength(1);
	});

	it('never renders a citizen bottom navigation', () => {
		render(AdminShell, { path: '/admin' });
		// There is no admin mobile design. A bottom tab bar here would be the
		// citizen shell leaking into the admin product.
		expect(document.querySelector('.sigap-bottom-nav')).toBeNull();
	});
});
