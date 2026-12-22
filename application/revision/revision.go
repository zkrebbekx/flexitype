// Package revision versions the ENTITY, not just the schema: a revision is
// an immutable snapshot of all of an entity's live attribute values at a
// point in time. Revisions support point-in-time reads, diffing and
// restore (which creates new forward state and never mutates history) — the
// object-versioning model PLM-class systems are built around.
package revision

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/zkrebbekx/flexitype/application/appctx"
	"github.com/zkrebbekx/flexitype/application/fieldacl"
	"github.com/zkrebbekx/flexitype/application/uow"
	domainattribute "github.com/zkrebbekx/flexitype/domain/attribute"
	domainerrors "github.com/zkrebbekx/flexitype/domain/errors"
	domaintypedef "github.com/zkrebbekx/flexitype/domain/typedef"
	"github.com/zkrebbekx/flexitype/domain/valueobjects"
	"github.com/zkrebbekx/flexitype/pkg/db"
	"github.com/zkrebbekx/flexitype/pkg/ulid"
)

// Value is one attribute's value captured in a revision. DataType is
// retained so a restore can reconstruct the typed value from its string form.
// Locale and Channel preserve the value's scope so scoped (localized /
// per-channel) values restore, diff and read back at the exact scope they
// were captured in rather than collapsing onto the base value.
type Value struct {
	AttributeDefinitionID string `json:"attribute_definition_id"`
	InternalName          string `json:"internal_name"`
	DisplayName           string `json:"display_name"`
	DataType              string `json:"data_type"`
	Locale                string `json:"locale,omitempty"`
	Channel               string `json:"channel,omitempty"`
	// Value is the display form (Value.String) — what the console and the
	// diff show. It is lossy for structured types and must not be used to
	// reconstruct a value; Typed is what a restore reads.
	Value string `json:"value"`
	// Typed is the self-describing round-trippable form (Value.MarshalTyped).
	//
	// It exists because the display form is not JSON for two data types:
	// media renders as a bare object key and quantity as "10 kg", and feeding
	// either back through the import decoder fails — so restoring ANY entity
	// holding media or a quantity aborted the whole unit of work and rolled
	// back. Revisions are the point-in-time recovery primitive, so those two
	// types had no working restore path at all.
	//
	// Absent on revisions captured before this field existed; Restore falls
	// back to the display form for those, which behaves exactly as it did.
	Typed json.RawMessage `json:"typed,omitempty"`
}

// Revision is an immutable snapshot of an entity's live values.
type Revision struct {
	ID               ulid.ID               `json:"id"`
	TenantID         valueobjects.TenantID `json:"tenant_id"`
	TypeDefinitionID string                `json:"type_definition_id"`
	EntityID         string                `json:"entity_id"`
	Seq              int                   `json:"seq"`
	Label            string                `json:"label,omitempty"`
	CreatedAt        time.Time             `json:"created_at"`
	Values           []Value               `json:"values"`
}

// Store persists entity revisions, scoped by tenant.
// Store persists revisions.
//
// Every entity-scoped method is keyed on (tenant, entity) and NOT on the type.
// An entity has exactly one anchor type at a time, but that anchor can NARROW
// — writing an inherited attribute anchors to the declaring parent, and naming
// the subtype afterwards moves the entity down. The value rows move with it;
// revision rows, keyed on the type, did not. That orphaned the history: a
// pre-narrowing revision became invisible to List and AsOf under the new
// anchor, and PurgeEntity — which purges under the new anchor — reported
// success while leaving a full snapshot of the entity's values, personal data
// included, readable through Revisions().Get.
//
// Keying on the entity removes the class rather than the instance: no type
// change can separate an entity from its own history.
type Store interface {
	// WithTx binds the store to a transaction so an erasure's revision purge
	// joins the value write's atomic unit of work — a rollback then also
	// un-does the revision delete, and the audit trail is never orphaned by a
	// value-tx abort. It mirrors the value repository's WithTx.
	WithTx(tx db.Tx) Store

	Create(ctx context.Context, r Revision) error
	Get(ctx context.Context, tenant valueobjects.TenantID, id ulid.ID) (Revision, error)
	List(ctx context.Context, tenant valueobjects.TenantID, entityID string) ([]Revision, error)
	// AsOf returns the latest revision at or before the instant, or NotFound.
	AsOf(ctx context.Context, tenant valueobjects.TenantID, entityID string, at time.Time) (Revision, error)
	// LastSeq returns the highest revision sequence for an entity, or 0.
	LastSeq(ctx context.Context, tenant valueobjects.TenantID, entityID string) (int, error)

	// LockEntitySeq serializes sequence allocation for one entity against
	// concurrent snapshots, until the caller's transaction ends.
	//
	// Seq is allocated as MAX(seq)+1. Under READ COMMITTED two concurrent
	// snapshots of the same entity both read the same MAX and both insert the
	// same seq, and the readers order by seq alone — so a point-in-time read
	// or a restore then selects whichever row Postgres returns first, which can
	// differ between replicas and between runs. That is the worst property for
	// a recovery primitive, because it is the operation an operator reaches for
	// when they already have a problem.
	LockEntitySeq(ctx context.Context, tenant valueobjects.TenantID, entityID string) error

	// PurgeEntity HARD-deletes every revision of one entity — the
	// right-to-erasure primitive — and returns the number of rows removed.
	PurgeEntity(ctx context.Context, tenant valueobjects.TenantID, entityID string) (int, error)

	// PurgeTenant HARD-deletes every revision of a tenant, returning the row
	// count.
	PurgeTenant(ctx context.Context, tenant valueobjects.TenantID) (int, error)
}

