// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/airencracken/comfylib/join"
	"github.com/airencracken/comfylib/join/jointest"
	"github.com/airencracken/comfylib/smtp"
	"github.com/airencracken/comfylib/token"
)

var joinCSRF = regexp.MustCompile(`name="` + join.CSRFField + `" value="([^"]+)"`)

// setAccess saves the mode and request options.
func setAccess(t *testing.T, app *App, a Access) {
	t.Helper()
	if err := app.store.saveInstanceSettings(context.Background(), a.Mode, &a, nil); err != nil {
		t.Fatal(err)
	}
}

func newBrowser(app *App) *testClient {
	return &testClient{app: app, cookies: map[string]*http.Cookie{}}
}

// ask fills in the request form as a new browser.
func ask(t *testing.T, app *App, values url.Values) (*testClient, *httptest.ResponseRecorder) {
	t.Helper()
	c := newBrowser(app)
	form := c.request("GET", "/ask", nil, nil)
	m := joinCSRF.FindStringSubmatch(form.Body.String())
	if m == nil {
		t.Fatalf("GET /ask = %d without the form:\n%s", form.Code, form.Body.String())
	}
	values.Set(join.CSRFField, m[1])
	return c, c.request("POST", "/ask", values, nil)
}

func askAs(t *testing.T, app *App, name, message string) (*testClient, *httptest.ResponseRecorder) {
	t.Helper()
	return ask(t, app, url.Values{"username": {name}, "password": {jointest.Password}, "confirm": {jointest.Password}, "message": {message}})
}

func pendingID(t *testing.T, s *Store, name string) int64 {
	t.Helper()
	var id int64
	if err := s.db.QueryRow("SELECT id FROM users WHERE username = ? AND join_nonce IS NOT NULL", name).Scan(&id); err != nil {
		t.Fatalf("no pending account %s: %v", name, err)
	}
	return id
}

func TestSettingsSaveAndExplainTheRequestOptions(t *testing.T) {
	t.Parallel()
	app, owner := newTestApp(t, false)
	signInTest(t, app, owner, true)
	page := owner.request("GET", "/settings", nil, nil)
	requireStatus(t, page, 200)
	for _, text := range []string{`name="join_requests"`, `name="approve_open"`, "Private: let people ask to join", "Open: approve new accounts",
		"Personal never takes requests", "a valid invitation always makes an account at once", `name="waiting_limit"`, `name="hourly_limit"`} {
		if !strings.Contains(page.Body.String(), text) {
			t.Errorf("settings page lacks %q", text)
		}
	}
	ctx := context.Background()
	requireStatus(t, owner.post("/settings", url.Values{"mode": {"private"}, "site_name": {"Fam"}, "join_options": {"1"}, "join_requests": {"1"}}), 303)
	if a, err := app.store.Access(ctx); err != nil || !a.JoinRequests || a.ApproveOpen || !a.AcceptsRequests() {
		t.Fatalf("after turning requests on: %+v, %v", a, err)
	}
	// A form without the options leaves them alone.
	requireStatus(t, owner.post("/settings", url.Values{"mode": {"open"}}), 303)
	if a, err := app.store.Access(ctx); err != nil || !a.JoinRequests || a.Mode != ModeOpen || a.AcceptsRequests() {
		t.Fatalf("a mode-only form changed the options: %+v, %v", a, err)
	}
	requireStatus(t, owner.post("/settings", url.Values{"mode": {"open"}, "site_name": {"Fam"}, "join_options": {"1"}, "approve_open": {"1"}}), 303)
	if a, err := app.store.Access(ctx); err != nil || a.JoinRequests || !a.ApproveOpen || !a.Approval() {
		t.Fatalf("after turning approval on: %+v, %v", a, err)
	}
	if page := owner.request("GET", "/settings", nil, nil); !strings.Contains(page.Body.String(), `name="approve_open" value="1" checked`) {
		t.Fatal("the saved option is not shown checked")
	}
	// A rejected form shows what was submitted.
	w := owner.post("/settings", url.Values{"mode": {"open"}, "site_name": {"bad\nname"}, "join_options": {"1"}, "join_requests": {"1"}})
	requireStatus(t, w, 422)
	if !strings.Contains(w.Body.String(), `name="join_requests" value="1" checked`) {
		t.Fatal("a rejected form lost the submitted option")
	}
	if a, _ := app.store.Access(ctx); a.JoinRequests {
		t.Fatal("a rejected form saved the options")
	}
}

