# Use Witmoot over SSH

Use `man witmoot` or `info witmoot` for local setup examples. Gentoo builds
include the SSH listener when the `ssh` USE flag is enabled.

Enable the Wish listener in your service configuration.

```ini
WITMOOT_SSH_ADDR="127.0.0.1:2224"
WITMOOT_SSH_KEYS_FILE="/var/lib/witmoot/ssh-keys"
```

Use a private key roster readable by the service account. Each line starts
with an exact existing Witmoot username and then the contents of that
member's OpenSSH public key file.

```text
alice ssh-ed25519 PUBLIC_KEY_DATA laptop
```

Replace `PUBLIC_KEY_DATA` with the copied data from the member's `.pub` file.
Use mode 0600 for a service-owned roster or 0640 for a roster readable by
the service group. You can enroll multiple keys for the same account.
Changes to the roster apply to new connections and active sessions on their
next refresh, post, or authorization check.

The SSH address above accepts loopback connections. To connect remotely,
bind to an appropriate interface and allow its TCP port in the firewall.
The persistent host key defaults to `ssh-host-ed25519` in the service data
directory. To supply another private host key, set `WITMOOT_SSH_HOST_KEY`.

```sh
ssh -t -p 2224 alice@witmoot.example.org
```

For a plain summary of your boards, run
`ssh -T -p 2224 alice@witmoot.example.org`. It includes thread and post
counts and the latest thread title without marking mentions as read.

Home and End move to the first and last entries on this page. In a thread
they jump to the top and bottom of the current page of posts. Space advances
one screen and Backspace moves back one screen. The footer tracks progress
within the page.

Use `j` / `k` or the arrow keys to navigate, `Enter` to open a selection,
and `Esc` to go back. Page Up and Page Down change pages. In an open thread,
`j` and `k` scroll the posts. Press `r` to refresh and `q` to quit.

Press `m` from the board list to see posts that mention you, newest first,
with new ones marked. `Enter` opens the conversation at the post and marks
it read, as opening it in the browser does.

Press `n` from a writable board to start a thread, or `a` from a thread to
reply. In the new thread editor, use Tab to switch between the title and body.
Press F2 or Ctrl+S to post. Esc closes the editor and keeps what you wrote
as a draft, which the browser also shows; the editor opens with your saved
draft for that conversation or board. The editor shows who can read the post. If that
audience changes while you write a new thread, the editor keeps your draft
and asks you to review the audience before posting again. Browser and SSH
posts use the same board permissions and show up in the same conversations.

In a thread, press `i` to list images attached to posts on the current page.
Choose one with `Enter` to see its thumbnail. Color terminals render the
thumbnail with character cells. When a thumbnail is unavailable or your
terminal cannot show it, open the attachment in your browser using the
displayed link. Set `WITMOOT_BASE_URL` to show a full link. The image route
uses your browser login to check access to the attachment. The browser also
handles attaching images, creating polls and events, voting, and answering.

A thread with a poll or a "who's coming" event shows it at the top: each
answer with its votes, percentage and voters, or the headcount with everyone's
names, marking your own vote and answer. Each post shows when it was written
and, if it was edited, when. Archived boards are marked in the board list and
in their threads. Times use your display time zone from **Your account**. See
[polls and who's coming](polls-and-events.md).
