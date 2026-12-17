import adapter from '@sveltejs/adapter-static';
import { vitePreprocess } from '@sveltejs/vite-plugin-svelte';
import { execSync } from 'node:child_process';

// Fork divergence: SvelteKit's version name defaults to the build's timestamp, which ends
// up in _app/version.json and in every chunk hash, so two builds of one commit differ.
// Name it after the commit instead (docs/REPRODUCIBLE-BUILDS.md): BUILD_COMMIT when the
// build passes it (the image's frontend stage, which has no .git), else `git rev-parse
// HEAD`, else SOURCE_DATE_EPOCH if set, else SvelteKit's default.
function versionName() {
	if (process.env.BUILD_COMMIT) return process.env.BUILD_COMMIT;
	try {
		return execSync('git rev-parse HEAD', { stdio: ['ignore', 'pipe', 'ignore'] })
			.toString()
			.trim();
	} catch {
		return process.env.SOURCE_DATE_EPOCH || undefined;
	}
}

/** @type {import('@sveltejs/kit').Config} */
const config = {
	preprocess: vitePreprocess(),
	kit: {
		adapter: adapter({
			fallback: '200.html'
		}),
		paths: {
			base: '/admin'
		},
		version: {
			name: versionName()
		}
	}
};

export default config;
