// SPDX-License-Identifier: AGPL-3.0-or-later
package imvault

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeImvault is an HTTP server that enforces key scopes the way Imvault's
// apiscope router does: the same route scopes, the same 403 challenge and
// the same JSON error body. A key with nil scopes belongs to an Imvault older
// than scopes, which reports none and refuses nothing.
type fakeImvault struct {
	mu       sync.Mutex
	keys     map[string][]string
	me       string // replaces the /me body when set
	requests []string
}

const fakeFull, fakeRead, fakeUpload, fakeOld = "imv_full", "imv_read", "imv_upload", "imv_old"

func newFakeImvault(t *testing.T) (*fakeImvault, *Client) {
	t.Helper()
	f := &fakeImvault{keys: map[string][]string{
		fakeFull:   {"read", "upload", "write"},
		fakeRead:   {"read"},
		fakeUpload: {"upload"},
		fakeOld:    nil,
	}}
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	c, err := New(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return f, c
}

func (f *fakeImvault) setScopes(key string, scopes ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys[key] = scopes
}

func routeScope(r *http.Request) string {
	switch {
	case r.Method == "POST" && r.URL.Path == "/api/v1/upload":
		return ScopeUpload
	case r.Method == "DELETE":
		return ScopeWrite
	}
	return ScopeRead
}

func (f *fakeImvault) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r.Method+" "+r.URL.Path)
	key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	scopes, known := f.keys[key]
	old := known && scopes == nil
	me := f.me
	f.mu.Unlock()
	if !known {
		w.Header().Set("WWW-Authenticate", `Bearer realm="imvault", error="invalid_token"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	need := routeScope(r)
	held := old
	for _, scope := range scopes {
		held = held || scope == need
	}
	if !held {
		w.Header().Set("WWW-Authenticate", `Bearer realm="imvault", error="insufficient_scope", scope="`+need+`"`)
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": fmt.Sprintf("This API key does not allow that. It needs the %q permission (scope %q); create a key that includes it.", scopeLabel(need), need)})
		return
	}
	switch {
	case r.URL.Path == "/api/v1/me":
		if me != "" {
			_, _ = w.Write([]byte(me))
			return
		}
		account := map[string]any{"id": 1, "username": "alex"}
		if !old {
			account["scopes"] = scopes
		}
		_ = json.NewEncoder(w).Encode(account)
	case r.URL.Path == "/api/v1/files":
		_, _ = w.Write([]byte(`{"files":[{"id":"photo","kind":"image","name":"tea.png","visibility":"private"}],"total":1}`))
	case r.URL.Path == "/api/v1/upload":
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"files":[{"id":"upload","kind":"image","visibility":"private"}]}`))
	case r.Method == "DELETE":
		w.WriteHeader(http.StatusNoContent)
	case strings.HasPrefix(r.URL.Path, "/api/v1/files/"):
		_, _ = w.Write([]byte(`{"id":"photo","kind":"image","name":"tea.png","visibility":"private"}`))
	default:
		http.NotFound(w, r)
	}
}

func TestConnectAcceptsAFullKey(t *testing.T) {
	_, c := newFakeImvault(t)
	if name, err := c.Connect(context.Background(), fakeFull); err != nil || name != "alex" {
		t.Fatalf("full key: %q %v", name, err)
	}
	account, err := c.Me(context.Background(), fakeFull)
	if err != nil || !account.ScopesReported || strings.Join(account.Scopes, " ") != "read upload write" || account.Missing() != nil {
		t.Fatalf("full key account: %+v %v", account, err)
	}
}

func TestConnectRefusesKeysMissingScopes(t *testing.T) {
	_, c := newFakeImvault(t)
	for key, want := range map[string]struct {
		missing  []string
		sentence string
	}{
		fakeRead: {[]string{"upload", "write"}, "This Imvault key is missing the Upload and Change permissions. Witmoot needs Upload to add the images you attach to posts and Change to remove an upload when its post is not saved."},
		// Imvault answers /me only with read, so an upload-only key is
		// refused there and reported as missing Read.
		fakeUpload: {[]string{"read"}, "This Imvault key is missing the Read permission. Witmoot needs Read to show your library and attach your images."},
	} {
		_, err := c.Connect(context.Background(), key)
		var missing *MissingScopesError
		if !errors.As(err, &missing) || strings.Join(missing.Missing, " ") != strings.Join(want.missing, " ") {
			t.Fatalf("%s: %v", key, err)
		}
		if !strings.HasPrefix(err.Error(), want.sentence) || !strings.Contains(err.Error(), "create a key with the Read, Upload and Change permissions") {
			t.Errorf("%s: %q", key, err)
		}
		if problem, ok := ScopeProblem(err); !ok || problem != err.Error() {
			t.Errorf("%s: ScopeProblem did not recognise the refusal", key)
		}
	}
}

