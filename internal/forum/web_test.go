package forum

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/airencracken/comfylib/token"
)

type testClient struct {
	app     *App
	cookies map[string]*http.Cookie
}

func newTestApp(t *testing.T, secure bool) (*App, *testClient) {
	t.Helper()
	app, err := New(testStore(t), Config{Name: "Our little board", SecureCookies: secure})
	if err != nil {
		t.Fatal(err)
	}
	return app, &testClient{app: app, cookies: make(map[string]*http.Cookie)}
}

func (c *testClient) request(method, path string, form url.Values, headers map[string]string) *httptest.ResponseRecorder {
	body := ""
	if form != nil {
		body = form.Encode()
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.RemoteAddr = "127.0.0.1:1234"
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, cookie := range c.cookies {
		r.AddCookie(cookie)
	}
	for key, value := range headers {
		r.Header.Set(key, value)
	}
	w := httptest.NewRecorder()
	c.app.ServeHTTP(w, r)
	for _, cookie := range w.Result().Cookies() {
		if cookie.MaxAge < 0 {
			delete(c.cookies, cookie.Name)
		} else {
			c.cookies[cookie.Name] = cookie
		}
	}
	return w
}

func (c *testClient) post(path string, form url.Values) *httptest.ResponseRecorder {
	if form == nil {
		form = make(url.Values)
	}
	if cookie := c.cookies[c.app.cookieName("csrf")]; cookie != nil {
		form.Set("csrf", cookie.Value)
	}
	return c.request("POST", path, form, nil)
}

func signInTest(t *testing.T, app *App, client *testClient, owner bool) int64 {
	t.Helper()
	hash, err := HashPassword("a long test password")
	if err != nil {
		t.Fatal(err)
	}
	if owner {
		err = app.store.CreateOwner(context.Background(), "alex", hash)
	} else {
		_, err = app.store.CreateUser(context.Background(), "alex", hash)
	}
	if err != nil {
		t.Fatal(err)
	}
	client.request("GET", "/login", nil, nil)
	w := client.post("/login", url.Values{"username": {"alex"}, "password": {"a long test password"}})
	if w.Code != 303 || w.Header().Get("Location") != "/" {
		t.Fatalf("login: %d %s", w.Code, w.Body.String())
	}
	user, _, err := app.store.Credentials(context.Background(), "alex")
	if err != nil {
		t.Fatal(err)
	}
	return user.ID
}

func requireStatus(t *testing.T, w *httptest.ResponseRecorder, code int) {
	t.Helper()
	if w.Code != code {
		t.Fatalf("status=%d want=%d body=%s", w.Code, code, w.Body.String())
	}
}

func TestPrivateRoutesAndPublicLanding(t *testing.T) {
	t.Parallel()
	app, client := newTestApp(t, false)
	user := testMember(t, app.store, "alex")
	if _, err := app.store.CreateTopic(context.Background(), 1, user, "Secret family plans", "Secret address", AudienceMembers); err != nil {
		t.Fatal(err)
	}
	w := client.request("GET", "/", nil, nil)
	requireStatus(t, w, 200)
	if strings.Contains(w.Body.String(), "Secret") || strings.Contains(w.Body.String(), "The kitchen table") {
		t.Fatal("private data on landing page")
	}
	for _, path := range []string{"/boards/1", "/boards/1/new", "/topics/1", "/recent", "/search?q=Secret", "/invites"} {
		t.Run(path, func(t *testing.T) {
			w := client.request("GET", path, nil, nil)
			requireStatus(t, w, 303)
			if w.Header().Get("Location") != "/login" || strings.Contains(w.Body.String(), "Secret") {
				t.Fatal("private route not protected")
			}
		})
	}
	for _, path := range []string{"/boards/1/new", "/topics/1/replies", "/invites"} {
		requireStatus(t, client.post(path, url.Values{"title": {"Intruder"}, "body": {"Nope"}}), 303)
	}
	w = client.request("GET", "/topics/1", nil, map[string]string{"HX-Request": "true"})
	if w.Header().Get("HX-Redirect") != "/login" {
		t.Fatal("HTMX must redirect to login")
	}
}

func TestInvitationsEndToEnd(t *testing.T) {
	t.Parallel()
	app, owner := newTestApp(t, false)
	signInTest(t, app, owner, true)
	w := owner.post("/invites", nil)
	requireStatus(t, w, 200)
	match := regexp.MustCompile(`/join\?invite=([a-f0-9]{64})`).FindStringSubmatch(w.Body.String())
	if len(match) != 2 {
		t.Fatal("no invitation link")
	}
	invite := match[1]
	var stored string
	if err := app.store.db.QueryRow("SELECT token_hash FROM invitations").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == invite || stored != token.Hash(invite) {
		t.Fatal("invitation should be stored only as a hash")
	}
	friend := &testClient{app: app, cookies: make(map[string]*http.Cookie)}
	requireStatus(t, friend.request("GET", "/join?invite="+invite, nil, nil), 200)
	form := url.Values{"username": {"jules"}, "password": {"another long password"}, "invite": {invite}, "role": {"owner"}}
	requireStatus(t, friend.post("/join", form), 303)
	user, _, err := app.store.Credentials(context.Background(), "jules")
	if err != nil || user.Role != "member" {
		t.Fatalf("role escalation: %+v %v", user, err)
	}
	requireStatus(t, friend.request("GET", "/", nil, nil), 200)
	requireStatus(t, friend.request("GET", "/invites", nil, nil), 403)
	requireStatus(t, friend.post("/invites", nil), 403)
	outsider := &testClient{app: app, cookies: make(map[string]*http.Cookie)}
	outsider.request("GET", "/join", nil, nil)
	form.Set("username", "outsider")
	requireStatus(t, outsider.post("/join", form), 422)
	form.Set("invite", "")
	requireStatus(t, outsider.post("/join", form), 422)
}

func TestPostingSearchEscapingAndHTMX(t *testing.T) {
	t.Parallel()
	app, client := newTestApp(t, false)
	signInTest(t, app, client, false)
	for _, path := range []string{"/", "/boards/1", "/boards/1/new", "/recent", "/search", "/search?q=recipe"} {
		requireStatus(t, client.request("GET", path, nil, nil), 200)
	}
	title := `Dinner <script>alert("x")</script>`
	body := "First line\nSecond line <img src=x onerror=alert(1)>"
	form := url.Values{"title": {title}, "body": {body}, "csrf": {client.cookies[app.cookieName("csrf")].Value}}
	w := client.request("POST", "/boards/1/new", form, map[string]string{"HX-Request": "true"})
	requireStatus(t, w, 200)
	path := w.Header().Get("HX-Redirect")
	if path != "/topics/1" {
		t.Fatalf("wrong HTMX redirect: %q", path)
	}
	w = client.request("GET", path, nil, nil)
	requireStatus(t, w, 200)
	if strings.Contains(w.Body.String(), `<script>alert`) || strings.Contains(w.Body.String(), `<img src=x`) || !strings.Contains(w.Body.String(), "&lt;img") {
		t.Fatal("user content is not escaped")
	}
	w = client.post(path+"/replies", url.Values{"body": {"I will bring the soup."}})
	requireStatus(t, w, 303)
	if w.Header().Get("Location") != "/topics/1?page=1#post-2" {
		t.Fatalf("reply redirect=%q", w.Header().Get("Location"))
	}
	w = client.request("GET", "/search?q=soup", nil, nil)
	requireStatus(t, w, 200)
	if !strings.Contains(w.Body.String(), "Dinner &lt;script&gt;") {
		t.Fatal("reply text not searchable")
	}
	w = client.post("/boards/1/new", url.Values{"title": {"x"}, "body": {"Keep my draft"}})
	requireStatus(t, w, 422)
	if !strings.Contains(w.Body.String(), "Keep my draft") {
		t.Fatal("validation lost draft")
	}
	requireStatus(t, client.post("/topics/1/replies", url.Values{"body": {" \n "}}), 422)
	requireStatus(t, client.post("/topics/1/replies", url.Values{"body": {strings.Repeat("a", 20001)}}), 422)
	stats, err := app.store.Stats(context.Background(), testReader)
	if err != nil || stats.Topics != 1 || stats.Posts != 2 {
		t.Fatalf("invalid posts persisted: %+v %v", stats, err)
	}
}

func TestCSRFAndCrossOriginProtection(t *testing.T) {
	t.Parallel()
	app, client := newTestApp(t, false)
	signInTest(t, app, client, true)
	for _, path := range []string{"/login", "/join", "/logout", "/invites", "/boards/1/new", "/topics/1/replies"} {
		t.Run(path, func(t *testing.T) {
			requireStatus(t, client.request("POST", path, url.Values{}, nil), 403)
			requireStatus(t, client.request("POST", path+"?csrf="+client.cookies[app.cookieName("csrf")].Value, url.Values{}, nil), 403)
		})
	}
	form := url.Values{"csrf": {client.cookies[app.cookieName("csrf")].Value}}
	requireStatus(t, client.request("POST", "/invites", form, map[string]string{"Origin": "https://evil.example"}), 403)
	requireStatus(t, client.request("POST", "/invites", form, map[string]string{"Sec-Fetch-Site": "cross-site"}), 403)
	var invites int
	if err := app.store.db.QueryRow("SELECT count(*) FROM invitations").Scan(&invites); err != nil || invites != 0 {
		t.Fatalf("CSRF side effect: %d %v", invites, err)
	}
}

func TestCookieSecurityAndLogout(t *testing.T) {
	t.Parallel()
	app, client := newTestApp(t, true)
	signInTest(t, app, client, false)
	session := client.cookies["__Host-witmoot_session"]
	if session == nil || !session.Secure || !session.HttpOnly || session.SameSite != http.SameSiteLaxMode || session.Path != "/" || session.Domain != "" {
		t.Fatalf("insecure session cookie: %+v", session)
	}
	var stored string
	if err := app.store.db.QueryRow("SELECT token_hash FROM sessions").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != token.Hash(session.Value) {
		t.Fatal("raw session stored")
	}
	w := client.request("GET", "/", nil, nil)
	if w.Header().Get("Cache-Control") != "no-store" || w.Header().Get("Content-Security-Policy") == "" || !strings.Contains(w.Body.String(), `hx-history="false"`) {
		t.Fatal("private pages can be cached or lack CSP")
	}
	requireStatus(t, client.post("/logout", nil), 303)
	client.cookies[session.Name] = session // Replaying the old cookie must fail.
	w = client.request("GET", "/boards/1", nil, nil)
	requireStatus(t, w, 303)
}

func TestDefaultFavicon(t *testing.T) {
	t.Parallel()
	app, client := newTestApp(t, false)
	signInTest(t, app, client, false)
	w := client.request("GET", "/", nil, nil)
	requireStatus(t, w, 200)
	body := w.Body.String()
	for _, want := range []string{`href="/static/favicon-32.png"`, `href="/static/favicon-16.png"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("default favicon link %s is missing", want)
		}
	}
	for _, path := range []string{"/static/favicon-32.png", "/static/favicon-16.png"} {
		w := client.request("GET", path, nil, nil)
		requireStatus(t, w, 200)
		if ct := w.Header().Get("Content-Type"); ct != "image/png" {
			t.Errorf("%s content type = %q, want image/png", path, ct)
		}
	}
}

func TestBadRoutesMethodsAndInput(t *testing.T) {
	t.Parallel()
	app, client := newTestApp(t, false)
	signInTest(t, app, client, false)
	for _, path := range []string{"/missing", "/boards/no", "/boards/999", "/topics/-1", "/topics/999", "/boards/999/new"} {
		requireStatus(t, client.request("GET", path, nil, nil), 404)
	}
	for _, path := range []string{"/boards/1?page=0", "/recent?page=99999999999999999999", "/search?q=" + strings.Repeat("a", 101)} {
		requireStatus(t, client.request("GET", path, nil, nil), 400)
	}
	requireStatus(t, client.request("GET", "/logout", nil, nil), 405)
	requireStatus(t, client.post("/boards/999/new", url.Values{"title": {"Hello there"}, "body": {"Hi"}}), 404)
	requireStatus(t, client.post("/topics/999/replies", url.Values{"body": {"Hi"}}), 404)
	requireStatus(t, client.post("/boards/1/new", url.Values{"title": {"Hello there"}, "body": {strings.Repeat("x", 257<<10)}}), 400)
	for _, path := range []string{"/static/htmx.min.js", "/static/app.js", "/static/style.css", "/healthz"} {
		requireStatus(t, client.request("GET", path, nil, nil), 200)
	}
}

// Routes touched by the audit fixes keep their methods, their owner gates, and
// their content types.
func TestChangedRoutesExistWithTheirContracts(t *testing.T) {
	t.Parallel()
	app, owner := newTestApp(t, false)
	signInTest(t, app, owner, true)
	member := memberClient(t, app, "jules")
	jules, _, err := app.store.Credentials(context.Background(), "jules")
	if err != nil {
		t.Fatal(err)
	}
	memberPath := func(format string) string { return fmt.Sprintf(format, jules.ID) }
	for _, route := range []struct {
		method, path string
		ownerOnly    bool
		wrongMethod  string
	}{
		{"GET", "/settings", true, "PUT"},
		{"POST", "/settings", true, "DELETE"},
		{"POST", "/settings/branding-assets", true, "GET"},
		{"POST", memberPath("/invites/members/%d/permission"), true, "GET"},
		{"POST", memberPath("/members/%d/avatar/remove"), true, "GET"},
		{"GET", "/moderation", true, "POST"},
		{"GET", "/members", true, "POST"},
		{"GET", "/account/export", false, "POST"},
		{"POST", "/login", false, "PUT"},
	} {
		w := owner.request(route.wrongMethod, route.path, nil, nil)
		if isMutating(route.wrongMethod) {
			w = owner.request(route.wrongMethod, route.path, nil, map[string]string{"X-CSRF-Token": owner.cookies[app.cookieName("csrf")].Value})
		}
		if w.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s: %d, want 405", route.wrongMethod, route.path, w.Code)
		}
		if route.ownerOnly {
			var w *httptest.ResponseRecorder
			if route.method == "GET" {
				w = member.request("GET", route.path, nil, nil)
			} else {
				w = member.post(route.path, url.Values{"enabled": {"1"}, "mode": {"open"}})
			}
			if w.Code != http.StatusForbidden {
				t.Errorf("member %s %s: %d, want 403", route.method, route.path, w.Code)
			}
		}
	}
	for path, contentType := range map[string]string{
		"/settings": "text/html; charset=utf-8", "/moderation": "text/html; charset=utf-8",
		"/account/export": "application/zip", "/healthz": "text/plain; charset=utf-8",
	} {
		w := owner.request("GET", path, nil, nil)
		if w.Code != http.StatusOK || w.Header().Get("Content-Type") != contentType {
			t.Errorf("GET %s: %d %q, want 200 %q", path, w.Code, w.Header().Get("Content-Type"), contentType)
		}
	}
}

func TestPasswordValidation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, password string
		valid          bool
	}{
		{"alex", "twelve chars long", true}, {"Alex_24", strings.Repeat("a", 72), true}, {"ab", "a long enough password", false}, {"a<script>", "a long enough password", false}, {"alex", "short", false}, {"alex", strings.Repeat("a", 73), false}, {"alex", strings.Repeat("界", 25), false}, {"alex", strings.Repeat("界", 12), true},
	} {
		if got := ValidateCredentials(tc.name, tc.password) == ""; got != tc.valid {
			t.Errorf("validation for %q length %d: %v", tc.name, len(tc.password), got)
		}
	}
}

func TestLoginFailureAndRateLimiting(t *testing.T) {
	t.Parallel()
	app, client := newTestApp(t, false)
	client.request("GET", "/login", nil, nil)
	w := client.post("/login", url.Values{"username": {"nobody"}, "password": {"incorrect"}})
	requireStatus(t, w, 422)
	if !strings.Contains(w.Body.String(), "did not match") {
		t.Fatal("missing login error")
	}
	for app.limiter.allow("127.0.0.1") {
	}
	w = client.post("/login", url.Values{"username": {"nobody"}, "password": {"incorrect"}})
	requireStatus(t, w, 429)
	if w.Header().Get("Retry-After") != "900" {
		t.Fatal("missing retry delay")
	}
}

func TestReplyRedirectAtPageBoundary(t *testing.T) {
	t.Parallel()
	app, client := newTestApp(t, false)
	user := signInTest(t, app, client, false)
	id, err := app.store.CreateTopic(context.Background(), 1, user, "A long conversation", "First", AudienceMembers)
	if err != nil {
		t.Fatal(err)
	}
	for i := 1; i < pageSize; i++ {
		if _, _, err := app.store.Reply(context.Background(), id, user, "More"); err != nil {
			t.Fatal(err)
		}
	}
	w := client.post(fmt.Sprintf("/topics/%d/replies", id), url.Values{"body": {"A fresh page"}})
	requireStatus(t, w, 303)
	if !strings.Contains(w.Header().Get("Location"), "?page=2#post-") {
		t.Fatal("reply did not open its page")
	}
	w = client.request("GET", fmt.Sprintf("/topics/%d?page=2", id), nil, nil)
	requireStatus(t, w, 200)
	if !strings.Contains(w.Body.String(), "A fresh page") || !strings.Contains(w.Body.String(), "Previous page") {
		t.Fatal("missing page content or navigation")
	}
}

func TestUnicodeMessageAtCharacterLimit(t *testing.T) {
	t.Parallel()
	app, client := newTestApp(t, false)
	signInTest(t, app, client, false)
	// URL encoding expands each three-byte character to nine bytes. The request
	// limit must still admit a message at the advertised 20,000-character limit.
	w := client.post("/boards/1/new", url.Values{"title": {"A message in any language"}, "body": {strings.Repeat("界", 20000)}})
	requireStatus(t, w, 303)
}

func TestMissingRecordsAreNamedByTheirRoute(t *testing.T) {
	t.Parallel()
	app, owner := newTestApp(t, false)
	signInTest(t, app, owner, true)
	for _, tc := range []struct {
		method, path, thing string
	}{
		{"GET", "/boards/999", "board"},
		{"GET", "/boards/999/new", "board"},
		{"GET", "/boards/999/settings", "board"},
		{"GET", "/boards/999/archive", "board"},
		{"GET", "/topics/999", "conversation"},
		{"POST", "/topics/999/replies", "conversation"},
		{"GET", "/posts/999/edit", "post"},
		{"GET", "/posts/999/remove", "post"},
		{"POST", "/invites/999/revoke", "invitation"},
		{"POST", "/invites/members/999/permission", "member"},
		{"GET", "/members/999/suspend", "member"},
		{"POST", "/members/999/reset", "member"},
		{"GET", "/groups/999", "group"},
		{"GET", "/groups/999/delete", "group"},
	} {
		var w *httptest.ResponseRecorder
		if tc.method == "POST" {
			w = owner.post(tc.path, url.Values{"body": {"hello"}, "enabled": {"1"}})
		} else {
			w = owner.request(tc.method, tc.path, nil, nil)
		}
		if w.Code != http.StatusNotFound || !strings.Contains(w.Body.String(), "We could not find that "+tc.thing+".") {
			t.Errorf("%s %s: %d, want the missing %s named", tc.method, tc.path, w.Code, tc.thing)
		}
	}
}

// closeTest closes a test resource and reports a failure.
// writeFields writes form fields the way the templates order them: the CSRF
// token first, where the middleware looks for it, then the rest by name.
func writeFields(t testing.TB, w *multipart.Writer, fields url.Values) {
	t.Helper()
	keys := slices.Sorted(maps.Keys(fields))
	if i := slices.Index(keys, "csrf"); i > 0 {
		keys = append([]string{"csrf"}, slices.Delete(keys, i, i+1)...)
	}
	for _, key := range keys {
		for _, value := range fields[key] {
			if err := w.WriteField(key, value); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func closeTest(t testing.TB, c io.Closer) {
	t.Helper()
	if err := c.Close(); err != nil {
		t.Error(err)
	}
}

// writeResponse writes a fake server reply and reports a failed write.
func writeResponse(t testing.TB, w io.Writer, body string) {
	t.Helper()
	if _, err := io.WriteString(w, body); err != nil {
		t.Error(err)
	}
}

// writeJSON writes a fake server's JSON reply and reports a failure.
func writeJSON(t testing.TB, w io.Writer, value any) {
	t.Helper()
	if err := json.NewEncoder(w).Encode(value); err != nil {
		t.Error(err)
	}
}

// removeForm deletes a parsed upload's temporary files.
func removeForm(t testing.TB, form *multipart.Form) {
	t.Helper()
	if err := form.RemoveAll(); err != nil {
		t.Error(err)
	}
}

// testToken returns a fresh token in the format sessions, links and CSRF
// cookies use.
func testToken() string {
	secret, _ := token.New()
	return secret
}
