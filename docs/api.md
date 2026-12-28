# Witmoot API

Witmoot has a small read-only API for dashboards and widgets, such as an
Overlook panel showing what is waiting for you. It never returns what posts
say: only conversation titles, board names, counts and links.

## Keys

Create a key under **Your account**, **API keys**; creating one asks for
your current password, with the same pacing as signing in. The key is shown once;
Witmoot keeps only a digest of it. Keys look like `wit_` followed by two
groups of lowercase letters and digits, and are sent as a bearer token:

```sh
curl -H "Authorization: Bearer wit_..." https://witmoot.example.org/api/v1/unread
```

Overlook does not need a copied key. Press **Connect** in Overlook, check who is
asking, and enter your Witmoot password on the page that opens. Witmoot then
gives Overlook's server a read-only key of its own, listed on your account page
as `Overlook (home.example.org)`. It counts toward the limit below and stops
working like any other key. In Personal mode only owners can connect.

Each key holds scopes from the shared Comfyware scope mechanism (comfylib
`apiscope`). Witmoot declares one scope, `read`, and every key holds it.
Every API route names the scope it needs; anything under `/api/v1/` that
is not a declared route answers 404 or 405. Browser sessions never
authenticate API requests.

A key stops working when you revoke it, when your password is reset (by a
reset link, `witmoot set-password` or the admin terminal, in the same
transaction that signs out your sessions), when your account is suspended,
and when it is deleted. Changing your own password from the account page
keeps your keys, and the page then says how many still work and links to
them so you can revoke any you no longer trust. A
member can hold up to 20 keys, and the account page shows when each was
last used.

## GET /api/v1/unread

Needs the `read` scope. Lists the key owner's unread replies and unread
mentions, newest first, within what they can read right now. Both lists
are paged together, 20 to a page; `page` runs from 1 to 10000.

```json
{
  "page": 1,
  "next_page": 2,
  "counts": {"conversations": 23, "replies": 41, "mentions": 3},
  "replies": [
    {"conversation_id": 12, "title": "Sunday lunch", "board_id": 1,
     "board": "The kitchen table", "unread": 4,
     "url": "https://witmoot.example.org/topics/12?page=2#post-310"}
  ],
  "mentions": [
    {"post_id": 311, "conversation_id": 12, "title": "Sunday lunch",
     "board_id": 1, "board": "The kitchen table", "author": "sam",
     "created_at": "2026-12-09T18:04:00Z",
     "url": "https://witmoot.example.org/topics/12?page=2#post-311"}
  ]
}
```

- `next_page` is `null` on the last page. Lists are always arrays.
- `counts` covers every page: conversations with unread replies, the
  unread replies in them, and unread mentions.
- A reply's `url` opens the first unread reply; a mention's opens the post.
  Links use `WITMOOT_BASE_URL` when it is set.
- `created_at` is RFC 3339 in UTC.
- Replies on archived boards and your own posts are not counted, as on the
  Unread replies page.

## Errors

Errors are JSON, `{"error": "...", "message": "..."}`, with
`Cache-Control: no-store`.

| Status | `error` | When |
| --- | --- | --- |
| 400 | `invalid_request` | `page` is not a whole number from 1 to 10000, or is sent twice |
| 401 | `unauthorized` | No key was sent; `WWW-Authenticate: Bearer realm="witmoot"` |
| 401 | `invalid_token` | The key is malformed, unknown, revoked, or belongs to a suspended account |
| 403 | `insufficient_scope` | The key does not hold the route's scope |
| 403 | `forbidden` | The forum is in Personal mode, where only owners can read |
| 404, 405 | | The path or method is not an API route |
