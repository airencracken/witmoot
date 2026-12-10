package forum

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
)

// Running every migration is most of the cost of a test that only needs an
// empty, current forum, and under the race detector it dominates the suite.
// openMigratedStore migrates one template per test binary with OpenStore,
// keeps its bytes, and writes a copy for each caller before opening it with
// OpenStore again. That second OpenStore finds the schema current, so the
// caller gets what OpenStore returns when an empty, current forum restarts.
// Tests of migrations themselves keep calling OpenStore on an empty or older
// file.
var migratedTemplate struct {
	once  sync.Once
	bytes []byte
	err   error
}

// openMigratedStore writes a migrated copy of an empty forum to path, which
// must not exist yet, and opens it with OpenStore.
func openMigratedStore(path string) (*Store, error) {
	migratedTemplate.once.Do(func() { migratedTemplate.bytes, migratedTemplate.err = buildMigratedTemplate() })
	if migratedTemplate.err != nil {
		return nil, migratedTemplate.err
	}
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, err
	}
	_, err = file.Write(migratedTemplate.bytes)
	if err = errors.Join(err, file.Close()); err != nil {
		return nil, err
	}
	return OpenStore(path)
}

// buildMigratedTemplate migrates a forum in a scratch directory and returns
// its bytes, with the write-ahead log folded in, then removes the directory.
func buildMigratedTemplate() (_ []byte, err error) {
	dir, err := os.MkdirTemp("", "witmoot-migrated-")
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	path := filepath.Join(dir, "template.db")
	s, err := OpenStore(path)
	if err != nil {
		return nil, err
	}
	// OpenStore records when analytics began; forget it so each copy's own
	// OpenStore records its own time, as for a new forum.
	_, err = s.db.Exec("DELETE FROM comfy_analytics_meta")
	if err == nil {
		_, err = s.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	}
	if err = errors.Join(err, s.Close()); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}
