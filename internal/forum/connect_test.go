// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/airencracken/comfylib/connect"
	"github.com/airencracken/comfylib/connect/connecttest"
	"github.com/airencracken/comfylib/token"
	"github.com/airencracken/comfylib/totp"
	"github.com/airencracken/comfylib/twofactor"
)

const (
	connectPassword = "a long test password"
	connectOrigin   = "https://example.com"
)

// connectFlow starts a connection as Overlook would and returns the approval
// page's address on the app.
func connectFlow(t *testing.T, flows *connect.Flows) string {
	t.Helper()
	target, err := flows.Begin("me", "overlook", "witmoot", connectOrigin, connecttest.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimPrefix(target, connectOrigin)
}

var connectField = regexp.MustCompile(`<input type="hidden" name="([^"]+)" value="([^"]*)">`)

// allowConnect opens the approval page and presses Allow.
func allowConnect(t *testing.T, c *testClient, target, password string) *httptest.ResponseRecorder {
	t.Helper()
	page := c.request("GET", target, nil, nil)
	requireStatus(t, page, http.StatusOK)
	form := url.Values{"decision": {"allow"}, "current_password": {password}}
	for _, m := range connectField.FindAllStringSubmatch(page.Body.String(), -1) {
		form.Set(m[1], html.UnescapeString(m[2]))
	}
	return c.request("POST", connect.Path, form, map[string]string{"Origin": connectOrigin})
}

// approveConnect approves a connection as c and returns the way back.
func approveConnect(t *testing.T, c *testClient, flows *connect.Flows) (connect.Flow, string) {
	t.Helper()
	w := allowConnect(t, c, connectFlow(t, flows), connectPassword)
	requireStatus(t, w, http.StatusSeeOther)
	back, err := url.Parse(w.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	flow, code, err := flows.Return("me", back.Query())
	if err != nil {
		t.Fatal(err)
	}
	return flow, code
}

// inApp sends a client's requests straight to the app.
type inApp struct{ app *App }

func (t inApp) RoundTrip(r *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	r.RequestURI = r.URL.RequestURI()
	t.app.ServeHTTP(w, r)
	return w.Result(), nil
}

// connectServer is Overlook's server talking to the app.
func connectServer(app *App) connect.Client {
	return connect.Client{HTTP: &http.Client{Transport: inApp{app}}}
}

func TestConnectContract(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	client := withPassword(t, f)
	server := httptest.NewServer(f.app)
	t.Cleanup(server.Close)
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	address, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	name := f.app.cookieName("session")
	jar.SetCookies(address, []*http.Cookie{{Name: name, Value: client.cookies[name].Value, Path: "/"}})
	connecttest.Check(t, connecttest.App{
		ID: "witmoot", URL: server.URL, Member: &http.Client{Jar: jar},
		Username: "reader", Password: connectPassword,
		ReadPath: "/api/v1/unread", SignIn: "/login",
		ChangePassword: func(t *testing.T) {
			if err := f.app.store.SetPassword(t.Context(), f.reader.ID, "another-hash"); err != nil {
				t.Fatal(err)
			}
		},
	})
	if n := keyCount(t, f, f.reader); n != 0 {
		t.Fatalf("the contract left %d keys", n)
	}
}

// The app's own headers must not replace the provider's: the approval form
// needs the reader in form-action, and browsers hide Origin under no-referrer.
func TestConnectKeepsTheProvidersHeaders(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	w := withPassword(t, f).request("GET", connectFlow(t, &connect.Flows{}), nil, nil)
	requireStatus(t, w, http.StatusOK)
	policies := w.Header().Values("Content-Security-Policy")
	if len(policies) != 1 || !strings.Contains(policies[0], "form-action 'self' "+connecttest.Reader) {
		t.Errorf("policy %q", policies)
	}
	if got := w.Header().Values("Referrer-Policy"); len(got) != 1 || got[0] != "same-origin" {
		t.Errorf("referrer policy %q", got)
	}
}

// An account closed between approval and exchange gets no key.
func TestConnectMakesNoKeyForAClosedAccount(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]string{
		"suspended": "UPDATE users SET suspended=1 WHERE id=?",
		"pending":   "UPDATE users SET join_nonce='" + strings.Repeat("a", 32) + "', join_requested_at=1 WHERE id=?",
		"deleted":   "UPDATE users SET deleted=1,suspended=1,password_hash='',email='',can_invite=0 WHERE id=?",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := privateBoardFixture(t)
			reader := withPassword(t, f)
			flows := &connect.Flows{}
			flow, code := approveConnect(t, reader, flows)
			if _, err := f.app.store.db.Exec(change, f.reader.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := connectServer(f.app).Exchange(t.Context(), flow, code); err == nil || name != "deleted" && !errors.Is(err, connectClosed) {
				t.Errorf("exchange: %v", err)
			}
			if n := keyCount(t, f, f.reader); n != 0 {
				t.Errorf("%d keys were made", n)
			}
			// Nor can its session open the approval page.
			requireLocation(t, reader.request("GET", connectFlow(t, flows), nil, nil), "/login")
		})
	}
}

