// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/airencracken/comfylib/token"
)

// unconfirmed turns the fixture reader's address back to unconfirmed.
func (f digestFixture) unconfirmed(t *testing.T) {
	t.Helper()
	if _, err := f.app.store.db.Exec("UPDATE users SET confirmed_email='' WHERE id=?", f.reader.ID); err != nil {
		t.Fatal(err)
	}
}

func confirmationPath(t *testing.T, body string) string {
	t.Helper()
	match := regexp.MustCompile(`https://forum\.example(/digest/confirm/[0-9a-f]{64})\n`).FindStringSubmatch(body)
	if match == nil {
		t.Fatalf("no confirmation link in:\n%s", body)
	}
	return match[1]
}

func (f digestFixture) confirmed(t *testing.T, user *User) bool {
	t.Helper()
	e, err := f.app.store.emailState(t.Context(), user.ID, f.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	return e.Confirmed
}

func TestUnconfirmedAddressesGetNoDigest(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	f.unconfirmed(t)
	if _, err := f.app.store.CreateTopic(t.Context(), 1, f.writer.ID, "News", "Hello", AudiencePublic); err != nil {
		t.Fatal(err)
	}
	if sent := f.send(t, f.slot.Add(time.Minute)); len(sent) != 0 {
		t.Fatal("a digest went to an unconfirmed address")
	}
	if recipients, err := f.app.store.digestRecipients(t.Context()); err != nil || len(recipients) != 0 {
		t.Fatalf("unconfirmed recipients: %+v %v", recipients, err)
	}
	// The claim refuses too, so no path can send for an unconfirmed address.
	if claimed, err := f.app.store.claimDigest(t.Context(), f.reader.ID, "2026-W01", f.clock.Now()); err != nil || claimed {
		t.Fatalf("claimed for an unconfirmed address: %v %v", claimed, err)
	}
}

func TestTurningOnTheDigestConfirmsTheAddressFirst(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	f.unconfirmed(t)
	if _, err := f.app.store.CreateTopic(t.Context(), 1, f.writer.ID, "Garden club", "Who is in?", AudiencePublic); err != nil {
		t.Fatal(err)
	}
	reader := sessionClient(t, f.app, f.reader)
	w := reader.post("/account/digest", url.Values{"digest": {"on"}, "day": {"1"}, "hour": {"8"}})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/account?saved=digest-confirm#account-digest" {
		t.Fatalf("turning on: %d %s", w.Code, w.Header().Get("Location"))
	}
	sent := f.mailer.messages()
	if len(sent) != 1 || sent[0].To != "reader@example.org" || sent[0].Subject != "Confirm your email for Our little board" {
		t.Fatalf("confirmation mail: %+v", sent)
	}
	// The mail goes to an address nobody has vouched for: no forum content.
	for _, leak := range []string{"reader", "writer", "Garden club", "Secret party plans", "Hidden planning room", "kitchen table"} {
		if strings.Contains(strings.ReplaceAll(sent[0].Body, "reader@example.org", ""), leak) {
			t.Errorf("the confirmation mail mentions %q:\n%s", leak, sent[0].Body)
		}
	}
	page := reader.request("GET", "/account", nil, nil).Body.String()
	if !strings.Contains(page, "We sent a confirmation link to <strong>reader@example.org</strong>") || !strings.Contains(page, "Send again") {
		t.Fatalf("pending state:\n%s", page)
	}
	if digests := f.send(t, f.slot.Add(time.Minute)); len(digests) != 0 {
		t.Fatal("a digest went out before confirmation")
	}
	path := confirmationPath(t, sent[0].Body)
	guest := sessionClient(t, f.app, nil)
	requireStatus(t, guest.request("GET", path, nil, nil), http.StatusOK)
	if f.confirmed(t, f.reader) {
		t.Fatal("opening the link confirmed without the button")
	}
	done := guest.post(path, nil)
	if done.Code != http.StatusOK || !strings.Contains(done.Body.String(), "Email confirmed") {
		t.Fatalf("confirming: %d %s", done.Code, done.Body.String())
	}
	if !f.confirmed(t, f.reader) {
		t.Fatal("the address is not confirmed")
	}
	// Single use.
	requireStatus(t, guest.post(path, nil), http.StatusNotFound)
	requireStatus(t, guest.request("GET", path, nil, nil), http.StatusNotFound)
	if _, err := f.app.store.db.Exec("UPDATE users SET digest_day=?1, digest_hour=?2 WHERE id=?3; UPDATE topics SET created_at=?4 WHERE title='Garden club'", isoWeekday(f.slot), f.slot.Hour(), f.reader.ID, f.slot.Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if digests := f.send(t, f.slot.AddDate(0, 0, 7).Add(time.Minute)); len(digests) != 1 {
		t.Fatalf("%d digests after confirmation", len(digests))
	}
	// A confirmed address is not asked again.
	before := len(f.mailer.messages())
	requireStatus(t, reader.post("/account/digest", url.Values{"digest": {"on"}, "day": {"2"}, "hour": {"9"}}), http.StatusSeeOther)
	if len(f.mailer.messages()) != before {
		t.Fatal("a confirmed address was sent another confirmation")
	}
}

func TestConfirmationLinksExpireAndBindToTheAddress(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	f.unconfirmed(t)
	s, ctx := f.app.store, t.Context()
	issue := func() string {
		t.Helper()
		code, _, err := s.issueEmailConfirmation(ctx, f.reader.ID, f.clock.Now())
		if err != nil || code == "" {
			t.Fatalf("issue: %q %v", code, err)
		}
		return code
	}
	code := issue()
	f.clock.Set(f.clock.Now().Add(emailConfirmTTL + time.Second))
	if err := s.confirmEmail(ctx, code, f.clock.Now()); err != errConfirmLink {
		t.Fatalf("an expired link: %v", err)
	}
	// Changing the address makes a waiting link useless, even after it is
	// changed back.
	code = issue()
	reader := sessionClient(t, f.app, f.reader)
	requireStatus(t, reader.post("/account/email", url.Values{"email": {"other@example.org"}}), http.StatusSeeOther)
	f.clock.Set(f.clock.Now().Add(emailChangeGap))
	requireStatus(t, reader.post("/account/email", url.Values{"email": {"reader@example.org"}}), http.StatusSeeOther)
	if err := s.confirmEmail(ctx, code, f.clock.Now()); err != errConfirmLink {
		t.Fatalf("a link for a replaced address: %v", err)
	}
	// A link whose address is no longer the member's does nothing, even if
	// it somehow survived the change.
	if _, err := s.db.Exec("INSERT INTO email_confirmations(token_hash,user_id,email,created_at,expires_at) VALUES(?,?,'stale@example.org',?,?)",
		token.Hash(strings.Repeat("b", 64)), f.reader.ID, f.clock.Now().Unix(), f.clock.Now().Add(time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := s.confirmEmail(ctx, strings.Repeat("b", 64), f.clock.Now()); err != errConfirmLink {
		t.Fatalf("a link for another address: %v", err)
	}
	// Leaving a confirmed address and coming back needs confirming again.
	if _, err := s.db.Exec("UPDATE users SET confirmed_email=email WHERE id=?", f.reader.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEmail(ctx, f.reader.ID, "away@example.org"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEmail(ctx, f.reader.ID, "reader@example.org"); err != nil {
		t.Fatal(err)
	}
	if f.confirmed(t, f.reader) {
		t.Fatal("returning to an address restored its old confirmation")
	}
	// Confirming, then changing the address, drops the confirmation and asks
	// the new address.
	f.clock.Set(f.clock.Now().Add(time.Hour))
	if _, err := s.db.Exec("UPDATE users SET confirmed_email=email WHERE id=?", f.reader.ID); err != nil {
		t.Fatal(err)
	}
	before := len(f.mailer.messages())
	w := reader.post("/account/email", url.Values{"email": {"new@example.org"}})
	if w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/account?saved=email-confirm" {
		t.Fatalf("new address: %d %s", w.Code, w.Header().Get("Location"))
	}
	if f.confirmed(t, f.reader) {
		t.Fatal("a new address kept the old confirmation")
	}
	sent := f.mailer.messages()[before:]
	if len(sent) != 1 || sent[0].To != "new@example.org" {
		t.Fatalf("confirmation for the new address: %+v", sent)
	}
	// Links belong to one member: confirming the reader leaves the writer alone.
	if _, err := s.db.Exec("UPDATE users SET email='writer@example.org' WHERE id=?", f.writer.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.confirmEmail(ctx, strings.TrimPrefix(confirmationPath(t, sent[0].Body), "/digest/confirm/"), f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if !f.confirmed(t, f.reader) || f.confirmed(t, f.writer) {
		t.Fatal("a link confirmed the wrong member")
	}
}

func TestTamperedConfirmationLinksAreRefused(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	f.unconfirmed(t)
	code, _, err := f.app.store.issueEmailConfirmation(t.Context(), f.reader.ID, f.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	guest := sessionClient(t, f.app, nil)
	guest.request("GET", "/", nil, nil)
	flipped := []byte(code)
	if flipped[0] == 'a' {
		flipped[0] = 'b'
	} else {
		flipped[0] = 'a'
	}
	for _, bad := range []string{string(flipped), code[:63], code + "0", strings.ToUpper(code), strings.Repeat("0", 64), "..%2f..%2fadmin", ""} {
		path := "/digest/confirm/" + bad
		if w := guest.request("GET", path, nil, nil); w.Code != http.StatusNotFound && w.Code != http.StatusMovedPermanently {
			t.Errorf("GET %q: %d", bad, w.Code)
		}
		if w := guest.post(path, nil); w.Code != http.StatusNotFound && w.Code != http.StatusMethodNotAllowed && w.Code != http.StatusMovedPermanently {
			t.Errorf("POST %q: %d", bad, w.Code)
		}
	}
	if f.confirmed(t, f.reader) {
		t.Fatal("a tampered link confirmed the address")
	}
	// A suspended member's link no longer works.
	if _, err := f.app.store.db.Exec("UPDATE users SET suspended=1 WHERE id=?", f.reader.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.app.store.confirmEmail(t.Context(), code, f.clock.Now()); err != errConfirmLink {
		t.Fatalf("a suspended member's link: %v", err)
	}
}

func TestConfirmationResendsArePaced(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	f.unconfirmed(t)
	reader := sessionClient(t, f.app, f.reader)
	resend := func() int {
		t.Helper()
		return reader.post("/account/digest/confirm", nil).Code
	}
	if code := resend(); code != http.StatusSeeOther {
		t.Fatalf("first send: %d", code)
	}
	if code := resend(); code != http.StatusTooManyRequests {
		t.Fatalf("an immediate resend: %d", code)
	}
	for range emailConfirmPerAddress - 1 {
		f.clock.Set(f.clock.Now().Add(emailConfirmGap + time.Second))
		if code := resend(); code != http.StatusSeeOther {
			t.Fatalf("a paced resend: %d", code)
		}
	}
	f.clock.Set(f.clock.Now().Add(emailConfirmGap + time.Second))
	if code := resend(); code != http.StatusTooManyRequests {
		t.Fatalf("a resend past the address's daily cap: %d", code)
	}
	if n := len(f.mailer.messages()); n != emailConfirmPerAddress {
		t.Fatalf("%d confirmation mails, want %d", n, emailConfirmPerAddress)
	}
	// A day later the allowance is back.
	f.clock.Set(f.clock.Now().Add(24 * time.Hour))
	if code := resend(); code != http.StatusSeeOther {
		t.Fatalf("a resend the next day: %d", code)
	}
	// A mail that fails to send does not use up the allowance.
	f.clock.Set(f.clock.Now().Add(emailConfirmGap + time.Second))
	f.mailer.failing = true
	if code := resend(); code != http.StatusBadGateway {
		t.Fatalf("a failed send: %d", code)
	}
	f.mailer.failing = false
	if code := resend(); code != http.StatusSeeOther {
		t.Fatalf("a resend after a failed send: %d", code)
	}
}

// Switching between addresses does not reset the member's allowance: every
// send in the last day counts, whichever address it went to.
func TestChangingAddressDoesNotResetThePace(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	f.unconfirmed(t)
	s, ctx := f.app.store, t.Context()
	addresses := []string{"one@example.org", "two@example.org"}
	for i := range emailConfirmDaily {
		f.clock.Set(f.clock.Now().Add(emailConfirmGap + time.Second))
		if err := s.changeEmail(ctx, f.reader.ID, addresses[i%2], f.clock.Now()); err != nil {
			t.Fatal(err)
		}
		if code, _, err := s.issueEmailConfirmation(ctx, f.reader.ID, f.clock.Now()); err != nil || code == "" {
			t.Fatalf("send %d: %v", i+1, err)
		}
	}
	f.clock.Set(f.clock.Now().Add(emailConfirmGap + time.Second))
	if err := s.changeEmail(ctx, f.reader.ID, "three@example.org", f.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.issueEmailConfirmation(ctx, f.reader.ID, f.clock.Now()); err != errConfirmTooSoon {
		t.Fatalf("a fresh address reset the member's limit: %v", err)
	}
	// The killed links are still there, still counted, and cannot confirm.
	var rows, live int
	if err := s.db.QueryRow("SELECT count(*), count(*) FILTER (WHERE used_at IS NULL) FROM email_confirmations WHERE user_id=?", f.reader.ID).Scan(&rows, &live); err != nil || rows != emailConfirmDaily || live != 0 {
		t.Fatalf("confirmation rows: %d, live %d, %v", rows, live, err)
	}
}

// Several members cannot flood one outsider's inbox.
func TestOneAddressCannotBeFlooded(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	s, ctx := f.app.store, t.Context()
	victim := "outsider@example.org"
	var members []int64
	for i := range emailConfirmPerAddress + 1 {
		id := testMember(t, s, fmt.Sprintf("flooder%d", i))
		if err := s.changeEmail(ctx, id, victim, f.clock.Now()); err != nil {
			t.Fatal(err)
		}
		members = append(members, id)
	}
	for i, id := range members {
		_, _, err := s.issueEmailConfirmation(ctx, id, f.clock.Now())
		if i < emailConfirmPerAddress && err != nil {
			t.Fatalf("member %d: %v", i, err)
		}
		if i == emailConfirmPerAddress && err != errConfirmTooSoon {
			t.Fatalf("the address was mailed %d times in a day: %v", i+1, err)
		}
	}
}

func TestDeadLinksCannotConfirm(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	f.unconfirmed(t)
	s, ctx := f.app.store, t.Context()
	code, _, err := s.issueEmailConfirmation(ctx, f.reader.ID, f.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetEmail(ctx, f.reader.ID, "away@example.org"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEmail(ctx, f.reader.ID, "reader@example.org"); err != nil {
		t.Fatal(err)
	}
	var used sql.NullInt64
	if err := s.db.QueryRow("SELECT used_at FROM email_confirmations WHERE user_id=?", f.reader.ID).Scan(&used); err != nil || !used.Valid {
		t.Fatalf("the link was not kept as dead: %v %v", used, err)
	}
	if err := s.confirmEmail(ctx, code, f.clock.Now()); err != errConfirmLink {
		t.Fatalf("a dead link confirmed: %v", err)
	}
	if e, err := s.emailState(ctx, f.reader.ID, f.clock.Now()); err != nil || e.Pending || e.Confirmed {
		t.Fatalf("state after a dead link: %+v %v", e, err)
	}
}

func TestEmailChangesArePaced(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	reader := sessionClient(t, f.app, f.reader)
	requireStatus(t, reader.post("/account/email", url.Values{"email": {"first@example.org"}}), http.StatusSeeOther)
	if w := reader.post("/account/email", url.Values{"email": {"second@example.org"}}); w.Code != http.StatusTooManyRequests {
		t.Fatalf("an immediate second change: %d", w.Code)
	}
	// Saving the same address again is not a change and does not restart
	// the wait.
	start := f.clock.Now()
	f.clock.Set(start.Add(emailChangeGap / 2))
	requireStatus(t, reader.post("/account/email", url.Values{"email": {"first@example.org"}}), http.StatusSeeOther)
	f.clock.Set(start.Add(emailChangeGap))
	requireStatus(t, reader.post("/account/email", url.Values{"email": {"second@example.org"}}), http.StatusSeeOther)
	var email string
	if err := f.app.store.db.QueryRow("SELECT email FROM users WHERE id=?", f.reader.ID).Scan(&email); err != nil || email != "second@example.org" {
		t.Fatalf("address after paced changes: %q %v", email, err)
	}
}

func TestEmailConfirmationCleanupKeepsTheWindow(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	s := f.app.store
	now := f.clock.Now()
	for i, age := range []time.Duration{time.Hour, 24 * time.Hour, 48 * time.Hour, emailConfirmKeep - time.Minute, emailConfirmKeep + time.Minute, 30 * 24 * time.Hour} {
		created := now.Add(-age).Unix()
		if _, err := s.db.Exec("INSERT INTO email_confirmations(token_hash,user_id,email,created_at,expires_at) VALUES(?,?,'a@example.org',?,?)",
			fmt.Sprintf("%064d", i), f.reader.ID, created, created+1); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.pruneEmailConfirmations(t.Context(), now); err != nil {
		t.Fatal(err)
	}
	var kept, oldest int64
	if err := s.db.QueryRow("SELECT count(*), min(created_at) FROM email_confirmations").Scan(&kept, &oldest); err != nil {
		t.Fatal(err)
	}
	if kept != 4 || oldest < now.Add(-emailConfirmKeep).Unix() {
		t.Fatalf("cleanup kept %d rows, oldest %s", kept, time.Unix(oldest, 0))
	}
	if emailConfirmKeep <= 24*time.Hour {
		t.Fatal("cleanup would drop rows the daily limits still count")
	}
}

// Changing the address and dropping its confirmation happen together.
func TestAddressChangeAndConfirmationMoveTogether(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	s, ctx := f.app.store, t.Context()
	f.unconfirmed(t)
	code, _, err := s.issueEmailConfirmation(ctx, f.reader.ID, f.clock.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE users SET confirmed_email=email WHERE id=?", f.reader.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TEMP TRIGGER fail_confirm_cleanup BEFORE UPDATE OF used_at ON email_confirmations BEGIN SELECT RAISE(ABORT, 'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.SetEmail(ctx, f.reader.ID, "else@example.org"); err == nil {
		t.Fatal("the address changed although its links could not be dropped")
	}
	var email, confirmed string
	if err := s.db.QueryRow("SELECT email, confirmed_email FROM users WHERE id=?", f.reader.ID).Scan(&email, &confirmed); err != nil || email != "reader@example.org" || confirmed != email {
		t.Fatalf("after the failed change: %q %q %v", email, confirmed, err)
	}
	if _, err := s.db.Exec("DROP TRIGGER temp.fail_confirm_cleanup"); err != nil {
		t.Fatal(err)
	}
	// Confirming spends the link and confirms together.
	if _, err := s.db.Exec("UPDATE users SET confirmed_email='' WHERE id=?", f.reader.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`CREATE TEMP TRIGGER fail_confirm BEFORE UPDATE OF confirmed_email ON users BEGIN SELECT RAISE(ABORT, 'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.confirmEmail(ctx, code, f.clock.Now()); err == nil {
		t.Fatal("confirmation succeeded although the address could not be marked")
	}
	if _, err := s.db.Exec("DROP TRIGGER temp.fail_confirm"); err != nil {
		t.Fatal(err)
	}
	if err := s.confirmEmail(ctx, code, f.clock.Now()); err != nil {
		t.Fatalf("the link was spent by the failed attempt: %v", err)
	}
}

func TestDigestNeedsAnAddressToTurnOn(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	if _, err := f.app.store.db.Exec("UPDATE users SET email='' WHERE id=?", f.reader.ID); err != nil {
		t.Fatal(err)
	}
	reader := sessionClient(t, f.app, f.reader)
	if w := reader.post("/account/digest", url.Values{"digest": {"on"}, "day": {"1"}, "hour": {"8"}}); w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "Add an email address") {
		t.Fatalf("turning on without an address: %d", w.Code)
	}
	if code := reader.post("/account/digest/confirm", nil).Code; code != http.StatusTooManyRequests {
		t.Fatalf("asking to confirm no address: %d", code)
	}
}

func TestEmailConfirmationRoutesAndSchema(t *testing.T) {
	t.Parallel()
	f := digestSetup(t)
	s := f.app.store
	reader := sessionClient(t, f.app, f.reader)
	guest := sessionClient(t, f.app, nil)
	guest.request("GET", "/", nil, nil)
	if w := reader.request("GET", "/account/digest/confirm", nil, nil); w.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET /account/digest/confirm: %d", w.Code)
	}
	if w := guest.post("/account/digest/confirm", nil); w.Code != http.StatusSeeOther || w.Header().Get("Location") != "/login" {
		t.Errorf("guest resend: %d %s", w.Code, w.Header().Get("Location"))
	}
	now := time.Now().Unix()
	hash := strings.Repeat("a", 64)
	for _, c := range []struct {
		name string
		sql  string
		args []any
	}{
		{"no address", "INSERT INTO email_confirmations(token_hash,user_id,email,created_at,expires_at) VALUES(?,?,'',?,?)", []any{hash, f.reader.ID, now, now + 1}},
		{"short hash", "INSERT INTO email_confirmations(token_hash,user_id,email,created_at,expires_at) VALUES('abc',?,'a@b.c',?,?)", []any{f.reader.ID, now, now + 1}},
		{"expires before created", "INSERT INTO email_confirmations(token_hash,user_id,email,created_at,expires_at) VALUES(?,?,'a@b.c',?,?)", []any{hash, f.reader.ID, now, now}},
		{"unknown member", "INSERT INTO email_confirmations(token_hash,user_id,email,created_at,expires_at) VALUES(?,99999,'a@b.c',?,?)", []any{hash, now, now + 1}},
		{"long confirmed address", "UPDATE users SET confirmed_email=? WHERE id=?", []any{strings.Repeat("x", 255), f.reader.ID}},
	} {
		if _, err := s.db.Exec(c.sql, c.args...); err == nil {
			t.Errorf("%s was accepted", c.name)
		}
	}
}
