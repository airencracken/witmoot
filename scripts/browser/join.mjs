// SPDX-License-Identifier: AGPL-3.0-or-later
import { act } from '../browser-controls.mjs';
import assert from 'node:assert/strict';

// checkJoin walks requests to join end to end: the owner turns them on and
// sets the limits, a stranger asks, sees the waiting page after signing in
// and on every member page, the owner approves one request (who can then use
// the board) and declines another (who is gone).
export async function checkJoin(browser, origin, password, javaScriptEnabled) {
	const contexts = [];
	const problems = [];
	const suffix = javaScriptEnabled ? 'js' : 'plain';
	const requesterPassword = 'a patient requester password';
	async function newPage() {
		const context = await browser.newContext({ javaScriptEnabled, colorScheme: 'light', viewport: { width: 390, height: 844 } });
		contexts.push(context);
		const page = await context.newPage();
		page.on('pageerror', error => problems.push(error.message));
		page.on('console', message => { if (message.type() === 'error' && /Content Security Policy|Refused to/.test(message.text())) problems.push(message.text()); });
		return page;
	}
	async function signIn(page, name, secret) {
		await page.goto(origin + '/login');
		await act(page.getByLabel('Username', { exact: true }), 'fill', name);
		await act(page.getByLabel('Password', { exact: true }), 'fill', secret);
		await act(page.getByRole('button', { name: 'Sign in', exact: true }), 'click');
	}
	async function fits(page, name) {
		assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), true, `${name} overflows`);
	}
	async function askToJoin(page, name, message) {
		await page.goto(origin + '/ask');
		assert.match(await page.locator('h1').innerText(), /Ask to join/);
		await fits(page, 'request form');
		await act(page.getByLabel('Username', { exact: true }), 'fill', name);
		await act(page.getByLabel('Password', { exact: true }), 'fill', requesterPassword);
		await act(page.getByLabel('Password again', { exact: true }), 'fill', requesterPassword);
		await act(page.getByLabel(/Message to the owners/), 'fill', message);
		await act(page.getByRole('button', { name: 'Send request', exact: true }), 'click');
		await page.waitForURL(origin + '/ask/waiting');
		assert.match(await page.locator('h1').innerText(), /waiting for an owner to approve it/);
	}
	try {
		const owner = await newPage();
		await signIn(owner, 'alex', password);
		await owner.waitForURL(origin + '/');
		await owner.goto(origin + '/settings');
		await owner.getByLabel('Private: let people ask to join').check();
		await act(owner.getByRole('button', { name: 'Save settings', exact: true }), 'click');
		await owner.waitForURL(/\/settings\?saved=1/);
		assert.equal(await owner.getByLabel('Private: let people ask to join').isChecked(), true);
		await act(owner.getByLabel('Requests that may wait at once'), 'fill', '20');
		await act(owner.getByLabel('Requests one visitor may send an hour'), 'fill', '30');
		await act(owner.locator('#join-limits').getByRole('button', { name: 'Save', exact: true }), 'click');
		await owner.waitForURL(/saved=limits/);
		await owner.getByText('The limits are saved', { exact: false }).waitFor();
		assert.equal(await owner.getByLabel('Requests one visitor may send an hour').inputValue(), '30');

		const approved = `join-${suffix}`;
		const requester = await newPage();
		await askToJoin(requester, approved, `I'm Alex's cousin from Leeds (${suffix}).`);
		await fits(requester, 'waiting page');
		await act(requester.getByRole('button', { name: 'Sign out', exact: true }), 'click');
		await requester.waitForURL(origin + '/login');
		await signIn(requester, approved, requesterPassword);
		await requester.waitForURL(origin + '/ask/waiting');
		await requester.goto(origin + '/recent');
		assert.equal(requester.url(), origin + '/ask/waiting');

		await owner.goto(origin + '/members');
		await owner.getByText('Requests to join', { exact: true }).waitFor();
		await owner.locator('#requests').getByText(`I'm Alex's cousin from Leeds (${suffix}).`, { exact: true }).waitFor();
		assert.ok(await owner.locator('.comfy-join-badge').count() > 0, 'no badge for the owner');
		await fits(owner, 'owner queue');
		await act(owner.getByRole('button', { name: `Approve ${approved}`, exact: true }), 'click');
		await owner.waitForURL(/join-approved/);
		await owner.getByText('The request was approved', { exact: false }).waitFor();
		await owner.getByText('Joined by request', { exact: false }).first().waitFor();

		await signIn(requester, approved, requesterPassword);
		await requester.waitForURL(origin + '/');
		assert.match(await requester.locator('h1').innerText(), new RegExp(`Good to see you, ${approved}`));
		await requester.goto(origin + '/recent');
		assert.equal(requester.url(), origin + '/recent');

		const declined = `nope-${suffix}`;
		const stranger = await newPage();
		await askToJoin(stranger, declined, 'Let me in');
		await owner.goto(origin + '/members');
		await act(owner.getByRole('button', { name: `Decline and delete ${declined}`, exact: true }), 'click');
		await owner.waitForURL(/join-declined/);
		await owner.getByText('The request was declined and deleted.', { exact: true }).waitFor();
		await stranger.goto(origin + '/ask/waiting');
		await stranger.getByText('No request is waiting', { exact: true }).waitFor();
		await signIn(stranger, declined, requesterPassword);
		await stranger.getByText('did not match', { exact: false }).waitFor();

		await owner.goto(origin + '/settings');
		await owner.getByLabel('Private: let people ask to join').uncheck();
		await act(owner.getByRole('button', { name: 'Save settings', exact: true }), 'click');
		await owner.waitForURL(/\/settings\?saved=1/);
		assert.deepEqual(problems, []);
		console.log(`PASS: ${javaScriptEnabled ? 'HTMX' : 'JavaScript disabled'} request form, waiting page after sign-in, owner limits, approve and decline`);
	} finally {
		for (const context of contexts) await context.close();
	}
}
