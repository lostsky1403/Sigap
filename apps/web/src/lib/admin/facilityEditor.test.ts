import { render, screen } from '@testing-library/svelte';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import FacilityEditor from './FacilityEditor.svelte';
import type { AdminFacility } from '$lib/api/types/api';

/**
 * P-04: the editor is the only way an operator can give a facility
 * coordinates through the UI, and without coordinates the facility never
 * appears in /facilities/nearby. The form-logic tests cover validation and
 * the request builders; these cover the wiring the logic cannot see — that
 * the fields are actually rendered, seeded from the row on edit, and handed
 * to onSubmit.
 */
function facilityRow(overrides: Partial<AdminFacility> = {}): AdminFacility {
	return {
		id: 'fac-1',
		name: 'Puskesmas Uji',
		type: 'puskesmas',
		address: 'Jl. Uji No. 1',
		kecamatan: 'Cibinong',
		kabupaten_kota: 'Bogor',
		provinsi: 'Jawa Barat',
		phone: '08123456789',
		total_beds: 10,
		available_beds: 5,
		is_active: true,
		short_code: 'UJI',
		...overrides
	};
}

describe('FacilityEditor coordinates and demo flag', () => {
	it('renders latitude, longitude, and the demo checkbox on create', () => {
		render(FacilityEditor, { props: { facility: null } });

		expect(screen.getByLabelText(/Lintang/)).toBeInTheDocument();
		expect(screen.getByLabelText(/Bujur/)).toBeInTheDocument();
		expect(screen.getByLabelText('Faskes demo')).toBeInTheDocument();
		// The note says what the coordinates are for, so an operator who
		// leaves them blank knows the consequence.
		expect(screen.getByText(/tidak muncul di \/nearby/)).toBeInTheDocument();
		// The demo helper says what the flag means, in the operator's words.
		expect(screen.getByText(/bukan faskes nyata/)).toBeInTheDocument();
	});

	it('seeds the fields from the row on edit', () => {
		render(FacilityEditor, {
			props: {
				facility: facilityRow({ latitude: -6.2088, longitude: 106.8456, is_demo: true })
			}
		});

		expect(screen.getByLabelText(/Lintang/)).toHaveValue('-6.2088');
		expect(screen.getByLabelText(/Bujur/)).toHaveValue('106.8456');
		expect(screen.getByLabelText('Faskes demo')).toBeChecked();
	});

	it('leaves the fields blank on edit when the row has no coordinates', () => {
		render(FacilityEditor, { props: { facility: facilityRow() } });

		expect(screen.getByLabelText(/Lintang/)).toHaveValue('');
		expect(screen.getByLabelText(/Bujur/)).toHaveValue('');
		expect(screen.getByLabelText('Faskes demo')).not.toBeChecked();
	});

	it('submits the typed coordinates and demo flag', async () => {
		const user = userEvent.setup();
		const onSubmit = vi.fn();
		render(FacilityEditor, { props: { facility: null, onSubmit } });

		// The required create fields, so the submit is not blocked by them.
		await user.type(screen.getByLabelText(/Nama fasilitas/), 'Puskesmas Baru');
		await user.selectOptions(screen.getByLabelText(/Tipe/), 'puskesmas');
		await user.type(screen.getByLabelText(/Jalan/), 'Jl. Baru No. 2');
		await user.type(screen.getByLabelText(/Kecamatan/), 'Cibinong');
		await user.type(screen.getByLabelText(/Kabupaten\/Kota/), 'Bogor');
		await user.type(screen.getByLabelText(/Provinsi/), 'Jawa Barat');
		await user.type(screen.getByLabelText(/Nomor telepon/), '08123456789');
		await user.type(screen.getByLabelText(/Kode singkat/), 'BRU');
		await user.type(screen.getByLabelText(/Lintang/), '-6.2088');
		await user.type(screen.getByLabelText(/Bujur/), '106.8456');
		await user.click(screen.getByLabelText('Faskes demo'));

		await user.click(screen.getByRole('button', { name: 'Simpan' }));

		expect(onSubmit).toHaveBeenCalledTimes(1);
		expect(onSubmit.mock.calls[0][0]).toMatchObject({
			latitude: '-6.2088',
			longitude: '106.8456',
			is_demo: true
		});
	});

	it('shows the range error and does not submit an out-of-range latitude', async () => {
		const user = userEvent.setup();
		const onSubmit = vi.fn();
		render(FacilityEditor, { props: { facility: null, onSubmit } });

		await user.type(screen.getByLabelText(/Lintang/), '200');
		await user.click(screen.getByRole('button', { name: 'Simpan' }));

		expect(screen.getByText('Lintang harus di antara -90 dan 90.')).toBeInTheDocument();
		expect(onSubmit).not.toHaveBeenCalled();
	});
});
