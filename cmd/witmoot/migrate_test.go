package main

import (
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"witmoot/internal/forum"
	"witmoot/internal/instance"
)

// olderInstance is an instance with an owner, as schema 35 left it.
func olderInstance(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "witmoot.db")
	s, err := forum.OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateOwner(t.Context(), "host", "hash"); err != nil {
		t.Fatal(err)
	}
	closeTest(t, s)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer closeTest(t, db)
	if _, err := db.Exec("ALTER TABLE api_keys DROP COLUMN terms; PRAGMA user_version=35"); err != nil {
		t.Fatal(err)
	}
	return dir
}

func schemaVersion(t *testing.T, dir string) (n int) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, "witmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer closeTest(t, db)
	if err := db.QueryRow("PRAGMA user_version").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func quietEnvironment(t *testing.T, dir string) {
	t.Helper()
	for _, key := range []string{"WITMOOT_IMVAULT_URL", "WITMOOT_TRUSTED_PROXIES", "WITMOOT_HOME_HTTP", "WITMOOT_NAME", "WITMOOT_SMTP_HOST", "WITMOOT_SMTP_FROM", "WITMOOT_SMTP_TLS", "WITMOOT_SMTP_PORT"} {
		t.Setenv(key, "")
	}
	t.Setenv("WITMOOT_SECURE_COOKIES", "false")
	t.Setenv("WITMOOT_BACKUP_INTERVAL", "0")       // Daily backups being off does not turn this one off.
	t.Setenv("WITMOOT_BASE_URL", "not-an-address") // Stops the server after the database opens.
	t.Setenv("WITMOOT_DATA_DIR", dir)
}

// Whichever command upgrades the database, the backup comes first.
func TestEveryUpgradeBacksUpAnOlderDatabase(t *testing.T) {
	for name, fail := range map[string]string{"serve": "WITMOOT_BASE_URL", "migrate": ""} {
		t.Run(name, func(t *testing.T) {
			dir := olderInstance(t)
			quietEnvironment(t, dir)
			if err := runCommand([]string{name}, strings.NewReader(""), io.Discard); fail == "" && err != nil || fail != "" && (err == nil || !strings.Contains(err.Error(), fail)) {
				t.Fatal(err)
			}
			found, err := filepath.Glob(filepath.Join(dir, "backups", "witmoot-before-*-from-schema-35-*"))
			if err != nil || len(found) != 1 || schemaVersion(t, dir) <= 35 {
				t.Fatal(found, err, schemaVersion(t, dir))
			}
		})
	}
}

func TestMigrateWithoutBackup(t *testing.T) {
	dir := olderInstance(t)
	quietEnvironment(t, dir)
	command := func(args ...string) error { return runCommand(args, strings.NewReader(""), io.Discard) }
	// Something that is not a private directory stands where backups go.
	if err := os.WriteFile(filepath.Join(dir, "backups"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"serve", "migrate"} {
		if err := command(name); err == nil || !strings.Contains(err.Error(), "the database was not changed") || !strings.Contains(err.Error(), `run "witmoot migrate --without-backup" once`) {
			t.Fatal(name, err)
		}
	}
	for _, argument := range []string{"now", "--no-backup"} {
		if err := command("migrate", argument); err == nil {
			t.Fatal("accepted", argument)
		}
	}
	server, err := instance.AcquireServer(filepath.Join(dir, "witmoot.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := command("migrate", "--without-backup"); err == nil || !strings.Contains(err.Error(), "stop Witmoot") {
		t.Fatal(err)
	}
	if n := schemaVersion(t, dir); n != 35 {
		t.Fatalf("schema %d after refusing", n)
	}
	closeTest(t, server)
	if err := command("migrate", "--without-backup"); err != nil {
		t.Fatal(err)
	}
	if n := schemaVersion(t, dir); n <= 35 {
		t.Fatalf("schema %d after upgrading", n)
	}
	missing := t.TempDir()
	t.Setenv("WITMOOT_DATA_DIR", missing)
	if err := command("migrate"); err == nil {
		t.Fatal("upgraded an instance that does not exist")
	}
	if _, err := os.Stat(filepath.Join(missing, "witmoot.db")); !os.IsNotExist(err) {
		t.Fatal("created an instance", err)
	}
}

// Docker counts failed health checks only after the start period, so a long
// backup before an upgrade must fit in it.
func TestContainerWaitsForAnUpgradeBackup(t *testing.T) {
	period := regexp.MustCompile(`--start-period=(\S+)`)
	for _, name := range []string{"Dockerfile", "Dockerfile.release"} {
		text, err := os.ReadFile(filepath.Join("..", "..", name)) // #nosec G304 -- fixed names
		if err != nil {
			t.Fatal(err)
		}
		found := period.FindSubmatch(text)
		if found == nil {
			t.Fatal(name, "has no start period")
		}
		if d, err := time.ParseDuration(string(found[1])); err != nil || d < 10*time.Minute {
			t.Errorf("%s waits only %s", name, found[1])
		}
	}
}
