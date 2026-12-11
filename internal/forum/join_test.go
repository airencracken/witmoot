// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"testing/quick"
	"time"

	"github.com/airencracken/comfylib/displaytime"
	"github.com/airencracken/comfylib/join"
	"github.com/airencracken/comfylib/join/jointest"
	"github.com/airencracken/comfylib/token"
	"golang.org/x/crypto/bcrypt"
)

// quickHash is bcrypt at its lowest cost: the same format sign-in checks,
// fast enough for the contract's many accounts under the race detector.
func quickHash(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	return string(hash), err
}

var testDummyHash = func() string {
	hash, err := quickHash("an unguessable dummy password")
	if err != nil {
		panic(err)
	}
	return hash
}()

// plantPending makes a pending account straight through the Store.
func plantPending(t *testing.T, s *Store, name string) join.Request {
	t.Helper()
	hash, err := quickHash(jointest.Password)
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.JoinStore().Create(context.Background(), join.NewAccount{Username: name, PasswordHash: hash, Message: "Hello, it's " + name,
		Via: "form", Requested: time.Now().UTC().Truncate(time.Second), Nonce: join.NewNonce()}, join.MaxWaiting)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func isOwner(t *testing.T, db *sql.DB, id int64) bool {
	t.Helper()
	var owner bool
	if err := db.QueryRow("SELECT role = 'owner' FROM users WHERE id = ?", id).Scan(&owner); err != nil {
		t.Fatal(err)
	}
	return owner
}

// The users table keeps every promise comfylib join makes of a Store.
func TestJoinStoreContract(t *testing.T) {
	t.Parallel()
	stores := sync.Map{}
	jointest.CheckStore(t, jointest.StoreSetup{
		Open: func(t *testing.T) (join.Store, int64) {
			s := testStore(t)
			hash, err := quickHash(jointest.ExistingPassword)
			if err != nil {
				t.Fatal(err)
			}
			id, err := s.CreateUser(context.Background(), jointest.Existing, hash)
			if err != nil {
				t.Fatal(err)
			}
			js := s.JoinStore()
			stores.Store(js, s)
			return js, id
		},
		Hash: quickHash,
		Authenticate: func(t *testing.T, js join.Store, user, password string) (int64, error) {
			s, _ := stores.Load(js)
			u, _, err := s.(*Store).checkPassword(context.Background(), user, password, testDummyHash)
			return u.ID, err
		},
		Privileged: func(t *testing.T, js join.Store, id int64) bool {
			s, _ := stores.Load(js)
			return isOwner(t, s.(*Store).db, id)
		},
	})
}

// joinRoutesApp is a Private board that takes requests, with an owner, a
// member, a members-only conversation and a clock the test moves.
type joinRoutesApp struct {
	app          *App
	owner        int64
	mu           sync.Mutex
	offset       time.Duration
	memberSecret string
}

func newJoinRoutesApp(t *testing.T) *joinRoutesApp {
	t.Helper()
	app, _ := newTestApp(t, false)
	h := &joinRoutesApp{app: app, memberSecret: "Grandma's spare key is under the blue pot"}
	app.now = func() time.Time {
		h.mu.Lock()
		defer h.mu.Unlock()
		return time.Now().Add(h.offset)
	}
	ownerHash, err := HashPassword("owner password long")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := app.store.CreateOwner(ctx, "olive", ownerHash); err != nil {
		t.Fatal(err)
	}
	owner, _, err := app.store.Credentials(ctx, "olive")
	if err != nil {
		t.Fatal(err)
	}
	h.owner = owner.ID
	member := testMember(t, app.store, "marisol")
	if _, err := app.store.CreateTopic(ctx, 1, member, "Family plans", h.memberSecret, AudienceMembers); err != nil {
		t.Fatal(err)
	}
	return h
}

// signIn posts the real sign-in form as a new browser and returns the
// cookies the answer set.
func (h *joinRoutesApp) signIn(t *testing.T, username, password string) []*http.Cookie {
	t.Helper()
	c := &testClient{app: h.app, cookies: map[string]*http.Cookie{}}
	c.request("GET", "/login", nil, nil)
	w := c.post("/login", url.Values{"username": {username}, "password": {password}})
	var out []*http.Cookie
	for _, cookie := range w.Result().Cookies() {
		if cookie.Name != h.app.cookieName("csrf") {
			out = append(out, cookie)
		}
	}
	// The browser keeps its CSRF cookie too, so later forms work.
	for _, cookie := range c.cookies {
		if cookie.Name == h.app.cookieName("csrf") {
			out = append(out, cookie)
		}
	}
	return out
}

// The real handler keeps comfylib join's promises: the form's token, the
// waiting page on every member route, refused API keys, withdraw, approve,
// decline and expiry.
func TestJoinRoutesContract(t *testing.T) {
	t.Parallel()
	h := newJoinRoutesApp(t)
	ctx := context.Background()
	jointest.CheckRoutes(t, jointest.RoutesSetup{
		Handler: h.app, Requests: h.app.joinRequests, Pages: h.app.joinPages,
		Open: func(t *testing.T) {
			if err := h.app.store.saveInstanceSettings(ctx, ModePrivate, &Access{JoinRequests: true}, nil); err != nil {
				t.Fatal(err)
			}
			// The checks send more requests from one address than a visitor may.
			if err := h.app.store.SetJoinLimits(ctx, join.Limits{Waiting: 50, PerHour: 60}); err != nil {
				t.Fatal(err)
			}
		},
		SignIn: h.signIn,
		MemberRoutes: []string{"/recent", "/account", "/bookmarks", "/search?q=plans", "/archive", "/boards/1", "/topics/1",
			"/recent/mentions", "/recent/unread", "/invites", "/members", "/settings", "/account/profile", "/members/1"},
		APIRoutes: []jointest.Route{{Method: "GET", Path: "/api/v1/unread"}},
		APICredential: func(t *testing.T, id int64) func(*http.Request) {
			key := token.NewPrefixed(apiKeyScheme)
			if _, err := h.app.store.db.Exec("INSERT INTO api_keys(user_id,name,prefix,key_hash,scopes,created_at) VALUES(?,?,?,?,?,?)",
				id, "planted", key.Prefix, key.Hash, apiScopes.MustGrant("read").String(), time.Now().Unix()); err != nil {
				t.Fatal(err)
			}
			return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+key.Full) }
		},
		Owner:      h.owner,
		Privileged: func(t *testing.T, id int64) bool { return isOwner(t, h.app.store.db, id) },
		Advance: func(t *testing.T, d time.Duration) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.offset += d
		},
		Forbidden: []string{"marisol", h.memberSecret, "Family plans"},
	})
}

