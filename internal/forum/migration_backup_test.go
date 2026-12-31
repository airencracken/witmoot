package forum

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/airencracken/comfylib/autobackup"

	"witmoot/internal/instance"
)

func TestAccountCommandsRefuseMigration(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "witmoot.db")
	old, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	migration, err := migrations.ReadFile("migrations/001_initial.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.Exec(string(migration) + "; PRAGMA user_version=1"); err != nil {
		t.Fatal(err)
	}
	closeTest(t, old)
	if current, err := OpenCurrentStore(path); err == nil {
		closeTest(t, current)
		t.Fatal("CLI migrated without being asked")
	}
	server, err := instance.AcquireServer(path)
	if err != nil {
		t.Fatal(err)
	}
	if migration, err := instance.Acquire(path, true); err == nil {
		closeTest(t, migration)
		t.Fatal("migration admitted while server is running")
	}
	closeTest(t, server)
	if store, err := OpenStore(path); err != nil {
		t.Fatal(err)
	} else {
		closeTest(t, store)
	}
	current, err := OpenCurrentStore(path)
	if err != nil {
		t.Fatal(err)
	}
	closeTest(t, current)
}

func quietUpgrade() autobackup.Upgrade {
	return autobackup.Upgrade{Version: "9.9.9", Command: "witmoot migrate --without-backup", Logger: slog.New(slog.DiscardHandler)}
}

const undoLastMigration = "ALTER TABLE api_keys DROP COLUMN terms; PRAGMA user_version=35"

// olderStore is a database with one conversation, as schema 35 left it.
func olderStore(t *testing.T) (path string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "witmoot.db")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	user := testMember(t, s, "rory")
	if _, err := s.CreateTopic(t.Context(), 1, user, "Private dinner", "Only for members.", AudienceMembers); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(undoLastMigration); err != nil {
		t.Fatal(err)
	}
	closeTest(t, s)
	return path
}

func databaseState(t *testing.T, path string) (version, topics int) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTest(t, db)
	if err := db.QueryRow("SELECT (SELECT user_version FROM pragma_user_version),(SELECT count(*) FROM topics WHERE title='Private dinner')").Scan(&version, &topics); err != nil {
		t.Fatal(err)
	}
	return version, topics
}

func upgradeBackups(t *testing.T, path string) []string {
	t.Helper()
	found, err := filepath.Glob(filepath.Join(filepath.Dir(path), "backups", "witmoot-before-*"))
	if err != nil {
		t.Fatal(err)
	}
	return found
}

// unpack puts a backup's files in a new directory, as an operator would.
func unpack(t *testing.T, backup string) string {
	t.Helper()
	archives, err := filepath.Glob(filepath.Join(backup, "snapshot.tar.*"))
	if err != nil || len(archives) != 1 {
		t.Fatal(archives, err)
	}
	dir := t.TempDir()
	if out, err := exec.Command("tar", "-xf", archives[0], "-C", dir).CombinedOutput(); err != nil { // #nosec G204 -- test paths
		t.Fatalf("%v: %s", err, out)
	}
	return dir
}

// The backup holds the database as the older version left it, with the key
// that members' Imvault connections need, and the ordinary rehearsal takes it.
func TestUpgradeBackupHoldsTheOlderDatabase(t *testing.T) {
	t.Parallel()
	path := olderStore(t)
	key := bytes.Repeat([]byte{37}, 32)
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "imvault.key"), key, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := OpenInstance(t.Context(), path, quietUpgrade())
	if err != nil {
		t.Fatal(err)
	}
	closeTest(t, s)
	if version, topics := databaseState(t, path); version != len(migrationFiles) || topics != 1 {
		t.Fatal(version, topics)
	}
	found := upgradeBackups(t, path)
	if len(found) != 1 || !strings.Contains(found[0], "witmoot-before-9.9.9-from-schema-35-") {
		t.Fatal(found)
	}
	if info, err := os.Stat(found[0]); err != nil || info.Mode().Perm() != 0o700 {
		t.Fatal("the backup is not private", err)
	}
	dir := unpack(t, found[0])
	if got, err := os.ReadFile(filepath.Join(dir, "imvault.key")); err != nil || !bytes.Equal(got, key) {
		t.Fatal("lost the connection key", err)
	}
	restored := filepath.Join(dir, "witmoot.db")
	if err := RehearseRestore(t.Context(), restored, t.TempDir(), 1<<30); err != nil {
		t.Fatal(err)
	}
	if version, topics := databaseState(t, restored); version != 35 || topics != 1 {
		t.Fatal(version, topics)
	}
}

