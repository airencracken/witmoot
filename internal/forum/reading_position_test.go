package forum

import (
	"fmt"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/airencracken/comfylib/navigation"
)

func TestRecentReturnPreservesListPageAndThreadAnchor(t *testing.T) {
	t.Parallel()
	app, _ := newTestApp(t, false)
	member := testMember(t, app.store, "reader")
	topic := recentTopic(t, app.store, 1, member, "Radio chat", "Original", AudienceMembers)
	for i := range pageSize + 2 {
		recentReply(t, app.store, topic, member, fmt.Sprintf("Message %d", i))
	}
	c := sessionClient(t, app, &User{ID: member, Role: "member"})
	listURL := "/recent?page=2"
	res := c.request(http.MethodGet, listURL, nil, nil)
	body := res.Body.String()
	match := regexp.MustCompile(`href="([^"]+)" hx-boost="false">Read in conversation`).FindStringSubmatch(body)
	if res.Code != http.StatusOK || len(match) != 2 {
		t.Fatal("missing Recent link", res.Code)
	}
	detail := navigation.Local(html.UnescapeString(match[1]))
	if detail == nil || !strings.HasPrefix(detail.Fragment, "post-") {
		t.Fatal("recent link lost its destination post anchor")
	}
	back := navigation.Return(detail.Query())
	if back == nil || back.RequestURI() != listURL || !strings.Contains(body, `id="`+back.Fragment+`"`) {
		t.Fatalf("lost list page or row: %v", back)
	}
	response := c.request(http.MethodGet, detail.RequestURI(), nil, nil)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), html.EscapeString(back.String())) {
		t.Fatal("thread could not return to its Recent post", response.Code)
	}
	for _, raw := range []string{"//example.test/recent", "/search#recent-post-1", "/boards/%2F", "/private#topic-1"} {
		if readingList(navigation.Local(raw)) != "" {
			t.Errorf("accepted unsafe return %q", raw)
		}
	}
}

func TestRemovingBookmarkKeepsItsListPosition(t *testing.T) {
	t.Parallel()
	app, _ := newTestApp(t, false)
	member := testMember(t, app.store, "reader")
	c := sessionClient(t, app, &User{ID: member, Role: "member"})
	for i := range pageSize + 3 {
		topic := recentTopic(t, app.store, 1, member, fmt.Sprintf("Conversation %d", i), "Original", AudienceMembers)
		var post int64
		if err := app.store.db.QueryRow("SELECT id FROM posts WHERE topic_id=?", topic).Scan(&post); err != nil {
			t.Fatal(err)
		}
		requireStatus(t, c.post(fmt.Sprintf("/posts/%d/bookmark", post), nil), http.StatusSeeOther)
	}
	response := c.request(http.MethodGet, "/bookmarks?page=2", nil, nil)
	form := regexp.MustCompile(`action="(/topics/[0-9]+/bookmark/remove)"[^>]*>\s*<input[^>]+>\s*<input type="hidden" name="return_to" value="([^"]+)"`).FindStringSubmatch(response.Body.String())
	if response.Code != http.StatusOK || len(form) != 3 {
		t.Fatal("bookmark form missing positioned return")
	}
	target := html.UnescapeString(form[2])
	back := navigation.Local(target)
	if back == nil || back.RequestURI() != "/bookmarks?page=2" || !strings.HasPrefix(back.Fragment, "bookmark-") {
		t.Fatalf("wrong bookmark return %q", target)
	}
	removed := c.post(form[1], url.Values{"return_to": {target}})
	if removed.Code != http.StatusSeeOther || removed.Header().Get("Location") != target {
		t.Fatalf("remove returned %d to %q", removed.Code, removed.Header().Get("Location"))
	}
	page := c.request(http.MethodGet, back.RequestURI(), nil, nil)
	if page.Code != http.StatusOK || !strings.Contains(page.Body.String(), `id="`+back.Fragment+`"`) || strings.Contains(page.Body.String(), form[1]) {
		t.Fatal("bookmark removal failed to land next to the removed row")
	}
}