func TestOpenWithApprovalTurnsSignUpIntoRequests(t *testing.T) {
	t.Parallel()
	app, owner := newTestApp(t, false)
	ownerID := signInTest(t, app, owner, true)
	setAccess(t, app, Access{Mode: ModeOpen, ApproveOpen: true})
	ctx := context.Background()
	visitor := newBrowser(app)
	if w := visitor.request("GET", "/join", nil, nil); w.Code != 303 || w.Header().Get("Location") != "/ask" {
		t.Fatalf("GET /join with approval = %d to %q", w.Code, w.Header().Get("Location"))
	}
	if w := visitor.request("GET", "/login", nil, nil); !strings.Contains(w.Body.String(), `href="/ask"`) {
		t.Fatal("the sign-in page does not point to the request form")
	}
	w := visitor.post("/join", url.Values{"username": {"sneaky"}, "password": {"a long enough password"}})
	requireStatus(t, w, 422)
	if !strings.Contains(w.Body.String(), "wait for an owner") {
		t.Fatalf("POST /join without an invitation: %s", w.Body.String())
	}
	if _, _, err := app.store.Credentials(ctx, "sneaky"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatal("registration without an invitation made an account")
	}
	if _, err := app.store.Register(ctx, "sneaky", "hash", ""); !errors.Is(err, errApproval) {
		t.Fatalf("Register without an invitation = %v, want errApproval", err)
	}
	// An invitation skips approval.
	code, hash := token.New()
	if err := testInvite(app.store, ownerID, hash); err != nil {
		t.Fatal(err)
	}
	if w := visitor.request("GET", "/join?invite="+code, nil, nil); w.Code != 200 {
		t.Fatalf("GET /join with an invitation = %d", w.Code)
	}
	w = visitor.post("/join", url.Values{"username": {"invited1"}, "password": {"a long enough password"}, "invite": {code}})
	if w.Code != 303 || w.Header().Get("Location") != "/" {
		t.Fatalf("POST /join with an invitation = %d %s", w.Code, w.Body.String())
	}
	if u, _, err := app.store.Credentials(ctx, "invited1"); err != nil || u.AwaitingApproval {
		t.Fatalf("the invited account is %+v, %v; want an ordinary member", u, err)
	}
	if w := visitor.request("GET", "/account", nil, nil); w.Code != 200 {
		t.Fatalf("the invited member cannot open their account: %d", w.Code)
	}
	// Without an invitation, people ask.
	_, sent := askAs(t, app, "asker1", "Hi")
	if sent.Code != 303 || sent.Header().Get("Location") != "/ask/waiting" {
		t.Fatalf("POST /ask = %d", sent.Code)
	}
	pendingID(t, app.store, "asker1")
}

func TestModesThatTakeNoRequests(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		access Access
		join   int
	}{
		{"private", Access{Mode: ModePrivate, ApproveOpen: true}, 200},
		{"open", Access{Mode: ModeOpen, JoinRequests: true}, 200},
		{"personal", Access{Mode: ModePersonal, JoinRequests: true, ApproveOpen: true}, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			app, owner := newTestApp(t, false)
			ownerID := signInTest(t, app, owner, true)
			code, hash := token.New()
			if tc.access.Mode != ModePersonal {
				if err := testInvite(app.store, ownerID, hash); err != nil {
					t.Fatal(err)
				}
			}
			setAccess(t, app, tc.access)
			visitor := newBrowser(app)
			w := visitor.request("GET", "/ask", nil, nil)
			if w.Code != 404 || !strings.Contains(w.Body.String(), "not taking requests") {
				t.Fatalf("GET /ask = %d", w.Code)
			}
			if strings.Contains(w.Body.String(), `name="username"`) {
				t.Fatal("a closed request page shows the form")
			}
			if w := visitor.request("GET", "/join?invite="+code, nil, nil); w.Code != tc.join {
				t.Fatalf("GET /join with an invitation = %d, want %d", w.Code, tc.join)
			}
			if tc.access.Mode == ModePersonal {
				w := visitor.post("/join", url.Values{"username": {"invited1"}, "password": {"a long enough password"}, "invite": {code}})
				requireStatus(t, w, 403)
				return
			}
			w = visitor.post("/join", url.Values{"username": {"invited1"}, "password": {"a long enough password"}, "invite": {code}})
			if w.Code != 303 {
				t.Fatalf("an invitation in %s = %d %s", tc.name, w.Code, w.Body.String())
			}
		})
	}
}