// Suspending a member ends an approval in progress, even once restored.
func TestConnectApprovalDoesNotOutliveASuspension(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	flow, code := approveConnect(t, withPassword(t, f), &connect.Flows{})
	for revision, action := range []string{"suspend", "restore"} {
		if err := f.app.store.ChangeMember(t.Context(), f.owner.ID, f.reader.ID, int64(revision), action, "reader"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := connectServer(f.app).Exchange(t.Context(), flow, code); err == nil || keyCount(t, f, f.reader) != 0 {
		t.Errorf("an approval from before a suspension made a key: %v", err)
	}
}

func TestConnectEndsOnlyTheWholeKey(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	key, other := apiKeyFor(t, f, f.reader), apiKeyFor(t, f, f.reader)
	prefix, _ := token.SplitPrefixed(apiKeyScheme, key)
	for _, wrong := range []string{
		apiKeyScheme + "_" + prefix + "_" + strings.Repeat("0", token.SecretLen),
		token.NewPrefixed(apiKeyScheme).Full, "not-a-key",
	} {
		if err := connectServer(f.app).End(t.Context(), connectOrigin, wrong); err != nil {
			t.Errorf("%q: %v", wrong, err)
		}
		if n := keyCount(t, f, f.reader); n != 2 {
			t.Fatalf("%q ended a key", wrong)
		}
	}
	for range 2 { // an ended key is already ended
		if err := connectServer(f.app).End(t.Context(), connectOrigin, key); err != nil {
			t.Errorf("end: %v", err)
		}
	}
	requireStatus(t, apiGet(t, f.app, "/api/v1/unread", key), http.StatusUnauthorized)
	requireStatus(t, apiGet(t, f.app, "/api/v1/unread", other), http.StatusOK)
}

func TestConnectBlocksWhoCannotUseAKey(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	reader := withPassword(t, f)
	blocked := func(reason string) {
		t.Helper()
		page := reader.request("GET", connectFlow(t, &connect.Flows{}), nil, nil).Body.String()
		if !strings.Contains(page, reason) || strings.Contains(page, `value="allow"`) {
			t.Errorf("page without %q:\n%s", reason, page)
		}
		w := allowConnect(t, reader, connectFlow(t, &connect.Flows{}), connectPassword)
		if w.Code != http.StatusForbidden || w.Header().Get("Location") != "" {
			t.Errorf("%q: approval went through: %d", reason, w.Code)
		}
	}
	for range apiKeyLimit {
		apiKeyFor(t, f, f.reader)
	}
	blocked("You have 20 API keys")
	if _, err := f.app.store.db.Exec("DELETE FROM api_keys"); err != nil {
		t.Fatal(err)
	}
	if err := f.app.store.SetMode(t.Context(), ModePersonal); err != nil {
		t.Fatal(err)
	}
	blocked(personalAPI)
	// An owner still can.
	page := sessionClient(t, f.app, f.owner).request("GET", connectFlow(t, &connect.Flows{}), nil, nil).Body.String()
	if !strings.Contains(page, `value="allow"`) || !strings.Contains(page, `name="current_password"`) {
		t.Errorf("an owner cannot approve in Personal mode:\n%s", page)
	}
}

// Guesses on the approval page and the account page count together.
func TestConnectSharesThePasswordLimit(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	reader := withPassword(t, f)
	target := connectFlow(t, &connect.Flows{})
	for i := range rateAttempts {
		if i%2 == 0 {
			requireStatus(t, reader.post("/account/keys", url.Values{"name": {"Guess"}, "current_password": {"wrong"}}), http.StatusForbidden)
		} else {
			requireStatus(t, allowConnect(t, reader, target, "wrong"), http.StatusUnprocessableEntity)
		}
	}
	if w := allowConnect(t, reader, target, connectPassword); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "Too many attempts") {
		t.Errorf("approval past the limit: %d", w.Code)
	}
	requireStatus(t, reader.post("/account/keys", url.Values{"name": {"Right"}, "current_password": {connectPassword}}), http.StatusTooManyRequests)
}

// connectVisitor is somebody sent from the approval page to sign in.
func connectVisitor(t *testing.T, app *App) (*testClient, string) {
	t.Helper()
	c := &testClient{app: app, cookies: map[string]*http.Cookie{}}
	target := connectFlow(t, &connect.Flows{})
	w := c.request("GET", target, nil, nil)
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
		t.Fatalf("signed out: %d to %q", w.Code, w.Header().Get("Location"))
	}
	c.request("GET", "/login", nil, nil)
	return c, target
}

