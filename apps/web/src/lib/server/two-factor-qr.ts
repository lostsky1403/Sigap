import QRCode from 'qrcode';

/**
 * The two-factor enrolment QR code as a PNG data URL, rendered locally
 * from the `otpauth://` URI — the secret is never sent to an external QR
 * service.
 *
 * Lives here, not in `keamanan/+page.server.ts`: SvelteKit rejects any
 * export from a `+page.server.ts` that is not `load`, `actions`, or a
 * `_`-prefixed name, so the helper must be importable without being
 * exported from the route module.
 *
 * Returns '' when the URI is not a well-formed `otpauth://` URI (wrong
 * scheme, unparseable, or no `secret` parameter) or the render fails.
 * Callers treat '' as "no QR": enrolment still works from the manual
 * secret, so a QR failure can never block enrolment.
 */
export async function totpQrDataUrl(totpURI: string): Promise<string> {
	if (!totpURI.startsWith('otpauth://')) return '';
	let url: URL;
	try {
		url = new URL(totpURI);
	} catch {
		return '';
	}
	// A URI that parses but carries no secret is not a usable enrolment
	// URI (it cannot come from Better Auth); rendering a QR for it would
	// only enrol the person into a dead account.
	if (!url.searchParams.get('secret')) return '';
	try {
		return await QRCode.toDataURL(totpURI, { errorCorrectionLevel: 'M', margin: 1 });
	} catch {
		return '';
	}
}