// SnapshotApplier applies a target value set to an entity in one unit of
// work — the write half of a restore, kept in the value interactor so it
// reuses the full validation path. Each SnapshotCell is a raw string value
// plus the data type to interpret it.
type SnapshotApplier interface {
	ApplySnapshot(ctx context.Context, typeDefID, entityID string, cells []SnapshotCell) error
}

// SnapshotCell is one attribute value to restore, at its captured scope.
type SnapshotCell struct {
	AttributeDefinitionID string
	DataType              string
	Locale                string
	Channel               string
	// Value is the display form, used only when Typed is absent (a revision
	// captured before the typed form existed).
	Value string
	// Typed is the round-trippable form. When set it is authoritative.
	Typed json.RawMessage
}

// Interactor implements the entity-revision usecases.
type Interactor struct {
	unit     uow.UnitOfWork
	store    Store
	typeDefs domaintypedef.Repository
	attrs    domainattribute.Repository
	values   appctx.ValueReader
	applier  SnapshotApplier
	now      func() time.Time
}

// NewInteractor wires the entity-revision usecases.
func NewInteractor(
	unit uow.UnitOfWork,
	store Store,
	typeDefs domaintypedef.Repository,
	attrs domainattribute.Repository,
	values appctx.ValueReader,
	applier SnapshotApplier,
	now func() time.Time,
) *Interactor {
	if now == nil {
		now = uow.UTCNow
	}
	return &Interactor{unit: unit, store: store, typeDefs: typeDefs, attrs: attrs, values: values, applier: applier, now: now}
}

// Create captures the entity's current live values as a new revision.
//
// As in List: the type is validated, the entity is the key. The capture reads
// the entity's values with no type filter, so a capture after the anchor
// narrows still records the full entity.
func (i *Interactor) Create(ctx context.Context, rawTypeID, entityID, label string) (*Revision, error) {
	tenant, err := i.resolveEntity(ctx, rawTypeID, entityID)
	if err != nil {
		return nil, err
	}
	values, err := i.snapshotValues(ctx, tenant, entityID)
	if err != nil {
		return nil, err
	}
	// Allocating the sequence and inserting the row must be one atomic step.
	// The lock is transaction-scoped, so it only serializes writers if the
	// allocation and the insert share a transaction — outside one, each
	// statement is its own transaction and the lock is released before the
	// insert, which is no protection at all.
	var rev Revision
	err = i.unit.Execute(ctx, func(tx db.Transactor, _ *uow.Collector) (err error) {
		store := i.store.WithTx(tx)
		err = store.LockEntitySeq(ctx, tenant, entityID)
		if err != nil {
			return err
		}
		last, err := store.LastSeq(ctx, tenant, entityID)
		if err != nil {
			return err
		}
		rev = Revision{
			ID:               ulid.New(),
			TenantID:         tenant,
			TypeDefinitionID: rawTypeID,
			EntityID:         entityID,
			Seq:              last + 1,
			Label:            label,
			CreatedAt:        i.now(),
			Values:           values,
		}
		return store.Create(ctx, rev)
	})
	if err != nil {
		return nil, err
	}
	return &rev, nil
}

