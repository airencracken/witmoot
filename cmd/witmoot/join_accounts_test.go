// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/airencracken/comfylib/join"

	"witmoot/internal/forum"
)

// The account commands treat a request to join as no account: list-users
// leaves it out and set-password refuses it.
func TestAccountCommandsIgnoreRequestsToJoin(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	t.Setenv("WITMOOT_DATA_DIR", data)
	provisionOwner(t, data, "alex", "a long test password")
	store, err := forum.OpenStore(filepath.Join(data, "witmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.JoinStore().Create(context.Background(), join.NewAccount{Username: "waiting1", PasswordHash: "hash",
		Via: "form", Requested: time.Now().UTC().Truncate(time.Second), Nonce: join.NewNonce()}, 50); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	var output bytes.Buffer
	if err := runCommand([]string{"list-users"}, strings.NewReader(""), &output); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(output.String(), "waiting1") {
		t.Fatalf("list-users shows a request to join:\n%s", &output)
	}
	output.Reset()
	err = runCommand([]string{"set-password", "--username", "waiting1", "--password-stdin"}, strings.NewReader("a long new password\n"), &output)
	if err == nil || !strings.Contains(err.Error(), "request to join") {
		t.Fatalf("set-password on a request to join = %v", err)
	}
}
