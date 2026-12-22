package postgres

import (
	"context"
	"fmt"
	"time"

	"github.com/lib/pq"

	"github.com/zkrebbekx/flexitype/application/feed"
	"github.com/zkrebbekx/flexitype/domain/valueobjects"
	"github.com/zkrebbekx/flexitype/pkg/db"
)

// feedStore reads the expanded event log for pull consumers.
type feedStore struct {
	q db.QueryExecer
}

// NewFeedStore builds the events-feed adapter.
func NewFeedStore(q db.QueryExecer) feed.Store {
	return &feedStore{q: q}
}

func (s *feedStore) List(ctx context.Context, tenant valueobjects.TenantID, after int64, types []string, limit int) ([]feed.Event, error) {
	query := `SELECT feed_seq, id, tenant_id, actor, event_type, aggregate_type, aggregate_id,
	        payload::text AS payload, occurred_at, recorded_at, type_definition_id, entity_id
	 FROM flexitype_event_outbox
	 WHERE tenant_id = ? AND feed_seq > ?`
	args := []any{tenant.String(), after}
	if len(types) > 0 {
		query += ` AND event_type = ANY(?)`
		args = append(args, pq.Array(types))
	}
	query += ` ORDER BY feed_seq LIMIT ?`
	args = append(args, limit)

	var rows []struct {
		outboxRow

		FeedSeq int64 `db:"feed_seq"`
	}
	if err := s.q.SelectContext(ctx, &rows, bind(query), args...); err != nil {
		return nil, fmt.Errorf("list feed events: %w", err)
	}

	out := make([]feed.Event, 0, len(rows))
	for i := range rows {
		r := &rows[i]
		out = append(out, feed.Event{Seq: r.FeedSeq, Envelope: envelopeFrom(r.outboxRow)})
	}
	return out, nil
}

func (s *feedStore) Floor(ctx context.Context, tenant valueobjects.TenantID) (int64, error) {
	var floor int64
	err := s.q.GetContext(ctx, &floor, bind(
		`SELECT COALESCE(min(feed_seq), 0) FROM flexitype_event_outbox
		 WHERE tenant_id = ? AND feed_seq IS NOT NULL`), tenant.String())
	if err != nil {
		return 0, fmt.Errorf("feed floor: %w", err)
	}
	return floor, nil
}

// pruneBatch bounds one DELETE. The pruner used to issue a single unbounded
// statement per hour: on a busy deployment that is one long transaction
// holding locks on a large slice of the outbox and cascading into every
// matching delivery row, which is exactly the shape that stalls writers.
const pruneBatch = 5000

func (s *feedStore) Prune(ctx context.Context, cutoff time.Time) (int, error) {
	// Deliveries cascade with their envelope, so an envelope is only
	// deletable once none of its deliveries still needs it.
	//
	// pending and inflight keep it alive until they settle. DEAD keeps it
	// alive too, and that is the point: a dead letter is the record of a
	// delivery that never succeeded, and it used to vanish with its envelope
	// at the retention cutoff — so the evidence an operator needs in order to
	// redrive it was deleted on a timer.
	total := 0
	for {
		res, err := s.q.ExecContext(ctx, bind(
			`DELETE FROM flexitype_event_outbox
			  WHERE id IN (
			      SELECT o.id FROM flexitype_event_outbox o
			       WHERE o.feed_seq IS NOT NULL AND o.recorded_at < ?
			         AND NOT EXISTS (SELECT 1 FROM flexitype_webhook_delivery d
			                          WHERE d.envelope_id = o.id
			                            AND d.status IN ('pending', 'inflight', 'dead'))
			       ORDER BY o.recorded_at
			       LIMIT ?)`), cutoff, pruneBatch)
		if err != nil {
			return total, fmt.Errorf("prune events: %w", err)
		}
		n, _ := res.RowsAffected()
		total += int(n)
		if int(n) < pruneBatch {
			return total, nil
		}
		// Give other writers a turn between batches, and stop promptly when
		// the process is shutting down.
		if done(ctx) {
			return total, nil
		}
	}
}

// PruneParked deletes envelopes parked before the cutoff, in bounded
// batches. Parked rows never got a feed_seq, so the envelope prune above
// never reached them and nothing else bounded them.
//
// There is no delivery-row guard: a parked envelope was never expanded, so
// no flexitype_webhook_delivery row can reference it. The cutoff is on
// parked_at — the clock starts when retries were exhausted, not when the
// event happened — so a redriven-then-reparked envelope earns a fresh
// retention window.
//
// This delete is DELIBERATE data loss: the envelope was committed and never
// delivered, and after this it never will be. The retention default (30
// days, see feed.DefaultParkedRetention) exists to make that loss a decision
// an operator had a month of a non-zero flexitype_outbox_parked gauge to
// prevent.
func (s *feedStore) PruneParked(ctx context.Context, cutoff time.Time) (int, error) {
	total := 0
	for {
		res, err := s.q.ExecContext(ctx, bind(
			`DELETE FROM flexitype_event_outbox
			  WHERE id IN (
			      SELECT id FROM flexitype_event_outbox
			       WHERE parked_at IS NOT NULL AND parked_at < ?
			       ORDER BY id
			       LIMIT ?)`), cutoff, pruneBatch)
		if err != nil {
			return total, fmt.Errorf("prune parked envelopes: %w", err)
		}
		n, _ := res.RowsAffected()
		total += int(n)
		if int(n) < pruneBatch {
			return total, nil
		}
		if done(ctx) {
			return total, nil
		}
	}
}

