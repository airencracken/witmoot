# Witmoot API

Witmoot has a small read-only API for dashboards and widgets, such as an
Overlook panel showing what is waiting for you. It never returns what posts
say: only conversation titles, board names, member names, dates, counts and links.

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
A key made by 0.33 or earlier was approved for unread replies and mentions
alone. It goes on reading those and nothing more, and your account page lists
it as **Read (unread only)**. Connect again from Overlook, or create a new key,
to allow the rest.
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

## GET /api/v1/search

Needs the `read` scope. Finds the conversations the key's owner would find on
the search page: those they can read right now with `q` in the title or in a
post, latest activity first. `q` is 1 to 100 characters, matched as written;
`limit` is 1 to 20, 10 without it.

```json
{
  "items": [
    {"kind": "conversation", "id": 12, "page_id": 12, "from": "sam",
     "about": "Mum's birthday", "group": "The kitchen table",
     "at": "2026-12-09T18:04:00Z"}
  ],
  "more": false
}
```

- `from` started the conversation, `about` is its title, `group` its board and
  `at` its latest reply. It is at `/topics/PAGE_ID`. Other Comfyware apps answer
  the same route in the same shape, with the text that matched; Witmoot never
  sends what posts say.
- Witmoot does not log or keep what you search for. A reverse proxy may write
  addresses, `q` included, to its access log; see that proxy's settings.

## GET /api/v1/shared

Needs the `read` scope. Lists the conversations people wrote in between two
times, within what the key's owner can read right now, latest first. Overlook's
Sunday paper asks for one week. `from` and `until` are times with a UTC offset, such as
`2026-12-20T08:00:00Z`, at most 8 days apart; `until` itself is not included.
`limit` is 1 to 20, 20 without it. Anything else answers 400.

```json
{
  "items": [
    {"kind": "conversation", "id": 12, "page_id": 12, "from": "sam",
     "about": "Mum's birthday", "group": "The kitchen table",
     "people": ["alex", "sam"], "started": true, "at": "2026-12-23T18:04:00Z"}
  ],
  "more": false
}
```

- `people` wrote in it during that time, up to 12 in alphabetical order, and
  `at` is the latest post then. `started` says it also began then.
- Removed posts and archived boards are left out. What posts say is never sent.
- Reading the list marks nothing as read.

## Errors

Errors are JSON, `{"error": "...", "message": "..."}`, with
`Cache-Control: no-store`.

| Status | `error` | When |
| --- | --- | --- |
| 400 | `invalid_request` | A parameter is missing, out of range or sent twice, or another one is sent to `search` or `shared` |
| 401 | `unauthorized` | No key was sent; `WWW-Authenticate: Bearer realm="witmoot"` |
| 401 | `invalid_token` | The key is malformed, unknown, revoked, or belongs to a suspended account |
| 403 | `insufficient_scope` | The key does not hold the route's scope |
| 403 | `approval_needed` | The key was made when keys could read only unread replies and mentions |
| 403 | `forbidden` | The forum is in Personal mode, where only owners can read |
| 404, 405 | | The path or method is not an API route |