func TestOwnerQueueBadgeAndDecisions(t *testing.T) {
	t.Parallel()
	app, owner := newTestApp(t, false)
	signInTest(t, app, owner, true)
	setAccess(t, app, Access{Mode: ModePrivate, JoinRequests: true})
	if err := app.store.SetJoinLimits(context.Background(), join.Limits{Waiting: 50, PerHour: 60}); err != nil {
		t.Fatal(err)
	}
	member := newBrowser(app)
	memberHash, _ := HashPassword("member password long")
	memberID, err := app.store.CreateUser(context.Background(), "marisol", memberHash)
	if err != nil {
		t.Fatal(err)
	}
	member.request("GET", "/login", nil, nil)
	requireStatus(t, member.post("/login", url.Values{"username": {"marisol"}, "password": {"member password long"}}), 303)

	askAs(t, app, "joiner1", "I'm Sam's cousin <script>alert(1)</script>")
	waiter, _ := askAs(t, app, "joiner2", "Hello")
	page := owner.request("GET", "/members", nil, nil)
	requireStatus(t, page, 200)
	body := page.Body.String()
	for _, text := range []string{"Requests to join", "joiner1", "joiner2", "&lt;script&gt;", "2 requests to join", `action="/members/requests"`} {
		if !strings.Contains(body, text) {
			t.Errorf("members page lacks %q", text)
		}
	}
	if strings.Contains(body, "<script>alert") {
		t.Fatal("a requester's message is not escaped")
	}
	if home := owner.request("GET", "/", nil, nil); !strings.Contains(home.Body.String(), "2 requests to join") {
		t.Fatal("the owner's badge is not on every page")
	}
	if home := member.request("GET", "/", nil, nil); strings.Contains(home.Body.String(), "requests to join") {
		t.Fatal("a member sees the owners' badge")
	}
	requireStatus(t, member.request("GET", "/members", nil, nil), 403)
	requests, err := app.joinRequests.List(context.Background())
	if err != nil || len(requests) != 2 {
		t.Fatalf("List = %v, %v", requests, err)
	}
	first, second := requests[0], requests[1]
	decide := func(c *testClient, r join.Request, action string) *httptest.ResponseRecorder {
		return c.post("/members/requests", url.Values{"request": {join.RequestField(r.Key())}, "decision": {action}})
	}
	// A member cannot decide, and nobody can without the form's token.
	requireStatus(t, decide(member, first, "approve"), 403)
	noToken := owner.request("POST", "/members/requests", url.Values{"request": {join.RequestField(first.Key())}, "decision": {"approve"}}, nil)
	requireStatus(t, noToken, 403)
	if r, _ := app.joinRequests.Lookup(context.Background(), first.ID); r.State != join.Pending {
		t.Fatal("a refused decision changed the request")
	}
	// A spoofed key naming an ordinary member, or a malformed one, changes nothing.
	for _, field := range []string{fmt.Sprintf("%d.%s", memberID, join.NewNonce()), fmt.Sprintf("%d.%s", first.ID, join.NewNonce()), "1", "x.y", ""} {
		w := owner.post("/members/requests", url.Values{"request": {field}, "decision": {"decline"}})
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "no longer waiting") {
			t.Fatalf("decision on %q = %d", field, w.Code)
		}
	}
	if _, err := app.store.UserByID(context.Background(), memberID); err != nil {
		t.Fatal("a spoofed decline removed an ordinary member")
	}
	w := decide(owner, first, "approve")
	if w.Code != 303 || !strings.Contains(w.Header().Get("Location"), "join-approved") {
		t.Fatalf("approve = %d %q", w.Code, w.Header().Get("Location"))
	}
	if after := owner.request("GET", w.Header().Get("Location"), nil, nil); !strings.Contains(after.Body.String(), "approved") || !strings.Contains(after.Body.String(), "Joined by request") {
		t.Fatal("the members page does not confirm the approval and show the record")
	}
	// Replays change nothing.
	for _, action := range []string{"approve", "decline"} {
		requireStatus(t, decide(owner, first, action), http.StatusConflict)
	}
	approved := newBrowser(app)
	approved.request("GET", "/login", nil, nil)
	if w := approved.post("/login", url.Values{"username": {"joiner1"}, "password": {jointest.Password}}); w.Code != 303 || w.Header().Get("Location") != "/" {
		t.Fatalf("the approved member's sign-in = %d to %q", w.Code, w.Header().Get("Location"))
	}
	if w := approved.request("GET", "/topics/1", nil, nil); w.Code == 303 {
		t.Fatal("the approved member is still sent away")
	}
	if u, _, _ := app.store.Credentials(context.Background(), "joiner1"); u.Role != "member" || u.CanInvite {
		t.Fatalf("the approved account is %+v, want a plain member", u)
	}
	w = decide(owner, second, "decline")
	if w.Code != 303 || !strings.Contains(w.Header().Get("Location"), "join-declined") {
		t.Fatalf("decline = %d", w.Code)
	}
	if _, err := app.joinRequests.Lookup(context.Background(), second.ID); !errors.Is(err, join.ErrNotFound) {
		t.Fatal("a declined request was kept")
	}
	if page := waiter.request("GET", "/ask/waiting", nil, nil); strings.Contains(page.Body.String(), "waiting for an owner") {
		t.Fatal("the declined requester still sees the waiting page")
	}
	if home := owner.request("GET", "/", nil, nil); strings.Contains(home.Body.String(), "requests to join") {
		t.Fatal("the badge stays after every request is answered")
	}
}

