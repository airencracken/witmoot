// SPDX-License-Identifier: AGPL-3.0-or-later

(() => {
	let tracker;

	function readingPost(posts) {
		const height = window.innerHeight;
		const readingLine = Math.min(height * .42, 360);
		let match;
		let nearest = Infinity;
		for (const post of posts) {
			const rect = post.getBoundingClientRect();
			const visible = Math.min(rect.bottom, height) - Math.max(rect.top, 0);
			if (visible < Math.min(48, rect.height / 2) || rect.height === 0) continue;
			const distance = Math.max(rect.top - readingLine, readingLine - rect.bottom, 0);
			if (distance >= nearest) continue;
			match = post;
			nearest = distance;
		}
		return match;
	}

	function track(root) {
		const events = new AbortController();
		const { signal } = events;
		const posts = root.querySelectorAll('[data-reading-post]');
		let saved = BigInt(root.dataset.readThrough);
		let sending = 0n;
		let candidate;
		let timer;
		let frame;

		function remember(id) {
			sending = id;
			fetch(root.dataset.readingPosition, {
				method: 'POST', keepalive: true, credentials: 'same-origin',
				body: new URLSearchParams({ csrf: root.dataset.readingCsrf, post: String(id) }),
			}).then((response) => {
				if (response.status !== 204) throw new Error('Reading position was not saved');
				if (id > saved) saved = id;
			}).catch(() => { candidate = undefined; }).finally(() => {
				if (sending === id) sending = 0n;
			});
		}

		function scan() {
			frame = undefined;
			const post = document.hidden ? undefined : readingPost(posts);
			if (candidate === post) return;
			candidate = post;
			clearTimeout(timer);
			if (!post || post.dataset.readingNumber === '1') return;
			const id = BigInt(post.dataset.readingPost);
			if (id <= saved || id <= sending) return;
			timer = setTimeout(() => {
				if (root.isConnected && !document.hidden && readingPost(posts) === post && id > saved && id > sending) remember(id);
			}, 1000);
		}

		function schedule() {
			if (frame === undefined) frame = requestAnimationFrame(scan);
		}

		window.addEventListener('scroll', schedule, { passive: true, signal });
		window.addEventListener('resize', schedule, { signal });
		document.addEventListener('visibilitychange', () => {
			clearTimeout(timer);
			candidate = undefined;
			if (!document.hidden) schedule();
		}, { signal });
		root.addEventListener('load', schedule, { capture: true, signal });
		schedule();
		return { root, stop() {
			events.abort();
			clearTimeout(timer);
			cancelAnimationFrame(frame);
		} };
	}

	function update() {
		const root = document.querySelector('[data-reading-position]');
		if (tracker?.root === root) return;
		tracker?.stop();
		tracker = root ? track(root) : undefined;
	}

	document.addEventListener('DOMContentLoaded', update);
	document.addEventListener('htmx:afterSettle', update);
})();
