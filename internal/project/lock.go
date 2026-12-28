package project

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// Lock waits until no other process or goroutine holds this project's lock, and
// takes it. Checking an item's state and then changing it takes several
// statements, which must not mix with someone else's.
//
// The lock is an open transaction on an empty database of its own: it works on
// every platform, and is given up if the process dies.
func (p *Project) Lock(ctx context.Context) (unlock func(), err error) {
	db, err := sql.Open("sqlite", filepath.Join(p.Root, DitsDir, "lock.db")+"?_pragma=busy_timeout(30000)&_txlock=immediate")
	if err != nil {
		return nil, fmt.Errorf("locking the project: %w", err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("locking the project: %w", err)
	}
	return func() {
		_ = tx.Rollback()
		db.Close()
	}, nil
}
