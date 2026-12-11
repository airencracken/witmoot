import { findBrowser, reservePort, waitForHTTP, stopProcess } from '../browser-runtime.mjs';
import { act, assertReadingPosition, checkSuiteControls } from '../browser-controls.mjs';
import assert from 'node:assert/strict';
import { spawn, execFileSync } from 'node:child_process';
import { mkdtemp, mkdir, rm } from 'node:fs/promises';
import { createServer } from 'node:net';
import { tmpdir } from 'node:os';
import { resolve, join } from 'node:path';
import { fileURLToPath } from 'node:url';
import { checkThemes } from './themes.mjs';
import { checkInvitations } from './invitations.mjs';
import { checkBoards } from './boards.mjs';
import { checkGroups } from './groups.mjs';
import { checkCommunity } from './community.mjs';
import { checkTimezones } from './timezones.mjs';
import { checkAvatars } from './avatars.mjs';
import { checkProfiles } from './profiles.mjs';
import { checkReplies } from './replies.mjs';
import { checkDrafts } from './drafts.mjs';
import { checkExtras } from './extras.mjs';
import { checkJoin } from './join.mjs';

const { chromium } = await import(process.env.PLAYWRIGHT_MODULE || 'playwright');
const root = fileURLToPath(new URL('../../', import.meta.url));
const binary = resolve(root, 'bin/witmoot');
const data = await mkdtemp(join(tmpdir(), 'witmoot-browser-long-directory-'.padEnd(120, 'x')));
const port = await reservePort();
const origin = `http://127.0.0.1:${port}`;
const env = { ...process.env, WITMOOT_DATA_DIR: data, WITMOOT_ADDR: `127.0.0.1:${port}`, WITMOOT_BASE_URL: origin, WITMOOT_TRUSTED_PROXIES: '', WITMOOT_SECURE_COOKIES: 'false', WITMOOT_IMVAULT_URL: '', WITMOOT_APPS: '[{"id":"songstead","url":"https://suite.example.org"}]' };
let server;
let browser;
const password = 'a friendly browser test password';
const problems = [];

async function ready() { await waitForHTTP(origin + '/healthz', { process: server }); }

async function startServer() {
	await stopServer();
	server = spawn(binary, [], { env, stdio: ['ignore', 'ignore', 'pipe'] });
	server.stderr.on('data', chunk => process.stderr.write(chunk));
	await ready();
}

async function stopServer() { await stopProcess(server); }

