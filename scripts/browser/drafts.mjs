import { act } from '../browser-controls.mjs';
import assert from 'node:assert/strict';

// Drafts save as the member types with HTMX, and with a Save draft button
// without JavaScript. Either way they come back, show on Recent, and go when
// posted or discarded.
export async function checkDrafts(page, javaScriptEnabled) {
	const label = javaScriptEnabled ? 'with HTMX' : 'without JavaScript';
	await page.goto(new URL('/boards/1/new', page.url()).href);
	await act(page.getByLabel('Give it a title'), 'fill', `Draft check ${label}`);
	await act(page.getByLabel('Your post'), 'fill', 'A conversation to keep a draft in.');
	await act(page.getByRole('button', { name: 'Start conversation', exact: true }), 'click');
	await page.waitForURL(/\/topics\/\d+$/);
	const topicURL = page.url();
	const text = `Half-finished reply ${label}`;
	await act(page.getByLabel('Your reply'), 'fill', text);
	if (javaScriptEnabled) {
		await page.locator('#draft-status').filter({ hasText: /^Draft saved \d\d:\d\d$/ }).waitFor();
	} else {
		await act(page.getByRole('button', { name: 'Save draft', exact: true }), 'click');
		await page.waitForURL(/\?draft=saved#reply$/);
		await page.getByText('Draft saved. Only you can see it, and it is kept for 30 days.').waitFor();
	}
	await page.goto(topicURL);
	assert.equal(await page.getByLabel('Your reply').inputValue(), text, 'The draft comes back on the topic page');
	await page.locator('#draft-status').filter({ hasText: /^Draft from / }).waitFor();
	await page.goto(new URL('/recent', topicURL).href);
	await page.getByRole('link', { name: 'You have a draft here' }).first().waitFor();
	for (const width of [320, 1280]) {
		await page.setViewportSize({ width, height: 800 });
		await page.goto(topicURL);
		assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), true, `The draft controls overflow at ${width}px`);
	}
	// Discarding empties the form; a new draft then goes away when posted.
	await act(page.getByRole('button', { name: 'Discard draft', exact: true }), 'click');
	await page.getByText('Draft discarded.').waitFor();
	assert.equal(await page.getByLabel('Your reply').inputValue(), '', 'Discarding empties the reply');
	if (!javaScriptEnabled) {
		await act(page.getByLabel('Your reply'), 'fill', text);
		await act(page.getByRole('button', { name: 'Save draft', exact: true }), 'click');
		await page.waitForURL(/\?draft=saved#reply$/);
	} else {
		await act(page.getByLabel('Your reply'), 'fill', text);
		await page.locator('#draft-status').filter({ hasText: /^Draft saved/ }).waitFor();
	}
	await act(page.getByRole('button', { name: 'Post reply', exact: true }), 'click');
	await page.locator(':target .post-body').filter({ hasText: text }).waitFor();
	await page.goto(new URL('/recent', topicURL).href);
	assert.equal(await page.getByRole('link', { name: 'You have a draft here' }).count(), 0, 'A posted draft still shows on Recent');
	// This server has no mail relay, so the digest says it is unavailable.
	await page.goto(new URL('/account#account-digest', topicURL).href);
	await page.getByText('Weekly digests are not available here').waitFor();
	await page.setViewportSize({ width: 320, height: 800 });
	assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), true, 'The account page overflows at 320px');
	await page.setViewportSize({ width: 1280, height: 800 });
	console.log(`PASS: drafts ${label} save, return, show on Recent, and go when posted`);
}