// List returns an entity's revisions, newest first, without value payloads.
//
// The type in the path is VALIDATED but is not the lookup key: an entity's
// history is keyed on the entity, so it survives the anchor narrowing that
// used to orphan it. Validating the type keeps the route honest — a bogus or
// cross-tenant type answers with an error rather than another type's
// history — while the read still returns everything that belongs to the
// entity.
func (i *Interactor) List(ctx context.Context, rawTypeID, entityID string) ([]Revision, error) {
	tenant, err := i.resolveEntity(ctx, rawTypeID, entityID)
	if err != nil {
		return nil, err
	}
	revs, err := i.store.List(ctx, tenant, entityID)
	if err != nil {
		return nil, err
	}
	for idx := range revs {
		revs[idx].Values = nil // list is metadata only
	}
	return revs, nil
}

// Get returns one revision with its value snapshot, less the values of any
// attribute the principal may not read.
func (i *Interactor) Get(ctx context.Context, rawRevisionID string) (*Revision, error) {
	rev, err := i.getUnredacted(ctx, rawRevisionID)
	if err != nil {
		return nil, err
	}
	return i.redact(ctx, rev)
}

// AsOf returns the entity's state at an instant: the latest revision at or
// before the timestamp, with the field ACL applied.
func (i *Interactor) AsOf(ctx context.Context, rawTypeID, entityID string, at time.Time) (*Revision, error) {
	// As in List: the type is validated, the entity is the key.
	tenant, err := i.resolveEntity(ctx, rawTypeID, entityID)
	if err != nil {
		return nil, err
	}
	rev, err := i.store.AsOf(ctx, tenant, entityID, at)
	if err != nil {
		return nil, err
	}
	return i.redact(ctx, &rev)
}

// Change is one attribute's difference between two revisions, at one scope.
type Change struct {
	AttributeDefinitionID string `json:"attribute_definition_id"`
	InternalName          string `json:"internal_name"`
	Locale                string `json:"locale,omitempty"`
	Channel               string `json:"channel,omitempty"`
	Kind                  string `json:"kind"` // added | changed | removed
	Before                string `json:"before,omitempty"`
	After                 string `json:"after,omitempty"`
}

// DiffOutput lists the changes from one revision to another.
type DiffOutput struct {
	FromSeq int      `json:"from_seq"`
	ToSeq   int      `json:"to_seq"`
	Changes []Change `json:"changes"`
}

// Diff compares two revisions and lists added, changed and removed values.
func (i *Interactor) Diff(ctx context.Context, rawFrom, rawTo string) (*DiffOutput, error) {
	from, err := i.Get(ctx, rawFrom)
	if err != nil {
		return nil, err
	}
	to, err := i.Get(ctx, rawTo)
	if err != nil {
		return nil, err
	}

	// Group by (attribute, locale, channel) and compare the groups as SETS.
	//
	// Keying one Value per scope collapsed a multi-valued attribute: several
	// values of one attribute shared a map entry and only the last survived,
	// so adding or removing a member of a multi-valued attribute produced no
	// change — or, worse, a spurious "changed" between two unrelated members.
	// A scoped value still diffs independently at its own (locale, channel).
	fromByScope := groupByScope(from.Values)
	toByScope := groupByScope(to.Values)

	out := &DiffOutput{FromSeq: from.Seq, ToSeq: to.Seq, Changes: []Change{}}
	for k, tvs := range toByScope {
		out.Changes = append(out.Changes, addedOrChanged(fromByScope[k], tvs)...)
	}
	for k, fvs := range fromByScope {
		out.Changes = append(out.Changes, removed(fvs, toByScope[k])...)
	}
	slices.SortStableFunc(out.Changes, func(x, y Change) int {
		return cmp.Or(
			cmp.Compare(x.InternalName, y.InternalName),
			cmp.Compare(x.Locale, y.Locale),
			cmp.Compare(x.Channel, y.Channel),
			cmp.Compare(x.AttributeDefinitionID, y.AttributeDefinitionID),
		)
	})
	return out, nil
}

