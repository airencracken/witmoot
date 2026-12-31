package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/airencracken/comfylib/autobackup"

	"witmoot/internal/forum"
	"witmoot/internal/instance"
)

// openInstance opens the live instance, whose older database is backed up
// before it is upgraded.
func openInstance(ctx context.Context, path string, withoutBackup bool) (*forum.Store, error) {
	return forum.OpenInstance(ctx, path, autobackup.Upgrade{
		Version: buildVersion(), Command: "witmoot migrate --without-backup",
		WithoutBackup: withoutBackup, Logger: slog.Default(),
	})
}

// migrateDatabase does what starting the server does to an older database, then
// exits. It is the only way to skip the backup, so that never outlasts one
// upgrade.
func migrateDatabase(args []string, out io.Writer) error {
	flags := commandFlags("migrate", out)
	withoutBackup := flags.Bool("without-backup", false, "upgrade even though no backup can be made")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("usage: witmoot migrate [--without-backup]")
	}
	directory, err := servicePaths().DataDir("WITMOOT_DATA_DIR")
	if err != nil {
		return err
	}
	path := filepath.Join(directory, "witmoot.db")
	if _, err := os.Stat(path); err != nil {
		return fmt.Errorf("open existing database: %w", err)
	}
	lock, err := instance.Acquire(path, true)
	if err != nil {
		return err
	}
	defer lock.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	store, err := openInstance(ctx, path, *withoutBackup)
	if err != nil {
		return err
	}
	defer closeStore(store)
	_, err = fmt.Fprintln(out, "The database is ready for Witmoot "+buildVersion()+".")
	return err
}