func TestJoinLimitsFormSavesWithinBounds(t *testing.T) {
	t.Parallel()
	app, owner := newTestApp(t, false)
	signInTest(t, app, owner, true)
	ctx := context.Background()
	page := owner.request("GET", "/settings", nil, nil)
	if !strings.Contains(page.Body.String(), `name="waiting_limit" type="number" inputmode="numeric" required min="1" max="1000" value="50"`) ||
		!strings.Contains(page.Body.String(), `value="5"`) {
		t.Fatal("the limits form does not show the defaults")
	}
	w := owner.post("/settings/join-limits", url.Values{"waiting_limit": {"7"}, "hourly_limit": {"3"}})
	if w.Code != 303 || !strings.Contains(w.Header().Get("Location"), "saved=limits") {
		t.Fatalf("saving limits = %d", w.Code)
	}
	if l, err := app.store.joinLimits(ctx); err != nil || l != (join.Limits{Waiting: 7, PerHour: 3}) {
		t.Fatalf("limits = %+v, %v", l, err)
	}
	if page := owner.request("GET", "/settings?saved=limits", nil, nil); !strings.Contains(page.Body.String(), "The limits are saved") {
		t.Fatal("no notice after saving limits")
	}
	for _, values := range []url.Values{
		{"waiting_limit": {"0"}, "hourly_limit": {"3"}},
		{"waiting_limit": {"1001"}, "hourly_limit": {"3"}},
		{"waiting_limit": {"7"}, "hourly_limit": {"61"}},
		{"waiting_limit": {"7"}, "hourly_limit": {"0"}},
		{"waiting_limit": {"-1"}, "hourly_limit": {"3"}},
		{"waiting_limit": {"abc"}, "hourly_limit": {"3"}},
		{"waiting_limit": {"1e3"}, "hourly_limit": {"3"}},
		{"waiting_limit": {"7", "8"}, "hourly_limit": {"3"}},
		{"waiting_limit": {"７"}, "hourly_limit": {"3"}},
	} {
		w := owner.post("/settings/join-limits", values)
		if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "Choose 1 to 1000") {
			t.Errorf("limits %v = %d", values, w.Code)
		}
	}
	if l, _ := app.store.joinLimits(ctx); l != (join.Limits{Waiting: 7, PerHour: 3}) {
		t.Fatalf("a refused form changed the limits to %+v", l)
	}
	requireStatus(t, owner.request("POST", "/settings/join-limits", url.Values{"waiting_limit": {"9"}, "hourly_limit": {"9"}}, nil), 403)
	member := newBrowser(app)
	hash, _ := HashPassword("member password long")
	if _, err := app.store.CreateUser(ctx, "marisol", hash); err != nil {
		t.Fatal(err)
	}
	member.request("GET", "/login", nil, nil)
	member.post("/login", url.Values{"username": {"marisol"}, "password": {"member password long"}})
	requireStatus(t, member.post("/settings/join-limits", url.Values{"waiting_limit": {"9"}, "hourly_limit": {"9"}}), 403)
	if err := app.store.SetJoinLimits(ctx, join.Limits{Waiting: 0, PerHour: 5}); !errors.Is(err, join.ErrLimits) {
		t.Fatalf("SetJoinLimits outside the bounds = %v", err)
	}
}

func TestOwnersLimitsApplyToTheForm(t *testing.T) {
	t.Parallel()
	app, _ := newTestApp(t, false)
	setAccess(t, app, Access{Mode: ModePrivate, JoinRequests: true})
	ctx := context.Background()
	if err := app.store.SetJoinLimits(ctx, join.Limits{Waiting: 50, PerHour: 1}); err != nil {
		t.Fatal(err)
	}
	if _, w := askAs(t, app, "joiner1", ""); w.Code != 303 {
		t.Fatalf("first request = %d", w.Code)
	}
	if _, w := askAs(t, app, "joiner2", ""); w.Code != http.StatusTooManyRequests {
		t.Fatalf("second request in the hour = %d, want 429", w.Code)
	}
	// A visitor who opened the form before the queue filled is told it is paused.
	if err := app.store.SetJoinLimits(ctx, join.Limits{Waiting: 2, PerHour: 60}); err != nil {
		t.Fatal(err)
	}
	late := newBrowser(app)
	m := joinCSRF.FindStringSubmatch(late.request("GET", "/ask", nil, nil).Body.String())
	if m == nil {
		t.Fatal("no form under the cap")
	}
	if err := app.store.SetJoinLimits(ctx, join.Limits{Waiting: 1, PerHour: 60}); err != nil {
		t.Fatal(err)
	}
	if page := newBrowser(app).request("GET", "/ask", nil, nil); !strings.Contains(page.Body.String(), "paused") || strings.Contains(page.Body.String(), `name="username"`) {
		t.Fatal("a full queue does not say requests are paused")
	}
	w := late.request("POST", "/ask", url.Values{join.CSRFField: {m[1]}, "username": {"joiner3"}, "password": {jointest.Password}, "confirm": {jointest.Password}}, nil)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "paused") {
		t.Fatalf("a request at the cap = %d", w.Code)
	}
}

