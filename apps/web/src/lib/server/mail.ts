// apps/web/src/lib/server/mail.ts
//
// Transactional-mail sink for the SIGAP self-hosted identity layer. Better Auth
// needs exactly two outbound messages — the email-verification link and the
// password-reset link — and this module is the ONLY place that "sends" them.
//
// TWO SINKS, CHOSEN BY CONFIGURATION
//
//   1. SMTP transport (real delivery). When `SIGAP_SMTP_URL` parses as
//      `smtp(s)://[user:pass@]host[:port]` AND `SIGAP_MAIL_FROM` names a sender
//      address, messages are sent with nodemailer. The URL form works with any
//      SMTP server — including Resend's (`smtps://resend:<api-key>@
//      smtp.resend.com:465`, see `.env.example`). No account exists yet and no
//      credential is stored anywhere in this repository; the operator supplies
//      both variables at runtime (see `assertMailConfig`).
//   2. Local capture (development only). With no transport configured, in a
//      `local` environment (`SIGAP_ENV=local`), the message is APPENDED to
//      `<repo-root>/.local-preview/mail.log` and a one-line preview (recipient,
//      subject, the actionable URL) is written to the server console. That file
//      is the local mail capture: a developer opens it, copies the link and
//      completes the flow. `.local-preview/` is gitignored at the repo root and
//      already holds the dev service logs (`web.log`, `api.log`, …), so
//      captured mail sits next to the process that produced it and never lands
//      in a commit.
//
// The path is resolved by walking UP from `process.cwd()` to the nearest
// ancestor holding `pnpm-workspace.yaml` (or `.git`) — NOT by assuming the cwd.
// `scripts/dev/Run-V22Service.ps1` does `Set-Location apps\web` before serving
// the web app, so a naive `join(process.cwd(), '.local-preview')` would create a
// stray untracked directory inside `apps/web`. `SIGAP_MAIL_LOG` overrides the
// file path outright when a run needs mail somewhere explicit.
//
// FAIL-CLOSED, NEVER SILENT
//
// `assertMailConfig()` (called from `auth.better.ts` at module construction,
// skipped during `vite build`) throws at startup when the configuration
// contradicts itself: an SMTP URL is set but incomplete (unparsable, or no
// sender address), or email verification is enforced in a non-local
// environment with no transport behind it (accounts would be created that can
// never verify). A deployment that believes it has mail must not discover the
// fact from a user complaint.
//
// On the request path the opposite rule holds: `sendMail` NEVER THROWS. Both
// callers are reached from public endpoints, and `/send-verification-email` in
// better-auth 1.7.20 re-throws a sender failure (dist/api/routes/
// email-verification.mjs: a real unverified address then gets 500 while an
// unknown one gets 200 — an enumeration oracle). A sink that cannot fail is
// what keeps those responses indistinguishable. A failed SMTP send is logged
// loudly (`SEND FAILED …`) and resolved anyway; a message with no sink at all
// in a non-local environment is logged as DROPPED and resolved. See
// `design/email-recovery-mfa.md` §anti-enumeration.

import { appendFileSync, existsSync, mkdirSync } from "node:fs";
import { dirname, join, resolve } from "node:path";
import nodemailer from "nodemailer";
import { emailVerificationRequired, isLocalEnvironment } from "./environment";

/** One outbound transactional message. `kind` is a log label, not a routing key. */
export interface SigapMail {
	to: string;
	subject: string;
	text: string;
	kind?: "email-verification" | "password-reset" | string;
}

/** A parsed, complete SMTP endpoint: host + port + TLS mode + credentials. */
export interface SmtpEndpoint {
	host: string;
	port: number;
	/** Implicit TLS (`smtps://`, or `smtp://` on port 465). Otherwise STARTTLS. */
	secure: boolean;
	user?: string;
	pass?: string;
}

/** A complete, sendable mail configuration: endpoint + sender address. */
export interface MailTransportConfig {
	smtp: SmtpEndpoint;
	from: string;
}

const CAPTURE_FILE_NAME = "mail.log";
const MAX_ROOT_WALK = 12;

/** Cached resolution — the repo does not move under a running process. */
let cachedPath: string | null = null;

/**
 * Nearest ancestor of `start` that looks like the repository root, or `null`
 * when the walk hits the filesystem root first. Sync and memoized-in-effect:
 * it runs once per process.
 */
