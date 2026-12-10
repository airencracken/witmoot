# Taking your data with you

Members download their own posts from **Your data** on the account page.
Owners download the whole community from **Settings**. Both ZIPs contain
`manifest.json` and an `archive.html` you can read offline. Witmoot cannot
import these archives yet.

## Member archives

An account archive holds your posts with their timestamps, the boards and
conversations they belong to, your profile, and your avatar. Other people's
replies are left out. A removed post keeps its place, marked
`removed: true`, with only the placeholder text.

You keep your own words from conversations you can no longer read. Those
entries leave out the board name, conversation title and images.

Unsent drafts appear under `drafts`, each with `topic_id` for a reply or
`board_id` for a new conversation, `where` naming that conversation or
board, its text, and `updated_at`. A draft is kept for 30 days after its
last save and is removed when you post it or can no longer post there, so
the archive only ever holds drafts you could still send.

Polls and "who's coming" events you started or answered appear under `polls`
and `events`, with your own votes and answers only. Choice positions start at
1. For conversations you can no longer read, the archive keeps your vote or
answer and leaves out the question, choices, time and place.

Shared Imvault previews you attached are copied into `images/`, with links to
their Imvault pages. A preview that cannot be fetched keeps its link and a
note saying it is unavailable. Archives hold previews only. Download originals
through
[Imvault's account export](https://github.com/airencracken/imvault/blob/master/docs/accounts.md#exporting-an-account).

## Community archives

Only owners can use `/community/export`. The archive holds every board and
conversation, private and empty ones included, every post with its author,
and available shared previews. It also records the site mode, public contact
and house rules, board descriptions and order, restricted and archived boards,
groups and their members, and every board grant and denial. Every poll and event is included with all
votes and answers and the members who gave them, and every thread note with
the posts it points to, under `thread_notes`. Member archives leave thread
notes out, because a note can be written by the starter or an owner. Anyone moving the
material elsewhere has what they need to keep private conversations private.

Passwords, sessions, email addresses, reset links and Imvault keys are left
out. Keep the archive private: it contains private conversations. It is a
record you can keep or move. It is not a backup.

## Preparing a download

Witmoot builds each archive in a temporary file before sending it, one at a
time. The host needs enough space in `TMPDIR` for the ZIP. If preparation
fails you see an error; a failed download is cut off and never left looking
complete.

A missing Imvault preview never blocks the download. In the manifest, `path`
means the image is included and `note` explains why it is not. Later removals
and account deletions do not change archives or backups already made.

## Leaving

**Delete your account** under **Your data** asks for your password and your
typed username. It clears your sign-ins, profile, image connection,
invitations, access grants, poll votes and event answers. Polls and events
you started are removed. Your posts become anonymous placeholders and
your conversation titles become "Conversation". Other people's replies stay
where they are. Your images in Imvault are not touched.

The last owner must hand over to another owner before leaving. Deletion cannot
recall backups, quotations or downloaded copies. When an owner deletes a whole
board, Witmoot shows what will go and links to the community export first.
Archiving a board keeps its conversations.

## Operator backups

A community archive leaves out the credentials needed to restore a running
server. For that, back up the whole data directory, including `imvault.key`;
see [logs and backups](deployment.md#logs-and-backups). Keep both kinds
private and test a restore now and then.
