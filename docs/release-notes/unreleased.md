# Unreleased

## Requests to join

Private mode gains **Let people ask to join**, and Open mode gains **Approve
new accounts**. Both are on the Settings page under the mode choice and both
start off, so upgrading changes nobody's sign-up. With either turned on,
people without an invitation ask at `/ask`: they choose a username and
password and write a short message. Their pending account holds the username
but can do nothing until an owner approves it; signing in shows only a page
saying the request is waiting, with buttons to sign out or withdraw it.
Pending accounts are not listed, counted, mentioned, emailed digests or
notifications, and cannot read members-only conversations, use API keys or
sign in over SSH. Personal mode never takes requests and still refuses
invitations. A valid invitation always makes an account at once, without
waiting, including in Open mode with approval.

Owners answer requests in **Requests to join** at the top of **Members**, see
a badge with the count beside the **Account** menu, and, when mail and
`WITMOOT_BASE_URL` are set, get one email per request at their confirmed
address. Unconfirmed addresses are never emailed; an owner whose address is
not confirmed, or whose server sends no mail, is told so on Settings and above
the queue. Approved accounts are ordinary members, and their entry on Members
records that they joined by request, who approved them and when. Declined
requests are deleted at once, and unanswered ones after 30 days. Under
**Settings → Requests to join**, owners set how many requests may wait (50 by
default) and how many one network may send an hour (5 by default). See
[requests to join](../../README.md#requests-to-join).

Migration 035 adds the request columns to accounts and the two options, the
limits and a ticket-signing secret to the site settings. Existing accounts
stay ordinary members. Back up the data directory before upgrading: startup
saves a pre-migration snapshot as usual, keep a verified backup before
upgrading, and going back to an older binary requires restoring the matching
pre-upgrade database.

This release uses Comfylib 0.18.0 and its OIDC module 0.1.1.
