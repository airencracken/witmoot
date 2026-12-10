// SPDX-License-Identifier: AGPL-3.0-or-later
package forum

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"witmoot/internal/imvault"
)

// scopedVault is a real HTTP server standing in for Imvault: it enforces key
// scopes with Imvault's route scopes and RFC 6750 refusals. A key with nil
// scopes is from an Imvault older than scopes: /me reports none and nothing
// is refused.
type scopedVault struct {
	mu      sync.Mutex
	keys    map[string][]string
	me      string
	deletes int
	refused []string
}

func (v *scopedVault) set(key string, scopes ...string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.keys[key] = scopes
}

func (v *scopedVault) setMe(body string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.me = body
}

func (v *scopedVault) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	scopes, known := v.keys[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	me := v.me
	v.mu.Unlock()
	if !known {
		w.Header().Set("WWW-Authenticate", `Bearer realm="imvault", error="invalid_token"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	need := "read"
	switch {
	case r.Method == "POST" && r.URL.Path == "/api/v1/upload":
		need = "upload"
	case r.Method == "DELETE":
		need = "write"
	}
	held := scopes == nil
	for _, scope := range scopes {
		held = held || scope == need
	}
	if !held {
		v.mu.Lock()
		v.refused = append(v.refused, r.Method+" "+r.URL.Path)
		v.mu.Unlock()
		w.Header().Set("WWW-Authenticate", `Bearer realm="imvault", error="insufficient_scope", scope="`+need+`"`)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = fmt.Fprintf(w, `{"error":"This API key does not allow that. It needs the scope %q."}`, need)
		return
	}
	switch {
	case r.URL.Path == "/api/v1/me":
		if me != "" {
			_, _ = w.Write([]byte(me))
			return
		}
		account := map[string]any{"username": "alex"}
		if scopes != nil {
			account["scopes"] = scopes
		}
		_ = json.NewEncoder(w).Encode(account)
	case r.URL.Path == "/api/v1/files":
		_, _ = w.Write([]byte(`{"files":[{"id":"own","kind":"image","name":"Family photo.png","visibility":"private"}],"total":1}`))
	case r.URL.Path == "/api/v1/upload":
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"files":[{"id":"upload1","kind":"image","name":"New.png","visibility":"private"}]}`))
	case r.Method == "DELETE":
		v.mu.Lock()
		v.deletes++
		v.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	case r.URL.Path == "/api/v1/files/own":
		_, _ = w.Write([]byte(`{"id":"own","kind":"image","name":"Family photo.png","visibility":"private"}`))
	case strings.HasPrefix(r.URL.Path, "/f/own/"):
		_, _ = w.Write(testPNG)
	default:
		http.NotFound(w, r)
	}
}

// scopedVaultApp is a signed-in owner on a Witmoot app wired to a real
// listener running scopedVault.
func scopedVaultApp(t *testing.T) (*App, *testClient, int64, *scopedVault) {
	t.Helper()
	a, c := newTestApp(t, false)
	id := signInTest(t, a, c, true)
	a.config.ImageKey = bytes.Repeat([]byte{42}, 32)
	vault := &scopedVault{keys: map[string][]string{
		"imv_full":   {"read", "upload", "write"},
		"imv_read":   {"read"},
		"imv_upload": {"upload"},
		"imv_old":    nil,
	}}
	server := httptest.NewServer(vault)
	t.Cleanup(server.Close)
	var err error
	if a.vault, err = imvault.New(server.URL); err != nil {
		t.Fatal(err)
	}
	return a, c, id, vault
}

func connected(t *testing.T, a *App, id int64) bool {
	t.Helper()
	_, err := a.store.Connection(context.Background(), id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Fatal(err)
	}
	return err == nil
}

// Connecting a key checks its scopes on GET /api/v1/me through Witmoot's real
// routes: a key Witmoot cannot use fully is refused with a sentence naming
// what it lacks, and nothing is stored.
func TestImvaultKeyScopesAtConnect(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		key, me  string
		status   int
		sentence string
	}{
		{"imv_full", "", 303, ""},
		{"imv_old", "", 303, ""},
		{"imv_read", "", 422, "This Imvault key is missing the Upload and Change permissions. Witmoot needs Upload to add the images you attach to posts and Change to remove an upload when its post is not saved."},
		{"imv_upload", "", 422, "This Imvault key is missing the Read permission. Witmoot needs Read to show your library and attach your images."},
		{"imv_full", `{"username":"alex","scopes":["read","upload"`, 422, "That key could not connect to Imvault."},
		{"imv_full", `{"username":"alex","scopes":"read upload write"}`, 422, "That key could not connect to Imvault."},
		{"imv_full", `{"username":"alex","scopes":["read","upload","write"]}` + strings.Repeat(" ", 2<<20), 422, "That key could not connect to Imvault."},
		{"imv_unknown", "", 422, "That key could not connect to Imvault."},
	} {
		t.Run(tc.key+fmt.Sprint(len(tc.me)), func(t *testing.T) {
			a, c, id, vault := scopedVaultApp(t)
			vault.setMe(tc.me)
			w := c.post("/account/imvault", url.Values{"api_key": {tc.key}})
			requireStatus(t, w, tc.status)
			if tc.status == 303 {
				if !connected(t, a, id) {
					t.Fatal("an accepted key was not stored")
				}
				return
			}
			if connected(t, a, id) {
				t.Fatal("a refused key was stored")
			}
			if body := html.UnescapeString(w.Body.String()); !strings.Contains(body, tc.sentence) || strings.Contains(body, tc.key) {
				t.Fatalf("refusal page lacks %q or echoes the key", tc.sentence)
			}
		})
	}
}