func requireLocation(t *testing.T, w *httptest.ResponseRecorder, want string) {
	t.Helper()
	if got := w.Header().Get("Location"); w.Code != http.StatusSeeOther || got != want {
		t.Fatalf("%d to %q, want %q", w.Code, got, want)
	}
}

// requireReturn follows a finished sign-in home and on to the approval page.
func requireReturn(t *testing.T, c *testClient, signedIn *httptest.ResponseRecorder, target string) {
	t.Helper()
	requireLocation(t, signedIn, "/")
	// Forms are boosted, so htmx follows to home itself. It must leave for the
	// approval page with a real navigation, not swap it into this document.
	w := c.request("GET", "/", nil, map[string]string{"HX-Request": "true"})
	if w.Code != http.StatusOK || w.Header().Get("HX-Redirect") != target {
		t.Errorf("htmx: %d to %q", w.Code, w.Header().Get("HX-Redirect"))
	}
	requireLocation(t, c.request("GET", "/", nil, nil), target)
	requireStatus(t, c.request("GET", target, nil, nil), http.StatusOK)
	// Only once: home is home again.
	requireStatus(t, c.request("GET", "/", nil, nil), http.StatusOK)
}

func TestSignInReturnsToTheApprovalPage(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	withPassword(t, f)

	c, target := connectVisitor(t, f.app)
	requireStatus(t, c.request("GET", "/", nil, nil), http.StatusOK) // still signed out
	requireReturn(t, c, c.post("/login", url.Values{"username": {"reader"}, "password": {connectPassword}}), target)

	c, target = connectVisitor(t, f.app)
	requireReturn(t, c, c.post("/join", url.Values{"username": {"newcomer"}, "password": {connectPassword}}), target)

	c, target = connectVisitor(t, f.app)
	secret, digest := token.New()
	if _, err := f.app.store.db.Exec("INSERT INTO auth_tokens(token_hash,user_id,purpose,created_at,expires_at) VALUES(?,?,?,?,?)",
		digest, f.reader.ID, TokenPasswordReset, time.Now().Unix(), time.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	requireReturn(t, c, c.post("/reset/"+secret, url.Values{"password": {connectPassword}, "confirm_password": {connectPassword}}), target)

	// Community sign-in, whose callback redirects to what this returns.
	if got, err := f.app.sharedSignIn(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/auth/shared/callback", nil), f.reader.ID); err != nil || got != "/" {
		t.Errorf("community sign-in goes to %q, %v", got, err)
	}
}

func TestSecondFactorReturnsToTheApprovalPage(t *testing.T) {
	t.Setenv("WITMOOT_TOTP_KEY", strings.Repeat("ab", 32))
	f := privateBoardFixture(t)
	reader := withPassword(t, f)
	requireStatus(t, reader.post(twofactor.AccountPath, url.Values{"action": {"start"}, "password": {connectPassword}}), http.StatusSeeOther)
	setup := regexp.MustCompile(`id="authenticator-key">([^<]+)`).FindStringSubmatch(reader.request("GET", twofactor.AccountPath, nil, nil).Body.String())
	if setup == nil {
		t.Fatal("no setup key")
	}
	code, err := totp.Code(setup[1], time.Now())
	if err != nil {
		t.Fatal(err)
	}
	enabled := reader.post(twofactor.AccountPath, url.Values{"action": {"enable"}, "code": {code}})
	recovery := regexp.MustCompile(`<code>([A-Z2-9]{5}-[A-Z2-9]{5})</code>`).FindStringSubmatch(enabled.Body.String())
	if recovery == nil {
		t.Fatalf("not enabled: %d", enabled.Code)
	}
	c, target := connectVisitor(t, f.app)
	requireLocation(t, c.post("/login", url.Values{"username": {"reader"}, "password": {connectPassword}}), twofactor.LoginPath)
	requireReturn(t, c, c.post(twofactor.LoginPath, url.Values{"code": {recovery[1]}}), target)
}

// Leaving /connect to the provider's own form check opens nothing else.
func TestOnlyConnectSkipsTheFormToken(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	apiKeyFor(t, f, f.reader)
	reader := sessionClient(t, f.app, f.reader)
	var id int64
	if err := f.app.store.db.QueryRow("SELECT id FROM api_keys").Scan(&id); err != nil {
		t.Fatal(err)
	}
	revoke := fmt.Sprintf("/account/keys/%d/revoke", id)
	for _, path := range []string{revoke, "/connected", "/connect%2f.." + revoke, "/connect/.." + revoke, "/connect/%2e%2e" + revoke, "//connect/.." + revoke} {
		w := reader.request("POST", path, url.Values{}, nil)
		if path == revoke {
			requireStatus(t, w, http.StatusForbidden)
		}
		if n := keyCount(t, f, f.reader); n != 1 {
			t.Fatalf("%s revoked a key without a form token", path)
		}
	}
}

func TestAccountSaysOverlookNeedsNoKey(t *testing.T) {
	t.Parallel()
	f := privateBoardFixture(t)
	page := sessionClient(t, f.app, f.reader).request("GET", "/account", nil, nil).Body.String()
	if !strings.Contains(page, "press Connect in Overlook itself") {
		t.Error("the keys section does not mention connecting from Overlook")
	}
}

func TestConnectOnAHomeNetwork(t *testing.T) {
	t.Parallel()
	for mode, allowed := range map[connect.PlainHTTP]bool{connect.ThisMachine: false, connect.HomeNetwork: true} {
		f := privateBoardFixture(t)
		client := withPassword(t, f)
		config := f.app.config
		config.PlainHTTP = mode
		app, err := New(f.app.store, config)
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(app)
		t.Cleanup(server.Close)
		jar, err := cookiejar.New(nil)
		if err != nil {
			t.Fatal(err)
		}
		address, err := url.Parse(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		name := app.cookieName("session")
		jar.SetCookies(address, []*http.Cookie{{Name: name, Value: client.cookies[name].Value, Path: "/"}})
		connecttest.CheckHome(t, connecttest.App{ID: "witmoot", SignIn: "/login", URL: server.URL, Member: &http.Client{Jar: jar}}, allowed)
	}
}
