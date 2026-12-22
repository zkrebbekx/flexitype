// Package feed serves the ordered event log to pull consumers: cursor
// pages over expanded envelopes, an SSE-friendly tail, and named
// compare-and-swap cursors so a replicated consuming service reads as one
// logical consumer. Design: docs/design/event-delivery.md.
package feed

import (
	"context"
	"errors"
	"regexp"
	"time"

	"github.com/zkrebbekx/flexitype/application/fieldacl"
	"github.com/zkrebbekx/flexitype/application/uow"
	domainerrors "github.com/zkrebbekx/flexitype/domain/errors"
	"github.com/zkrebbekx/flexitype/domain/valueobjects"
	"github.com/zkrebbekx/flexitype/pkg/events"
)

// ErrCursorConflict is returned when a compare-and-swap commit loses the
// race — another consumer replica advanced the cursor first.
var ErrCursorConflict = errors.New("feed: cursor position changed since read")

// ErrGone is returned when a cursor points before the retention floor:
// events were pruned, so the consumer must re-baseline instead of
// silently missing history.
var ErrGone = errors.New("feed: cursor older than retention; re-baseline required")

var consumerPattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{1,63}$`)

// Event is one feed entry.
type Event struct {
	Seq      int64           `json:"seq"`
	Envelope events.Envelope `json:"envelope"`
}

// Store reads the expanded event log.
type Store interface {
	// List returns events with feed_seq > after for the tenant, in feed
	// order, optionally filtered by event type.
	List(ctx context.Context, tenant valueobjects.TenantID, after int64, types []string, limit int) ([]Event, error)

	// Floor returns the smallest retained feed_seq for the tenant (0 when
	// no events are retained).
	Floor(ctx context.Context, tenant valueobjects.TenantID) (int64, error)

	// Prune deletes expanded envelopes recorded before the cutoff whose
	// deliveries have all settled. Returns rows removed.
	Prune(ctx context.Context, cutoff time.Time) (int, error)

	// DeadLetterStranded marks as DEAD the pending deliveries of a
	// subscription that has been inactive since before the cutoff.
	//
	// Deactivating a subscription rests its backlog: the rows stay pending so
	// reactivating resumes them. Nothing owned them after that. ClaimDue skips
	// an inactive subscription, so they never transition; the envelope prune
	// keeps any envelope with a pending delivery; and the dead-letter and
	// parked prunes look at other states. A deactivated subscription therefore
	// pinned its backlog, and its envelopes, for ever — retention stopped
	// bounding the largest table, and the pinned set grew with every
	// deactivation.
	//
	// Dead is the right terminus rather than a delete: it keeps the redrive
	// path (reactivate, then RedeliverDead), and the existing dead-letter
	// prune then reclaims the rows on its own schedule, which reclaims their
	// envelopes in the pass after that.
	DeadLetterStranded(ctx context.Context, cutoff time.Time) (int, error)

	// PruneDeadLetters deletes DEAD delivery rows older than the cutoff, so
	// their envelopes become prunable. Returns rows removed.
	//
	// The envelope prune deliberately keeps anything a dead delivery still
	// references — the evidence an operator needs in order to redrive it —
	// but nothing else ever deleted a dead row, so a single decommissioned
	// endpoint pinned its envelopes for ever and FLEXITYPE_EVENT_RETENTION
	// stopped bounding the outbox or the feed at all. The bound has to exist
	// somewhere; it exists here, well past the attempt window.
	PruneDeadLetters(ctx context.Context, cutoff time.Time) (int, error)

	// PruneParked deletes envelopes that were parked before the cutoff.
	// Returns rows removed.
	//
	// A parked envelope has no feed_seq, so the envelope prune never
	// reached it and one poisonous event type could grow the outbox for
	// ever. The bound has to exist somewhere; it exists here, under its own
	// long retention. Deleting a parked envelope is DELIBERATE data loss —
	// the event was never delivered and never will be — so the retention is
	// far past the window in which an operator should have noticed the
	// parked gauge and redriven.
	PruneParked(ctx context.Context, cutoff time.Time) (int, error)
}

// CursorStore persists named consumer cursors.
type CursorStore interface {
	Get(ctx context.Context, tenant valueobjects.TenantID, consumer string) (int64, error)
	// Commit advances the cursor with compare-and-swap: it fails with
	// ErrCursorConflict unless the stored position equals expected.
	Commit(ctx context.Context, tenant valueobjects.TenantID, consumer string, position, expected int64, now time.Time) error
}

// Interactor implements the feed usecases.
type Interactor struct {
	store   Store
	cursors CursorStore
	acl     *fieldacl.Resolver
	now     func() time.Time
}

// NewInteractor wires the feed usecases. The resolver applies the field ACL
// to value payloads; pass nil to serve the feed unfiltered, which is only
// correct when every caller of this interactor is already privileged.
func NewInteractor(store Store, cursors CursorStore, acl *fieldacl.Resolver) *Interactor {
	return &Interactor{store: store, cursors: cursors, acl: acl, now: uow.UTCNow}
}

// ListInput is one feed page request.
type ListInput struct {
	After int64
	Types []string
	Limit int
}

// ListOutput is one feed page.
type ListOutput struct {
	Items []Event `json:"items"`
	// NextCursor feeds the following request's After; equals After when
	// the page is empty.
	NextCursor int64 `json:"next_cursor"`
}

// List pages the event log. Returns ErrGone when After points before the
// retention floor.
func (i *Interactor) List(ctx context.Context, in ListInput) (*ListOutput, error) {
	if in.After < 0 {
		return nil, domainerrors.NewValidation("after must not be negative")
	}
	limit := in.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	tenant := uow.TenantFromContext(ctx)

	if in.After > 0 {
		floor, err := i.store.Floor(ctx, tenant)
		if err != nil {
			return nil, err
		}
		// A cursor strictly below floor-1 skips pruned events.
		if floor > 0 && in.After < floor-1 {
			return nil, ErrGone
		}
	}

	items, err := i.store.List(ctx, tenant, in.After, in.Types, limit)
	if err != nil {
		return nil, err
	}
	out := &ListOutput{Items: items, NextCursor: in.After}
	if len(items) > 0 {
		out.NextCursor = items[len(items)-1].Seq
	}
	if out.Items, err = i.redact(ctx, out.Items); err != nil {
		return nil, err
	}
	return out, nil
}

// Cursor returns a named consumer's committed position (0 = start).
func (i *Interactor) Cursor(ctx context.Context, consumer string) (int64, error) {
	if !consumerPattern.MatchString(consumer) {
		return 0, domainerrors.NewValidation("consumer name must be lowercase alphanumeric with _ or -, 2-64 chars")
	}
	return i.cursors.Get(ctx, uow.TenantFromContext(ctx), consumer)
}

// CommitCursor advances a named cursor via compare-and-swap. Returns
// ErrCursorConflict when another replica advanced it first.
func (i *Interactor) CommitCursor(ctx context.Context, consumer string, position, expected int64) error {
	if !consumerPattern.MatchString(consumer) {
		return domainerrors.NewValidation("consumer name must be lowercase alphanumeric with _ or -, 2-64 chars")
	}
	if position < 0 || expected < 0 {
		return domainerrors.NewValidation("cursor positions must not be negative")
	}
	if position < expected {
		return domainerrors.NewValidation("cursor cannot move backwards")
	}
	return i.cursors.Commit(ctx, uow.TenantFromContext(ctx), consumer, position, expected, i.now())
}

// redact masks the value fields of every event whose attribute the principal
// may not read. The envelope, its sequence and its identifiers stay intact so
// cursors remain gap-free and a consumer still learns that the attribute
// changed; only the value itself is replaced, and the payload carries the
// redaction marker.
//
// The SSE tail pages through List, so it inherits the same filter.
func (i *Interactor) redact(ctx context.Context, items []Event) ([]Event, error) {
	if i.acl == nil || uow.AccessFromContext(ctx).Admin || len(items) == 0 {
		return items, nil
	}
	var ids []valueobjects.AttributeDefinitionID
	for i := range items {
		e := &items[i]
		if id, ok := fieldacl.PayloadAttribute(e.Envelope.Payload); ok {
			ids = append(ids, id)
		}
	}
	readable, err := i.acl.Readable(ctx, ids)
	if err != nil {
		return nil, err
	}
	for idx := range items {
		id, ok := fieldacl.PayloadAttribute(items[idx].Envelope.Payload)
		if !ok || readable[id.String()] {
			continue
		}
		masked, err := fieldacl.MaskPayload(items[idx].Envelope.Payload)
		if err != nil {
			return nil, err
		}
		items[idx].Envelope.Payload = masked
	}
	return items, nil
}

// DefaultDeadLetterRetention bounds how long a dead delivery is kept.
//
// It is far longer than the event retention (7 days by default) because a
// dead letter is the record of a delivery that never succeeded: it must
// outlive the events it references long enough for an operator to notice and
// redrive. It is a bound, not a policy against redriving — 30 days is well
// past any attempt window.
const DefaultDeadLetterRetention = 30 * 24 * time.Hour

// DefaultParkedRetention bounds how long a parked envelope is kept before
// the pruner deletes it.
//
// Pruning a parked envelope is deliberate data loss: the event was committed
// but never delivered, and after the prune it never will be. The default is
// therefore generous — 30 days, matching the dead-letter retention and far
// past the window in which the parked gauge should have been alerted on and
// the envelopes redriven. It is a bound on unbounded growth, not a policy
// against redriving.
const DefaultParkedRetention = 30 * 24 * time.Hour

// Pruner deletes events past retention on an interval.
type Pruner struct {
	store          Store
	retention      time.Duration
	deadLetterKeep time.Duration
	parkedKeep     time.Duration
	interval       time.Duration
	onError        func(error)
	now            func() time.Time
}

// NewPruner builds a retention pruner (interval defaults to hourly).
func NewPruner(store Store, retention time.Duration, onError func(error)) *Pruner {
	return &Pruner{
		store:          store,
		retention:      retention,
		deadLetterKeep: DefaultDeadLetterRetention,
		parkedKeep:     DefaultParkedRetention,
		interval:       time.Hour,
		onError:        onError,
		now:            uow.UTCNow,
	}
}

// WithDeadLetterRetention overrides how long a dead delivery is kept before
// it stops pinning its envelope. Non-positive values are ignored.
func (p *Pruner) WithDeadLetterRetention(d time.Duration) *Pruner {
	if d > 0 {
		p.deadLetterKeep = d
	}
	return p
}

// WithParkedRetention overrides how long a parked envelope is kept before it
// is deleted. Deleting a parked envelope is deliberate data loss — keep this
// well past the alerting-and-redrive window. Non-positive values are ignored.
func (p *Pruner) WithParkedRetention(d time.Duration) *Pruner {
	if d > 0 {
		p.parkedKeep = d
	}
	return p
}

// Run prunes until ctx ends.
func (p *Pruner) Run(ctx context.Context) {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		// Stranded backlog first, so a subscription that has been off longer
		// than the retention enters the dead-letter path in this pass and
		// leaves it in a later one, instead of being pinned for ever.
		if _, err := p.store.DeadLetterStranded(ctx, p.now().Add(-p.retention)); err != nil && p.onError != nil {
			p.onError(err)
		}
		// Dead letters next: removing an expired one makes its envelope
		// eligible in the same pass, rather than an hour later.
		if _, err := p.store.PruneDeadLetters(ctx, p.now().Add(-p.deadLetterKeep)); err != nil && p.onError != nil {
			p.onError(err)
		}
		if _, err := p.store.Prune(ctx, p.now().Add(-p.retention)); err != nil && p.onError != nil {
			p.onError(err)
		}
		// Parked envelopes last: they are outside the feed_seq prune above
		// (no feed_seq), so they need their own bound, under the long parked
		// retention. This delete is deliberate data loss (see PruneParked).
		if _, err := p.store.PruneParked(ctx, p.now().Add(-p.parkedKeep)); err != nil && p.onError != nil {
			p.onError(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