// Concurrent requests never pass the owner's cap.
func TestConcurrentRequestsRespectTheCap(t *testing.T) {
	t.Parallel()
	app, _ := newTestApp(t, false)
	setAccess(t, app, Access{Mode: ModePrivate, JoinRequests: true})
	ctx := context.Background()
	if err := app.store.SetJoinLimits(ctx, join.Limits{Waiting: 50, PerHour: 60}); err != nil {
		t.Fatal(err)
	}
	type prepared struct {
		c      *testClient
		values url.Values
	}
	var forms []prepared
	for i := range 20 {
		c := newBrowser(app)
		page := c.request("GET", "/ask", nil, nil)
		m := joinCSRF.FindStringSubmatch(page.Body.String())
		if m == nil {
			t.Fatal("no form")
		}
		forms = append(forms, prepared{c, url.Values{join.CSRFField: {m[1]}, "username": {fmt.Sprintf("racer%d", i)}, "password": {jointest.Password}, "confirm": {jointest.Password}}})
	}
	if err := app.store.SetJoinLimits(ctx, join.Limits{Waiting: 5, PerHour: 60}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	codes := make([]int, len(forms))
	for i, f := range forms {
		wg.Go(func() { codes[i] = f.c.request("POST", "/ask", f.values, nil).Code })
	}
	wg.Wait()
	made, paused := 0, 0
	for _, code := range codes {
		switch code {
		case 303:
			made++
		case http.StatusServiceUnavailable:
			paused++
		default:
			t.Errorf("unexpected status %d", code)
		}
	}
	if n, err := app.joinRequests.Count(ctx); made != 5 || paused != 15 || err != nil || n != 5 {
		t.Fatalf("made %d, paused %d, count %d, %v; want 5, 15, 5", made, paused, n, err)
	}
}

func TestOwnersAreEmailedOncePerRequest(t *testing.T) {
	t.Parallel()
	app, _ := newTestApp(t, false)
	setAccess(t, app, Access{Mode: ModePrivate, JoinRequests: true})
	ctx := context.Background()
	mailer := &digestMailer{}
	app.mailer, app.config.BaseURL = mailer, "https://witmoot.example"
	for _, owner := range []struct{ name, email, confirmed string }{
		{"olive", "olive@example.test", "olive@example.test"},
		{"oscar", "oscar@example.test", ""},
	} {
		if err := app.store.CreateOwner(ctx, owner.name, "hash"); err != nil {
			t.Fatal(err)
		}
		// Changing the address clears its confirmation, so confirm after.
		if _, err := app.store.db.Exec("UPDATE users SET email=? WHERE username=?", owner.email, owner.name); err != nil {
			t.Fatal(err)
		}
		if _, err := app.store.db.Exec("UPDATE users SET confirmed_email=? WHERE username=?", owner.confirmed, owner.name); err != nil {
			t.Fatal(err)
		}
	}
	if _, w := askAs(t, app, "joiner1", "Line one\nLine two"); w.Code != 303 {
		t.Fatalf("request = %d", w.Code)
	}
	sent := mailer.messages()
	if len(sent) != 1 || sent[0].To != "olive@example.test" {
		t.Fatalf("sent %+v, want one email to the confirmed owner", sent)
	}
	body := sent[0].Body
	for _, text := range []string{"joiner1 asked to join", "> Line one", "> Line two", "https://witmoot.example/members#requests", "does not approve anybody"} {
		if !strings.Contains(body, text) {
			t.Errorf("email lacks %q:\n%s", text, body)
		}
	}
	if !strings.Contains(sent[0].Subject, "joiner1") {
		t.Errorf("subject %q", sent[0].Subject)
	}
	mailer.failing = true
	if _, w := askAs(t, app, "joiner2", ""); w.Code != 303 {
		t.Fatalf("a mail failure refused the request: %d", w.Code)
	}
	mailer.failing = false
	app.config.BaseURL = ""
	askAs(t, app, "joiner3", "")
	app.config.BaseURL, app.mailer = "https://witmoot.example", smtp.Disabled{}
	askAs(t, app, "joiner4", "")
	if got := len(mailer.messages()); got != 1 {
		t.Fatalf("%d emails, want only the first", got)
	}
}

func TestRequestFormRefusesAdversarialInput(t *testing.T) {
	t.Parallel()
	app, _ := newTestApp(t, false)
	setAccess(t, app, Access{Mode: ModePrivate, JoinRequests: true})
	ctx := context.Background()
	if err := app.store.SetJoinLimits(ctx, join.Limits{Waiting: 1000, PerHour: 60}); err != nil {
		t.Fatal(err)
	}
	testMember(t, app.store, "marisol")
	plantPending(t, app.store, "waiting1")
	pw := jointest.Password
	for _, tc := range []struct {
		name   string
		values url.Values
		status int
		text   string
	}{
		{"too long", url.Values{"username": {strings.Repeat("a", 65)}, "password": {pw}, "confirm": {pw}}, 400, "without spaces or invisible"},
		{"25 characters", url.Values{"username": {strings.Repeat("a", 25)}, "password": {pw}, "confirm": {pw}}, 400, usernameProblem},
		{"short", url.Values{"username": {"ab"}, "password": {pw}, "confirm": {pw}}, 400, usernameProblem},
		{"space", url.Values{"username": {"bad name"}, "password": {pw}, "confirm": {pw}}, 400, "without spaces or invisible"},
		{"bidi", url.Values{"username": {"\u202eevil"}, "password": {pw}, "confirm": {pw}}, 400, "without spaces or invisible"},
		{"zero width", url.Values{"username": {"ev\u200bil"}, "password": {pw}, "confirm": {pw}}, 400, "without spaces or invisible"},
		{"unicode letters", url.Values{"username": {"名前名前"}, "password": {pw}, "confirm": {pw}}, 400, usernameProblem},
		{"invalid utf-8 name", url.Values{"username": {"ab\xffcd"}, "password": {pw}, "confirm": {pw}}, 400, "without spaces or invisible"},
		{"long message", url.Values{"username": {"joiner1"}, "password": {pw}, "confirm": {pw}, "message": {strings.Repeat("é", 501)}}, 400, "500 characters"},
		{"invalid utf-8 message", url.Values{"username": {"joiner1"}, "password": {pw}, "confirm": {pw}, "message": {"hi\xff"}}, 400, "500 characters"},
		{"short password", url.Values{"username": {"joiner1"}, "password": {"short"}, "confirm": {"short"}}, 400, "12"},
		{"mismatch", url.Values{"username": {"joiner1"}, "password": {pw}, "confirm": {pw + "x"}}, 400, "do not match"},
		{"member's name", url.Values{"username": {"Marisol"}, "password": {pw}, "confirm": {pw}}, 409, "that username is already in use"},
		{"pending name", url.Values{"username": {"WAITING1"}, "password": {pw}, "confirm": {pw}}, 409, "that username is already in use"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, w := ask(t, app, tc.values)
			if w.Code != tc.status || !strings.Contains(w.Body.String(), tc.text) {
				t.Fatalf("%d, want %d with %q:\n%s", w.Code, tc.status, tc.text, w.Body.String())
			}
		})
	}
	if n, err := app.joinRequests.Count(ctx); err != nil || n != 1 {
		t.Fatalf("refused forms made requests: %d, %v", n, err)
	}
	t.Run("oversized body", func(t *testing.T) {
		_, w := ask(t, app, url.Values{"username": {"joiner1"}, "password": {pw}, "confirm": {pw}, "message": {strings.Repeat("x", 20<<10)}})
		requireStatus(t, w, http.StatusRequestEntityTooLarge)
	})
	t.Run("bidi controls are removed from messages", func(t *testing.T) {
		_, w := askAs(t, app, "joiner9", "hello \u202eworld\u2066!")
		requireStatus(t, w, 303)
		var message string
		if err := app.store.db.QueryRow("SELECT join_message FROM users WHERE username='joiner9'").Scan(&message); err != nil || message != "hello world!" {
			t.Fatalf("stored message %q, %v", message, err)
		}
	})
	t.Run("registration sees a pending name as taken", func(t *testing.T) {
		setAccess(t, app, Access{Mode: ModeOpen})
		c := newBrowser(app)
		c.request("GET", "/join", nil, nil)
		w := c.post("/join", url.Values{"username": {"waiting1"}, "password": {"a long enough password"}})
		if w.Code != 422 || !strings.Contains(w.Body.String(), "that username is already in use") {
			t.Fatalf("registering a pending name = %d", w.Code)
		}
	})
}