function findRepoRoot(start: string): string | null {
	let dir = resolve(start);
	for (let i = 0; i < MAX_ROOT_WALK; i++) {
		if (existsSync(join(dir, "pnpm-workspace.yaml")) || existsSync(join(dir, ".git"))) {
			return dir;
		}
		const parent = dirname(dir);
		if (parent === dir) break;
		dir = parent;
	}
	return null;
}

/**
 * Absolute path of the capture file: `SIGAP_MAIL_LOG` when set, else
 * `<repo-root>/.local-preview/mail.log`, else `<cwd>/.local-preview/mail.log`
 * as a last resort (a non-repository checkout).
 */
export function capturePath(): string {
	if (cachedPath) return cachedPath;
	const override = process.env.SIGAP_MAIL_LOG?.trim();
	if (override) {
		cachedPath = resolve(override);
		return cachedPath;
	}
	const root = findRepoRoot(process.cwd()) ?? process.cwd();
	cachedPath = join(root, ".local-preview", CAPTURE_FILE_NAME);
	return cachedPath;
}

/** True when an SMTP endpoint is configured. NOT a claim that mail is delivered. */
export function smtpConfigured(): boolean {
	return Boolean(process.env.SIGAP_SMTP_URL?.trim());
}

/**
 * Parse `smtp(s)://[user:pass@]host[:port]` into an endpoint, or `null` when
 * the value is not a usable SMTP URL. `smtps://` means implicit TLS
 * (default port 465); `smtp://` means STARTTLS (default port 587), except
 * port 465, which is implicit TLS by convention. Credentials are
 * percent-decoded, so a password containing `@` or `:` must be encoded.
 */
export function parseSmtpUrl(raw: string): SmtpEndpoint | null {
	let url: URL;
	try {
		url = new URL(raw.trim());
	} catch {
		return null;
	}
	if (url.protocol !== "smtp:" && url.protocol !== "smtps:") return null;
	if (!url.hostname) return null;
	const explicitPort = url.port ? Number(url.port) : NaN;
	if (url.port && (!Number.isInteger(explicitPort) || explicitPort < 1 || explicitPort > 65535)) {
		return null;
	}
	const secure = url.protocol === "smtps:" || explicitPort === 465;
	const port = Number.isInteger(explicitPort) ? explicitPort : secure ? 465 : 587;
	let user: string | undefined;
	let pass: string | undefined;
	try {
		user = url.username ? decodeURIComponent(url.username) : undefined;
		pass = url.password ? decodeURIComponent(url.password) : undefined;
	} catch {
		return null;
	}
	return { host: url.hostname, port, secure, user, pass };
}

/**
 * The complete mail configuration, or `null` when delivery is not set up.
 * Complete means BOTH halves exist: a parseable `SIGAP_SMTP_URL` and a
 * `SIGAP_MAIL_FROM` sender address containing `@`. Either half alone is a
 * misconfiguration, not a transport — see `assertMailConfig`.
 */
export function mailTransportConfig(): MailTransportConfig | null {
	const raw = process.env.SIGAP_SMTP_URL?.trim();
	if (!raw) return null;
	const smtp = parseSmtpUrl(raw);
	const from = process.env.SIGAP_MAIL_FROM?.trim();
	if (!smtp || !from || !from.includes("@")) return null;
	return { smtp, from };
}

/** True when a message handed to `sendMail` will actually be sent over SMTP. */
export function mailTransportReady(): boolean {
	return mailTransportConfig() !== null;
}

/**
 * True when a message handed to `sendMail` can actually reach someone: either
 * a real transport exists, or the run is local and the capture file is the
 * delivery mechanism. In a non-local environment with no transport, the
 * message has nowhere to go — pages that offer email flows must say so
 * instead of pretending (see the forgot-password page).
 */
export function mailDeliverable(): boolean {
	return mailTransportReady() || isLocalEnvironment();
}

/**
 * Fail closed at startup on a self-contradictory mail configuration. Called
 * from `auth.better.ts` at module construction; `building` is passed through
 * so `vite build`/prerender — which evaluates the module with no runtime env
 * — is not failed by an absent configuration.
 *
 * Throws when:
 *
 *   - `SIGAP_SMTP_URL` is set but the transport is incomplete (the URL does
 *     not parse, or `SIGAP_MAIL_FROM` is missing). A half-configured sender
 *     must be fixed or removed, not discovered from dropped mail.
 *   - Email verification is enforced (`SIGAP_REQUIRE_EMAIL_VERIFICATION=true`)
 *     in a non-local environment with no transport: every new account would be
 *     created unverifiable. In a local environment the capture file delivers
 *     the link to the developer, so no throw.
 */
