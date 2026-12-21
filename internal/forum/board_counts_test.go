package forum

import (
	"fmt"
	"strings"
	"testing"
)

func TestBoardCountsAgreeInNumber(t *testing.T) {
	app, client := newTestApp(t, false)
	user := signInTest(t, app, client, true)
	home := func() string {
		w := client.request("GET", "/", nil, nil)
		if w.Code != 200 {
			t.Fatal(w.Code)
		}
		return w.Body.String()
	}
	if body := home(); !strings.Contains(body, ">0 conversations · 0 posts<") {
		t.Fatal("an empty board's counts")
	}
	for n, want := range []string{">1 conversation · 1 post<", ">2 conversations · 2 posts<"} {
		if _, err := app.store.CreateTopic(t.Context(), 1, user, fmt.Sprintf("Plan %d", n), "Hello", AudienceMembers); err != nil {
			t.Fatal(err)
		}
		if body := home(); !strings.Contains(body, want) || strings.Contains(body, "<strong>1</strong><span>conversations<") {
			t.Errorf("after %d conversations the home page lacks %q", n+1, want)
		}
	}
}