// cursorStore persists named feed cursors.
type cursorStore struct {
	q db.QueryExecer
}

// NewCursorStore builds the feed-cursor adapter.
func NewCursorStore(q db.QueryExecer) feed.CursorStore {
	return &cursorStore{q: q}
}

func (s *cursorStore) Get(ctx context.Context, tenant valueobjects.TenantID, consumer string) (int64, error) {
	var position int64
	err := s.q.GetContext(ctx, &position, bind(
		`SELECT position FROM flexitype_event_cursor WHERE tenant_id = ? AND consumer = ?`),
		tenant.String(), consumer)
	if isNoRows(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("get cursor: %w", err)
	}
	return position, nil
}

func (s *cursorStore) Commit(ctx context.Context, tenant valueobjects.TenantID, consumer string, position, expected int64, now time.Time) error {
	if expected == 0 {
		// First commit may create the row; the CAS guard still applies if
		// another replica created it with a different position first.
		res, err := s.q.ExecContext(ctx, bind(`INSERT INTO flexitype_event_cursor
		   (tenant_id, consumer, position, updated_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT (tenant_id, consumer) DO UPDATE
		   SET position = EXCLUDED.position, updated_at = EXCLUDED.updated_at
		   WHERE flexitype_event_cursor.position = 0`),
			tenant.String(), consumer, position, now)
		if err != nil {
			return fmt.Errorf("commit cursor: %w", err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return feed.ErrCursorConflict
		}
		return nil
	}

	res, err := s.q.ExecContext(ctx, bind(`UPDATE flexitype_event_cursor
	 SET position = ?, updated_at = ?
	 WHERE tenant_id = ? AND consumer = ? AND position = ?`),
		position, now, tenant.String(), consumer, expected)
	if err != nil {
		return fmt.Errorf("commit cursor: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return feed.ErrCursorConflict
	}
	return nil
}

// PruneDeadLetters deletes dead delivery rows older than the cutoff, in
// bounded batches, so their envelopes become prunable.
//
// The envelope prune keeps anything a dead delivery references, which is
// right — the dead letter is the evidence an operator needs in order to
// redrive it — but nothing else ever deleted a dead row. A single
// decommissioned endpoint therefore pinned its envelopes for ever, and
// FLEXITYPE_EVENT_RETENTION stopped bounding the outbox (described in
// migration 000025 as "the largest table in an event-heavy deployment") or
// the events feed. Nothing surfaced it: the deployment looked healthy until
// the table did.
//
// The cutoff is on updated_at, which is when the delivery last failed, so the
// clock starts when the row went dead rather than when the event happened.
// DeadLetterStranded marks the pending backlog of a long-inactive
// subscription as dead, so retention can reach it.
//
// updated_at is the row's own clock: a delivery rested by a deactivation stops
// being touched, so it ages from the moment the subscription went off. A
// subscription reactivated inside the window keeps its backlog untouched and
// resumes exactly as before.
func (s *feedStore) DeadLetterStranded(ctx context.Context, cutoff time.Time) (int, error) {
	total := 0
	for {
		res, err := s.q.ExecContext(ctx, bind(
			`UPDATE flexitype_webhook_delivery
			    SET status = 'dead', updated_at = now()
			  WHERE id IN (
			      SELECT d.id FROM flexitype_webhook_delivery d
			       WHERE d.status = 'pending' AND d.updated_at < ?
			         AND NOT EXISTS (SELECT 1 FROM flexitype_webhook_subscription s
			                          WHERE s.id = d.subscription_id AND s.active)
			       ORDER BY d.updated_at
			       LIMIT ?)`), cutoff, pruneBatch)
		if err != nil {
			return total, fmt.Errorf("dead-letter stranded deliveries: %w", err)
		}
		n, _ := res.RowsAffected()
		total += int(n)
		if int(n) < pruneBatch {
			return total, nil
		}
		if done(ctx) {
			return total, nil
		}
	}
}

func (s *feedStore) PruneDeadLetters(ctx context.Context, cutoff time.Time) (int, error) {
	total := 0
	for {
		res, err := s.q.ExecContext(ctx, bind(
			`DELETE FROM flexitype_webhook_delivery
			  WHERE id IN (
			      SELECT id FROM flexitype_webhook_delivery
			       WHERE status = 'dead' AND updated_at < ?
			       ORDER BY updated_at
			       LIMIT ?)`), cutoff, pruneBatch)
		if err != nil {
			return total, fmt.Errorf("prune dead letters: %w", err)
		}
		n, _ := res.RowsAffected()
		total += int(n)
		if int(n) < pruneBatch {
			return total, nil
		}
		if done(ctx) {
			return total, nil
		}
	}
}

// done reports whether ctx is cancelled. A batch loop checks it between
// batches and stops with the work done so far, which is not an error.
func done(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return true
	default:
		return false
	}
}
