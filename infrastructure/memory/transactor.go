package memory

import (
	"context"
	"errors"
	"fmt"

	"github.com/zkrebbekx/flexitype/pkg/db"
)

// Errors that this file returns. Test for them with errors.Is.
var (
	errMemoryTransactionAlreadyFinished      = errors.New("memory: transaction already finished")
	errMemoryRollbackInsideNestedTransaction = errors.New("memory: rollback inside nested transaction")
)

// transactor satisfies db.Transactor without a database. It honours the
// commit-hook contract (pre-commit before commit, post-commit after,
// rollback hooks on abort) and — via a per-transaction undo journal — restores
// exactly the keys a rolled-back unit of work wrote, so a failed unit of work
// leaves no partial data (matching PostgreSQL atomicity) without disturbing the
// committed writes of any interleaved transaction.
type transactor struct {
	db.TxMarker

	store *Store
}

func (t *transactor) Begin(context.Context) (db.Transactor, error) {
	// A fresh undo journal per transaction: repositories bound to this tx (via
	// WithTx) record the prior value of each key they touch into it, and
	// Rollback replays it. No whole-store copy is taken.
	return &memTx{store: t.store, journal: newUndoJournal()}, nil
}

// journalOf returns the undo journal of a memory transaction, or nil when tx is
// not a memory transaction — a write made outside any transaction is not
// journalled, since there is nothing to roll back to.
func journalOf(tx db.Tx) *undoJournal {
	if t, ok := tx.(*memTx); ok {
		return t.journal
	}
	return nil
}

func (t *transactor) Commit(context.Context) error   { return db.ErrNotInTransaction }
func (t *transactor) Rollback(context.Context) error { return db.ErrNotInTransaction }

func (t *transactor) InTransaction(ctx context.Context, fn func(tx db.Transactor) error) error {
	tx, _ := t.Begin(ctx)
	if err := fn(tx); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	return tx.Commit(ctx)
}

// A hook outside a transaction is a programming defect; db.Tx has no error here.
// ast-grep-ignore: no-panic-in-library
func (t *transactor) OnPreCommit(db.Hook) { panic("memory: OnPreCommit outside transaction") }

// A hook outside a transaction is a programming defect; db.Tx has no error here.
// ast-grep-ignore: no-panic-in-library
func (t *transactor) OnPostCommit(db.Hook) { panic("memory: OnPostCommit outside transaction") }

// A hook outside a transaction is a programming defect; db.Tx has no error here.
// ast-grep-ignore: no-panic-in-library
func (t *transactor) OnRollback(db.Hook) { panic("memory: OnRollback outside transaction") }

// memTx is one logical transaction: hook bookkeeping plus the undo journal
// that reverses the data mutations its bound repositories make on rollback.
type memTx struct {
	db.TxMarker

	store    *Store
	journal  *undoJournal
	depth    int
	done     bool
	pre      []db.Hook
	post     []db.Hook
	rollback []db.Hook
}

func (t *memTx) Begin(context.Context) (db.Transactor, error) {
	if t.done {
		return nil, errMemoryTransactionAlreadyFinished
	}
	t.depth++
	return t, nil
}

func (t *memTx) Commit(ctx context.Context) error {
	if t.done {
		return errMemoryTransactionAlreadyFinished
	}
	if t.depth > 0 {
		t.depth--
		return nil
	}
	for _, h := range t.pre {
		if err := h(ctx); err != nil {
			_ = t.Rollback(ctx)
			return fmt.Errorf("pre-commit hook: %w", err)
		}
	}
	t.done = true
	// Release the media-key locks BEFORE the post-commit hooks run, matching
	// pg_advisory_xact_lock (released at COMMIT). A post-commit blob-GC hook
	// of this same transaction may need to take a lock this transaction held.
	if t.store != nil {
		t.store.releaseMediaKeys(t.journal)
	}
	var errs []error
	for _, h := range t.post {
		if err := h(ctx); err != nil {
			errs = append(errs, fmt.Errorf("post-commit hook: %w", err))
		}
	}
	return errors.Join(errs...)
}

func (t *memTx) Rollback(ctx context.Context) error {
	if t.done {
		return nil
	}
	// A nested rollback only unwinds one nesting level; the outermost frame
	// performs the actual undo. Mirrors the SQL transactor's depth guard, which
	// the snapshot-based memTx used to ignore.
	if t.depth > 0 {
		t.depth--
		return errMemoryRollbackInsideNestedTransaction
	}
	t.done = true
	// Undo only the keys this transaction wrote (its journal), then run the
	// rollback observers. Restoring just those keys — not the whole store —
	// preserves any writes a concurrently interleaved transaction has committed.
	if t.store != nil && t.journal != nil {
		t.store.rollback(t.journal)
	}
	// A rolled-back transaction frees its media-key locks too, before its
	// rollback hooks run — the same release point Commit uses.
	if t.store != nil {
		t.store.releaseMediaKeys(t.journal)
	}
	var errs []error
	for _, h := range t.rollback {
		if err := h(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (t *memTx) InTransaction(ctx context.Context, fn func(tx db.Transactor) error) error {
	tx, err := t.Begin(ctx)
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback(ctx)
		return err
	}
	return tx.Commit(ctx)
}

func (t *memTx) OnPreCommit(h db.Hook)  { t.pre = append(t.pre, h) }
func (t *memTx) OnPostCommit(h db.Hook) { t.post = append(t.post, h) }
func (t *memTx) OnRollback(h db.Hook)   { t.rollback = append(t.rollback, h) }