func TestConnectAcceptsImvaultWithoutScopes(t *testing.T) {
	_, c := newFakeImvault(t)
	name, err := c.Connect(context.Background(), fakeOld)
	if err != nil || name != "alex" {
		t.Fatalf("an Imvault older than scopes: %q %v", name, err)
	}
	account, err := c.Me(context.Background(), fakeOld)
	if err != nil || account.ScopesReported || account.Scopes != nil {
		t.Fatalf("old Imvault account: %+v %v", account, err)
	}
}

func TestConnectRefusesMalformedAccounts(t *testing.T) {
	f, c := newFakeImvault(t)
	for _, body := range []string{
		`{"username":"alex"`,
		`[]`,
		`{"username":""}`,
		`{"username":"alex","scopes":"read upload write"}`,
		`{"username":"alex","scopes":{"read":true}}`,
		`{"username":"alex","scopes":[1,2,3]}`,
		`{"username":"alex","scopes":[["read"]]}`,
		`{"username":"alex","scopes":[` + strings.TrimSuffix(strings.Repeat(`"read",`, 65), ",") + `]}`,
	} {
		f.mu.Lock()
		f.me = body
		f.mu.Unlock()
		if _, err := c.Connect(context.Background(), fakeFull); !errors.Is(err, ErrUnavailable) {
			t.Errorf("accepted %s: %v", body, err)
		}
	}
	// Scopes reported but empty or null: nothing Witmoot needs.
	for _, body := range []string{`{"username":"alex","scopes":[]}`, `{"username":"alex","scopes":null}`} {
		f.mu.Lock()
		f.me = body
		f.mu.Unlock()
		var missing *MissingScopesError
		if _, err := c.Connect(context.Background(), fakeFull); !errors.As(err, &missing) || len(missing.Missing) != 3 {
			t.Errorf("%s: %v", body, err)
		}
	}
	// A future scope Witmoot does not know is ignored.
	f.mu.Lock()
	f.me = `{"username":"alex","scopes":["admin","read","upload","write","read"]}`
	f.mu.Unlock()
	if _, err := c.Connect(context.Background(), fakeFull); err != nil {
		t.Errorf("extra and repeated scopes: %v", err)
	}
}

func TestConnectRefusesOversizedReply(t *testing.T) {
	f, c := newFakeImvault(t)
	f.mu.Lock()
	// Valid JSON even when cut at the limit, so only the size check refuses it.
	f.me = `{"username":"alex","scopes":["read","upload","write"]}` + strings.Repeat(" ", 2<<20)
	f.mu.Unlock()
	if _, err := c.Connect(context.Background(), fakeFull); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("accepted a reply over 1 MiB: %v", err)
	}
}

func TestConnectDoesNotFollowRedirects(t *testing.T) {
	elsewhere := 0
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		elsewhere++
		_, _ = w.Write([]byte(`{"username":"mallory","scopes":["read","upload","write"]}`))
	}))
	defer other.Close()
	vault := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/api/v1/me", http.StatusFound)
	}))
	defer vault.Close()
	c, err := New(vault.URL)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Connect(context.Background(), fakeFull); !errors.Is(err, ErrUnavailable) || elsewhere != 0 {
		t.Fatalf("followed a redirect to another server: %v, %d requests there", err, elsewhere)
	}
}

func TestScopeRefusalMidOperation(t *testing.T) {
	f, c := newFakeImvault(t)
	ctx := context.Background()
	// Connected as a full key, later limited in Imvault.
	f.setScopes(fakeFull, "upload", "write")
	_, _, err := c.List(ctx, fakeFull, "", 0)
	if refusal := (*ScopeError)(nil); !errors.As(err, &refusal) || refusal.Scope != ScopeRead ||
		err.Error() != "This Imvault key does not allow reading your Imvault library; create a key with the Read, Upload and Change permissions in Imvault and connect it under Account, Images." {
		t.Fatalf("list without read: %v", err)
	}
	if _, err := c.File(ctx, fakeFull, "photo"); !isScope(err, ScopeRead) {
		t.Fatalf("file without read: %v", err)
	}
	f.setScopes(fakeFull, "read", "write")
	if _, err := c.Upload(ctx, fakeFull, "tea.png", pngBytes); !isScope(err, ScopeUpload) || !strings.Contains(err.Error(), "does not allow uploading images") {
		t.Fatalf("upload without upload: %v", err)
	}
	f.setScopes(fakeFull, "read", "upload")
	if err := c.Delete(ctx, fakeFull, "photo"); !isScope(err, ScopeWrite) || !strings.Contains(err.Error(), "does not allow removing images") {
		t.Fatalf("delete without write: %v", err)
	}
	f.setScopes(fakeFull, "read", "upload", "write")
	if err := c.Delete(ctx, fakeFull, "photo"); err != nil {
		t.Fatalf("delete with write: %v", err)
	}
}

