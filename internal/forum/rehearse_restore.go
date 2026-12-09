// SPDX-License-Identifier: AGPL-3.0-or-later

package forum

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"

	"github.com/airencracken/comfylib/autobackup"
)

// RehearseRestore copies a completed SQLite snapshot and its optional Imvault
// key, applies the normal offline migrations and verifies the result.
func RehearseRestore(ctx context.Context, input, scratch string, limit int64) (err error) {
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(input + suffix); !errors.Is(err, os.ErrNotExist) {
			return errors.New("database has SQLite sidecars; use a completed snapshot")
		}
	}
	dir, err := os.MkdirTemp(scratch, "witmoot-rehearsal-")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	path := filepath.Join(dir, "witmoot.db")
	if err := autobackup.CopyPrivate(ctx, input, path, limit); err != nil {
		return err
	}
	key, err := rehearsalImvaultKey(ctx, filepath.Join(filepath.Dir(input), "imvault.key"), dir)
	if err != nil {
		return err
	}
	if err := validateBackup(ctx, path); err != nil {
		return fmt.Errorf("invalid Witmoot snapshot: %w", err)
	}
	if err := requireWitmootSchema(ctx, path); err != nil {
		return err
	}

	s, err := OpenStore(path)
	if err != nil {
		return fmt.Errorf("migrate restored snapshot: %w", err)
	}
	if err := s.Close(); err != nil {
		return err
	}
	if err := validateBackup(ctx, path); err != nil {
		return fmt.Errorf("read migrated snapshot: %w", err)
	}
	return validateSnapshotConnections(ctx, path, key)
}

func requireWitmootSchema(ctx context.Context, path string) error {
	u := url.URL{Scheme: "file", Path: path, RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	defer db.Close()
	var version, users, posts int
	if err := db.QueryRowContext(ctx,
		"SELECT user_version,(SELECT count(*) FROM users),(SELECT count(*) FROM posts) FROM pragma_user_version").Scan(&version, &users, &posts); err != nil {
		return fmt.Errorf("read Witmoot snapshot: %w", err)
	}
	if version < 1 || version > len(migrationFiles) {
		return fmt.Errorf("unsupported Witmoot database schema %d", version)
	}
	return nil
}

func rehearsalImvaultKey(ctx context.Context, source, dir string) ([]byte, error) {
	keyFile := filepath.Join(dir, "imvault.key")
	err := autobackup.CopyPrivate(ctx, source, keyFile, 32)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	key, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, err
	}
	if len(key) != 32 {
		return nil, errors.New("Imvault connection key must be 32 bytes")
	}
	return key, nil
}
