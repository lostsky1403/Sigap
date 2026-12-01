/**
 * Environment predicates for the web tier.
 *
 * `SIGAP_ENV` is the single marker that decides whether a dev-only
 * affordance is armed anywhere in the stack: the Go API refuses dev
 * capabilities outside `local` (`config.GuardDevCapabilities`), the
 * production compose overlays refuse to start without an explicit
 * non-local value, and the base compose defaults it to `local` for
 * development.
 *
 * The comparison here is deliberately identical to the one in
 * `localE2eActorHeader()` (`auth.ts`): lowercased, no trim, `=== 'local'`.
 * Two gates that read the same variable must agree on every value — a
 * banner that claimed the dev identity was armed while the selector
 * refused to inject it (or vice versa) would be a lie in exactly the
 * direction this file exists to prevent. In particular an unset or
 * blank `SIGAP_ENV` is NOT local, so the fail-closed direction is to
 * hide every dev-only affordance.
 */
export function isLocalEnvironment(): boolean {
	return (process.env.SIGAP_ENV || '').toLowerCase() === 'local';
}

/**
 * Whether Better Auth enforces email verification before sign-in.
 *
 * One env comparison, read here so `auth.better.ts` (which enforces it) and
 * `mail.ts` (which must fail closed when enforcement has no delivery behind
 * it) cannot drift apart. Default off: enforcing verification before a real
 * transport exists locks every account out — see
 * `design/email-recovery-mfa.md` §7(4).
 */
export function emailVerificationRequired(): boolean {
	return process.env.SIGAP_REQUIRE_EMAIL_VERIFICATION === 'true';
}