// muxRoutes reads the routes Witmoot registers itself, with sample values
// for their wildcards.
func muxRoutes(t *testing.T) [][2]string {
	t.Helper()
	var routes [][2]string
	pattern := regexp.MustCompile(`mux\.Handle(?:Func)?\("(GET|POST) (/[^"]*)",`)
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range pattern.FindAllStringSubmatch(string(data), -1) {
			path := strings.NewReplacer("{$}", "", "{id}", "1", "{token}", strings.Repeat("a", 64), "{name}", "mascot").Replace(m[2])
			routes = append(routes, [2]string{m[1], path})
		}
	}
	for _, action := range []string{"archive", "restore", "delete"} {
		routes = append(routes, [2]string{"GET", "/boards/1/" + action}, [2]string{"POST", "/boards/1/" + action})
	}
	for _, action := range []string{"suspend", "restore"} {
		routes = append(routes, [2]string{"GET", "/members/1/" + action}, [2]string{"POST", "/members/1/" + action})
	}
	if len(routes) < 100 {
		t.Fatalf("found only %d routes", len(routes))
	}
	return routes
}

// publicRoutes answer anybody signed out, so a pending account sees them
// as a visitor does.
var publicRoutes = map[string]bool{
	"GET /static/": true, "GET /static/comfyware/": true, "GET /branding/mascot": true, "GET /healthz": true,
	"GET /about": true, "GET /login": true, "POST /login": true, "GET /join": true, "POST /join": true,
	"GET /reset/" + strings.Repeat("a", 64): true, "POST /reset/" + strings.Repeat("a", 64): true,
	"GET /digest/confirm/" + strings.Repeat("a", 64): true, "POST /digest/confirm/" + strings.Repeat("a", 64): true,
	"GET /digest/unsubscribe": true, "POST /digest/unsubscribe": true,
}

// A browser holding a pending account's ticket reaches the waiting page
// from every member route, by GET and by POST, and the API refuses it.
func TestPendingAccountOnEveryMemberRoute(t *testing.T) {
	t.Parallel()
	h := newJoinRoutesApp(t)
	setAccess(t, h.app, Access{Mode: ModePrivate, JoinRequests: true})
	plantPending(t, h.app.store, "joiner1")
	cookies := h.signIn(t, "joiner1", jointest.Password)
	csrf := ""
	for _, c := range cookies {
		if c.Name == h.app.cookieName("csrf") {
			csrf = c.Value
		}
		if c.Name == h.app.cookieName("session") {
			t.Fatal("a pending account got a session")
		}
	}
	checked := 0
	for _, route := range muxRoutes(t) {
		key := route[0] + " " + route[1]
		if publicRoutes[key] || isJoinPath(route[1]) {
			continue
		}
		var form url.Values
		if route[0] == "POST" {
			form = url.Values{"csrf": {csrf}}
		}
		w := recordingResponse(h.app, route[0], route[1], form, cookies)
		if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/ask/waiting" {
			t.Errorf("%s = %d to %q, want the waiting page", key, w.Code, w.Header().Get("Location"))
		}
		if strings.Contains(w.Body.String(), h.memberSecret) || strings.Contains(w.Body.String(), "marisol") {
			t.Errorf("%s leaks member content", key)
		}
		checked++
	}
	if checked < 80 {
		t.Fatalf("checked only %d member routes", checked)
	}
	if w := recordingResponse(h.app, "GET", "/", nil, cookies); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/ask/waiting" {
		t.Fatalf("GET / = %d", w.Code)
	}
	if w := recordingResponse(h.app, "GET", "/api/v1/unread", nil, cookies); w.Code != http.StatusUnauthorized && w.Code != http.StatusForbidden {
		t.Fatalf("the API answered a pending browser %d", w.Code)
	}
	// Signed out, the same routes still send people to sign in.
	if w := recordingResponse(h.app, "GET", "/recent", nil, nil); w.Header().Get("Location") != "/login" {
		t.Fatalf("a signed-out visitor is sent to %q", w.Header().Get("Location"))
	}
}

