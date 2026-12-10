// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"fmt"
	"html"
	"net/http"
	"strings"
	"testing"
)

func TestThreadSearchLinksToExactVisiblePosts(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	s := f.app.store
	ctx := t.Context()
	reader := sessionClient(t, f.app, f.reader)
	for range pageSize - 1 {
		if _, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "An unrelated message"); err != nil {
			t.Fatal(err)
		}
	}
	removed, _, err := s.Reply(ctx, f.topicID, f.writer.ID, "match 100% removed")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.RemovePost(ctx, f.owner.ID, removed, 0, false); err != nil {
		t.Fatal(err)
	}
	hit, _, err := s.Reply(ctx, f.topicID, f.writer.ID, strings.Repeat("leading words ", 50)+"MATCH 100% <script> keep this")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateTopic(ctx, f.boardID, f.writer.ID, "Some other topic", "match 100% in a different conversation", AudienceMembers); err != nil {
		t.Fatal(err)
	}
	path := fmt.Sprintf("/topics/%d/search", f.topicID)
	request := path + "?q=match+100%25"
	w := reader.request("GET", request, nil, nil)
	link := readingLink((Post{TopicID: f.topicID, ID: hit, Number: pageSize + 2}).URL(), request, fmt.Sprintf("post-match-%d", hit))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), html.EscapeString(link)) ||
		!strings.Contains(w.Body.String(), "MATCH 100% &lt;script&gt; keep this") || strings.Contains(w.Body.String(), "removed") ||
		strings.Contains(w.Body.String(), "different conversation") {
		t.Fatal("search returned the wrong posts or failed to escape the excerpt", w.Code)
	}
	target, _, _ := strings.Cut(link, "#")
	if w := reader.request("GET", target, nil, nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "Back to list") {
		t.Fatal("matching reply lost its search context", w.Code)
	}
	if w := reader.request("GET", path+"?q=site+owner", nil, nil); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "No posts in this conversation match") {
		t.Fatal("removed post appeared in search results", w.Code)
	}
	for _, bad := range []string{"?q=one&q=two", "?q=%00", "?page=-1", "?q=%"} {
		requireStatus(t, reader.request("GET", path+bad, nil, nil), http.StatusBadRequest)
	}
	requireStatus(t, sessionClient(t, f.app, f.outsider).request("GET", request, nil, nil), http.StatusNotFound)
}
