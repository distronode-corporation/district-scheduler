<script lang="ts">
	import { page } from '$app/state';
	import { resolve } from '$app/paths';
	import { currentUser, authStatus, meetingRecordingOn } from '#lib/stores.ts';
	import type { Snippet } from 'svelte';

	let { children }: { children: Snippet } = $props();

	const navItems = [
		{ section: 'Your account', href: resolve('/settings/profile'), label: 'Profile' },
		{ section: 'Your account', href: resolve('/settings/notifications'), label: 'Notifications' },
		{ section: 'Workspace', href: resolve('/settings/branding'), label: 'Branding', adminOnly: true },
		{ section: 'Workspace', href: resolve('/settings/email'), label: 'Email', adminOnly: true },
		{ section: 'Workspace', href: resolve('/settings/google'), label: 'Google OAuth', adminOnly: true },
		{ section: 'Workspace', href: resolve('/settings/zoom'), label: 'Zoom', adminOnly: true },
		{ section: 'Workspace', href: resolve('/settings/video'), label: 'Video', adminOnly: true },
		{ section: 'Workspace', href: resolve('/settings/storage'), label: 'Storage', adminOnly: true, recording: true },
		{ section: 'Workspace', href: resolve('/settings/payments'), label: 'Payments', adminOnly: true },
		{ section: 'Workspace', href: resolve('/settings/ai'), label: 'AI', adminOnly: true },
		{ section: 'Workspace', href: resolve('/settings/tracking'), label: 'Tracking', adminOnly: true },
	];

	// Storage holds only the recordings toggle, so it goes with MEETING_RECORDING=off.
	const visibleNavItems = $derived(
		navItems.filter(
			(item) =>
				(!item.adminOnly || $currentUser?.is_admin) &&
				(!('recording' in item) || meetingRecordingOn($authStatus))
		)
	);
</script>

<svelte:head><title>Settings — Calnode</title></svelte:head>

<div class="mb-8">
	<h1 class="text-2xl font-semibold tracking-tight">Settings</h1>
	<p class="mt-1 text-sm text-muted-foreground">Manage your profile, preferences, and integrations.</p>
</div>

<div class="flex gap-8">
	<nav class="w-44 shrink-0">
		<ul class="space-y-0.5">
			{#each visibleNavItems as item, i}
				{#if item.section !== visibleNavItems[i - 1]?.section}
					<li class="mb-1 px-3 text-xs font-semibold uppercase tracking-wide text-muted-foreground/60 first:mt-0 mt-4">
						{item.section}
					</li>
				{/if}
				{@const active = page.url.pathname.startsWith(item.href)}
				<li>
					<a
						href={item.href}
						class="block rounded-md px-3 py-2 text-sm font-medium transition-colors
							{active
								? 'bg-accent text-accent-foreground'
								: 'text-muted-foreground hover:bg-accent/50 hover:text-accent-foreground'}"
					>
						{item.label}
					</a>
				</li>
			{/each}
		</ul>
	</nav>

	<div class="min-w-0 flex-1">
		{@render children()}
	</div>
</div>