func TestAccessJoinModes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		access Access
		want   join.Mode
	}{
		{Access{Mode: ModePersonal}, join.ModeClosed},
		{Access{Mode: ModePersonal, JoinRequests: true, ApproveOpen: true}, join.ModeClosed},
		{Access{Mode: ModePrivate}, join.ModeInviteOnly},
		{Access{Mode: ModePrivate, ApproveOpen: true}, join.ModeInviteOnly},
		{Access{Mode: ModePrivate, JoinRequests: true}, join.ModeRequests},
		{Access{Mode: ModeOpen}, join.ModeOpen},
		{Access{Mode: ModeOpen, JoinRequests: true}, join.ModeOpen},
		{Access{Mode: ModeOpen, ApproveOpen: true}, join.ModeRequests},
	} {
		if got := tc.access.JoinMode(); got != tc.want {
			t.Errorf("%+v.JoinMode() = %s, want %s", tc.access, got, tc.want)
		}
		if got, want := tc.access.Approval(), tc.access.Mode == ModeOpen && tc.access.ApproveOpen; got != want {
			t.Errorf("%+v.Approval() = %v", tc.access, got)
		}
	}
}

// Whatever the switches say, Personal takes nobody, every other mode admits
// invitations, and only a switch in its own mode opens requests.
func TestAccessJoinModeProperties(t *testing.T) {
	t.Parallel()
	modes := []Mode{ModePersonal, ModePrivate, ModeOpen}
	check := func(m uint8, requests, approve bool) bool {
		a := Access{Mode: modes[int(m)%len(modes)], JoinRequests: requests, ApproveOpen: approve}
		jm := a.JoinMode()
		if jm.AdmitsInvitations() != (a.Mode != ModePersonal) {
			return false
		}
		wantRequests := a.Mode == ModePrivate && requests || a.Mode == ModeOpen && approve
		return a.AcceptsRequests() == wantRequests && jm.Valid()
	}
	if err := quick.Check(check, &quick.Config{MaxCount: 500}); err != nil {
		t.Fatal(err)
	}
}

