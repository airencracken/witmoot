# Unreleased

## Polls and who's coming

Polls take two to ten choices, can allow more than one answer, and can close
at a set time as well as by hand. Results show a bar, a count and a percentage
for each answer, with the names of the people who chose it. Votes are not
anonymous, and the poll says so.

A new conversation can also ask who's coming: pick a date and time, an
optional place and an optional respond-by time. Members answer Yes, Maybe or
No, with up to 10 guests on Yes, and see a headcount such as "6 coming, 2
maybe" with everyone's names. Times appear in each reader's display time zone.

Both follow the conversation's read and post permissions, pause on archived
boards, refresh every 30 seconds with JavaScript on, and work without it. The
SSH reader shows results and headcounts. Account and community archives
include them, account deletion removes a member's votes and answers, and
removing an opening post or deleting a board removes its poll and event. See
[polls and who's coming](../polls-and-events.md).

The SSH reader now uses each member's display time zone for these times.

Migration 028 rebuilds the poll choice and vote tables to allow ten choices
and multiple answers, keeping existing votes, and adds tables for events and
answers. Startup saves a pre-migration snapshot as usual. Keep a verified
backup before upgrading; going back to an older binary requires restoring the
matching pre-upgrade database.

## Imvault key permissions

Imvault API keys now carry permissions. When you connect a key, Witmoot checks
it holds Read, Upload and Change, and refuses one that does not with a
sentence naming what is missing and why Witmoot needs it. Keys from an Imvault
release before permissions existed connect as before. If Imvault later
refuses a connected key for a missing permission, the library, post or avatar
step says which permission the key lacks instead of a general failure. See
[images at the table](../imvault.md).

## Faster pages on a busy board

Checked against a forum of 200 boards, 20,000 conversations and 300,000
posts, opening a long conversation as a signed-in member took several seconds
while Witmoot worked out where you had read to; it now takes about a
millisecond. The home page, which counted every post on each visit, now
loads in about a fifth of the time, and late pages of a long conversation
no longer read every earlier post. Recent now goes back 100 pages; older
posts are on their boards. `make test-scale` builds the same forum and checks
the query plans and timings.

Migration 029 stores each conversation's post count and keeps it up to date.

## The same facts in every view

The SSH reader now shows when each post was written and last edited, in your
display time zone, marks archived boards and their threads, and shows your
own poll vote, how many people voted and your answer to "who's coming", as
the browser does. Readable archives show when a post was edited, call a poll
that closed on time closed, and the community archive now includes thread
notes.

## Mentions

Write @name in a post to mention a member. If they can read the
conversation, the post appears under **Mentions**, next to **Unread
replies**, marked new until they open it. Members who cannot read the
conversation are not told, and nothing tells the writer who was or was not
notified, so a mention never reveals a conversation. Editing a post notifies
only the names the edit adds. Names in code spans, web addresses and email
addresses do not count, and each post mentions at most ten people. Turn
mentions off under **Your account**, **Notifications**. The SSH reader lists
your mentions on `m`.

Migration 030 adds the mentions table and the setting.

## Drafts

A reply or new conversation you are writing is saved as you type, so a
closed tab or a lost connection no longer loses it. Without JavaScript,
**Save draft** does the same, and a post that cannot be sent keeps its text
as a draft. Drafts are private, hold one reply per conversation and one new
conversation per board, and Recent and the board list mark where you have
one with "You have a draft here". A draft goes when you post or discard it,
when you can no longer post there, and 30 days after its last save. Each
member keeps up to 200. Your account archive includes them, and the SSH
editor opens with your draft and keeps one when you press Esc.

Migration 031 adds the drafts table.

## Weekly digest

Members can ask for a weekly email of what they missed: mentions, new
conversations and replies on boards they can read, and polls closing in the
coming week. It is off until a member turns it on under **Your account**,
**Notifications**, where they pick the day and hour in their own time zone.
Digests only go to an address the member has confirmed through a link
mailed to it, which works once, for 24 hours, and only for that address;
a new address needs confirming again. Access is checked when the digest is sent, a quiet week sends nothing, and
each week sends at most once. Digests are plain text with no images or
tracking, and the link at the bottom of each one turns them off without
signing in. Digests need mail and `WITMOOT_BASE_URL`; without them the
account page says they are not available.

Migration 032 adds the digest settings and the record of sent weeks, and
migration 033 adds email confirmation.

## Read-only API keys

Members can create read-only API keys under **Your account**, **API keys**,
for dashboards and widgets. `GET /api/v1/unread` returns the key owner's
unread replies and mentions with titles, boards, counts and links, paged,
and never what posts say. Keys use the shared Comfyware scope mechanism:
every route declares the scope it needs and anything undeclared is
refused. See [the API guide](../api.md).

A password reset, whether by reset link, `witmoot set-password` or the
admin terminal, revokes the account's API keys in the same transaction
that signs out its sessions, and suspension revokes them too. Changing
your own password keeps them, and the account page says how many still
work with a link to revoke them. Creating a key asks for your current
password.

Migration 034 adds API keys. This needs the comfylib release that adds `apiscope`.

## Event and poll times across clock changes

Event, respond-by and poll closing times now read daylight saving changes
the way calendar apps do: a time skipped when clocks go forward moves on
by the gap, and a time that happens twice when clocks go back means the
first one. Witmoot now uses comfylib's shared `displaytime.ParseFuture`
for this.

## Development

`make check` now runs `make test-mutation-anchors` first. In about a second
it confirms every mutation table entry still finds its code exactly once
and names exactly one test that exists, so a refactor that strands a
mutation fails the quick check instead of the slow mutation run.
