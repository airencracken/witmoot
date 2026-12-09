// SPDX-License-Identifier: AGPL-3.0-or-later
import { act } from '../browser-controls.mjs';
import assert from 'node:assert/strict';
import { join } from 'node:path';

// A future wall-clock time. The form reads it in the member's display time
// zone and the page shows it in the same zone, so the text round-trips.
function eventTime() {
	const day = new Date(Date.now() + 30 * 24 * 3600 * 1000);
	const pad = n => String(n).padStart(2, '0');
	const input = `${day.getUTCFullYear()}-${pad(day.getUTCMonth() + 1)}-${pad(day.getUTCDate())}T18:30`;
	const month = day.toLocaleString('en-US', { month: 'short', timeZone: 'UTC' });
	return { input, shown: `${month} ${day.getUTCDate()}, ${day.getUTCFullYear()} · 18:30` };
}

async function assertNoOverflow(page, label) {
	for (const width of [1280, 768, 390, 320]) {
		await page.setViewportSize({ width, height: 900 });
		assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true, `${label} overflows at ${width}px`);
	}
	await page.setViewportSize({ width: 1280, height: 900 });
}

export async function checkExtras(browser, origin, password, javaScriptEnabled) {
	const mode = javaScriptEnabled ? 'HTMX' : 'JavaScript disabled';
	const context = await browser.newContext({ javaScriptEnabled, colorScheme: javaScriptEnabled ? 'dark' : 'light', viewport: { width: 1280, height: 900 } });
	const problems = [];
	try {
		const page = await context.newPage();
		page.on('pageerror', error => problems.push(error.message));
		page.on('console', message => { if (message.type() === 'error' && /Content Security Policy|Refused to/.test(message.text())) problems.push(message.text()); });
		if (javaScriptEnabled) await page.clock.install();
		await page.goto(origin + '/login');
		await act(page.getByLabel('Username', { exact: true }), 'fill', 'alex');
		await act(page.getByLabel('Password', { exact: true }), 'fill', password);
		await act(page.getByRole('button', { name: 'Sign in', exact: true }), 'click');
		await page.waitForURL(origin + '/');

		await page.goto(origin + '/boards/1/new');
		const when = eventTime();
		await act(page.getByLabel('Give it a title'), 'fill', `Games night ${mode}`);
		await act(page.getByLabel('Your post'), 'fill', 'Who is in, and what shall we play?');
		await page.getByText('Add a poll', { exact: true }).click();
		await page.getByLabel('Poll question').fill('Which games <tonight>?');
		await page.getByLabel('Choices', { exact: true }).fill('Chess\nCards\nA very long board game name that keeps going so the label has to wrap on a phone');
		await page.getByLabel('Allow more than one answer', { exact: true }).check();
		await page.getByText("Ask who's coming", { exact: true }).click();
		await page.getByLabel('When', { exact: true }).fill(when.input);
		await page.getByLabel('Where (optional)', { exact: true }).fill('The kitchen table');
		await assertNoOverflow(page, `compose (${mode})`);
		await act(page.getByRole('button', { name: 'Start conversation', exact: true }), 'click');
		await page.waitForURL(/\/topics\/\d+$/);
		const topicURL = page.url();

		assert.match(await page.locator('.event-heading').innerText(), new RegExp(when.shown.replace(/[.*+?^${}()|[\]\\]/g, '\\$&')));
		const event = page.getByRole('region', { name: "Who's coming" });
		await event.getByText('No answers yet', { exact: true }).waitFor();
		assert.match(await event.locator('.event-when').innerText(), /The kitchen table/);
		await event.getByRole('radio', { name: 'Yes', exact: true }).check();
		await event.getByLabel('Guests you are bringing', { exact: true }).fill('2');
		await act(event.getByRole('button', { name: 'Save answer', exact: true }), 'click');
		await page.getByRole('region', { name: "Who's coming" }).getByText('3 coming, 0 maybe', { exact: true }).waitFor();
		assert.match(await page.locator('.event-answers').innerText(), /alex \(\+2\)/);

		const poll = page.getByRole('region', { name: 'Which games <tonight>?' });
		await poll.getByRole('checkbox', { name: 'Chess', exact: true }).check();
		await poll.getByRole('checkbox', { name: 'Cards', exact: true }).check();
		await act(poll.getByRole('button', { name: 'Save vote', exact: true }), 'click');
		const results = page.getByRole('region', { name: 'Which games <tonight>?' });
		await results.getByText('1 person has voted', { exact: false }).waitFor();
		assert.equal(await results.getByText('1 vote, 100%', { exact: true }).count(), 2);
		assert.equal(await results.getByText('0 votes, 0%', { exact: true }).count(), 1);
		assert.equal(await results.getByText('Chosen by alex', { exact: true }).count(), 2);
		assert.equal(await results.locator('meter').count(), 3);
		assert.equal(await results.locator('meter[aria-hidden="true"]').count(), 3);
		await results.getByText('Votes are not anonymous.', { exact: false }).waitFor();
		assert.equal(await results.getByRole('checkbox', { name: 'Chess', exact: true }).isChecked(), true);
		await assertNoOverflow(page, `topic (${mode})`);
		if (process.env.WITMOOT_SCREENSHOT_DIR) {
			const suffix = javaScriptEnabled ? 'dark' : 'light';
			await page.setViewportSize({ width: 390, height: 1400 });
			await page.locator('#event').scrollIntoViewIfNeeded();
			await page.screenshot({ path: join(process.env.WITMOOT_SCREENSHOT_DIR, `extras-phone-${suffix}.png`), fullPage: true });
			await page.setViewportSize({ width: 1280, height: 1400 });
			await page.screenshot({ path: join(process.env.WITMOOT_SCREENSHOT_DIR, `extras-desktop-${suffix}.png`), fullPage: true });
			await page.setViewportSize({ width: 1280, height: 900 });
		}

		if (javaScriptEnabled) {
			// Another tab changes the answer; the first page picks it up on its next refresh.
			const other = await context.newPage();
			await other.goto(topicURL);
			const otherEvent = other.getByRole('region', { name: "Who's coming" });
			await otherEvent.getByRole('radio', { name: 'Maybe', exact: true }).check();
			await act(otherEvent.getByRole('button', { name: 'Save answer', exact: true }), 'click');
			await other.getByRole('region', { name: "Who's coming" }).getByText('0 coming, 1 maybe', { exact: true }).waitFor();
			await other.close();
			const refreshed = page.waitForResponse(response => response.url() === `${topicURL}/event/responses` && response.status() === 200);
			await page.clock.fastForward(31000);
			await refreshed;
			await page.getByRole('region', { name: "Who's coming" }).getByText('0 coming, 1 maybe', { exact: true }).waitFor();
		}

		await act(page.getByRole('button', { name: 'Close poll', exact: true }), 'click');
		const closed = page.getByRole('region', { name: 'Which games <tonight>?' });
		await closed.getByText('Poll closed', { exact: false }).waitFor();
		assert.equal(await closed.getByRole('button', { name: 'Save vote' }).count(), 0);
		assert.equal(await closed.getByText('Chosen by alex', { exact: true }).count(), 2);
		assert.deepEqual(problems, [], 'Browser script or CSP errors');
		console.log(`PASS: ${mode} polls with several answers, who's coming with guests, live refresh, and phone to desktop layouts`);
	} finally {
		await context.close();
	}
}
