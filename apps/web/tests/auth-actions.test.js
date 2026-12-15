// Auth form action regression tests — boots the production adapter-node build
// and exercises the REAL Better Auth (self-hosted `auth` schema) contract, with
// NO Supabase mock. Two boots drive the two environments that matter:
//
//   1. UNCONFIGURED — no BETTER_AUTH_SECRET and no Postgres URL. Asserts the
//      degraded "auth not configured" wiring: login/register pages render
//      authConfigured=false (the 'Layanan akun belum diaktifkan' notice), the
//      login action fails 503 (service unavailable, not a whole-site 500), and
//      logout still 303s.
//   2. DB-WIRED PLACEHOLDER — BETTER_AUTH_SECRET set and SIGAP_DATABASE_URL
//      pointed at a closed localhost port so `locals.auth` is truthy WITHOUT a
//      live Postgres. Asserts the form-validation short-circuit: empty /
//      too-short / mismatched credentials return 400 before any DB query.
//
// The successful sign-in cookie (`better-auth.session_token`) is intentionally
// NOT asserted here: producing it requires a live Postgres reachable at
// SIGAP_DATABASE_URL with the `auth` schema migrated. See the summary note /
// scripts/verify-better-auth-journey.mjs for the live-DB journey.
//
// Usage: node tests/auth-actions.test.js  (builds first if build/ is absent)

import assert from 'node:assert';
import { spawn, spawnSync } from 'node:child_process';
import fs from 'node:fs';
import net from 'node:net';
import path from 'node:path';
import { fileURLToPath } from 'node:url';

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const root = path.join(__dirname, '..');
const buildEntry = path.join(root, 'build', 'index.js');

if (!fs.existsSync(buildEntry)) {
	console.log('build/ not found — running vite build first');
	const built = spawnSync('pnpm build', { cwd: root, shell: true, stdio: 'inherit' });
	if (built.status !== 0) {
		console.error('vite build failed');
		process.exit(1);
	}
}
assert(fs.existsSync(buildEntry), 'build/index.js must exist after build');

const freePort = () =>
	new Promise((resolve, reject) => {
		const srv = net.createServer();
		srv.listen(0, '127.0.0.1', () => {
			const port = srv.address().port;
			srv.close(() => resolve(port));
		});
		srv.on('error', reject);
	});

// Build a child env with every auth-affecting var scrubbed, then the caller's
// overrides applied. This guarantees the UNCONFIGURED boot is genuinely absent
// of a DB/secret even if the parent process exported one.
const cleanEnv = (overrides) => {
	const env = { ...process.env };
	delete env.SIGAP_DATABASE_URL;
	delete env.DATABASE_URL;
	delete env.BETTER_AUTH_SECRET;
	delete env.BETTER_AUTH_URL;
	delete env.PUBLIC_SUPABASE_URL;
	delete env.PUBLIC_SUPABASE_ANON_KEY;
	return { ...env, ...overrides };
};

// Spawn the built server on a fresh port and block until /auth/login answers.
const startApp = async (overrides) => {
	const port = await freePort();
	const webUrl = `http://127.0.0.1:${port}`;
	const child = spawn(process.execPath, [buildEntry], {
		cwd: root,
		env: cleanEnv({
			PORT: String(port),
			HOST: '127.0.0.1',
			ORIGIN: webUrl,
			...overrides
		}),
		stdio: ['ignore', 'ignore', 'inherit']
	});
	for (let i = 0; i < 60; i++) {
		try {
			const r = await fetch(webUrl + '/auth/login');
			if (r.status === 200) return { child, webUrl };
		} catch {
			// not up yet
		}
		await new Promise((r) => setTimeout(r, 500));
	}
	child.kill();
	throw new Error('web server did not become ready: ' + webUrl);
};

const stopApp = async (child) => {
	if (child && !child.killed) {
		child.kill();
		await new Promise((r) => child.once('exit', r));
	}
};

const post = (webUrl, route, fields, cookies) =>
	fetch(webUrl + route, {
		method: 'POST',
		headers: {
			'content-type': 'application/x-www-form-urlencoded',
			// Emulate a real browser form submission: text/html accept puts
			// SvelteKit in form mode (redirect 303 / fail status + HTML) instead
			// of JSON action mode (HTTP 200 + envelope), matching production.
			accept: 'text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8',
			origin: webUrl,
			...(cookies ? { cookie: cookies } : {})
		},
		body: new URLSearchParams(fields).toString(),
		redirect: 'manual'
	});

let failed = 0;
const check = (name, ok, actual) => {
	if (ok) {
		console.log(`  PASS  ${name}`);
	} else {
		failed++;
		console.log(`  FAIL  ${name}  (actual: ${JSON.stringify(actual)})`);
	}
};