// A pending account appears nowhere a member does and can do nothing a
// member can.
func TestPendingAccountsAreInvisibleAndPowerless(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := testStore(t)
	ownerHash, err := quickHash("owner password long")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateOwner(ctx, "olive", ownerHash); err != nil {
		t.Fatal(err)
	}
	owner, _, err := s.Credentials(ctx, "olive")
	if err != nil {
		t.Fatal(err)
	}
	member := testMember(t, s, "marisol")
	topic, err := s.CreateTopic(ctx, 1, owner.ID, "Members only plans", "Meet at the lake", AudienceMembers)
	if err != nil {
		t.Fatal(err)
	}
	countBefore, err := s.memberCount(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p := plantPending(t, s, "waiting1")
	// Give the pending account everything a member could have set, as a
	// restored or tampered database might.
	// Changing the address clears its confirmation, so confirm it after.
	if _, err := s.db.Exec(`UPDATE users SET email='w@example.test', digest_enabled=1 WHERE id=?`, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`UPDATE users SET confirmed_email='w@example.test' WHERE id=?`, p.ID); err != nil {
		t.Fatal(err)
	}

	t.Run("counts", func(t *testing.T) {
		if n, err := s.memberCount(ctx); err != nil || n != countBefore {
			t.Fatalf("member count = %d, %v; want %d", n, err, countBefore)
		}
		stats, err := s.Stats(ctx, &owner)
		if err != nil || stats.Members != countBefore {
			t.Fatalf("stats members = %d, %v; want %d", stats.Members, err, countBefore)
		}
		metrics, err := s.Metrics(ctx, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range metrics {
			if m.Label == "Members" && m.Value != int64(countBefore) {
				t.Fatalf("metrics members = %d, want %d", m.Value, countBefore)
			}
		}
	})
	t.Run("lists", func(t *testing.T) {
		members, err := s.Members(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range members {
			if m.ID == p.ID {
				t.Fatal("the members page lists a pending account")
			}
		}
		invite, err := s.InviteMembers(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range invite {
			if m.ID == p.ID {
				t.Fatal("the invitation page lists a pending account")
			}
		}
		board, err := s.BoardMembers(ctx, 1)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range board {
			if m.ID == p.ID {
				t.Fatal("board settings list a pending account")
			}
		}
		group, err := s.GroupMembers(ctx, 999)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range group {
			if m.ID == p.ID {
				t.Fatal("group settings list a pending account")
			}
		}
		archive, err := s.CommunityContributions(ctx, &owner)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range archive.Members {
			if m.ID == p.ID {
				t.Fatal("the community archive lists a pending account")
			}
		}
	})
	t.Run("digests", func(t *testing.T) {
		recipients, err := s.digestRecipients(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recipients {
			if r.ID == p.ID {
				t.Fatal("a pending account would get a digest")
			}
		}
		if claimed, err := s.claimDigest(ctx, p.ID, "2026-W50", time.Now()); err != nil || claimed {
			t.Fatalf("claimDigest = %v, %v; want false", claimed, err)
		}
		if err := s.setDigestSchedule(ctx, p.ID, digestSchedule{Enabled: true, Day: 1, Hour: 8}, time.Now()); err == nil {
			t.Fatal("a pending account saved a digest schedule")
		}
	})
	t.Run("mentions", func(t *testing.T) {
		// A public conversation on an Open site, which anybody may read, so
		// only the mention rule keeps the pending account out.
		if err := s.SetMode(ctx, ModeOpen); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if err := s.SetMode(ctx, ModePrivate); err != nil {
				t.Error(err)
			}
		}()
		public, err := s.CreateTopic(ctx, 1, owner.ID, "Open picnic", "Everyone welcome", AudiencePublic)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.Reply(ctx, public, owner.ID, "Hello @waiting1 and @marisol"); err != nil {
			t.Fatal(err)
		}
		var pending, ordinary int
		if err := s.db.QueryRow("SELECT (SELECT count(*) FROM mentions WHERE user_id=?), (SELECT count(*) FROM mentions WHERE user_id=?)", p.ID, member).Scan(&pending, &ordinary); err != nil {
			t.Fatal(err)
		}
		if pending != 0 || ordinary != 1 {
			t.Fatalf("mentions: pending %d, member %d; want 0 and 1", pending, ordinary)
		}
		if err := s.setMentionsEnabled(ctx, p.ID, false); err == nil {
			t.Fatal("a pending account changed its mention setting")
		}
	})
	t.Run("credentials", func(t *testing.T) {
		if _, err := s.UserByID(ctx, p.ID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("UserByID = %v, want no rows", err)
		}
		if err := s.NewSession(ctx, strings.Repeat("a", 64), p.ID, time.Now().Add(time.Hour)); err == nil {
			t.Fatal("NewSession made a session for a pending account")
		}
		if _, err := s.db.Exec("INSERT INTO sessions(token_hash,user_id,expires_at) VALUES(?,?,?)", strings.Repeat("b", 64), p.ID, time.Now().Add(time.Hour).Unix()); err != nil {
			t.Fatal(err)
		}
		if u, err := s.Session(ctx, strings.Repeat("b", 64)); err != nil || u != nil {
			t.Fatalf("a planted session = %+v, %v; want nobody", u, err)
		}
		if _, err := s.createAPIKey(ctx, p.ID, "dashboard", time.Now()); err == nil {
			t.Fatal("a pending account made an API key")
		}
		key := token.NewPrefixed(apiKeyScheme)
		if _, err := s.db.Exec("INSERT INTO api_keys(user_id,name,prefix,key_hash,scopes,created_at) VALUES(?,?,?,?,?,?)",
			p.ID, "planted", key.Prefix, key.Hash, apiScopes.MustGrant("read").String(), time.Now().Unix()); err != nil {
			t.Fatal(err)
		}
		if _, _, err := s.apiKeyUser(ctx, key.Full, time.Now()); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("a planted API key = %v, want refused", err)
		}
		if err := s.CreateAuthToken(ctx, p.ID, TokenPasswordReset, strings.Repeat("c", 64), time.Now().Add(time.Hour)); err == nil {
			t.Fatal("a reset link was made for a pending account")
		}
		if _, err := s.db.Exec("INSERT INTO auth_tokens(token_hash,user_id,purpose,created_at,expires_at) VALUES(?,?,?,?,?)",
			strings.Repeat("d", 64), p.ID, string(TokenPasswordReset), time.Now().Unix(), time.Now().Add(time.Hour).Unix()); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AuthTokenValid(ctx, strings.Repeat("d", 64), TokenPasswordReset, time.Now()); !errors.Is(err, errAuthToken) {
			t.Fatalf("a planted reset link checks as %v", err)
		}
		if _, err := s.ResetPassword(ctx, strings.Repeat("d", 64), "new-hash", time.Now()); !errors.Is(err, errAuthToken) {
			t.Fatalf("a planted reset link redeemed: %v", err)
		}
		app := &App{store: s}
		if _, err := app.wishAccount(ctx, "waiting1"); err == nil {
			t.Fatal("a pending account opened the SSH reader")
		}
	})
	t.Run("reading", func(t *testing.T) {
		reader := &User{ID: p.ID, Role: "member"}
		topics, _, err := s.Topics(ctx, 0, "", 20, 0, reader)
		if err != nil {
			t.Fatal(err)
		}
		if len(topics) != 0 {
			t.Fatalf("a pending reader sees %d members-only conversations", len(topics))
		}
		if _, err := s.Topic(ctx, topic, reader); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("a pending reader opened a members-only conversation: %v", err)
		}
		if _, err := s.Topic(ctx, topic, &User{ID: member, Role: "member"}); err != nil {
			t.Fatalf("a member cannot open the members-only conversation: %v", err)
		}
	})
	t.Run("acting", func(t *testing.T) {
		if _, err := canWrite(ctx, s.db, p.ID); err == nil {
			t.Fatal("a pending account may write, vote or answer events")
		}
		if _, _, err := s.Reply(ctx, topic, p.ID, "Let me in"); err == nil {
			t.Fatal("a pending account replied")
		}
		if err := s.votePoll(ctx, topic, p.ID, []int{1}); err == nil {
			t.Fatal("a pending account voted")
		}
		if err := s.respondToEvent(ctx, topic, p.ID, "yes", 0); err == nil {
			t.Fatal("a pending account answered an event")
		}
		if _, err := s.CreateInvitation(ctx, p.ID, strings.Repeat("e", 64), "abcd", InvitationOptions{}); err == nil {
			t.Fatal("a pending account made an invitation")
		}
		if err := s.SaveAvatar(ctx, p.ID, pngAvatarFixture(t, 64, 64)); err == nil {
			t.Fatal("a pending account saved an avatar")
		}
		if _, err := s.MemberProfile(ctx, p.ID); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("a pending account has a profile page: %v", err)
		}
		if err := s.SetTimezone(ctx, p.ID, "Europe/Paris"); err == nil {
			t.Fatal("a pending account saved a time zone")
		}
	})
	t.Run("owners cannot act on it as a member", func(t *testing.T) {
		if err := s.ChangeMember(ctx, owner.ID, p.ID, 0, "suspend", "waiting1"); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("suspending a pending account = %v, want no rows", err)
		}
		if err := s.SetInvitePermission(ctx, p.ID, true); err == nil {
			t.Fatal("a pending account was allowed to invite")
		}
		if _, err := s.SaveGroup(ctx, owner.ID, Group{Name: "Cousins"}, []int64{p.ID}); !errors.Is(err, errGroupMembers) {
			t.Fatalf("adding a pending account to a group = %v", err)
		}
		b, err := s.Board(ctx, 1, &owner)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := s.SaveBoard(ctx, owner.ID, b, map[int64]string{p.ID: "write"}, nil); !errors.Is(err, errBoardAccess) {
			t.Fatalf("granting a pending account board access = %v", err)
		}
	})
	t.Run("usernames stay held", func(t *testing.T) {
		if err := s.SetMode(ctx, ModeOpen); err != nil {
			t.Fatal(err)
		}
		if _, err := s.Register(ctx, "WAITING1", "hash", ""); !errors.Is(err, errUsernameTaken) {
			t.Fatalf("registering a pending account's name = %v", err)
		}
		if _, err := s.CreateUser(ctx, "Waiting1", "hash"); !errors.Is(err, errUsernameTaken) {
			t.Fatalf("CreateUser with a pending account's name = %v, want taken", err)
		}
		if err := s.CreateOwner(ctx, "waiting1", "hash"); !errors.Is(err, errUsernameTaken) {
			t.Fatalf("CreateOwner with a pending account's name = %v, want taken", err)
		}
	})
}