// addedOrChanged is the changes of one scope group for the values only the
// newer revision holds.
func addedOrChanged(fvs, tvs []Value) []Change {
	var out []Change
	for i := range tvs {
		tv := &tvs[i]
		if containsValue(fvs, tv.Value) {
			continue
		}
		kind, before := "added", ""
		// A single-valued attribute reads better as "changed": there is
		// exactly one value on each side, so naming the one it replaced is
		// the useful report.
		if len(tvs) == 1 && len(fvs) == 1 {
			kind, before = "changed", fvs[0].Value
		}
		out = append(out, change(*tv, kind, before, tv.Value))
	}
	return out
}

// removed is the changes of one scope group for the values only the older
// revision holds.
func removed(fvs, tvs []Value) []Change {
	// A single value on each side was already reported as the "changed" half
	// by addedOrChanged.
	if len(tvs) == 1 && len(fvs) == 1 {
		return nil
	}
	var out []Change
	for i := range fvs {
		fv := &fvs[i]
		if !containsValue(tvs, fv.Value) {
			out = append(out, change(*fv, "removed", fv.Value, ""))
		}
	}
	return out
}

// scopeKey identifies a revision value by attribute and scope, so scoped
// values of the same attribute are distinct map entries.
func scopeKey(v Value) string {
	return v.AttributeDefinitionID + "\x00" + v.Locale + "\x00" + v.Channel
}

// groupByScope collects the values of each (attribute, scope), so a
// multi-valued attribute keeps every member instead of one arbitrary one.
func groupByScope(vs []Value) map[string][]Value {
	out := make(map[string][]Value, len(vs))
	for i := range vs {
		v := &vs[i]
		k := scopeKey(*v)
		out[k] = append(out[k], *v)
	}
	return out
}

// containsValue reports whether a group already holds this display value.
func containsValue(vs []Value, value string) bool {
	for i := range vs {
		v := &vs[i]
		if v.Value == value {
			return true
		}
	}
	return false
}

// change builds a Change carrying the value's attribute identity and scope.
func change(v Value, kind, before, after string) Change {
	return Change{
		AttributeDefinitionID: v.AttributeDefinitionID,
		InternalName:          v.InternalName,
		Locale:                v.Locale,
		Channel:               v.Channel,
		Kind:                  kind,
		Before:                before,
		After:                 after,
	}
}

// Restore makes the entity's current values match a revision by applying its
// snapshot through the normal value write path, then captures the result as
// a new revision. History is never mutated.
func (i *Interactor) Restore(ctx context.Context, rawRevisionID string) (*Revision, error) {
	rev, err := i.getUnredacted(ctx, rawRevisionID)
	if err != nil {
		return nil, err
	}
	cells := make([]SnapshotCell, 0, len(rev.Values))
	for i := range rev.Values {
		v := &rev.Values[i]
		cells = append(cells, SnapshotCell{
			AttributeDefinitionID: v.AttributeDefinitionID,
			DataType:              v.DataType,
			Locale:                v.Locale,
			Channel:               v.Channel,
			Value:                 v.Value,
			Typed:                 v.Typed,
		})
	}
	err = i.applier.ApplySnapshot(ctx, rev.TypeDefinitionID, rev.EntityID, cells)
	if err != nil {
		return nil, err
	}
	// Record the follow-up revision under the entity's CURRENT anchor, not
	// the anchor at capture time. After the anchor narrows, the captured type
	// is stale: recording it would write a revision whose type no longer
	// names the entity's rows.
	captureType, err := i.currentAnchor(ctx, rev)
	if err != nil {
		return nil, err
	}
	return i.Create(ctx, captureType, rev.EntityID, "restored from revision "+itoa(rev.Seq))
}

// getUnredacted loads one revision with its complete value snapshot, before the field
// ACL is applied. Restore uses it: a restore replays every captured value
// through the value write path, which enforces write permission per
// attribute, so restoring from a redacted copy would silently archive the
// values the principal cannot see.
func (i *Interactor) getUnredacted(ctx context.Context, rawRevisionID string) (*Revision, error) {
	id, err := ulid.Parse(rawRevisionID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}
	rev, err := i.store.Get(ctx, uow.TenantFromContext(ctx), id)
	if err != nil {
		return nil, err
	}
	return &rev, nil
}

