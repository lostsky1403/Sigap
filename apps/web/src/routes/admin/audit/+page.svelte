<script lang="ts">
	import { onDestroy, onMount } from 'svelte';
	import { page } from '$app/stores';
	import { goto } from '$app/navigation';
	import AdminPageHeader from '$lib/admin/AdminPageHeader.svelte';
	import AdminFreshness from '$lib/admin/AdminFreshness.svelte';
	import AdminReadState from '$lib/admin/AdminReadState.svelte';
	import DataTable from '$lib/ui/DataTable.svelte';
	import { RADIUS } from '$lib/design/tokens';
	import { listAuditEvents, type AuditQuery } from '$lib/api/endpoints/admin';
	import { formatDateTime, formatNumber } from '$lib/domain/format';
	import { getSession, subscribeToSession } from '$lib/stores/session';
	import type { ApiError } from '$lib/api/errors';
	import type { AuditEventRow } from '$lib/api/types/api';

	/**
	 * P-18: the read side of the append-only audit log.
	 *
	 * Before this page the audit log was write-only: `audit.read` existed
	 * in the seed and in migration 0017 (granted to super_admin only) but
	 * no endpoint and no page ever read `audit_events`. This page is the
	 * first reader, and it is deliberately a READER, not an editor: the
	 * log is append-only and hash-chained, there is no delete or edit
	 * surface anywhere, and the page says so.
	 *
	 * The server sends `action_label` (Indonesian) alongside the raw
	 * `action`, so an unknown action still shows something instead of a
	 * blank cell. IP and user-agent hashes are never serialised, and the
	 * write path sanitises metadata, so the Detail column renders
	 * metadata as-is: there is nothing raw left to mask.
	 *
	 * Pagination is server-side ("Muat lebih banyak"), not client-side:
	 * the log is unbounded, so loading everything and paging in the
	 * browser would grow without limit.
	 */
	let rows: AuditEventRow[] = [];
	let total = 0;
	let listError: ApiError | null = null;
	let listLoading = true;
	let loadingMore = false;
	let hasSession = getSession().hasSession;
	let unsubscribeSession: (() => void) | undefined;
	let loadedAt: Date | null = null;
	let refreshing = false;

	onDestroy(() => unsubscribeSession?.());

	/**
	 * Filter options for every action the server emits, with the
	 * server's row labels verbatim (`auditActionLabels` in the Go
	 * handler). The label here and the label on the row must stay
	 * identical — they drifted once ("Janji dibuat" vs "Janji temu
	 * dibuat", eight options naming actions the server never emits),
	 * and audit-action-labels.test.ts now pins the two sides together.
	 *
	 * Coverage is complete, not curated: the list once held only
	 * mutations plus `audit.list`, so the actions filling production
	 * (`authz.denied` first, then the read/list actions) could not be
	 * filtered at all. The test derives the emitted set from the Go
	 * emission sites and fails if an action is missing here without an
	 * explicit, reasoned exclusion.
	 */
	const ACTION_OPTIONS: ReadonlyArray<{ value: string; label: string }> = [
		{ value: 'appointment.created', label: 'Janji temu dibuat' },
		{ value: 'appointment.cancelled', label: 'Janji temu dibatalkan' },
		{ value: 'appointment.cancel.denied', label: 'Pembatalan janji temu ditolak' },
		{ value: 'appointment.checked_in', label: 'Check-in janji temu' },
		{ value: 'appointment.claimed', label: 'Janji temu ditautkan ke akun' },
		{ value: 'appointment.claim.denied', label: 'Penautan janji temu ditolak' },
		{ value: 'appointment.status_updated', label: 'Status janji temu diubah' },
		{ value: 'appointment.list', label: 'Daftar janji temu dilihat' },
		{ value: 'appointment.options', label: 'Pilihan janji temu dilihat' },
		{ value: 'consent.granted', label: 'Persetujuan diberikan' },
		{ value: 'consent.withdrawn', label: 'Persetujuan ditarik' },
		{ value: 'consent.withdraw.denied', label: 'Penarikan persetujuan ditolak' },
		{ value: 'facility.created', label: 'Fasilitas dibuat' },
		{ value: 'facility.updated', label: 'Fasilitas diubah' },
		{ value: 'facility.deactivated', label: 'Fasilitas dinonaktifkan' },
		{ value: 'facility.reactivated', label: 'Fasilitas diaktifkan kembali' },
		{ value: 'facility.deleted', label: 'Fasilitas dihapus' },
		{ value: 'facility.get', label: 'Detail fasilitas dilihat' },
		{ value: 'facility.list', label: 'Daftar fasilitas dilihat' },
		{ value: 'service_unit.created', label: 'Unit layanan dibuat' },
		{ value: 'service_unit.updated', label: 'Unit layanan diubah' },
		{ value: 'service_unit.get', label: 'Detail unit layanan dilihat' },
		{ value: 'service_unit.list', label: 'Daftar unit layanan dilihat' },
		{ value: 'schedule.created', label: 'Jadwal dibuat' },
		{ value: 'schedule.updated', label: 'Jadwal diubah' },
		{ value: 'schedule.get', label: 'Detail jadwal dilihat' },
		{ value: 'schedule.list', label: 'Daftar jadwal dilihat' },
		{ value: 'schedule.options', label: 'Pilihan jadwal dilihat' },
		{ value: 'practitioner.created', label: 'Praktisi dibuat' },
		{ value: 'practitioner.updated', label: 'Praktisi diubah' },
		{ value: 'practitioner.get', label: 'Detail praktisi dilihat' },
		{ value: 'practitioner.list', label: 'Daftar praktisi dilihat' },
		{ value: 'practitioner.options', label: 'Pilihan praktisi dilihat' },
		{ value: 'organization.created', label: 'Organisasi dibuat' },
		{ value: 'organization.updated', label: 'Organisasi diubah' },
		{ value: 'organization.get', label: 'Detail organisasi dilihat' },
		{ value: 'organization.list', label: 'Daftar organisasi dilihat' },
		{ value: 'user.role.granted', label: 'Peran diberikan' },
		{ value: 'user.role.revoked', label: 'Peran dicabut' },
		{ value: 'user.roles.update', label: 'Peran pengguna diubah' },
		{ value: 'user.get', label: 'Detail pengguna dilihat' },
		{ value: 'user.list', label: 'Daftar pengguna dilihat' },
		{ value: 'user.disabled', label: 'Pengguna dinonaktifkan' },
		{ value: 'user.enabled', label: 'Pengguna diaktifkan kembali' },
		{ value: 'role.list', label: 'Daftar peran dilihat' },
		{ value: 'queue.generate', label: 'Nomor antrean dibuat' },
		{ value: 'queue.status_updated', label: 'Status antrean diubah' },
		{ value: 'queue.list', label: 'Daftar antrean dilihat' },
		{ value: 'queue.read', label: 'Detail antrean dilihat' },
		{ value: 'notification.list', label: 'Daftar notifikasi dilihat' },
		{ value: 'notification.get', label: 'Detail notifikasi dilihat' },
		{ value: 'notification.summary', label: 'Ringkasan notifikasi dilihat' },
		{ value: 'notification.retry', label: 'Pengiriman notifikasi diulang' },
		{ value: 'notification.cancel', label: 'Notifikasi dibatalkan' },
		{ value: 'patient.identifier.recorded', label: 'Nomor identitas pasien dicatat' },
		{ value: 'satusehat.encounter.synced', label: 'Kunjungan tersinkron ke SATUSEHAT' },
		{ value: 'satusehat.encounter.sync_failed', label: 'Sinkronisasi SATUSEHAT gagal' },
		{ value: 'satusehat.encounter.sync_skipped', label: 'Sinkronisasi SATUSEHAT dilewati' },
		{ value: 'authz.denied', label: 'Akses ditolak (otorisasi)' },
		{ value: 'audit.list', label: 'Log audit dibaca' },
		{ value: 'audit.chain.genesis', label: 'Rantai audit v2 dimulai' }
	];

	const ACTOR_TYPE_LABEL: Record<string, string> = {
		user: 'Pengguna',
		system: 'Sistem',
		dev: 'Pengembang',
		anonymous: 'Anonim',
		service: 'Layanan',
		bot: 'Bot'
	};

	const PAGE_SIZE = 100;

	interface AuditFilters {
		action: string;
		actor_type: string;
		from: string;
		to: string;
		request_id: string;
	}

	function emptyFilters(): AuditFilters {
		return { action: '', actor_type: '', from: '', to: '', request_id: '' };
	}

	function filtersFromParams(params: URLSearchParams): AuditFilters {
		return {
			action: params.get('action') ?? '',
			actor_type: params.get('actor_type') ?? '',
			from: params.get('from') ?? '',
			to: params.get('to') ?? '',
			request_id: params.get('request_id') ?? ''
		};
	}

	function hasActiveFilters(filters: AuditFilters): boolean {
		return Object.values(filters).some((value) => value !== '');
	}

	/**
	 * The datetime-local inputs carry no timezone, so they are converted
	 * to UTC ISO (RFC3339) before being sent — the Go handler parses
	 * RFC3339 only, and a bare "2026-12-07T10:00" would be a 400.
	 */
	function buildQuery(filters: AuditFilters, offset: number): AuditQuery {
		const query: AuditQuery = { limit: PAGE_SIZE, offset };
		if (filters.action !== '') query.action = filters.action;
		if (filters.actor_type !== '') query.actor_type = filters.actor_type;
		if (filters.request_id !== '') query.request_id = filters.request_id;
		if (filters.from !== '') {
			const parsed = new Date(filters.from);
			if (!Number.isNaN(parsed.getTime())) query.from = parsed.toISOString();
		}
		if (filters.to !== '') {
			const parsed = new Date(filters.to);
			if (!Number.isNaN(parsed.getTime())) query.to = parsed.toISOString();
		}
		return query;
	}

	function applyFiltersToUrl(url: URL, filters: AuditFilters): URL {
		const next = new URL(url);
		for (const key of Object.keys(filters) as Array<keyof AuditFilters>) {
			if (filters[key] === '') next.searchParams.delete(key);
			else next.searchParams.set(key, filters[key]);
		}
		return next;
	}

	/**
	 * Filters are DERIVED from the URL rather than held in local state and
	 * mirrored into it. The URL is the single source of truth, which is
	 * what makes a pasted link reproduce the operator's view exactly.
	 */
	$: filters = filtersFromParams($page.url.searchParams);
	$: hasMore = rows.length < total;

	/**
	 * Loads the first page for a given filter set. The filters are a
	 * parameter, not the derived `$: filters` — see `onFilterChange`:
	 * the derived value only re-runs when the `$page` store updates,
	 * which a bare `history.replaceState` never triggers, so loading
	 * with the derived value after a filter change refetched with the
	 * OLD filters (B5, Dec 2026). Callers that already know the new
	 * filters pass them in; plain refreshes use the current ones.
	 */
	async function loadFirstPage(nextFilters: AuditFilters = filters) {
		listLoading = true;
		listError = null;
		const result = await listAuditEvents(buildQuery(nextFilters, 0));
		if (result.ok) {
			rows = result.data.data;
			total = result.data.total;
			loadedAt = new Date();
		} else {
			listError = result.error;
		}
		listLoading = false;
	}

	async function loadMore() {
		if (loadingMore || !hasMore) return;
		loadingMore = true;
		const result = await listAuditEvents(buildQuery(filters, rows.length));
		if (result.ok) {
			// The log audits its own reads: every list call appends one
			// `audit.list` row at the top, so the newest-first page
			// shifts by one between calls and page N+1's first row
			// duplicates page N's last row (verified: page 2 overlaps
			// page 1 by exactly 1 row). Appending it verbatim gives the
			// keyed {#each} a duplicate row.id, which breaks the Svelte
			// flush mid-update: the button stays "Memuat..." and the
			// count stays put even though the fetch returned 200 with
			// 100 rows (B4, Dec 2026). Drop rows we already hold.
			const seen = new Set(rows.map((row) => row.id));
			rows = [...rows, ...result.data.data.filter((row) => !seen.has(row.id))];
			total = result.data.total;
			loadedAt = new Date();
		} else {
			listError = result.error;
		}
		loadingMore = false;
	}

	async function refreshAudit() {
		refreshing = true;
		await loadFirstPage();
		refreshing = false;
	}

	async function onFilterChange<K extends keyof AuditFilters>(key: K, value: AuditFilters[K]) {
		const next = { ...filters, [key]: value };
		const url = applyFiltersToUrl(new URL($page.url), next);
		// goto, not history.replaceState: replaceState does not notify
		// the $page store, so `filters` — derived from
		// $page.url.searchParams — stayed stale and loadFirstPage
		// refetched with the OLD filters, while AdminReadState
		// recreating the slot on the loading change reset the select
		// to "Semua aksi" (B5, Dec 2026). goto updates $page, so the
		// derived filters and the controls stay in sync with the URL.
		// replaceState rather than pushState: typing in a filter should not
		// fill the browser history with one entry per keystroke.
		await goto(url, { replaceState: true, keepFocus: true, noScroll: true });
		// A filter change is a new query, not a continuation of the old
		// list: reload from offset 0 with the NEW filters rather than
		// the derived ones (which may not have re-run yet).
		void loadFirstPage(next);
	}

	async function clearFilters() {
		const url = applyFiltersToUrl(new URL($page.url), emptyFilters());
		await goto(url, { replaceState: true, keepFocus: true, noScroll: true });
		void loadFirstPage(emptyFilters());
	}

	onMount(() => {
		unsubscribeSession = subscribeToSession((session) => {
			hasSession = session.hasSession;
		});
		void loadFirstPage();
	});

	function actorOf(row: AuditEventRow): string {
		if (row.actor_email) return row.actor_email;
		return ACTOR_TYPE_LABEL[row.actor_type] ?? row.actor_type;
	}

	function resourceOf(row: AuditEventRow): string {
		if (row.resource_type && row.resource_id) return `${row.resource_type}: ${row.resource_id}`;
		return row.resource_type ?? '-';
	}

	/** Metadata rendered as readable "kunci: nilai" lines, not raw JSON. */
	function detailLines(row: AuditEventRow): string[] {
		if (!row.metadata) return [];
		return Object.entries(row.metadata).map(([key, value]) => {
			if (typeof value === 'string' || typeof value === 'number' || typeof value === 'boolean') {
				return `${key}: ${value}`;
			}
			return `${key}: ${JSON.stringify(value)}`;
		});
	}
