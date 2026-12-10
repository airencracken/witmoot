// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func TestThreadNoteFollowsConversationPermissionsAndRevision(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	topic := fmt.Sprintf("/topics/%d", f.topicID)
	path := topic + "/note"
	author := sessionClient(t, f.app, f.writer)
	reader := sessionClient(t, f.app, f.reader)
	owner := sessionClient(t, f.app, f.owner)
	outsider := sessionClient(t, f.app, f.outsider)
	edit := func(revision, body, posts string) url.Values {
		return url.Values{"revision": {revision}, "body": {body}, "posts": {posts}}
	}
	support := fmt.Sprintf("%s?page=1#post-%d", topic, f.postID)
	requireStatus(t, author.request("POST", path, edit("0", "Forgery", support), nil), 403)
	requireStatus(t, reader.post(path, edit("0", "Not the author", support)), 403)
	requireStatus(t, outsider.post(path, edit("0", "Hidden topic", support)), 404)
	requireStatus(t, author.post(path, edit("0", "Invalid citation", "999999")), 422)
	requireStatus(t, author.post(path, edit("0", "Working configuration <script>alert(1)</script>", support)), 303)
	w := reader.request("GET", topic, nil, nil)
	requireStatus(t, w, 200)
	if !strings.Contains(w.Body.String(), "Working configuration &lt;script&gt;") || !strings.Contains(w.Body.String(), ">Post 1</a>") ||
		strings.Contains(w.Body.String(), "Save thread note") {
		t.Fatal("read-only member did not receive a safe note and supporting link")
	}
	w = outsider.request("GET", topic, nil, nil)
	requireStatus(t, w, 404)
	if strings.Contains(w.Body.String(), "Working configuration") {
		t.Fatal("private note escaped the board")
	}
	requireStatus(t, owner.post(path, edit("0", "Stale edit", support)), 409)
	requireStatus(t, owner.post(path, edit("1", "Owner correction", support)), 303)
	requireStatus(t, author.post(path, edit("2", "", "")), 303)
	if w := reader.request("GET", topic, nil, nil); strings.Contains(w.Body.String(), "Owner correction") {
		t.Fatal("cleared note still rendered")
	}
	if _, err := f.app.store.db.Exec("UPDATE thread_notes SET posts='{}'"); err == nil {
		t.Fatal("schema accepted a malformed list of supporting posts")
	}
}