// redact drops the values of attributes the principal may not read. A
// revision is captured in full — it is the point-in-time recovery record —
// so the filter is applied on the way out, once per read, rather than at
// capture time where it would make the record depend on who took it.
func (i *Interactor) redact(ctx context.Context, rev *Revision) (*Revision, error) {
	if uow.AccessFromContext(ctx).Admin || len(rev.Values) == 0 {
		return rev, nil
	}
	ids := make([]valueobjects.AttributeDefinitionID, 0, len(rev.Values))
	for i := range rev.Values {
		v := &rev.Values[i]
		id, err := valueobjects.ParseAttributeDefinitionID(v.AttributeDefinitionID)
		if err != nil {
			return nil, domainerrors.NewValidation(err.Error())
		}
		ids = append(ids, id)
	}
	readable, err := fieldacl.New(i.attrs).Readable(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]Value, 0, len(rev.Values))
	for i := range rev.Values {
		v := &rev.Values[i]
		if readable[v.AttributeDefinitionID] {
			out = append(out, *v)
		}
	}
	clone := *rev
	clone.Values = out
	return &clone, nil
}

// currentAnchor returns the type the entity's live rows are anchored to now.
// The anchor is an invariant of the entity, so every live row carries the
// same type and the first row answers. When the entity holds no live rows,
// it returns the revision's captured type, which Create then validates.
func (i *Interactor) currentAnchor(ctx context.Context, rev *Revision) (string, error) {
	entityID, err := valueobjects.ParseEntityID(rev.EntityID)
	if err != nil {
		return "", domainerrors.NewValidation(err.Error())
	}
	rows, err := i.values.ListByEntities(ctx, rev.TenantID, []valueobjects.EntityID{entityID})
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return rev.TypeDefinitionID, nil
	}
	return rows[0].TypeDefinitionID().String(), nil
}

// resolveEntity parses the type id, loads the type and enforces the tenant.
func (i *Interactor) resolveEntity(ctx context.Context, rawTypeID, entityID string) (valueobjects.TenantID, error) {
	typeID, err := valueobjects.ParseTypeDefinitionID(rawTypeID)
	if err != nil {
		return "", domainerrors.NewValidation(err.Error())
	}
	_, err = valueobjects.ParseEntityID(entityID)
	if err != nil {
		return "", domainerrors.NewValidation(err.Error())
	}
	t, err := i.typeDefs.Get(ctx, typeID)
	if err != nil {
		return "", err
	}
	if err := uow.EnsureTenant(ctx, t.TenantID(), "type_definition", rawTypeID); err != nil {
		return "", err
	}
	return t.TenantID(), nil
}

// snapshotValues captures an entity's live values with their attribute names
// and data types.
//
// The read is keyed on (tenant, entity) and NOT on the type, for the same
// reason the Store is (see Store): the write path re-anchors every value row
// when the anchor narrows to a subtype, so a type-keyed read under the anchor
// at capture time matches zero rows and records an empty entity. The anchor
// is an invariant of the entity — every live row carries the same type — so
// the entity-keyed read returns the same rows the type-keyed read returned
// whenever that one worked at all.
func (i *Interactor) snapshotValues(ctx context.Context, tenant valueobjects.TenantID, rawEntityID string) ([]Value, error) {
	entityID, err := valueobjects.ParseEntityID(rawEntityID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}
	vals, err := i.values.ListByEntities(ctx, tenant, []valueobjects.EntityID{entityID})
	if err != nil {
		return nil, err
	}
	out := make([]Value, 0, len(vals))
	for _, av := range vals {
		def, err := i.attrs.Get(ctx, av.AttributeDefinitionID())
		if err != nil {
			return nil, err
		}
		s := def.Snapshot()
		scope := av.Scope()
		typed, err := av.Value().MarshalTyped()
		if err != nil {
			return nil, fmt.Errorf("capture value %s: %w", av.ID(), err)
		}
		out = append(out, Value{
			AttributeDefinitionID: av.AttributeDefinitionID().String(),
			InternalName:          s.InternalName,
			DisplayName:           s.DisplayName,
			DataType:              string(av.Value().DataType()),
			Locale:                scope.Locale,
			Channel:               scope.Channel,
			Value:                 av.Value().String(),
			Typed:                 typed,
		})
	}
	slices.SortStableFunc(out, func(x, y Value) int {
		return cmp.Or(
			cmp.Compare(x.InternalName, y.InternalName),
			cmp.Compare(x.Locale, y.Locale),
			cmp.Compare(x.Channel, y.Channel),
		)
	})
	return out, nil
}

// itoa avoids importing strconv for a single use.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b [20]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}