// The new routes exist with the methods they document.
func TestJoinRoutesExist(t *testing.T) {
	t.Parallel()
	app, owner := newTestApp(t, false)
	signInTest(t, app, owner, true)
	setAccess(t, app, Access{Mode: ModePrivate, JoinRequests: true})
	visitor := newBrowser(app)
	for _, tc := range []struct {
		method, path string
		status       int
		location     string
	}{
		{"GET", "/ask", 200, ""},
		{"GET", "/ask/", 200, ""},
		{"HEAD", "/ask", 200, ""},
		{"GET", "/ask/waiting", 303, "/login"},
		{"POST", "/ask/withdraw", 303, "/login"},
		{"POST", "/ask/leave", 303, "/login"},
		{"GET", "/ask/withdraw", 405, ""},
		{"DELETE", "/ask", 405, ""},
		{"GET", "/ask/nothing", 404, ""},
	} {
		var form url.Values
		if tc.method == "POST" {
			form = url.Values{}
		}
		w := visitor.request(tc.method, tc.path, form, nil)
		if w.Code != tc.status || w.Header().Get("Location") != tc.location {
			t.Errorf("%s %s = %d to %q, want %d to %q", tc.method, tc.path, w.Code, w.Header().Get("Location"), tc.status, tc.location)
		}
	}
	if w := owner.post("/members/requests", url.Values{}); w.Code != http.StatusConflict {
		t.Errorf("POST /members/requests = %d", w.Code)
	}
	if w := owner.post("/settings/join-limits", url.Values{"waiting_limit": {"50"}, "hourly_limit": {"5"}}); w.Code != 303 {
		t.Errorf("POST /settings/join-limits = %d", w.Code)
	}
	if w := owner.request("GET", "/members/requests", nil, nil); w.Code == 200 {
		t.Errorf("GET /members/requests = %d, want no page", w.Code)
	}
}

