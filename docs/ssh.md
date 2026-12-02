# Read Witmoot over SSH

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
Changes to the roster apply to new connections and to active readers on
their next refresh or authorization check.

The SSH address above accepts loopback connections. To connect remotely,
bind to an appropriate interface and allow its TCP port in the firewall.
The persistent host key defaults to `ssh-host-ed25519` in the service data
directory. To supply another private host key, set `WITMOOT_SSH_HOST_KEY`.

```sh
ssh -t -p 2224 alice@witmoot.example.org
```

Use j/k or Up/Down to move between boards and threads, Enter to open a selection, and Esc to go back. Page Up and Page Down change pages. In an open thread, j/k scroll the posts. This is a reading view with the same board and audience permissions as the browser. Use the browser to post, view attachments, or vote.
Press r to refresh and q to quit.