async function flow(javaScriptEnabled) {
	const context = await browser.newContext({ javaScriptEnabled, colorScheme: javaScriptEnabled ? 'dark' : 'light', viewport: { width: 1280, height: 900 } });
	const page = await context.newPage();
	page.on('pageerror', error => problems.push(error.message));
	page.on('console', message => { if (message.type() === 'error' && /Content Security Policy|Refused to/.test(message.text())) problems.push(message.text()); });
	await page.goto(origin);
	assert.match(await page.locator('h1').innerText(), /Good company/);
	await act(page.getByRole('link', { name: 'Sign in', exact: false }).first(), 'click');
	await act(page.getByLabel('Username', { exact: true }), 'fill', 'alex');
	await act(page.getByLabel('Password', { exact: true }), 'fill', password);
	await act(page.getByRole('button', { name: 'Sign in' }), 'click');
	await page.waitForURL(origin + '/');
	await checkSuiteControls(page, { apps: true, javascript: javaScriptEnabled });
	assert.match(await page.locator('h1').innerText(), /Good to see you, alex/);
	if (javaScriptEnabled) await checkInvitations(browser, origin, await context.storageState(), { app: 'witmoot', revokePath: '/invites?saved=1', screenshots: process.env.WITMOOT_SCREENSHOT_DIR });
	await act(page.getByRole('link', { name: 'The kitchen table', exact: true }), 'click');
	await act(page.getByRole('link', { name: 'Start a conversation', exact: true }), 'click');
	const title = javaScriptEnabled ? 'Sunday lunch together' : 'An afternoon in the garden';
	await act(page.getByLabel('Give it a title'), 'fill', title);
	await act(page.getByLabel('Your post'), 'fill', 'Shall we get together this weekend?\nI can bring soup.');
	await page.getByText('Add a poll', { exact: true }).click();
	await page.getByLabel('Poll question').fill('Where should we meet?');
	await page.getByLabel('Choices', { exact: true }).fill('The park\nThe library');
	await act(page.getByRole('button', { name: 'Start conversation', exact: true }), 'click');
	await page.waitForURL(/\/topics\/\d+$/);
	const topicURL = page.url();
	assert.equal(await page.locator('h1').innerText(), title);
	const poll = page.getByRole('region', { name: 'Where should we meet?' });
	await poll.getByRole('radio', { name: 'The park', exact: true }).check();
	await poll.getByRole('button', { name: 'Save vote', exact: true }).click();
	await poll.getByText('1 vote, 100%', { exact: true }).waitFor();
	assert.equal(await poll.getByRole('radio', { name: 'The park', exact: true }).isChecked(), true);
	await poll.getByRole('button', { name: 'Close poll', exact: true }).click();
	await poll.getByText('Poll closed', { exact: false }).waitFor();
	assert.equal(await poll.getByRole('button', { name: 'Save vote' }).count(), 0);
	await act(page.getByLabel('Your reply'), 'fill', 'That sounds lovely. I will bring bread.');
	await act(page.getByRole('button', { name: 'Post reply' }), 'click');
	await page.waitForURL(/#post-/);
	assert.equal(await page.locator('.post').count(), 2);
	assert.match(await page.locator('.post-body').last().innerText(), /bring bread/);
	assert.equal(await page.getByText('Bookmark here', { exact: true }).count(), 0);
	assert.equal(await page.locator('.post form[action$="/bookmark"]').count(), 0);
	const replyLink = page.url();
	await page.getByText('Add a thread note', {exact:true}).click();
	await page.getByLabel('Note', {exact:true}).fill('Meet at the library.');
	await page.getByLabel('Supporting post links, one per line', {exact:true}).fill(replyLink);
	await act(page.getByRole('button', {name:'Save thread note',exact:true}), 'click');
	await page.getByRole('heading', {name:'Thread note',exact:true}).waitFor();
	assert.ok(await page.locator('#thread-note').getByRole('link', {name:'Post 2',exact:true}).isVisible());

	const resume = page.getByRole('link', { name: 'Resume reading', exact: true });
	if (javaScriptEnabled) {
		// Put the second post on the reading line and return to the thread after it is saved.
		await page.setViewportSize({ width: 1100, height: 480 });
		await page.goto(topicURL);
		const secondPost = page.locator('.post').last();
		const anchor = await secondPost.getAttribute('id');
		if (await resume.count() === 0) {
			const saved = page.waitForResponse(response => response.url() === `${topicURL}/reading-position` && response.status() === 204);
			await secondPost.evaluate(post => scrollTo(0, post.getBoundingClientRect().top + scrollY - innerHeight * .42 + 10));
			await saved;
		}
		await page.setViewportSize({ width: 1280, height: 900 });
		await page.goto(topicURL);
		assert.equal(await resume.getAttribute('href'), new URL(topicURL).pathname + `?page=1#${anchor}`);
		await act(resume, 'click');
		await page.waitForURL(`${topicURL}?page=1#${anchor}`);
		if (process.env.WITMOOT_SCREENSHOT_DIR) await page.screenshot({ path: join(process.env.WITMOOT_SCREENSHOT_DIR, 'thread-resume.png') });
	} else {
		assert.equal(await resume.count(), 0);
	}
	const lastPost = await page.locator('.post').last().getAttribute('id');
	await act(page.getByRole('link', { name: 'Jump to latest post', exact: true }), 'click');
	await page.waitForURL(`${topicURL}?page=1#${lastPost}`);
	assert.match(await page.locator(':target').innerText(), /bring bread/);
	await act(page.getByRole('link', { name: 'Find in conversation', exact: true }), 'click');
	await page.getByLabel('Words in a post or reply', { exact: true }).fill('bring bread');
	await act(page.getByRole('button', { name: 'Search', exact: true }), 'click');
	await page.getByRole('region', { name: 'Matching posts' }).getByRole('link').click();
	await page.locator(':target').filter({ hasText: 'bring bread' }).waitFor();
	await page.getByRole('link', { name: 'Back to list', exact: true }).click();
	await page.waitForURL(url => url.pathname.endsWith('/search') && url.searchParams.get('q') === 'bring bread' && /^#post-match-\d+$/.test(url.hash));
	await act(page.getByRole('link', { name: 'Recent', exact: true }), 'click');
	await page.getByRole('heading', { name: 'Recent posts', exact: true }).waitFor();
	await act(page.getByRole('link', { name: 'Unread replies', exact: true }), 'click');
	await page.getByRole('heading', { name: 'Unread replies', exact: true }).waitFor();
	await page.getByText('No unread replies in conversations where you have a reading position.', { exact: true }).waitFor();
	await act(page.getByRole('link', { name: 'All recent posts', exact: true }), 'click');
	await page.getByRole('heading', { name: 'Recent posts', exact: true }).waitFor();
	const feedPosts = page.locator('.recent-post').filter({ has: page.getByRole('heading', { name: title, exact: true }) });
	await feedPosts.first().waitFor();
	assert.equal(await feedPosts.count(), 2, 'Original post and reply appear individually');
	assert.match(await feedPosts.first().locator('.post-body').innerText(), /bring bread/);
	assert.match(await feedPosts.last().locator('.post-body').innerText(), /bring soup/);
	await feedPosts.first().getByRole('link', { name: 'Read in conversation', exact: true }).click();
	await page.waitForURL(/\?page=1&return_to=[^#]+#post-/);
	assert.equal(await page.locator('h1').innerText(), title);
	assert.match(await page.locator(':target .post-body').innerText(), /bring bread/);
	const recentBack = page.getByRole('link', { name: 'Back to list', exact: true });
	const recentAnchor = new URL(await recentBack.getAttribute('href'), origin).hash;
	assert.match(recentAnchor, /^#recent-post-\d+$/);
	await recentBack.click();
	await page.waitForURL(origin + '/recent' + recentAnchor);
	await page.locator(recentAnchor).waitFor();
	await page.goto(topicURL);

	if (javaScriptEnabled) {
		// Trigger server-side validation and verify HTMX displays the error and keeps the form usable.
		await act(page.getByLabel('Your reply'), 'fill', '   ');
		await act(page.getByRole('button', { name: 'Post reply' }), 'click');
		await page.getByRole('alert').waitFor();
		assert.match(await page.getByRole('alert').innerText(), /Write a reply/);
		assert.equal(await page.getByRole('alert').evaluate(el => el === document.activeElement), true);
		await page.goto(topicURL);
		// Cross a conversation page boundary and follow that message from Recent.
		const csrf = await page.locator('form[action="/logout"] input[name="csrf"]').inputValue();
		for (let i = 0; i < 19; i++) {
			const reply = await page.request.post(`${topicURL}/replies`, { form: { csrf, body: `Feed pagination reply ${i}` } });
			assert.equal(reply.status(), 200, 'Seed reply through the normal authenticated posting route');
		}
		await act(page.getByRole('link', { name: 'Recent', exact: true }), 'click');
		await page.locator('.recent-post').first().waitFor();
		assert.equal(await page.locator('.recent-post').count(), 20);
		assert.match(await page.locator('.recent-post').first().locator('.post-body').innerText(), /Feed pagination reply 18/);
		const latestLink = await page.locator('.recent-post').first().getByRole('link', { name: 'Read in conversation', exact: true }).getAttribute('href');
		assert.match(latestLink, /\?page=2&return_to=[^#]+#post-/);
		if (process.env.WITMOOT_SCREENSHOT_DIR) {
			await mkdir(process.env.WITMOOT_SCREENSHOT_DIR, { recursive: true });
			await page.screenshot({ path: join(process.env.WITMOOT_SCREENSHOT_DIR, 'recent-desktop.png'), fullPage: true });
		}
		for (const width of [768, 390, 320]) {
			await page.setViewportSize({ width, height: 844 });
			assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth), true, `Recent overflows at ${width}px`);
		}
		await page.setViewportSize({ width: 390, height: 844 });
		if (process.env.WITMOOT_SCREENSHOT_DIR) await page.screenshot({ path: join(process.env.WITMOOT_SCREENSHOT_DIR, 'recent-mobile.png'), fullPage: true });
		await page.setViewportSize({ width: 1280, height: 900 });
		await act(page.getByRole('link', { name: 'Next page', exact: true }).first(), 'click');
		await page.waitForURL(/\/recent\?page=2$/);
		await page.getByRole('link', { name: 'Previous page', exact: true }).first().waitFor();
		assert.equal(await page.locator('.recent-post').count(), 1);
		await act(page.getByRole('link', { name: 'Previous page', exact: true }).first(), 'click');
		await page.waitForURL(/\/recent\?page=1$/);
		await page.locator('.recent-post').first().getByText('Feed pagination reply 18', { exact: true }).waitFor();
		await act(page.locator('.recent-post').first().getByRole('link', { name: 'Read in conversation', exact: true }), 'click');
		await page.waitForURL(/\?page=2&return_to=[^#]+#post-/);
		assert.match(await page.locator(':target .post-body').innerText(), /Feed pagination reply 18/);
		await recentBack.click();
		await page.waitForURL(url => url.pathname === '/recent' && url.searchParams.get('page') === '1' && url.hash.startsWith('#recent-post-'));
		const row = page.locator('.recent-post').nth(8);
		const rowID = await row.getAttribute('id');
		await row.getByRole('link', { name: 'Read in conversation', exact: true }).click();
		await recentBack.click();
		await assertReadingPosition(page, '#' + rowID);

	}
	await act(page.getByRole('link', { name: 'Search', exact: true }), 'click');
	await act(page.getByLabel('Search conversations and posts'), 'fill', title);
	await act(page.getByRole('button', { name: 'Search', exact: true }), 'click');
	await page.getByRole('link', { name: title, exact: true }).click();
	await recentBack.click();
	await page.waitForURL(url => url.pathname === '/search' && url.searchParams.get('q') === title && /^#topic-/.test(url.hash));
	await act(page.getByRole('link', { name: 'Invites', exact: true }), 'click');
	const inviteLabel = javaScriptEnabled ? 'Sunday guests' : 'Garden guests';
	await act(page.getByLabel('Label (optional)', { exact: true }), 'fill', inviteLabel);
	await act(page.getByLabel('Uses', { exact: true }), 'fill', '2');
	await act(page.getByLabel('Expires after (days)', { exact: true }), 'fill', '14');
	await act(page.getByRole('button', { name: 'Create invitation' }), 'click');
	const invite = await page.getByLabel('Invitation link', { exact: true }).inputValue();
	assert.equal(new URL(invite).origin, origin);
	assert.match(new URL(invite).search, /^\?invite=[a-f0-9]{64}$/);
	assert.equal(await page.getByRole('link', { name: 'Invitation link', exact: true }).count(), 0);
	assert.equal(await page.getByRole('button', { name: 'Copy link', exact: true }).isVisible(), javaScriptEnabled);
	const guest = await browser.newContext({ javaScriptEnabled });
	const guestPage = await guest.newPage();
	await guestPage.goto(invite);
	await act(guestPage.getByLabel('Username', { exact: true }), 'fill', javaScriptEnabled ? 'jules' : 'sam');
	await act(guestPage.getByLabel('Password', { exact: true }), 'fill', password);
	await act(guestPage.getByRole('button', { name: 'Create account' }), 'click');
	await guestPage.waitForURL(origin + '/');
	assert.equal(await guestPage.getByRole('link', { name: 'Invites', exact: true }).count(), 0);
	await guest.close();
	await page.goto(origin + '/invites');
	const invitation = page.locator('.invitation-record').filter({ has: page.getByRole('heading', { name: inviteLabel, exact: true }) });
	assert.match(await invitation.innerText(), /1 of 2 used/);
	await act(invitation.getByRole('button', { name: `Revoke invitation ${inviteLabel}`, exact: true }), 'click');
	await page.waitForURL(origin + '/invites?saved=1');
	assert.match(await invitation.innerText(), /revoked/i);
	const lateGuest = await browser.newContext({ javaScriptEnabled });
	const latePage = await lateGuest.newPage();
	await latePage.goto(invite);
	await act(latePage.getByLabel('Username', { exact: true }), 'fill', javaScriptEnabled ? 'latejules' : 'latesam');
	await act(latePage.getByLabel('Password', { exact: true }), 'fill', password);
	await act(latePage.getByRole('button', { name: 'Create account' }), 'click');
	await latePage.getByRole('alert').waitFor();
	assert.match(await latePage.getByRole('alert').innerText(), /revoked/);
	await lateGuest.close();
	await act(page.getByRole('link', { name: 'Our board', exact: true }).first(), 'click');
	await page.getByRole('heading', { name: 'Good to see you, alex', exact: true }).waitFor();
	if (javaScriptEnabled) {
		const screenshotDir = process.env.WITMOOT_SCREENSHOT_DIR;
		if (screenshotDir) {
			await mkdir(screenshotDir, { recursive: true });
			await page.screenshot({ path: join(screenshotDir, 'board-desktop.png'), fullPage: true });
			await act(page.getByRole('combobox', { name: 'Color theme' }), 'selectOption', 'light');
			await page.screenshot({ path: join(screenshotDir, 'board-light.png'), fullPage: true });
			await act(page.getByRole('combobox', { name: 'Color theme' }), 'selectOption', 'dark');
		}
		await page.setViewportSize({ width: 390, height: 844 });
		assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), true, 'Mobile page overflows');
		if (screenshotDir) await page.screenshot({ path: join(screenshotDir, 'board-mobile.png'), fullPage: true });
	}
	await checkReplies(page, javaScriptEnabled);
	await checkDrafts(page, javaScriptEnabled);
	await act(page.getByRole('button', { name: 'Sign out' }), 'click');
	await page.waitForURL(origin + '/');
	await page.getByRole('heading', { name: /Good company/ }).waitFor();
	await page.goto(topicURL);
	await page.waitForURL(origin + '/login');
	await context.close();
	console.log(`PASS: ${javaScriptEnabled ? 'HTMX' : 'JavaScript disabled'} sign-in, topics, replies, search, invitations, private access, sign-out`);
}


async function modeFlow(javaScriptEnabled) {
	const context = await browser.newContext({ javaScriptEnabled, colorScheme: javaScriptEnabled ? 'dark' : 'light', viewport: { width: 1280, height: 900 } });
	const page = await context.newPage();
	page.on('pageerror', error => problems.push(error.message));
	page.on('console', message => { if (message.type() === 'error' && /Content Security Policy|Refused to/.test(message.text())) problems.push(message.text()); });
	await page.goto(origin + '/login');
	await act(page.getByLabel('Username', { exact: true }), 'fill', 'alex');
	await act(page.getByLabel('Password', { exact: true }), 'fill', password);
	await act(page.getByRole('button', { name: 'Sign in' }), 'click');
	await page.waitForURL(origin + '/');
	const guestContext = await browser.newContext({ javaScriptEnabled });
	const guest = await guestContext.newPage();
	await page.goto(origin + '/settings');
	const product = (await page.locator('p').filter({ hasText: /^Running Witmoot / }).innerText()).trim().replace(/^Running /, '').replace(/\.$/, '');
	assert.equal(product, execFileSync(binary, ['--version'], { encoding: 'utf8' }).trim());
	assert.equal(await page.getByLabel('Show version in the footer').isChecked(), false);
	for (const visible of [true, false]) {
		await page.getByLabel('Show version in the footer').setChecked(visible);
		await act(page.getByRole('button', { name: 'Save settings' }), 'click');
		await page.waitForURL(origin + '/settings?saved=1');
		await page.waitForFunction(({ product, visible }) => document.querySelector('footer')?.textContent.includes(product) === visible, { product, visible });
		assert.equal(await page.getByLabel('Show version in the footer').isChecked(), visible);
		assert.equal((await page.locator('footer').innerText()).includes(product), visible);
		await guest.goto(origin + '/login');
		assert.equal((await guest.locator('footer').innerText()).includes(product), visible);
	}
	console.log(`PASS: ${javaScriptEnabled ? 'HTMX' : 'JavaScript disabled'} optional version footer saves and shows for visitors`);
	async function choose(mode) {
		await page.goto(origin + '/settings');
		await page.getByRole('radio', { name: new RegExp(`^${mode}`) }).check();
		await act(page.getByRole('button', { name: 'Save settings' }), 'click');
		await page.waitForURL(origin + '/settings?saved=1');
		assert.equal(await page.getByRole('radio', { name: new RegExp(`^${mode}`) }).isChecked(), true);
		assert.match(await page.getByRole('status').innerText(), /settings are saved/);
	}
	await choose('Open');
	await guest.goto(origin);
	assert.match(await guest.locator('h1').innerText(), /Welcome to Witmoot/);
	assert.equal(await guest.getByRole('link', { name: 'Sunday lunch together', exact: true }).count(), 0);
	await page.goto(origin + '/boards/1/new');
	assert.match(await page.locator('.audience-note').innerText(), /Public/);
	const title = javaScriptEnabled ? 'An open picnic' : 'A public garden day';
	await act(page.getByLabel('Give it a title'), 'fill', title);
	await act(page.getByLabel('Your post'), 'fill', 'Come along and bring a friend.');
	await act(page.getByRole('button', { name: 'Start conversation', exact: true }), 'click');
	await page.waitForURL(/\/topics\/\d+$/);
	const publicURL = page.url();
	await guest.goto(publicURL);
	assert.equal(await guest.locator('h1').innerText(), title);
	assert.equal(await guest.getByRole('button', { name: 'Post reply' }).count(), 0);
	await guest.goto(origin + '/search?q=' + encodeURIComponent(title));
	await guest.getByRole('link', { name: title, exact: true }).waitFor();
	await guest.goto(origin + '/join');
	await act(guest.getByLabel('Username', { exact: true }), 'fill', javaScriptEnabled ? 'robin' : 'taylor');
	await act(guest.getByLabel('Password', { exact: true }), 'fill', password);
	await act(guest.getByRole('button', { name: 'Create account' }), 'click');
	await guest.waitForURL(origin + '/');
	assert.equal(await guest.getByRole('link', { name: 'Settings', exact: true }).count(), 0);
	if (javaScriptEnabled) {
		await page.goto(publicURL);
		const posts = page.locator('#posts');
		if (await posts.getAttribute('data-read-through') === '0') {
			await page.waitForResponse(response => response.url() === `${publicURL}/reading-position` && response.status() === 204);
		}
		assert.equal(await page.getByRole('link', { name: 'Resume reading', exact: true }).count(), 0);
	}
	await guest.goto(publicURL);
	await act(guest.getByLabel('Your reply'), 'fill', 'Count me in.');
	await act(guest.getByRole('button', { name: 'Post reply' }), 'click');
	await guest.waitForURL(/#post-/);
	assert.match(await guest.locator('.post-body').last().innerText(), /Count me in/);
	if (javaScriptEnabled) {
		await page.goto(origin + '/recent/unread');
		const conversation = page.locator('.topic-row').filter({ has: page.getByRole('heading', { name: title, exact: true }) });
		await conversation.getByRole('link', { name: 'First unread reply', exact: true }).click();
		await page.locator(':target .post-body').filter({ hasText: 'Count me in.' }).waitFor();
		await page.getByRole('link', { name: 'Back to list', exact: true }).click();
		await page.waitForURL(/\/recent\/unread#topic-\d+$/);
	}
	await choose('Personal');
	const response = await guest.goto(publicURL);
	assert.equal(response.status(), 403);
	assert.equal(await guest.locator('.post-body').count(), 0);
	assert.equal(await page.getByRole('link', { name: 'Invites', exact: true }).count(), 0);
	await page.goto(origin + '/boards/1/new');
	assert.match(await page.locator('.audience-note').innerText(), /Owners only/);
	if (javaScriptEnabled) {
		await page.goto(origin + '/settings');
		if (process.env.WITMOOT_SCREENSHOT_DIR) await page.screenshot({ path: join(process.env.WITMOOT_SCREENSHOT_DIR, 'settings-desktop.png'), fullPage: true });
		await page.setViewportSize({ width: 390, height: 844 });
		assert.equal(await page.evaluate(() => document.documentElement.scrollWidth <= window.innerWidth), true, 'Settings overflows on mobile');
		if (process.env.WITMOOT_SCREENSHOT_DIR) await page.screenshot({ path: join(process.env.WITMOOT_SCREENSHOT_DIR, 'settings-mobile.png'), fullPage: true });
	}
	await choose('Private');
	await guest.goto(publicURL);
	assert.equal(await guest.locator('h1').innerText(), title); // Existing account access is restored.
	await act(guest.getByRole('button', { name: 'Sign out' }), 'click');
	await guest.waitForURL(origin + '/');
	await guest.getByRole('heading', { name: /Good company/ }).waitFor();
	await guest.goto(publicURL);
	await guest.waitForURL(origin + '/login');
	await guestContext.close();
	await context.close();
	console.log(`PASS: ${javaScriptEnabled ? 'HTMX' : 'JavaScript disabled'} settings, all modes, audience labels, public browsing, open signup, and restored access`);
}
try {
	execFileSync(binary, ['create-owner', '--username', 'alex', '--password-stdin'], { env, input: password + '\n' });
	await startServer();
	browser = await chromium.launch({ headless: true, executablePath: await findBrowser({ required: true }) });
	await checkThemes(browser, origin);
	await flow(true);
	await flow(false);
	await modeFlow(true);
	await modeFlow(false);
	await checkBoards(browser, origin, password, true);
	await checkBoards(browser, origin, password, false);
	// Keep each scenario within the real sign-in rate limit. Data survives the restart.
	await startServer();
	await checkGroups(browser, origin, password, true);
	await checkGroups(browser, origin, password, false);
	await startServer();
	await checkTimezones(browser, origin, password, true);
	await checkTimezones(browser, origin, password, false);
	await startServer();
	await checkExtras(browser, origin, password, true);
	await checkExtras(browser, origin, password, false);
	await startServer();
	await checkAvatars(browser, origin, password, true);
 await startServer();
 await checkAvatars(browser, origin, password, false);
 await startServer();
 await checkProfiles(browser, origin, password, true);
 await checkProfiles(browser, origin, password, false);
 await checkCommunity(browser, origin, password, true);
	await checkCommunity(browser, origin, password, false);
	await checkJoin(browser, origin, password, true);
	await checkJoin(browser, origin, password, false);
	assert.deepEqual(problems, [], 'Browser script or CSP errors');
} finally {
	if (browser) await browser.close();
	await stopServer();
	await rm(data, { recursive: true, force: true });
}