export function assertMailConfig(opts: { building: boolean }): void {
	if (opts.building) return;
	if (smtpConfigured() && !mailTransportReady()) {
		throw new Error(
			"SIGAP_SMTP_URL is set but the mail transport is incomplete: " +
				"the URL must parse as smtp(s)://[user:pass@]host[:port] and SIGAP_MAIL_FROM " +
				"must be set to a valid sender address. Fix the configuration or unset " +
				"SIGAP_SMTP_URL to use the local capture file."
		);
	}
	if (emailVerificationRequired() && !isLocalEnvironment() && !mailTransportReady()) {
		throw new Error(
			"SIGAP_REQUIRE_EMAIL_VERIFICATION=true but no mail transport is configured in a " +
				"non-local environment: new accounts would be created that can never verify. " +
				"Set SIGAP_SMTP_URL + SIGAP_MAIL_FROM, or leave verification off until delivery exists."
		);
	}
}

/** First `http(s)://` token in the body — the link a developer actually needs. */
function firstUrl(text: string): string | null {
	const match = /https?:\/\/\S+/.exec(text);
	return match ? match[0] : null;
}

let captureDirReadyFor: string | null = null;

/**
 * Create the capture directory once per resolved path. Called inside the
 * non-throwing body, so a permission failure surfaces as a log line rather than
 * as a 500 on a public endpoint.
 */
function ensureCaptureDir(file: string): void {
	const dir = dirname(file);
	if (captureDirReadyFor === dir) return;
	mkdirSync(dir, { recursive: true });
	captureDirReadyFor = dir;
}

/**
 * Hand one message to the configured sink.
 *
 * - Transport configured: send over SMTP. A send failure is logged loudly
 *   and swallowed — see the module header: the sink must never throw, or the
 *   public endpoints gain an enumeration oracle.
 * - No transport, local environment: append to the capture file, print the
 *   one-line preview.
 * - No transport, non-local environment: **nothing is delivered** — one loud
 *   error per message, and no link written to disk. A real deployment must
 *   not persist live reset links in a plaintext file.
 *
 * Resolves in all cases; never rejects. Callers in `auth.better.ts` pass the
 * `{ user, url, token }` payload Better Auth hands them straight through.
 */
export async function sendMail(mail: SigapMail): Promise<void> {
	const label = mail.kind ? `${mail.kind} ` : "";
	const config = mailTransportConfig();
	if (config) {
		const transporter = nodemailer.createTransport({
			host: config.smtp.host,
			port: config.smtp.port,
			secure: config.smtp.secure,
			auth: config.smtp.user
				? { user: config.smtp.user, pass: config.smtp.pass ?? "" }
				: undefined
		});
		try {
			await transporter.sendMail({
				from: config.from,
				to: mail.to,
				subject: mail.subject,
				text: mail.text
			});
			console.log(
				`[sigap mail] sent ${label}to=${mail.to} subject=${mail.subject} via ${config.smtp.host}`
			);
		} catch (err) {
			console.error(`[sigap mail] SEND FAILED ${label}to=${mail.to} subject=${mail.subject}`, err);
		}
		return;
	}

	if (!isLocalEnvironment()) {
		console.error(
			`[sigap mail] DROPPED ${label}to=${mail.to} subject=${mail.subject} — no mail transport ` +
				"configured (set SIGAP_SMTP_URL + SIGAP_MAIL_FROM). A reset/verification link was " +
				"requested that cannot reach anyone."
		);
		return;
	}

	const stamp = new Date().toISOString();
	let file = "";
	try {
		file = capturePath();
		ensureCaptureDir(file);
		appendFileSync(
			file,
			`=== ${stamp}${mail.kind ? ` | ${mail.kind}` : ""} | to: ${mail.to} | subject: ${mail.subject} ===\n${mail.text}\n\n`
		);
	} catch (err) {
		console.error(`[sigap mail] capture failed for ${label}to=${mail.to} (${file || "path unresolved"})`, err);
		return;
	}

	const url = firstUrl(mail.text);
	console.log(
		`[sigap mail] captured ${label}to=${mail.to} subject=${mail.subject}${url ? ` url=${url}` : ""} → ${file}`
	);
}
