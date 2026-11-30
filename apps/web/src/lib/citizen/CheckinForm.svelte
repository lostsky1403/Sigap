<script lang="ts">
	import { tick } from 'svelte';
	import Field from '$lib/ui/Field.svelte';
	import Input from '$lib/ui/Input.svelte';
	import Button from '$lib/ui/Button.svelte';
	import { validateLookupCode } from '$lib/citizen/citizenFlow';

	/**
	 * The check-in form.
	 *
	 * One field: the 6-character check-in code. No appointment id is asked
	 * for (P-02). The backend resolves the appointment from the code alone
	 * — exact match, then the O/0 I/1 fold — exactly like the status lookup
	 * and cancel endpoints, so a citizen who closed the confirmation tab
	 * or switched phones only needs the code they were shown.
	 *
	 * Bound with `bind:value` rather than a callback prop. The parent needs
	 * to seed this from the query string and read it on submit, and two-way
	 * binding expresses that without a pair of one-way callbacks that can
	 * drift out of sync with the input they are supposed to mirror.
	 *
	 * `autocomplete="off"`. A browser autofilling a check-in code from an
	 * unrelated stored value would turn a typo into a wrong-code rejection
	 * with no visible cause, which is the most confusing way this page can
	 * fail.
	 */
	export let checkinCode: string = '';
	export let submitting: boolean = false;
	export let errors: Record<string, string> = {};
	export let onSubmit: () => void = () => {};

	// Shown only after a submit attempt, so a pristine form is not a wall of
	// red. `validateLookupCode` still gates the request; this decides whether
	// the message is visible yet.
	let attempted = false;

	$: codeError = errors.checkin_code ?? (attempted ? validateLookupCode(checkinCode) : '');

	async function handleSubmit() {
		attempted = true;

		// Focus the invalid control once its error has rendered, so a
		// keyboard user is taken to the problem instead of being left on the
		// submit button with a message somewhere above them.
		const firstInvalidId = validateLookupCode(checkinCode)
			? 'sigap-checkin-checkin_code'
			: null;

		if (firstInvalidId) {
			await tick();
			document.getElementById(firstInvalidId)?.focus();
			return;
		}

		onSubmit();
	}
</script>

<form class="sigap-checkin-form" novalidate on:submit|preventDefault={handleSubmit}>
	<!--
		The helper is the approved copy and it carries real information: the
		exact shape of the code and where it comes from. Without it a citizen
		who cannot find the code has nothing to go on, and one who types a
		five-character code learns nothing until it fails.
	-->
	<Field
		id="sigap-checkin-checkin_code"
		label="Kode check-in"
		helper="6 karakter huruf dan angka, misalnya 4F8K2Q. Ada di halaman konfirmasi janji temu Anda."
		required
		error={codeError}
	>
		<Input
			id="sigap-checkin-checkin_code"
			bind:value={checkinCode}
			describedBy={codeError ? 'sigap-checkin-checkin_code-error' : ''}
			invalid={Boolean(codeError)}
			placeholder="Contoh: 4F8K2Q"
			autocomplete="off"
		/>
	</Field>

	<Button type="submit" disabled={submitting} fullWidth>
		{submitting ? 'Memproses...' : 'Check-In'}
	</Button>
</form>

<style>
	.sigap-checkin-form {
		display: flex;
		flex-direction: column;
		gap: var(--sigap-space-4);
	}

	/*
		Monospaced so a six-character code reads as a code. Scoped to this form
		rather than global: only this field holds a code, and monospacing every
		text input on a civic page would be noise.
	*/
	.sigap-checkin-form :global(#sigap-checkin-checkin_code) {
		font-family: ui-monospace, SFMono-Regular, Menlo, monospace;
		letter-spacing: 0.08em;
	}
</style>