// A redirect from /me is not followed, so another server never sees the key.
func TestImvaultConnectIgnoresRedirectElsewhere(t *testing.T) {
	t.Parallel()
	a, c := newTestApp(t, false)
	id := signInTest(t, a, c, true)
	a.config.ImageKey = bytes.Repeat([]byte{42}, 32)
	var sawKey bool
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawKey = r.Header.Get("Authorization") != ""
		_, _ = w.Write([]byte(`{"username":"mallory","scopes":["read","upload","write"]}`))
	}))
	defer other.Close()
	vault := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	defer vault.Close()
	var err error
	if a.vault, err = imvault.New(vault.URL); err != nil {
		t.Fatal(err)
	}
	requireStatus(t, c.post("/account/imvault", url.Values{"api_key": {"imv_full"}}), 422)
	if sawKey || connected(t, a, id) {
		t.Fatal("followed a redirect to another server")
	}
}

// A key connected before Witmoot checked scopes, or limited in Imvault
// afterwards, is explained in plain words when Imvault refuses it mid-post.
func TestImvaultScopeRefusalDuringPost(t *testing.T) {
	t.Parallel()
	_, c, _, vault := scopedVaultApp(t)
	requireStatus(t, c.post("/account/imvault", url.Values{"api_key": {"imv_full"}}), 303)
	vault.set("imv_full", "read", "write")
	w := multipartPost(t, c, "/boards/1/new", imageForm(), [][]byte{testPNG}, true)
	requireStatus(t, w, 422)
	body := html.UnescapeString(w.Body.String())
	if !strings.Contains(body, "This Imvault key does not allow uploading images; create a key with the Read, Upload and Change permissions in Imvault") ||
		!strings.Contains(body, "A good day together") {
		t.Fatal("the upload refusal did not explain the missing permission or lost the draft")
	}
	vault.set("imv_full", "upload", "write")
	form := imageForm()
	form.Set("image_ids", "own")
	w = c.post("/boards/1/new", form)
	requireStatus(t, w, 422)
	if !strings.Contains(html.UnescapeString(w.Body.String()), "does not allow reading your Imvault library") {
		t.Fatal("choosing a library image without read was not explained")
	}
}

func TestImvaultScopeRefusalLoadingLibrary(t *testing.T) {
	t.Parallel()
	_, c, _, vault := scopedVaultApp(t)
	requireStatus(t, c.post("/account/imvault", url.Values{"api_key": {"imv_full"}}), 303)
	vault.set("imv_full", "upload", "write")
	for _, path := range []string{"/imvault/library", "/account/avatar/imvault"} {
		w := c.request("GET", path, nil, nil)
		requireStatus(t, w, 200)
		body := html.UnescapeString(w.Body.String())
		if !strings.Contains(body, "This Imvault key does not allow reading your Imvault library") || strings.Contains(body, imvault.ErrUnavailable.Error()) {
			t.Errorf("%s did not explain the missing read permission", path)
		}
	}
	w := c.post("/account/avatar/imvault", url.Values{"image_id": {"own"}})
	requireStatus(t, w, 403)
	if !strings.Contains(html.UnescapeString(w.Body.String()), "does not allow reading your Imvault library") {
		t.Fatal("avatar import without read was not explained")
	}
	vault.set("imv_full", "read", "upload", "write")
	requireStatus(t, c.request("GET", "/imvault/library", nil, nil), 200)
}

// Without write, Witmoot cannot remove an upload whose post failed; Imvault
// refuses the delete and Witmoot leaves it, rather than retrying or failing
// differently.
func TestImvaultCleanupWithoutWriteIsRefusedNotRetried(t *testing.T) {
	t.Parallel()
	a, c, _, vault := scopedVaultApp(t)
	requireStatus(t, c.post("/account/imvault", url.Values{"api_key": {"imv_full"}}), 303)
	if _, err := a.store.db.Exec(`CREATE TRIGGER reject_attachment BEFORE INSERT ON attachments BEGIN SELECT RAISE(ABORT,'test failure'); END`); err != nil {
		t.Fatal(err)
	}
	vault.set("imv_full", "read", "upload")
	requireStatus(t, multipartPost(t, c, "/boards/1/new", imageForm(), [][]byte{testPNG}, true), 500)
	vault.mu.Lock()
	defer vault.mu.Unlock()
	if strings.Join(vault.refused, ",") != "DELETE /api/v1/files/upload1" || vault.deletes != 0 {
		t.Fatalf("cleanup requests: refused %v, deleted %d", vault.refused, vault.deletes)
	}
}

// Adversarial keys never reach Imvault and never appear in the page.
func TestImvaultConnectRejectsAdversarialKeys(t *testing.T) {
	t.Parallel()
	a, c, id, _ := scopedVaultApp(t)
	for _, key := range []string{"", " ", "imv full", "imv_full\r\nX-Injected: 1", "imv_\x00", strings.Repeat("k", 513), "imv_é"} {
		w := c.post("/account/imvault", url.Values{"api_key": {key}})
		requireStatus(t, w, 422)
		if !strings.Contains(w.Body.String(), "Enter a valid Imvault API key.") || connected(t, a, id) {
			t.Errorf("accepted or mishandled key %q", key)
		}
	}
}
