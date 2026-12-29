// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"testing"

	"github.com/airencracken/comfylib/autobackup"
	"github.com/airencracken/comfylib/autobackup/autobackuptest"
)

// Owners learn that backups have stopped from the page they open first.
// Members never do.
func TestOwnersAreWarnedWhenBackupsStop(t *testing.T) {
	t.Parallel()
	a, owner := newTestApp(t, false)
	signInTest(t, a, owner, true)
	other, member := newTestApp(t, false)
	signInTest(t, other, member, false)
	autobackuptest.CheckWarning(t, autobackuptest.App{
		Name: "witmoot", Front: []string{"/"}, Settings: []string{"/settings", "/admin/metrics"},
		Use: func(r *autobackup.Runner) { a.config.Backups, other.config.Backups = r, r },
		Get: func(isOwner bool, path string) string {
			client := member
			if isOwner {
				client = owner
			}
			return client.request("GET", path, nil, nil).Body.String()
		},
	})
}
