// What the login page learns from GET /v1/auth/status. Every answer ends in a
// state the page can show: a 404 means no workspace uses this host as its
// public host (multi-tenant mode), and anything else that is not a readable
// 200 is an error the page reports instead of waiting on it.

export type AuthStatus = {
	claimed: boolean;
	email_login: boolean;
	providers: string[];
	smtp_configured: boolean;
	demo_mode: boolean;
};

export type AuthStatusResult =
	| { kind: 'ok'; status: AuthStatus }
	| { kind: 'no_workspace' }
	| { kind: 'error' };

export async function loadAuthStatus(fetcher: typeof fetch = fetch): Promise<AuthStatusResult> {
	let res: Response;
	try {
		res = await fetcher('/v1/auth/status');
	} catch {
		return { kind: 'error' };
	}
	if (res.status === 404) return { kind: 'no_workspace' };
	if (!res.ok) return { kind: 'error' };
	try {
		const status = (await res.json()) as AuthStatus | null;
		return status !== null && typeof status === 'object' ? { kind: 'ok', status } : { kind: 'error' };
	} catch {
		return { kind: 'error' };
	}
}