func TestFailedUpgradeBackupLeavesTheDatabaseAlone(t *testing.T) {
	t.Parallel()
	path := olderStore(t)
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "backups"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if s, err := OpenInstance(t.Context(), path, quietUpgrade()); !errors.As(err, new(*autobackup.UpgradeError)) {
		t.Fatal(s, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := OpenInstance(ctx, path, quietUpgrade()); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if version, topics := databaseState(t, path); version != 35 || topics != 1 {
		t.Fatal(version, topics)
	}
}

// A damaged key already breaks image connections. It must not stop an upgrade
// too, and nothing that is not a key may be copied.
func TestDamagedImageKeyDoesNotStopAnUpgrade(t *testing.T) {
	t.Parallel()
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, bytes.Repeat([]byte{1}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, damage := range map[string]func(string) error{
		"short":     func(key string) error { return os.WriteFile(key, []byte("bad key"), 0o600) },
		"link":      func(key string) error { return os.Symlink(outside, key) },
		"directory": func(key string) error { return os.Mkdir(key, 0o700) },
	} {
		path := olderStore(t)
		if err := damage(filepath.Join(filepath.Dir(path), "imvault.key")); err != nil {
			t.Fatal(name, err)
		}
		s, err := OpenInstance(t.Context(), path, quietUpgrade())
		if err != nil {
			t.Fatal(name, err)
		}
		closeTest(t, s)
		found := upgradeBackups(t, path)
		if len(found) != 1 {
			t.Fatal(name, found)
		}
		if _, err := os.Lstat(filepath.Join(unpack(t, found[0]), "imvault.key")); !errors.Is(err, os.ErrNotExist) {
			t.Error(name, "key was copied", err)
		}
	}
}

func TestInstancesWithNothingToLoseMakeNoUpgradeBackup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	paths := map[string]string{}
	for name, statement := range map[string]string{"current": "SELECT 1", "never set up": undoLastMigration} {
		paths[name] = filepath.Join(dir, name, "witmoot.db")
		if err := os.Mkdir(filepath.Dir(paths[name]), 0o700); err != nil {
			t.Fatal(err)
		}
		s, err := OpenStore(paths[name])
		if err != nil {
			t.Fatal(err)
		}
		if name == "current" {
			testMember(t, s, "rory")
		}
		if _, err := s.db.Exec(statement); err != nil {
			t.Fatal(err)
		}
		closeTest(t, s)
	}
	paths["new"] = filepath.Join(dir, "witmoot.db")
	for name, path := range paths {
		s, err := OpenInstance(t.Context(), path, quietUpgrade())
		if err != nil {
			t.Fatal(name, err)
		}
		closeTest(t, s)
		if found := upgradeBackups(t, path); len(found) != 0 {
			t.Error(name, found)
		}
	}
}

func TestSeveralProcessesUpgradeOneDatabaseOnce(t *testing.T) {
	t.Parallel()
	path := olderStore(t)
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			s, err := OpenInstance(t.Context(), path, quietUpgrade())
			if err != nil {
				t.Error(err)
				return
			}
			closeTest(t, s)
		})
	}
	wg.Wait()
	if found := upgradeBackups(t, path); len(found) != 1 {
		t.Fatal(found)
	}
}
