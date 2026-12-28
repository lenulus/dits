package sqlite

import (
	"context"
	"database/sql"

	"github.com/lenulus/dits/internal/store"
)

// querier is what a database and a transaction in it have in common.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type transaction interface {
	querier
	Commit() error
	Rollback() error
}

// begin starts a transaction, or joins the one the store is in.
func (s *Store) begin(ctx context.Context) (transaction, error) {
	if s.q != querier(s.db) {
		return joined{s.q}, nil
	}
	return s.db.BeginTx(ctx, nil)
}

// joined is part of a larger transaction, which alone commits or rolls back.
type joined struct{ querier }

func (joined) Commit() error   { return nil }
func (joined) Rollback() error { return nil }

// InTx runs f with a store whose every read and write is part of one
// transaction. If f fails, nothing that it wrote remains. The store passed to f
// must not be used after f returns.
func (s *Store) InTx(ctx context.Context, f func(store.DB) error) error {
	tx, err := s.begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := f(&Store{db: s.db, q: tx}); err != nil {
		return err
	}
	return tx.Commit()
}
