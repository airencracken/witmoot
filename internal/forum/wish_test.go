//go:build !no_ssh

// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"crypto/ed25519"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"witmoot/internal/imvault"
)

func TestWishSSHAuthenticatesAndNavigates(t *testing.T) {
	t.Parallel()
	fixture := privateBoardFixture(t)
	app := fixture.app
	vault, err := imvault.New("https://images.example")
	if err != nil {
		t.Fatal(err)
	}
	app.vault = vault
	previewRequested := make(chan string, 1)
	previewPNG := pngAvatarFixture(t, 48, 36)
	vault.HTTP.Transport = vaultTransport(func(r *http.Request) (*http.Response, error) {
		previewRequested <- r.URL.Path
		response := httptest.NewRecorder()
		writeResponse(t, response, string(previewPNG))
		return response.Result(), nil
	})
	if _, err := app.store.db.Exec("UPDATE boards SET position=-1 WHERE id=?", fixture.boardID); err != nil {
		t.Fatal(err)
	}
	_, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "keys")
	key := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	if err := os.WriteFile(keyFile, []byte("writer "+key+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	server, err := app.SSHServer(keyFile, filepath.Join(dir, "host-key"))
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	finished := make(chan error, 1)
	go func() { finished <- server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close(); <-finished })
	dial := func(name string) (*ssh.Client, error) {
		return ssh.Dial("tcp", listener.Addr().String(), &ssh.ClientConfig{
			User: name, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
			HostKeyCallback: ssh.FixedHostKey(server.HostSigners[0].PublicKey()), Timeout: 3 * time.Second,
		})
	}
	if denied, err := dial("outsider"); err == nil {
		denied.Close()
		t.Fatal("key worked for the wrong account")
	}
	client, err := dial("writer")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	command, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if out, err := command.Output("echo unauthorized"); err == nil || len(out) != 0 {
		t.Fatal("SSH accepted a shell command")
	}
	command.Close()
	snapshot := func() (string, error) {
		t.Helper()
		channel, err := client.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		defer channel.Close()
		output, err := channel.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := channel.Shell(); err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(output)
		if err != nil {
			t.Fatal(err)
		}
		return string(data), channel.Wait()
	}
	if text, err := snapshot(); err != nil || !strings.Contains(text, "Hidden planning room") || strings.Contains(text, "Original message") || strings.ContainsAny(text, "\x1b\r") {
		t.Fatal("unexpected non-interactive snapshot", err, text)
	}

	session, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	if err := session.RequestPty("xterm-256color", 22, 105, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	input, err := session.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := session.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := session.Shell(); err != nil {
		t.Fatal(err)
	}
	send := func(keys string) {
		t.Helper()
		if _, err := io.WriteString(input, keys); err != nil {
			t.Fatal(err)
		}
	}
	awaitWishOutput(t, output, "> Hidden planning room")
	if err := session.WindowChange(13, 64); err != nil {
		t.Fatal(err)
	}
	send("\r")
	awaitWishOutput(t, output, "Secret party plans")
	send("\r")
	awaitWishOutput(t, output, "Original message")
	send("i")
	awaitWishOutput(t, output, "secret.png")
	send("\r")
	awaitWishOutput(t, output, "/images/1")
	select {
	case path := <-previewRequested:
		if path != "/f/example/thumb" {
			t.Fatalf("unexpected preview source %q", path)
		}
	default:
		t.Fatal("the color terminal did not request its attachment thumbnail")
	}
	send("\x1b")
	awaitWishOutput(t, output, "Esc: thread")
	send("\x1b")
	awaitWishOutput(t, output, "a: reply")
	send("a")
	awaitWishOutput(t, output, "F2 or Ctrl+S: post")
	if err := session.WindowChange(20, 95); err != nil {
		t.Fatal(err)
	}
	send("\x1b[200~A reply with a quiet question.\r\nOn a second line.\x1b[201~")
	awaitWishOutput(t, output, "On a second line.")
	send("\x13\x13")
	awaitWishOutput(t, output, "Posted.")
	web := sessionClient(t, app, fixture.writer)
	reply := web.request("GET", fmt.Sprintf("/topics/%d", fixture.topicID), nil, nil)
	requireStatus(t, reply, 200)
	if strings.Count(reply.Body.String(), "A reply with a quiet question.") != 1 || !strings.Contains(reply.Body.String(), "On a second line.") {
		t.Fatal("the reply was missing or was published more than once")
	}

	send("\x1b")
	awaitWishOutput(t, output, "n: new thread")
	send("n")
	awaitWishOutput(t, output, "Tab: switch fields")
	send("\x1b[200~New over SSH\x1b[201~\r\x1b[200~First text from the terminal.\x1b[201~")
	awaitWishOutput(t, output, "First text from the terminal.")
	send("\x1bOQ")
	awaitWishOutput(t, output, "Posted.")
	board := web.request("GET", fmt.Sprintf("/boards/%d", fixture.boardID), nil, nil)
	requireStatus(t, board, 200)
	if !strings.Contains(board.Body.String(), "New over SSH") {
		t.Fatal("thread created in SSH was missing from the web board")
	}

	if err := os.WriteFile(keyFile, []byte("# account key revoked\n"), 0600); err != nil {
		t.Fatal(err)
	}
	send("r")
	if text, err := snapshot(); err == nil || text != "" {
		t.Fatal("revoked key read snapshot over existing connection")
	}
	closed := make(chan error, 1)
	go func() { closed <- session.Wait() }()
	select {
	case err := <-closed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("an open session continued after key revocation")
	}
	if reconnect, err := dial("writer"); err == nil {
		reconnect.Close()
		t.Fatal("revoked key could reconnect")
	}
}

func awaitWishOutput(t *testing.T, output io.Reader, want string) {
	t.Helper()
	found := make(chan bool, 1)
	go func() {
		buffer := make([]byte, 4096)
		previous := ""
		for {
			n, err := output.Read(buffer)
			text := previous + string(buffer[:n])
			if strings.Contains(text, want) {
				found <- true
				return
			}
			if err != nil {
				found <- false
				return
			}
			previous = text[max(0, len(text)-len(want)):]
		}
	}()
	select {
	case ok := <-found:
		if !ok {
			t.Fatalf("terminal ended before displaying %q", want)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("terminal did not display %q", want)
	}
}

func TestWishControlSequencesAndKeyFileValidation(t *testing.T) {
	t.Parallel()
	if actual := wishText("Read\x1b]52;c;secret\a\u202e this\nnow", true); actual != "Read this\nnow" {
		t.Fatalf("terminal text = %q", actual)
	}
	_, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		t.Fatal(err)
	}
	key := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	path := filepath.Join(t.TempDir(), "keys")
	for _, row := range []string{"../owner " + key, "reader command=\"x\" " + key, "reader " + key + "\noutsider " + key} {
		if err := os.WriteFile(path, []byte(row+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := wishKeys(path); err == nil {
			t.Fatal("malformed key mapping accepted")
		}
	}
}

func TestWishForumReusesBoardAndModePermissions(t *testing.T) {
	t.Parallel()
	fixture := privateBoardFixture(t)
	app := fixture.app
	active := func(name string) func() (User, error) {
		return func() (User, error) { return app.wishAccount(t.Context(), name) }
	}
	m := wishModel{app: app, ctx: t.Context(), width: 100, height: 24, account: active("outsider"), boardID: fixture.boardID, topicID: fixture.topicID}
	if result := m.load()().(wishResult); result.err == nil || len(result.posts) != 0 {
		t.Fatal("a restricted thread was delivered to an outsider")
	}
	m.account = active("reader")
	if result := m.load()().(wishResult); result.err != nil || len(result.posts) != 1 || result.posts[0].Body != "Original message" {
		t.Fatal("authorized member could not read the private thread")
	}
	m.posts = []Post{{Number: 1, Author: "writer", Body: "removed text that must never appear", Removed: true}}
	if view := m.View().Content; strings.Contains(view, "must never appear") || !strings.Contains(view, "removed") {
		t.Fatal("removed text leaked through the terminal view")
	}
	if err := app.store.SetMode(t.Context(), ModePersonal); err != nil {
		t.Fatal(err)
	}
	if result := m.load()().(wishResult); !result.revoked {
		t.Fatal("Personal mode still allowed a member")
	}
}

func TestWishRejectsPendingAccount(t *testing.T) {
	t.Parallel()
	s := testStore(t)
	plantPending(t, s, "waiting1")
	app := &App{store: s}
	if _, err := app.wishAccount(t.Context(), "waiting1"); err == nil {
		t.Fatal("a pending account opened the SSH reader")
	}
}
