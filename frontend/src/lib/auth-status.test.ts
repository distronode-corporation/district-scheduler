import { describe, test, expect } from 'vitest';
import { loadAuthStatus } from './auth-status';

const answer = (status: number, body: string) => async () => new Response(body, { status, headers: { 'Content-Type': 'application/json' } });

describe('loadAuthStatus', () => {
	test('a 200 gives the status', async () => {
		const status = { claimed: true, email_login: true, providers: ['google'], smtp_configured: false, demo_mode: false };
		expect(await loadAuthStatus(answer(200, JSON.stringify(status)))).toEqual({ kind: 'ok', status });
	});

	test('a 404 (no workspace for this host) is its own state, never a spinner (#92)', async () => {
		expect(await loadAuthStatus(answer(404, '{"error":"no workspace for host"}'))).toEqual({ kind: 'no_workspace' });
	});

	test('another failed status, a network error or an unreadable body is an error', async () => {
		expect(await loadAuthStatus(answer(500, '{}'))).toEqual({ kind: 'error' });
		expect(await loadAuthStatus(async () => Promise.reject(new TypeError('Failed to fetch')))).toEqual({ kind: 'error' });
		expect(await loadAuthStatus(answer(200, 'not json'))).toEqual({ kind: 'error' });
		expect(await loadAuthStatus(answer(200, 'null'))).toEqual({ kind: 'error' });
	});
});