func TestStreamImageReportsScopeRefusal(t *testing.T) {
	c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="imvault", error="insufficient_scope", scope="read"`)
		w.WriteHeader(http.StatusForbidden)
	})
	if _, _, err := c.StreamImage(context.Background(), "key", "photo", "thumb"); !isScope(err, ScopeRead) {
		t.Fatalf("stream: %v", err)
	}
}

func isScope(err error, scope string) bool {
	var refusal *ScopeError
	return errors.As(err, &refusal) && refusal.Scope == scope
}

// A 403 is a scope refusal only when its challenge says so; anything else
// stays the general failure, and an unrecognised scope name is never echoed.
func TestOnlyInsufficientScopeChallengesAreScopeRefusals(t *testing.T) {
	for _, tc := range []struct {
		status     int
		challenges []string
		scope      string
		refused    bool
	}{
		{403, []string{`Bearer realm="imvault", error="insufficient_scope", scope="write"`}, "write", true},
		{403, []string{`bearer error=insufficient_scope, scope=upload`}, "upload", true},
		{403, []string{`Basic realm="x"`, `Bearer error="insufficient_scope", scope="read"`}, "read", true},
		{403, []string{`Bearer realm="imvault", error="insufficient_scope", scope="<script>alert(1)</script>"`}, "", true},
		{403, []string{`Bearer realm="imvault", error="insufficient_scope"`}, "", true},
		{403, nil, "", false},
		{403, []string{`Bearer realm="imvault", error="invalid_token"`}, "", false},
		{403, []string{`Bearer error="insufficient_scope", error="invalid_token"`}, "", false},
		{403, []string{`Bearer error="insufficient_scope`}, "", false},
		{403, []string{`Basic error="insufficient_scope"`}, "", false},
		{403, []string{`Bearer realm="imvault", error="insufficient_scope", scope="write"` + strings.Repeat(" ", maxChallengeLen)}, "", false},
		{401, []string{`Bearer error="insufficient_scope", scope="read"`}, "", false},
		{404, []string{`Bearer error="insufficient_scope", scope="read"`}, "", false},
	} {
		resp := &http.Response{StatusCode: tc.status, Header: http.Header{"Www-Authenticate": tc.challenges}}
		refusal, ok := refusedScope(resp)
		if ok != tc.refused || (ok && refusal.Scope != tc.scope) {
			t.Errorf("%d %q: %+v %v", tc.status, tc.challenges, refusal, ok)
		}
		if ok && strings.Contains(refusal.Error(), "<") {
			t.Errorf("echoed an untrusted scope: %q", refusal.Error())
		}
	}
}

func TestBearerChallengeParsing(t *testing.T) {
	for value, want := range map[string]map[string]string{
		`Bearer realm="imvault", error="insufficient_scope", scope="write"`: {"realm": "imvault", "error": "insufficient_scope", "scope": "write"},
		`Bearer`:                           {},
		`Bearer realm="a \"quoted\" name"`: {"realm": `a "quoted" name`},
		`Bearer realm="a,b", scope=read`:   {"realm": "a,b", "scope": "read"},
		`Bearer  REALM = "x" ,error=y`:     {"realm": "x", "error": "y"},
		`Bearer realm="x",`:                {"realm": "x"},
	} {
		got, ok := bearerParams(value)
		if !ok || fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%q: %v %v, want %v", value, got, ok, want)
		}
	}
	for _, value := range []string{
		``, `Basic realm="x"`, `Bearerrealm="x"`, `Bearer realm`, `Bearer realm="x" error="y"`,
		`Bearer realm="x`, `Bearer realm="x", realm="y"`, `Bearer =x`, `Bearer re alm="x"`,
		`Bearer realm=x y`, `Bearer realm=<x>`, `Bearer realm="x",,error="y"`, "Bearer realm=\"x\"\r\nSet-Cookie: a=b",
	} {
		if got, ok := bearerParams(value); ok {
			t.Errorf("accepted %q as %v", value, got)
		}
	}
}

// Property: any input parses without panicking, never yields more than the
// parameters it could hold, and a challenge built from parsed parameters
// parses back to the same parameters.
func FuzzBearerParams(f *testing.F) {
	f.Add(`Bearer realm="imvault", error="insufficient_scope", scope="write"`)
	f.Add(`Bearer realm="a \"b\"", scope=read`)
	f.Add(`Bearer realm="\`)
	f.Fuzz(func(t *testing.T, value string) {
		params, ok := bearerParams(value)
		if !ok {
			return
		}
		if len(params) > len(value) {
			t.Fatalf("%d parameters from %d bytes", len(params), len(value))
		}
		var b strings.Builder
		b.WriteString("Bearer")
		first := true
		for name, val := range params {
			if !first {
				b.WriteByte(',')
			}
			first = false
			b.WriteString(" " + name + `="` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(val) + `"`)
		}
		again, ok := bearerParams(b.String())
		if len(b.String()) <= maxChallengeLen && (!ok || fmt.Sprint(again) != fmt.Sprint(params)) {
			t.Fatalf("%q parsed as %v, rebuilt %q parsed as %v %v", value, params, b.String(), again, ok)
		}
	})
}