try {
	// ---- Phase 1: UNCONFIGURED (no Better Auth secret, no Postgres) ----
	{
		console.log('Phase 1: auth unconfigured (no BETTER_AUTH_SECRET / no DB)');
		const { child, webUrl } = await startApp({});

		for (const p of ['/auth/login', '/auth/register']) {
			const r = await fetch(webUrl + p);
			const body = await r.text();
			check(`GET ${p} -> 200`, r.status === 200, r.status);
			check(
				`GET ${p} renders authConfigured=false (unavailable notice)`,
				body.includes('data-testid="auth-unavailable"'),
				body.slice(0, 80)
			);
			check(
				`GET ${p} shows the "akun belum diaktifkan" copy (authConfigured===false path)`,
				body.includes('Layanan akun belum diaktifkan'),
				body.slice(0, 80)
			);
		}

		// The forgot-password and reset pages withhold their forms the same
		// way when the auth store is absent: the outage notice, not a form
		// that can never succeed.
		for (const p of ['/auth/lupa-kata-sandi', '/auth/atur-ulang-kata-sandi']) {
			const r = await fetch(webUrl + p);
			const body = await r.text();
			check(`GET ${p} -> 200`, r.status === 200, r.status);
			check(
				`GET ${p} renders authConfigured=false (unavailable notice)`,
				body.includes('data-testid="auth-unavailable"'),
				body.slice(0, 80)
			);
		}

		// The login page must offer the way out for a forgotten password.
		let r = await fetch(webUrl + '/auth/login');
		let body = await r.text();
		check('GET /auth/login links to the forgot-password page', body.includes('/auth/lupa-kata-sandi'), body.slice(0, 200));
		check('GET /auth/login shows "Lupa kata sandi?"', body.includes('Lupa kata sandi?'), body.slice(0, 200));

		// The register page must NOT promise a verification email when
		// verification is off (the default): no email is ever sent.
		r = await fetch(webUrl + '/auth/register');
		body = await r.text();
		check(
			'GET /auth/register does NOT promise a verification email when verification is off',
			!body.includes('periksa email bila verifikasi diaktifkan'),
			body.slice(0, 200)
		);

		// The forgot-password and reset actions with a store absent must fail
		// 503 (service unavailable), never a 500 or an errant 404.
		r = await post(webUrl, '/auth/lupa-kata-sandi', { email: 'a@b.c' });
		check('POST /auth/lupa-kata-sandi unconfigured -> 503', r.status === 503, r.status);

		r = await post(webUrl, '/auth/atur-ulang-kata-sandi', {
			token: 'deadbeefdeadbeefdeadbeef',
			password: 'valid-password',
			confirm: 'valid-password'
		});
		check('POST /auth/atur-ulang-kata-sandi unconfigured -> 503', r.status === 503, r.status);

		// The login action with a store absent must fail 503 (service
		// unavailable), never a 500 or an errant 404 (missing action).
		r = await post(webUrl, '/auth/login', { email: 'a@b.c', password: 'whatever' });
		check('POST /auth/login unconfigured -> 503', r.status === 503, r.status);

		// Logout is store-independent: it must still 303 and land on /.
		r = await post(webUrl, '/auth/logout', {});
		check('POST /auth/logout -> 303', r.status === 303, r.status);
		check('logout redirects to /', r.headers.get('location') === '/', r.headers.get('location'));

		// P-13: the two-factor pages. The settings page requires a session,
		// so without one it 303s to the sign-in form (never a 500 or a form
		// that can never succeed); the challenge page renders its code form
		// (it carries no session of its own), and both actions fail 503
		// with the store absent.
		r = await fetch(webUrl + '/auth/keamanan', { redirect: 'manual' });
		check('GET /auth/keamanan signed-out -> 303', r.status === 303, r.status);
		check(
			'GET /auth/keamanan redirects to the sign-in form',
			(r.headers.get('location') ?? '').startsWith('/auth/login?redirectTo='),
			r.headers.get('location')
		);

		r = await fetch(webUrl + '/auth/login/dua-faktor');
		body = await r.text();
		check('GET /auth/login/dua-faktor -> 200', r.status === 200, r.status);
		// The challenge page withholds its form the same way when the auth
		// store is absent: the outage notice, not a form that can never
		// succeed (the action below answers 503 in this state).
		check(
			'GET /auth/login/dua-faktor renders authConfigured=false (unavailable notice)',
			body.includes('data-testid="auth-unavailable"'),
			body.slice(0, 80)
		);
		check(
			'GET /auth/login/dua-faktor withholds the code form when unconfigured',
			!body.includes('data-testid="totp-form"'),
			body.slice(0, 80)
		);

		// The settings page load redirects a signed-out visitor to the
		// sign-in form, and that redirect also wins the render after the
		// enable action refuses (503) — so the POST answers 303 to the
		// sign-in form, which is the correct way out for a signed-out
		// visitor, not a form that can never succeed.
		r = await post(webUrl, '/auth/keamanan?/enable', { password: 'whatever' });
		check('POST /auth/keamanan?/enable signed-out -> 303', r.status === 303, r.status);
		check(
			'POST /auth/keamanan?/enable redirects to the sign-in form',
			(r.headers.get('location') ?? '').startsWith('/auth/login?redirectTo='),
			r.headers.get('location')
		);

		r = await post(webUrl, '/auth/login/dua-faktor', { method: 'totp', code: '123456' });
		check('POST /auth/login/dua-faktor unconfigured -> 503', r.status === 503, r.status);

		await stopApp(child);
	}

	// ---- Phase 2: DB-WIRED placeholder (validation short-circuit, no live DB) --
	{
		console.log('Phase 2: DB-wired placeholder (validation short-circuits; no live DB)');
		const { child, webUrl } = await startApp({
			BETTER_AUTH_SECRET: 'test-secret-not-used-to-sign-real-sessions',
			// Closed localhost port: `databaseConfigured()` is true so the action
			// body runs, but no real Postgres is reachable — the 400 assertions
			// below must return before any DB query would be issued.
			SIGAP_DATABASE_URL: 'postgres://sigap:test@127.0.0.1:59999/sigap?sslmode=verify-full&sslrootcert=/run/sigap-certs/ca.crt',
			// Non-local with no SMTP transport, so mail cannot be delivered:
			// the forgot-password page must say so honestly (mail-unavailable),
			// deterministically, whatever the parent process exported.
			SIGAP_ENV: 'staging'
		});

		// Auth is now "configured" (locals.auth truthy), so the page should NOT
		// render the unavailable notice.
		let r = await fetch(webUrl + '/auth/login');
		let body = await r.text();
		check(
			'GET /auth/login with DB-wired placeholder does NOT render unavailable notice',
			!body.includes('data-testid="auth-unavailable"'),
			body.slice(0, 80)
		);

		// P-13: the challenge page renders its code form once auth is
		// configured (it carries no session of its own, so no redirect).
		r = await fetch(webUrl + '/auth/login/dua-faktor');
		body = await r.text();
		check('GET /auth/login/dua-faktor (DB-wired) -> 200', r.status === 200, r.status);
		check(
			'GET /auth/login/dua-faktor renders the authenticator-code form',
			body.includes('data-testid="totp-form"'),
			body.slice(0, 80)
		);

		// Empty email/password: the action validates before signInEmail, so this
		// must 400 with no DB touch.
		r = await post(webUrl, '/auth/login', { email: '', password: '' });
		body = await r.text();
		check('POST /auth/login empty fields -> 400', r.status === 400, r.status);
		check('login missing-fields message present', body.includes('wajib diisi'), body.slice(0, 80));

		// Register validation ladder — none of these should reach signUpEmail.
		r = await post(webUrl, '/auth/register', { email: '', password: '', confirm: '' });
		body = await r.text();
		check('POST /auth/register empty fields -> 400', r.status === 400, r.status);
		check('register missing-fields message present', body.includes('wajib diisi'), body.slice(0, 80));

		r = await post(webUrl, '/auth/register', {
			email: 'new@example.com',
			password: 'short',
			confirm: 'short'
		});
		body = await r.text();
		check('POST /auth/register short password -> 400', r.status === 400, r.status);
		check('register min-length message present', body.includes('minimal 8 karakter'), body.slice(0, 80));

		r = await post(webUrl, '/auth/register', {
			email: 'new@example.com',
			password: 'valid-password',
			confirm: 'different-password'
		});
		body = await r.text();
		check('POST /auth/register password mismatch -> 400', r.status === 400, r.status);
		check('register mismatch message present', body.includes('tidak sama'), body.slice(0, 80));

		// Forgot-password page: auth is configured, but mail cannot be
		// delivered in this environment (non-local, no SMTP transport), so
		// the form is withheld and the page says so honestly.
		r = await fetch(webUrl + '/auth/lupa-kata-sandi');
		body = await r.text();
		check('GET /auth/lupa-kata-sandi (DB-wired) -> 200', r.status === 200, r.status);
		check(
			'GET /auth/lupa-kata-sandi renders mail-unavailable when delivery is impossible',
			body.includes('data-testid="mail-unavailable"'),
			body.slice(0, 200)
		);
		check(
			'GET /auth/lupa-kata-sandi withholds the form when delivery is impossible',
			!body.includes('data-testid="forgot-form"'),
			body.slice(0, 200)
		);

		// Empty email: the action validates before the delivery check.
		r = await post(webUrl, '/auth/lupa-kata-sandi', { email: '' });
		body = await r.text();
		check('POST /auth/lupa-kata-sandi empty email -> 400', r.status === 400, r.status);
		check('forgot empty-email message present', body.includes('Email wajib diisi'), body.slice(0, 80));

		// A real address with no delivery: fail closed with an honest 503,
		// not a success message for mail that goes nowhere.
		r = await post(webUrl, '/auth/lupa-kata-sandi', { email: 'user@example.com' });
		body = await r.text();
		check('POST /auth/lupa-kata-sandi with no delivery -> 503', r.status === 503, r.status);
		check('forgot no-delivery message present', body.includes('belum tersedia'), body.slice(0, 80));

		// Reset page without a token: the invalid state, not a form.
		r = await fetch(webUrl + '/auth/atur-ulang-kata-sandi');
		body = await r.text();
		check('GET /auth/atur-ulang-kata-sandi without token -> 200', r.status === 200, r.status);
		check(
			'GET /auth/atur-ulang-kata-sandi without token renders reset-invalid',
			body.includes('data-testid="reset-invalid"'),
			body.slice(0, 200)
		);
		check(
			'GET /auth/atur-ulang-kata-sandi without token withholds the form',
			!body.includes('data-testid="reset-form"'),
			body.slice(0, 200)
		);

		// With a token (validity is the action's job, not the page's): the form.
		r = await fetch(webUrl + '/auth/atur-ulang-kata-sandi?token=abc123');
		body = await r.text();
		check('GET /auth/atur-ulang-kata-sandi?token=… -> 200', r.status === 200, r.status);
		check(
			'GET /auth/atur-ulang-kata-sandi?token=… renders the reset form',
			body.includes('data-testid="reset-form"'),
			body.slice(0, 200)
		);

		// Reset validation ladder — none of these should reach resetPassword.
		r = await post(webUrl, '/auth/atur-ulang-kata-sandi', {
			token: '',
			password: 'valid-password',
			confirm: 'valid-password'
		});
		body = await r.text();
		check('POST /auth/atur-ulang-kata-sandi empty token -> 400', r.status === 400, r.status);
		check('reset empty-token message present', body.includes('tidak valid'), body.slice(0, 80));

		r = await post(webUrl, '/auth/atur-ulang-kata-sandi', {
			token: 'abc123',
			password: 'short',
			confirm: 'short'
		});
		body = await r.text();
		check('POST /auth/atur-ulang-kata-sandi short password -> 400', r.status === 400, r.status);
		check('reset min-length message present', body.includes('minimal 8 karakter'), body.slice(0, 80));

		r = await post(webUrl, '/auth/atur-ulang-kata-sandi', {
			token: 'abc123',
			password: 'valid-password',
			confirm: 'different-password'
		});
		body = await r.text();
		check('POST /auth/atur-ulang-kata-sandi password mismatch -> 400', r.status === 400, r.status);
		check('reset mismatch message present', body.includes('tidak sama'), body.slice(0, 80));

		// A well-formed reset reaches the token lookup, which fails fast
		// against the closed-port placeholder DB: 503, not a hang or a 500.
		r = await post(webUrl, '/auth/atur-ulang-kata-sandi', {
			token: 'abc123',
			password: 'valid-password',
			confirm: 'valid-password'
		});
		body = await r.text();
		check('POST /auth/atur-ulang-kata-sandi with DB unreachable -> 503', r.status === 503, r.status);

		// The register page must NOT promise a verification email when
		// verification is off, even with auth configured.
		r = await fetch(webUrl + '/auth/register');
		body = await r.text();
		check(
			'GET /auth/register (DB-wired) does NOT promise a verification email',
			!body.includes('periksa email bila verifikasi diaktifkan'),
			body.slice(0, 200)
		);

		// Logout still 303s (signOut on a sessionless request is swallowed; the
		// redirect is unconditional).
		r = await post(webUrl, '/auth/logout', {});
		check('POST /auth/logout (DB-wired) -> 303', r.status === 303, r.status);

		await stopApp(child);
	}

	if (failed === 0) {
		console.log('✅ Auth form action regression tests passed (Better Auth contract)');
	} else {
		console.log(`❌ ${failed} auth action check(s) failed`);
	}
} catch (err) {
	failed++;
	console.error('❌ Auth action test failure:', err.message);
}

process.exit(failed === 0 ? 0 : 1);