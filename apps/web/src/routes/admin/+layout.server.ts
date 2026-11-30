import type { LayoutServerLoad } from './$types';
import { isLocalEnvironment } from '$lib/server/environment';

/**
 * Admin layout data.
 *
 * One field, and it is the only thing this layout needs from the server:
 * whether the "Pratinjau pengembangan" banner may be shown. The banner
 * states that the admin screens run as a seeded test identity, which is
 * true only while the dev-identity affordance is armed — and that
 * affordance is armed only under `SIGAP_ENV=local` (see
 * `localE2eActorHeader()` in `$lib/server/auth.ts` and the Go side's
 * `GuardDevCapabilities`). So the banner is shown exactly when the
 * process is local, and hidden in production, staging, and whenever
 * `SIGAP_ENV` is unset — fail closed, never defaulting to "local".
 *
 * A boolean is all the client ever sees: the raw env value stays on the
 * server, following the root layout's rule that only safe, serializable
 * facts cross into the browser.
 */
export const load: LayoutServerLoad = () => {
	return {
		showDevBanner: isLocalEnvironment()
	};
};