// Approving keeps the record and makes an ordinary member; deleting the
// approver later leaves "an owner whose account is gone", and deleting the
// member clears the message.
func TestJoinRecordSurvivesApproverDeletion(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := testStore(t)
	for _, name := range []string{"olive", "oscar"} {
		hash, err := HashPassword("owner password long")
		if err != nil {
			t.Fatal(err)
		}
		if err := s.CreateOwner(ctx, name, hash); err != nil {
			t.Fatal(err)
		}
	}
	olive, oliveHash, err := s.Credentials(ctx, "olive")
	if err != nil {
		t.Fatal(err)
	}
	p := plantPending(t, s, "joiner1")
	js := s.JoinStore()
	if ok, err := js.Approve(ctx, p.Key(), olive.ID, time.Now(), time.Now().Add(-join.Lifetime)); err != nil || !ok {
		t.Fatalf("Approve = %v, %v", ok, err)
	}
	r, err := js.Lookup(ctx, p.ID)
	if err != nil || !r.JoinedByRequest() || r.Approver != olive.ID || r.Message != p.Message {
		t.Fatalf("record = %+v, %v", r, err)
	}
	members, err := s.Members(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range members {
		if m.ID == p.ID {
			found = true
			if html := string(joinRecord(m, m.joinApproverName, displaytime.New(""))); !strings.Contains(html, "Joined by request") || !strings.Contains(html, "olive") {
				t.Fatalf("record on the members page = %q", html)
			}
		} else if joinRecord(m, m.joinApproverName, displaytime.New("")) != "" {
			t.Fatalf("%s did not ask to join but shows a record", m.Username)
		}
	}
	if !found {
		t.Fatal("the approved member is not on the members page")
	}
	if err := s.DeleteAccount(ctx, olive.ID, "olive", oliveHash); err != nil {
		t.Fatal(err)
	}
	if r, err := js.Lookup(ctx, p.ID); err != nil || r.Approver != 0 || !r.JoinedByRequest() {
		t.Fatalf("after the approver left: %+v, %v", r, err)
	}
	_, memberHash, err := s.Credentials(ctx, "joiner1")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteAccount(ctx, p.ID, "joiner1", memberHash); err != nil {
		t.Fatal(err)
	}
	var message string
	if err := s.db.QueryRow("SELECT join_message FROM users WHERE id=?", p.ID).Scan(&message); err != nil || message != "" {
		t.Fatalf("a deleted member's join message = %q, %v", message, err)
	}
}

// A pending account's own password opens only the waiting page, and an
// expired one fails like a wrong password.
func TestPendingSignInGetsTheWaitingPage(t *testing.T) {
	t.Parallel()
	h := newJoinRoutesApp(t)
	ctx := context.Background()
	if err := h.app.store.saveInstanceSettings(ctx, ModePrivate, &Access{JoinRequests: true}, nil); err != nil {
		t.Fatal(err)
	}
	plantPending(t, h.app.store, "joiner1")
	c := &testClient{app: h.app, cookies: map[string]*http.Cookie{}}
	c.request("GET", "/login", nil, nil)
	w := c.post("/login", url.Values{"username": {"joiner1"}, "password": {jointest.Password}})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/ask/waiting" {
		t.Fatalf("pending sign-in = %d to %q", w.Code, w.Header().Get("Location"))
	}
	if _, ok := c.cookies[h.app.cookieName("session")]; ok {
		t.Fatal("a pending account got a session cookie")
	}
	w = c.post("/login", url.Values{"username": {"joiner1"}, "password": {"wrong password 12"}})
	if w.Code != http.StatusUnprocessableEntity || strings.Contains(w.Header().Get("Location"), "waiting") {
		t.Fatalf("a wrong password for a pending account = %d", w.Code)
	}
	h.offset = join.Lifetime
	fresh := &testClient{app: h.app, cookies: map[string]*http.Cookie{}}
	fresh.request("GET", "/login", nil, nil)
	w = fresh.post("/login", url.Values{"username": {"joiner1"}, "password": {jointest.Password}})
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "did not match") {
		t.Fatalf("an expired request's sign-in = %d %s", w.Code, w.Header().Get("Location"))
	}
}

// The background sweep deletes requests nobody answered in 30 days.
func TestBackgroundSweepExpiresRequests(t *testing.T) {
	t.Parallel()
	h := newJoinRoutesApp(t)
	p := plantPending(t, h.app.store, "joiner1")
	h.offset = join.Lifetime + time.Minute
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); h.app.RunBackground(ctx) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := h.app.store.JoinStore().Lookup(context.Background(), p.ID); errors.Is(err, join.ErrNotFound) {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatal("the background sweep kept an expired request")
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
}

// recordingResponse runs a request through the handler with the given
// cookies and returns the recorder.
func recordingResponse(app *App, method, path string, form url.Values, cookies []*http.Cookie) *httptest.ResponseRecorder {
	body := ""
	if form != nil {
		body = form.Encode()
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if form != nil {
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	app.ServeHTTP(w, r)
	return w
}