// openSchemaStore builds a database at schema version, as an older release
// left it.
func openSchemaStore(t *testing.T, path string, version int) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range migrationFiles[:version] {
		migration, err := migrations.ReadFile("migrations/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(migration)); err != nil {
			t.Fatalf("%s: %v", file, err)
		}
	}
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestJoinMigrationUpgradesAndInstallsFresh(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "old.db")
	old := openSchemaStore(t, path, 34)
	if _, err := old.Exec(`INSERT INTO users(username,password_hash,role,created_at) VALUES('olive','h','owner',1),('marisol','h','member',2);
		UPDATE settings SET mode='open' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeLogged("store", s)
	var version, pending int
	if err := s.db.QueryRow("SELECT user_version, (SELECT count(*) FROM users WHERE join_nonce IS NOT NULL) FROM pragma_user_version").Scan(&version, &pending); err != nil || version != len(migrationFiles) || pending != 0 {
		t.Fatalf("upgraded to %d with %d pending, %v", version, pending, err)
	}
	access, err := s.Access(ctx)
	if err != nil || access != (Access{Mode: ModeOpen}) || access.JoinMode() != join.ModeOpen {
		t.Fatalf("upgraded access %+v, %v; want Open without approval", access, err)
	}
	if l, err := s.joinLimits(ctx); err != nil || l != join.DefaultLimits() {
		t.Fatalf("upgraded limits %+v, %v", l, err)
	}
	if secret, err := s.joinSecret(ctx); err != nil || len(secret) != 32 {
		t.Fatalf("upgraded secret %d bytes, %v", len(secret), err)
	}
	marisol, _, err := s.Credentials(ctx, "marisol")
	if err != nil || marisol.AwaitingApproval {
		t.Fatalf("an existing member is %+v, %v", marisol, err)
	}
	if r, err := s.JoinStore().Lookup(ctx, marisol.ID); err != nil || r.State != join.Member || r.JoinedByRequest() {
		t.Fatalf("an existing member looks up as %+v, %v", r, err)
	}
	if _, err := s.Register(ctx, "newbie", "hash", ""); err != nil {
		t.Fatalf("Open registration after the upgrade: %v", err)
	}
	// Two fresh installs get their own ticket secrets.
	var secrets []string
	for _, name := range []string{"a.db", "b.db"} {
		fresh, err := OpenStore(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		access, err := fresh.Access(ctx)
		if err != nil || access != (Access{Mode: ModePrivate}) {
			t.Fatalf("fresh access %+v, %v", access, err)
		}
		secret, err := fresh.joinSecret(ctx)
		if err != nil {
			t.Fatal(err)
		}
		secrets = append(secrets, string(secret))
		closeLogged("store", fresh)
	}
	if secrets[0] == secrets[1] {
		t.Fatal("two installs share a ticket secret")
	}
}

// The migration is all or nothing: one that fails part way leaves schema 34.
func TestJoinMigrationIsAtomic(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "old.db")
	old := openSchemaStore(t, path, 34)
	if _, err := old.Exec("ALTER TABLE users ADD COLUMN join_via TEXT"); err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err := OpenStore(path); err == nil {
		closeLogged("store", s)
		t.Fatal("a failing migration opened the store")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeLogged("database", db)
	var version, nonce, requests int
	if err := db.QueryRow(`SELECT user_version, (SELECT count(*) FROM pragma_table_info('users') WHERE name='join_nonce'),
		(SELECT count(*) FROM pragma_table_info('settings') WHERE name='join_requests') FROM pragma_user_version`).Scan(&version, &nonce, &requests); err != nil {
		t.Fatal(err)
	}
	if version != 34 || nonce != 0 || requests != 0 {
		t.Fatalf("after a failed migration: schema %d, join_nonce %d, join_requests %d", version, nonce, requests)
	}
}

// The schema refuses values the code never writes.
func TestJoinSchemaConstraints(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	member := testMember(t, s, "marisol")
	for _, statement := range []string{
		"UPDATE users SET join_nonce = 'XYZ' WHERE id = ?",
		"UPDATE users SET join_nonce = '" + strings.Repeat("A", 32) + "' WHERE id = ?",
		"UPDATE users SET join_nonce = '" + strings.Repeat("a", 31) + "' WHERE id = ?",
		"UPDATE users SET join_message = '" + strings.Repeat("m", 501) + "' WHERE id = ?",
		"UPDATE users SET join_approved_by = 99999 WHERE id = ?",
	} {
		if _, err := s.db.Exec(statement, member); err == nil {
			t.Errorf("accepted %s", statement)
		}
	}
	for _, statement := range []string{
		"UPDATE settings SET join_requests = 2", "UPDATE settings SET approve_open = -1",
		"UPDATE settings SET join_waiting_limit = 0", "UPDATE settings SET join_waiting_limit = 1001",
		"UPDATE settings SET join_hourly_limit = 0", "UPDATE settings SET join_hourly_limit = 61",
		"UPDATE settings SET join_secret = 'short'",
	} {
		if _, err := s.db.Exec(statement); err == nil {
			t.Errorf("accepted %s", statement)
		}
	}
	if _, err := s.db.Exec("UPDATE users SET join_nonce = ? WHERE id = ?", join.NewNonce(), member); err != nil {
		t.Fatalf("refused a well-formed nonce: %v", err)
	}
}

// Owners who will not be emailed about requests are told so on Settings and
// above the queue, and only while the site takes requests.
func TestOwnersAreToldWhenRequestEmailsWillNotReachThem(t *testing.T) {
	t.Parallel()
	app, owner := newTestApp(t, false)
	ownerID := signInTest(t, app, owner, true)
	confirm := func(confirmed bool) {
		t.Helper()
		if _, err := app.store.db.Exec("UPDATE users SET email='alex@example.test' WHERE id=?", ownerID); err != nil {
			t.Fatal(err)
		}
		value := ""
		if confirmed {
			value = "alex@example.test"
		}
		if _, err := app.store.db.Exec("UPDATE users SET confirmed_email=? WHERE id=?", value, ownerID); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name      string
		access    Access
		mail      bool
		baseURL   string
		confirmed bool
		want      string
	}{
		{"requests off", Access{Mode: ModePrivate}, true, "https://witmoot.example", false, ""},
		{"approval off in Open", Access{Mode: ModeOpen, JoinRequests: true}, false, "", false, ""},
		{"no mail", Access{Mode: ModePrivate, JoinRequests: true}, false, "https://witmoot.example", true, joinNoMail},
		{"no base URL", Access{Mode: ModeOpen, ApproveOpen: true}, true, "", true, joinNoMail},
		{"unconfirmed", Access{Mode: ModePrivate, JoinRequests: true}, true, "https://witmoot.example", false, joinUnconfirmed},
		{"confirmed", Access{Mode: ModeOpen, ApproveOpen: true}, true, "https://witmoot.example", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setAccess(t, app, tc.access)
			app.mailer, app.config.BaseURL = smtp.Sender(smtp.Disabled{}), tc.baseURL
			if tc.mail {
				app.mailer = &digestMailer{}
			}
			confirm(tc.confirmed)
			for _, path := range []string{"/settings", "/members"} {
				body := owner.request("GET", path, nil, nil).Body.String()
				for _, note := range []string{joinNoMail, joinUnconfirmed} {
					if shown := strings.Contains(body, note); shown != (note == tc.want) {
						t.Errorf("%s: note %q shown = %v", path, note, shown)
					}
				}
				if link := strings.Contains(body, `href="`+joinConfirmAnchor+`"`); link != (tc.want == joinUnconfirmed) {
					t.Errorf("%s: confirm link shown = %v", path, link)
				}
			}
		})
	}
}
