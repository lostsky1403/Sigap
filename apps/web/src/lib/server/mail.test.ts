import { createServer, type Server, type Socket } from 'node:net';
import { existsSync, mkdtempSync, readFileSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { describe, expect, it, beforeEach, afterEach, vi } from 'vitest';

/**
 * The mail sink (`mail.ts`): SMTP transport + local capture + fail-closed
 * startup guard.
 *
 * `capturePath` memoizes its resolution, so every test re-imports the module
 * after `vi.resetModules()` — the same isolation the production process gets
 * from starting once. Environment is manipulated directly (same pattern as
 * `environment.test.ts`); the original env is restored after each test.
 */

const ORIGINAL_ENV = { ...process.env };
const MAIL_KEYS = ['SIGAP_ENV', 'SIGAP_SMTP_URL', 'SIGAP_MAIL_FROM', 'SIGAP_MAIL_LOG', 'SIGAP_REQUIRE_EMAIL_VERIFICATION'];

function setEnv(env: Record<string, string | undefined>) {
	for (const [key, value] of Object.entries(env)) {
		if (value === undefined) delete process.env[key];
		else process.env[key] = value;
	}
}

async function loadMail() {
	vi.resetModules();
	return (await import('./mail')) as typeof import('./mail');
}

beforeEach(() => {
	for (const key of MAIL_KEYS) delete process.env[key];
	vi.restoreAllMocks();
});

afterEach(() => {
	setEnv(ORIGINAL_ENV);
	vi.restoreAllMocks();
});

/**
 * A minimal SMTP server: enough of the protocol for nodemailer to complete a
 * send (EHLO → MAIL FROM → RCPT TO → DATA → QUIT), and nothing more. It
 * records the envelope and the message body so the test can assert the
 * transport actually delivered the message — not merely that `sendMail`
 * resolved.
 */
interface FakeSmtp {
	port: number;
	from: string[];
	to: string[];
	data: string;
	close: () => Promise<void>;
}

function startFakeSmtp(): Promise<FakeSmtp> {
	return new Promise((resolve, reject) => {
		const received: { from: string[]; to: string[]; data: string } = {
			from: [],
			to: [],
			data: ''
		};
		const sockets = new Set<Socket>();
		const server: Server = createServer((socket) => {
			sockets.add(socket);
			socket.write('220 fake.test ESMTP\r\n');
			let buffer = '';
			let inData = false;
			const dataLines: string[] = [];
			socket.on('data', (chunk: Buffer) => {
				buffer += chunk.toString('utf8');
				let idx: number;
				while ((idx = buffer.indexOf('\r\n')) >= 0) {
					const line = buffer.slice(0, idx);
					buffer = buffer.slice(idx + 2);
					if (inData) {
						if (line === '.') {
							inData = false;
							received.data = dataLines.join('\n');
							dataLines.length = 0;
							socket.write('250 OK\r\n');
						} else {
							dataLines.push(line);
						}
						continue;
					}
					const upper = line.toUpperCase();
					if (upper.startsWith('EHLO') || upper.startsWith('HELO')) {
						socket.write('250-fake.test\r\n250 8BITMIME\r\n');
					} else if (upper.startsWith('MAIL FROM:')) {
						received.from.push(line.slice('MAIL FROM:'.length).trim());
						socket.write('250 OK\r\n');
					} else if (upper.startsWith('RCPT TO:')) {
						received.to.push(line.slice('RCPT TO:'.length).trim());
						socket.write('250 OK\r\n');
					} else if (upper === 'DATA') {
						inData = true;
						socket.write('354 End data with <CR><LF>.<CR><LF>\r\n');
					} else if (upper === 'QUIT') {
						socket.write('221 Bye\r\n');
						socket.end();
					} else {
						socket.write('250 OK\r\n');
					}
				}
			});
			socket.on('close', () => sockets.delete(socket));
		});
		server.on('error', reject);
		server.listen(0, '127.0.0.1', () => {
			const address = server.address();
			if (!address || typeof address === 'string') {
				reject(new Error('fake SMTP server did not bind a port'));
				return;
			}
			resolve({
				port: address.port,
				get from() {
					return received.from;
				},
				get to() {
					return received.to;
				},
				get data() {
					return received.data;
				},
				close: () =>
					new Promise<void>((done) => {
						for (const s of sockets) s.destroy();
						server.close(() => done());
					})
			});
		});
	});
}

describe('parseSmtpUrl', () => {
	it('parses smtp:// with the STARTTLS default port 587', async () => {
		const mail = await loadMail();
		expect(mail.parseSmtpUrl('smtp://mail.example.com')).toEqual({
			host: 'mail.example.com',
			port: 587,
			secure: false,
			user: undefined,
			pass: undefined
		});
	});

	it('parses smtps:// with the implicit-TLS default port 465', async () => {
		const mail = await loadMail();
		const parsed = mail.parseSmtpUrl('smtps://resend:key123@smtp.resend.com');
		expect(parsed).toEqual({
			host: 'smtp.resend.com',
			port: 465,
			secure: true,
			user: 'resend',
			pass: 'key123'
		});
	});

	it('treats smtp:// on port 465 as implicit TLS', async () => {
		const mail = await loadMail();
		const parsed = mail.parseSmtpUrl('smtp://user:pass@mail.example.com:465');
		expect(parsed?.secure).toBe(true);
		expect(parsed?.port).toBe(465);
	});

	it('keeps an explicit non-default port', async () => {
		const mail = await loadMail();
		expect(mail.parseSmtpUrl('smtp://mail.example.com:2525')?.port).toBe(2525);
	});

	it('percent-decodes credentials', async () => {
		const mail = await loadMail();
		const parsed = mail.parseSmtpUrl('smtp://user%40corp:p%40ss%3Aword@mail.example.com');
		expect(parsed?.user).toBe('user@corp');
		expect(parsed?.pass).toBe('p@ss:word');
	});

	it.each([
		['garbage', 'not a URL at all'],
		['http://mail.example.com', 'wrong scheme'],
		['smtp://', 'no host'],
		['smtp://mail.example.com:0', 'port out of range'],
		['smtp://mail.example.com:99999', 'port out of range'],
		['smtp://mail.example.com:abc', 'non-numeric port'],
		['', 'empty']
	])('returns null for %s (%s)', async (raw) => {
		const mail = await loadMail();
		expect(mail.parseSmtpUrl(raw)).toBeNull();
	});
});

describe('mailTransportConfig', () => {
	it('is complete only when both the URL and the sender are present', async () => {
		const mail = await loadMail();
		setEnv({ SIGAP_SMTP_URL: 'smtp://mail.example.com', SIGAP_MAIL_FROM: 'SIGAP <noreply@sigap.test>' });
		expect(mail.mailTransportConfig()).toEqual({
			smtp: { host: 'mail.example.com', port: 587, secure: false, user: undefined, pass: undefined },
			from: 'SIGAP <noreply@sigap.test>'
		});
		expect(mail.mailTransportReady()).toBe(true);
		expect(mail.mailDeliverable()).toBe(true);
	});

	it('is null with a URL but no sender — a half-configured transport is not a transport', async () => {
		const mail = await loadMail();
		setEnv({ SIGAP_SMTP_URL: 'smtp://mail.example.com', SIGAP_MAIL_FROM: undefined });
		expect(mail.mailTransportConfig()).toBeNull();
		expect(mail.mailTransportReady()).toBe(false);
	});

	it('is null with a sender but no URL', async () => {
		const mail = await loadMail();
		setEnv({ SIGAP_SMTP_URL: undefined, SIGAP_MAIL_FROM: 'SIGAP <noreply@sigap.test>' });
		expect(mail.mailTransportConfig()).toBeNull();
	});

	it('is null when the sender has no address in it', async () => {
		const mail = await loadMail();
		setEnv({ SIGAP_SMTP_URL: 'smtp://mail.example.com', SIGAP_MAIL_FROM: 'SIGAP' });
		expect(mail.mailTransportConfig()).toBeNull();
	});

	it('is null when the URL does not parse', async () => {
		const mail = await loadMail();
		setEnv({ SIGAP_SMTP_URL: 'http://mail.example.com', SIGAP_MAIL_FROM: 'noreply@sigap.test' });
		expect(mail.mailTransportConfig()).toBeNull();
	});
});

describe('mailDeliverable', () => {
	it('is true in a local environment with no transport — capture is the delivery', async () => {
		const mail = await loadMail();
		setEnv({ SIGAP_ENV: 'local' });
		expect(mail.mailDeliverable()).toBe(true);
	});

	it('is false in a non-local environment with no transport — nothing can reach anyone', async () => {
		const mail = await loadMail();
		setEnv({ SIGAP_ENV: 'staging' });
		expect(mail.mailDeliverable()).toBe(false);
	});

	it('is false when the environment is unset and there is no transport', async () => {
		const mail = await loadMail();
		setEnv({ SIGAP_ENV: undefined });
		expect(mail.mailDeliverable()).toBe(false);
	});
});

describe('assertMailConfig', () => {
	it('never throws while building, even with a contradictory configuration', async () => {
		const mail = await loadMail();
		setEnv({
			SIGAP_SMTP_URL: 'not-a-url',
			SIGAP_REQUIRE_EMAIL_VERIFICATION: 'true',
			SIGAP_ENV: 'production'
		});
		expect(() => mail.assertMailConfig({ building: true })).not.toThrow();
	});

	it('throws when an SMTP URL is set but the transport is incomplete', async () => {
		const mail = await loadMail();
		setEnv({ SIGAP_SMTP_URL: 'smtp://mail.example.com', SIGAP_MAIL_FROM: undefined });
		expect(() => mail.assertMailConfig({ building: false })).toThrow(/incomplete/);
	});

	it('throws when verification is enforced with no transport outside local', async () => {
		const mail = await loadMail();
		setEnv({ SIGAP_REQUIRE_EMAIL_VERIFICATION: 'true', SIGAP_ENV: 'production' });
		expect(() => mail.assertMailConfig({ building: false })).toThrow(
			/SIGAP_REQUIRE_EMAIL_VERIFICATION/
		);
	});

	it('does not throw for enforced verification in a local environment — capture delivers', async () => {
		const mail = await loadMail();
		setEnv({ SIGAP_REQUIRE_EMAIL_VERIFICATION: 'true', SIGAP_ENV: 'local' });
		expect(() => mail.assertMailConfig({ building: false })).not.toThrow();
	});

	it('does not throw when the transport is complete', async () => {
		const mail = await loadMail();
		setEnv({
			SIGAP_SMTP_URL: 'smtp://mail.example.com',
			SIGAP_MAIL_FROM: 'noreply@sigap.test',
			SIGAP_REQUIRE_EMAIL_VERIFICATION: 'true',
			SIGAP_ENV: 'production'
		});
		expect(() => mail.assertMailConfig({ building: false })).not.toThrow();
	});

	it('does not throw with no mail configuration at all', async () => {
		const mail = await loadMail();
		expect(() => mail.assertMailConfig({ building: false })).not.toThrow();
	});
});

describe('sendMail', () => {
	it('delivers over SMTP to a real server: envelope and body arrive intact', async () => {
		const smtp = await startFakeSmtp();
		try {
			setEnv({
				SIGAP_SMTP_URL: `smtp://127.0.0.1:${smtp.port}`,
				SIGAP_MAIL_FROM: 'SIGAP <noreply@sigap.test>'
			});
			const mail = await loadMail();
			await mail.sendMail({
				to: 'user@example.com',
				subject: 'Atur ulang kata sandi Anda',
				text: 'Buka tautan ini: https://sigap.test/reset/TOKEN123',
				kind: 'password-reset'
			});
			expect(smtp.from).toEqual(['<noreply@sigap.test>']);
			expect(smtp.to).toEqual(['<user@example.com>']);
			expect(smtp.data).toContain('Subject: Atur ulang kata sandi Anda');
			expect(smtp.data).toContain('https://sigap.test/reset/TOKEN123');
		} finally {
			await smtp.close();
		}
	}, 15000);

	it('never throws when the SMTP server is unreachable — the failure is logged, not raised', async () => {
		const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
		const logSpy = vi.spyOn(console, 'log').mockImplementation(() => {});
		try {
			setEnv({
				SIGAP_SMTP_URL: 'smtp://127.0.0.1:59998',
				SIGAP_MAIL_FROM: 'noreply@sigap.test'
			});
			const mail = await loadMail();
			await expect(
				mail.sendMail({
					to: 'user@example.com',
					subject: 'Atur ulang kata sandi Anda',
					text: 'link',
					kind: 'password-reset'
				})
			).resolves.toBeUndefined();
			const logged = [...errorSpy.mock.calls.map((c) => String(c[0])), ...logSpy.mock.calls.map((c) => String(c[0]))].join('\n');
			expect(logged).toMatch(/SEND FAILED/);
		} finally {
			errorSpy.mockRestore();
			logSpy.mockRestore();
		}
	}, 15000);

	it('captures to SIGAP_MAIL_LOG in a local environment, with the link on the console', async () => {
		const dir = mkdtempSync(join(tmpdir(), 'sigap-mail-'));
		try {
			const logFile = join(dir, 'mail.log');
			const logSpy = vi.spyOn(console, 'log').mockImplementation(() => {});
			try {
				setEnv({ SIGAP_ENV: 'local', SIGAP_MAIL_LOG: logFile });
				const mail = await loadMail();
				expect(mail.capturePath()).toBe(logFile);
				await mail.sendMail({
					to: 'dev@example.com',
					subject: 'Verifikasi email Anda',
					text: 'Buka tautan ini: https://sigap.test/verify/TOKEN456',
					kind: 'email-verification'
				});
			} finally {
				logSpy.mockRestore();
			}
			const content = readFileSync(logFile, 'utf8');
			expect(content).toContain('email-verification');
			expect(content).toContain('to: dev@example.com');
			expect(content).toContain('Verifikasi email Anda');
			expect(content).toContain('https://sigap.test/verify/TOKEN456');
		} finally {
			rmSync(dir, { recursive: true, force: true });
		}
	});

	it('drops loudly — and writes nothing — with no transport outside a local environment', async () => {
		const dir = mkdtempSync(join(tmpdir(), 'sigap-mail-'));
		try {
			const logFile = join(dir, 'mail.log');
			const errorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
			try {
				setEnv({ SIGAP_ENV: 'staging', SIGAP_MAIL_LOG: logFile });
				const mail = await loadMail();
				await mail.sendMail({
					to: 'user@example.com',
					subject: 'Atur ulang kata sandi Anda',
					text: 'Buka tautan ini: https://sigap.test/reset/SECRET-LINK',
					kind: 'password-reset'
				});
				const logged = errorSpy.mock.calls.map((c) => String(c[0])).join('\n');
				expect(logged).toMatch(/DROPPED/);
			} finally {
				errorSpy.mockRestore();
			}
			// A live reset link must never land in a plaintext file.
			expect(existsSync(logFile)).toBe(false);
		} finally {
			rmSync(dir, { recursive: true, force: true });
		}
	});

	it('smtpConfigured reports only that a URL is set, not that mail is delivered', async () => {
		const mail = await loadMail();
		setEnv({ SIGAP_SMTP_URL: 'smtp://mail.example.com' });
		expect(mail.smtpConfigured()).toBe(true);
		setEnv({ SIGAP_SMTP_URL: undefined });
		expect(mail.smtpConfigured()).toBe(false);
	});
});