</script>

<div class="sigap-admin-page">
	<AdminPageHeader title="Log audit" subtitle="Catatan kejadian sistem, terbaru dulu.">
		<svelte:fragment slot="aside">
			<AdminFreshness {loadedAt} {refreshing} onRefresh={() => void refreshAudit()} />
		</svelte:fragment>
	</AdminPageHeader>

	<!--
		The provenance of this page, stated before any row. The log is
		append-only and hash-chained: nothing here can be edited or
		deleted, and the page has no such control. Access is gated on
		`audit.read`, granted to super_admin only — anyone else sees the
		server's 403 as this page's error state, not an empty table.
	-->
	<p class="sigap-audit-note">
		Log ini hanya-baca dan tidak bisa diubah atau dihapus. Setiap baris dibaca dari
		<code>audit_events</code>; membaca log ini sendiri tercatat sebagai kejadian
		<code>audit.list</code>.
	</p>

	<form class="sigap-audit-filters" on:submit|preventDefault>
		<label class="sigap-audit-filter">
			<span>Aksi</span>
			<select
				value={filters.action}
				on:change={(event) =>
					onFilterChange('action', (event.currentTarget as HTMLSelectElement).value)}
			>
				<option value="">Semua aksi</option>
				{#each ACTION_OPTIONS as option (option.value)}
					<option value={option.value}>{option.label}</option>
				{/each}
			</select>
		</label>
		<label class="sigap-audit-filter">
			<span>Aktor</span>
			<select
				value={filters.actor_type}
				on:change={(event) =>
					onFilterChange('actor_type', (event.currentTarget as HTMLSelectElement).value)}
			>
				<option value="">Semua aktor</option>
				{#each Object.entries(ACTOR_TYPE_LABEL) as [value, label] (value)}
					<option {value}>{label}</option>
				{/each}
			</select>
		</label>
		<label class="sigap-audit-filter">
			<span>Dari</span>
			<input
				type="datetime-local"
				value={filters.from}
				on:change={(event) =>
					onFilterChange('from', (event.currentTarget as HTMLInputElement).value)}
			/>
		</label>
		<label class="sigap-audit-filter">
			<span>Sampai</span>
			<input
				type="datetime-local"
				value={filters.to}
				on:change={(event) =>
					onFilterChange('to', (event.currentTarget as HTMLInputElement).value)}
			/>
		</label>
		<label class="sigap-audit-filter">
			<span>ID permintaan</span>
			<input
				type="search"
				placeholder="req_…"
				value={filters.request_id}
				on:input={(event) =>
					onFilterChange('request_id', (event.currentTarget as HTMLInputElement).value)}
			/>
		</label>
		{#if hasActiveFilters(filters)}
			<button
				type="button"
				class="sigap-audit-filters__reset"
				style:border-radius={RADIUS.control}
				on:click={clearFilters}
			>
				Hapus filter
			</button>
		{/if}
	</form>

	<AdminReadState
		loading={listLoading}
		error={listError}
		{hasSession}
		rowCount={rows.length}
		emptyTitle="Belum ada kejadian audit"
		emptyDescription="Tidak ada kejadian yang tercatat untuk filter saat ini."
		onRetry={() => void loadFirstPage()}
	>
		{#if rows.length === 0}
			<div class="sigap-admin-nomatch" style:border-radius={RADIUS.panel} role="status">
				<p class="sigap-admin-nomatch__title">Tidak ada kejadian yang cocok</p>
				<p class="sigap-admin-nomatch__body">Ubah atau hapus filter Anda.</p>
			</div>
		{:else}
			<p class="sigap-audit-count" role="status">
				Menampilkan {formatNumber(rows.length)} dari {formatNumber(total)} kejadian.
			</p>
			<DataTable
				caption="Kejadian audit, terbaru dulu"
				columns={[
					{ label: 'Waktu' },
					{ label: 'Aktor' },
					{ label: 'Aksi' },
					{ label: 'Sumber daya', secondary: true },
					{ label: 'Fasilitas', secondary: true },
					{ label: 'Detail' }
				]}
			>
				{#each rows as row (row.id)}
					<tr>
						<td class="sigap-audit-row__time">{formatDateTime(row.occurred_at)}</td>
						<td>{actorOf(row)}</td>
						<td>{row.action_label}</td>
						<td class="sigap-table-col-secondary">{resourceOf(row)}</td>
						<td class="sigap-table-col-secondary">{row.facility_name ?? '-'}</td>
						<td class="sigap-audit-row__detail">
							{#each detailLines(row) as line (line)}
								<span class="sigap-audit-row__detail-line">{line}</span>
							{/each}
							{#if detailLines(row).length === 0}
								<span class="sigap-table-col-secondary">—</span>
							{/if}
						</td>
					</tr>
				{/each}
			</DataTable>

			{#if hasMore}
				<button
					type="button"
					class="sigap-audit-load-more"
					style:border-radius={RADIUS.control}
					disabled={loadingMore}
					on:click={() => void loadMore()}
				>
					{loadingMore ? 'Memuat...' : 'Muat lebih banyak'}
				</button>
			{/if}
		{/if}
	</AdminReadState>
</div>

<style>
	.sigap-audit-note {
		margin: 0 0 var(--space-4, 1rem);
		color: var(--color-text-secondary, inherit);
		font-size: var(--font-size-sm, 0.875rem);
	}

	.sigap-audit-filters {
		display: flex;
		flex-wrap: wrap;
		gap: var(--space-3, 0.75rem);
		align-items: end;
		margin-bottom: var(--space-4, 1rem);
	}

	.sigap-audit-filter {
		display: flex;
		flex-direction: column;
		gap: var(--space-1, 0.25rem);
		font-size: var(--font-size-sm, 0.875rem);
	}

	.sigap-audit-filter select,
	.sigap-audit-filter input {
		padding: var(--space-2, 0.5rem);
		border: 1px solid var(--color-border, #ccc);
		background: var(--color-surface, #fff);
		color: inherit;
	}

	.sigap-audit-filters__reset,
	.sigap-audit-load-more {
		padding: var(--space-2, 0.5rem) var(--space-3, 0.75rem);
		border: 1px solid var(--color-border, #ccc);
		background: var(--color-surface, #fff);
		color: inherit;
		cursor: pointer;
	}

	.sigap-audit-filters__reset:disabled,
	.sigap-audit-load-more:disabled {
		cursor: default;
		opacity: 0.6;
	}

	.sigap-audit-count {
		margin: 0 0 var(--space-3, 0.75rem);
		font-size: var(--font-size-sm, 0.875rem);
		color: var(--color-text-secondary, inherit);
	}

	.sigap-audit-row__time {
		white-space: nowrap;
	}

	.sigap-audit-row__detail-line {
		display: block;
		font-size: var(--font-size-sm, 0.875rem);
	}

	.sigap-audit-load-more {
		margin-top: var(--space-4, 1rem);
	}
</style>
