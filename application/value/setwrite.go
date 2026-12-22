package value

import (
	"context"
	"fmt"

	"github.com/zkrebbekx/flexitype/application/activity"
	"github.com/zkrebbekx/flexitype/application/appctx"
	apptypedef "github.com/zkrebbekx/flexitype/application/typedef"
	"github.com/zkrebbekx/flexitype/application/uow"
	domainattribute "github.com/zkrebbekx/flexitype/domain/attribute"
	domainerrors "github.com/zkrebbekx/flexitype/domain/errors"
	domainvalue "github.com/zkrebbekx/flexitype/domain/value"
	"github.com/zkrebbekx/flexitype/domain/valueobjects"
	"github.com/zkrebbekx/flexitype/pkg/db"
)

// valueWrite is one value write in progress inside a unit of work. setWithin
// builds it; its methods are the steps of the write, in order.
type valueWrite struct {
	i        *Interactor
	tx       db.Transactor
	c        *uow.Collector
	in       SetInput
	defID    valueobjects.AttributeDefinitionID
	entityID valueobjects.EntityID

	values domainvalue.Repository
	reads  appctx.ValueReader
	def    *domainattribute.Definition

	// entityType is the type the entity is anchored to after this write.
	entityType valueobjects.TypeDefinitionID
	// internal is resolved from the attribute, not taken on trust.
	internal bool
}

// run performs the write and returns the value's snapshot.
func (w *valueWrite) run(ctx context.Context) (domainvalue.Snapshot, error) {
	if err := w.load(ctx); err != nil {
		return domainvalue.Snapshot{}, err
	}
	v, err := w.parse(ctx)
	if err != nil {
		return domainvalue.Snapshot{}, err
	}
	scope, err := w.scope()
	if err != nil {
		return domainvalue.Snapshot{}, err
	}
	if err := w.gate(ctx, v); err != nil {
		return domainvalue.Snapshot{}, err
	}
	if err := w.checkUnique(ctx, scope, v); err != nil {
		return domainvalue.Snapshot{}, err
	}
	return w.store(ctx, scope, v)
}

// load binds the repositories to the transaction, locks the definition and
// decides where and whether the write may land.
func (w *valueWrite) load(ctx context.Context) error {
	attrs := w.i.attrs.WithTx(w.tx)
	w.values = w.i.values.WithTx(w.tx)
	reads, err := appctx.ReaderOf(w.values) // read port bound to the same tx
	if err != nil {
		return err
	}
	w.reads = reads

	// Lock the definition: value validity depends on it, so definition
	// updates and value writes serialize. During an import the same
	// definition is locked once per chunk transaction and reused across its
	// cells (see importCache), instead of re-locking it for every value.
	w.def, err = w.i.lockDefinition(ctx, attrs, w.defID)
	if err != nil {
		return err
	}
	err = uow.EnsureTenant(ctx, w.def.TenantID(), "attribute_definition", w.in.AttributeDefinitionID)
	if err != nil {
		return err
	}
	err = w.resolveEntityType(ctx)
	if err != nil {
		return err
	}
	w.resolveInternal()
	err = w.refuseArchivedType(ctx)
	if err != nil {
		return err
	}
	return w.authorize(ctx)
}

// resolveEntityType resolves the entity's declared type and proves the
// attribute is in its inherited schema.
//
// The anchor is an INVARIANT of the entity, not an input to each write. An
// entity that already holds values keeps the type it was first written under;
// a caller naming a different one is rejected rather than silently splitting
// the entity in two.
//
// It used to default to the attribute's DECLARING type, so writing an
// inherited attribute (declared on the parent) and an own attribute (declared
// on the subtype) produced rows under two anchors. Reads, dependency source
// loading, completeness scoring, revision capture, facets, the grid and
// PurgeEntity are all keyed on the anchor, so each saw only half the entity —
// and PurgeEntity, the right-to-erasure primitive, reported success while
// permanently missing the rows under the other anchor.
func (w *valueWrite) resolveEntityType(ctx context.Context) error {
	anchor, anchored, err := w.values.EntityAnchor(ctx, uow.TenantFromContext(ctx), w.entityID)
	if err != nil {
		return err
	}
	w.entityType = w.def.TypeDefinitionID()
	if anchored {
		w.entityType = anchor
	}
	if w.in.TypeDefinitionID == "" {
		return w.checkInherited(ctx)
	}
	supplied, err := valueobjects.ParseTypeDefinitionID(w.in.TypeDefinitionID)
	if err != nil {
		return domainerrors.NewValidation(err.Error())
	}
	w.entityType = supplied
	if anchored && !supplied.Equals(anchor) {
		if err := w.reconcileAnchor(ctx, anchor, supplied); err != nil {
			return err
		}
	}
	return w.checkInherited(ctx)
}

// reconcileAnchor handles a supplied type that differs from the entity's
// anchor. It sets w.entityType to the type the write lands under.
//
// One anchor change is legitimate: NARROWING. A client that writes an
// inherited attribute before it names the subtype anchors the entity to the
// declaring parent, and naming the subtype afterwards should narrow the entity
// rather than fail. The rows already written move with it, or the entity is
// split — which is the whole defect. Anything else is a conflict, reported
// rather than resolved silently.
func (w *valueWrite) reconcileAnchor(ctx context.Context, anchor, supplied valueobjects.TypeDefinitionID) error {
	typeDefs := w.i.typeDefs.WithTx(w.tx)
	suppliedType, err := typeDefs.Get(ctx, supplied)
	if err != nil {
		return err
	}
	narrowing, err := apptypedef.IsAncestorOrSelf(ctx, typeDefs, suppliedType, anchor)
	if err != nil {
		return err
	}
	if narrowing {
		if _, rerr := w.values.ReanchorEntity(ctx, uow.TenantFromContext(ctx), w.entityID, supplied); rerr != nil {
			return rerr
		}
		w.entityType = supplied
		return nil
	}
	// The supplied type may instead be an ANCESTOR of the current anchor.
	// That is not a conflict: the entity is already anchored to something
	// more specific, so the write is satisfied where it is, and widening it
	// would undo a narrowing another write performed.
	//
	// Refusing it broke restoring a pre-narrowing revision outright — Restore
	// replays with the captured (parent) type — and the error said the entity
	// was "anchored to an unrelated type", which was wrong on its face.
	anchorType, err := typeDefs.Get(ctx, anchor)
	if err != nil {
		return err
	}
	widening, err := apptypedef.IsAncestorOrSelf(ctx, typeDefs, anchorType, supplied)
	if err != nil {
		return err
	}
	if !widening {
		return domainerrors.NewValidation(
			"the entity is already anchored to an unrelated type",
			"entity", w.in.EntityID, "anchor", anchor.String(), "supplied", supplied.String())
	}
	w.entityType = anchor
	return nil
}

// checkInherited proves the attribute is in the entity type's inherited
// schema.
func (w *valueWrite) checkInherited(ctx context.Context) error {
	if w.entityType.Equals(w.def.TypeDefinitionID()) {
		return nil
	}
	typeDefs := w.i.typeDefs.WithTx(w.tx)
	declared, err := typeDefs.Get(ctx, w.entityType)
	if err != nil {
		return err
	}
	ok, err := apptypedef.IsAncestorOrSelf(ctx, typeDefs, declared, w.def.TypeDefinitionID())
	if err != nil {
		return err
	}
	if !ok {
		return domainerrors.NewValidation(
			"the attribute is not part of the entity type's inherited schema",
			"attribute", w.def.InternalName(), "entity_type", w.entityType.String())
	}
	return nil
}

// refuseArchivedType refuses a write under an archived type. An archived
// type accepts no new data. Archiving was a pure soft delete with no
// write-path guard, while the FQL binder excludes archived types from query
// scope — so a write under an archived type succeeded and the data was then
// unqueryable, invisible to the very surface an operator would use to find
// it.
//
// The materializer is exempt: it may clear or rewrite a derived value on a
// type being wound down, and blocking it would strand stale computed values
// that the archive is meant to retire.
func (w *valueWrite) refuseArchivedType(ctx context.Context) error {
	if w.internal {
		return nil
	}
	typeDefs := w.i.typeDefs.WithTx(w.tx)
	entityTypeDef, err := typeDefs.Get(ctx, w.entityType)
	if err != nil {
		return err
	}
	// The WHOLE chain, not just the anchor. Checking only the anchor's own
	// flag meant archiving a PARENT left writes under its live subtypes
	// succeeding — while the FQL binder skips an archived type anywhere in
	// the chain, so the data was then unqueryable. That is the original
	// failure mode, reached by archiving the parent instead of the leaf.
	chain, err := apptypedef.Chain(ctx, typeDefs, entityTypeDef)
	if err != nil {
		return err
	}
	for _, link := range chain {
		if link.IsArchived() {
			return domainerrors.NewArchived("type_definition", link.ID().String())
		}
	}
	return nil
}

// resolveInternal decides whether this is the materializer's own write.
//
// Internal is honoured only on a COMPUTED attribute, which is the only thing
// the materializer writes.
//
// The field is exported and it turns off the archived-type guard, the
// computed-attribute guard, the field ACL and the dependency write gate. Its
// sibling fromUpload is unexported for exactly that reason; unexporting this
// one would take the materializer's only entry point with it. Binding it to
// the caller's access does not help either — an embedded library caller is
// admin by default, which is the case that matters.
//
// So the privilege is bound to the SUBJECT instead: a derived value is the
// service's own output and answers to no dependency rule, while an ordinary
// attribute is a caller's submission whatever flag rides with it.
//
// It runs before the archived-type guard. The guard once read the flag
// before the write resolved it, so the flag was always false there and the
// materializer exemption never applied.
func (w *valueWrite) resolveInternal() {
	w.internal = w.in.Internal && w.def.IsComputed()
}

// authorize decides whether the caller may write this attribute.
func (w *valueWrite) authorize(ctx context.Context) error {
	// Computed attributes are read-only: only the materializer (Internal)
	// may write their derived value.
	if w.def.IsComputed() && !w.internal {
		return domainerrors.NewValidation("attribute is computed (read-only)", "attribute", w.def.InternalName())
	}
	// Field-level access control: the principal must be permitted to write
	// this attribute (the materializer writes as the system).
	if !w.internal && !uow.AccessFromContext(ctx).CanWrite(w.def.InternalName()) {
		return domainerrors.NewForbidden("not permitted to write this attribute", "attribute", w.def.InternalName())
	}
	return nil
}

// parse turns the raw input into a typed value.
func (w *valueWrite) parse(ctx context.Context) (valueobjects.Value, error) {
	switch {
	case w.def.DataType() == valueobjects.DataTypeMedia && !w.in.fromUpload:
		// A media value is a reference to stored bytes, so a write that did
		// not come from the upload path may only point at an object key this
		// tenant already owns — and it inherits that key's stored metadata
		// rather than declaring its own.
		//
		// Accepting raw media metadata here was a cross-tenant read and a
		// cross-tenant delete. Download authorization asks "does any value
		// row in my tenant reference this key", so a caller who learned
		// another tenant's key — they leak into revision payloads, CSV
		// exports and URLs — could mint that row themselves and then stream
		// the file, or remove the value and have GC delete the other tenant's
		// blob. The declared MIME type and size were also attacker-chosen, so
		// the media constraint's allowlist and the upload path's content
		// sniffing were both bypassable.
		return w.i.adoptMediaValue(ctx, w.values, w.in.Value)
	case w.def.DataType() == valueobjects.DataTypeQuantity:
		// Quantities convert to the family's base unit; a unit outside the
		// family is rejected (mixing families).
		return w.i.quantityValue(ctx, w.def, w.in.Value)
	default:
		v, err := valueobjects.ParseValue(w.def.DataType(), w.in.Value)
		if err != nil {
			return v, domainerrors.NewValidation(err.Error())
		}
		return v, nil
	}
}

// scope is the write's scope. Scope is allowed only along the dimensions the
// attribute enables.
func (w *valueWrite) scope() (valueobjects.Scope, error) {
	scope := valueobjects.Scope{Locale: w.in.Locale, Channel: w.in.Channel}
	if scope.Locale != "" && !w.def.Localizable() {
		return scope, domainerrors.NewValidation("attribute is not localizable", "attribute", w.def.InternalName())
	}
	if scope.Channel != "" && !w.def.Scopable() {
		return scope, domainerrors.NewValidation("attribute is not scopable", "attribute", w.def.InternalName())
	}
	return scope, nil
}

// gate applies the dependency rules to the write.
func (w *valueWrite) gate(ctx context.Context, v valueobjects.Value) error {
	if err := w.i.checkDependencies(ctx, w.tx, w.def, w.entityType, w.entityID, v); err != nil {
		return err
	}
	// A dependency that DEMANDS a value cannot be judged from the value in
	// hand: what it asks for usually lives on another attribute, and in an
	// import or a batch that attribute may not be written yet. Record the
	// entity and let the unit of work check it once every write has landed.
	if !w.internal {
		w.i.noteWrite(w.c, w.tx, entityRef{
			tenant: w.def.TenantID(),
			typeID: w.entityType,
			entity: w.entityID,
		})
	}
	return nil
}

// checkUnique refuses a value another entity already holds, for a unique
// attribute.
//
// This is a read followed by a write, which would admit two concurrent
// writers of the same value under READ COMMITTED. It is safe only because
// lockDefinition took a row lock on the attribute definition, in this same
// transaction, before we got here: every writer of this attribute serializes
// on that row, so the second writer's count observes the first writer's
// committed value. Removing or weakening that lock reintroduces the race, and
// the duplicate it admits is permanent — the check only ever asks whether a
// NEW value collides, so no later write surfaces it.
// TestConcurrencyInvariantsPostgres pins the resulting invariant.
//
// Uniqueness applies per scope: the same value may exist in a different
// locale/channel.
func (w *valueWrite) checkUnique(ctx context.Context, scope valueobjects.Scope, v valueobjects.Value) error {
	if !w.def.Unique() {
		return nil
	}
	count, err := w.reads.CountByDefinitionAndValue(ctx, w.defID, scope, v, w.entityID)
	if err != nil {
		return fmt.Errorf("check uniqueness: %w", err)
	}
	if count > 0 {
		return domainerrors.NewConflict("value already used by another entity",
			"attribute", w.def.InternalName(), "value", v.String())
	}
	return nil
}

// store upserts or appends the value.
//
// Single-valued attributes upsert; multi-valued attributes append unless the
// exact value is already present.
func (w *valueWrite) store(ctx context.Context, scope valueobjects.Scope, v valueobjects.Value) (domainvalue.Snapshot, error) {
	all, err := w.i.existingValues(ctx, w.reads, w.defID, w.entityID)
	if err != nil {
		return domainvalue.Snapshot{}, fmt.Errorf("load existing values: %w", err)
	}
	// Values are scoped: only those in the same (locale, channel) share this
	// write's identity, so an entity holds one value per scope.
	var existing []*domainvalue.AttributeValue
	for _, av := range all {
		if av.Scope().Equals(scope) {
			existing = append(existing, av)
		}
	}
	if !w.def.MultiValued() && len(existing) > 0 {
		return w.update(ctx, existing[0], v)
	}
	for _, av := range existing {
		if av.Value().Equal(v) {
			return av.Snapshot(), nil
		}
	}
	return w.insert(ctx, scope, v)
}

// update overwrites a single-valued attribute's value in place.
func (w *valueWrite) update(ctx context.Context, av *domainvalue.AttributeValue, v valueobjects.Value) (domainvalue.Snapshot, error) {
	before := av.Snapshot()
	evts, err := av.UpdateValue(w.def, v, w.i.now())
	if err != nil {
		return domainvalue.Snapshot{}, err
	}
	snap := av.Snapshot()
	if len(evts) == 0 {
		return snap, nil
	}
	if err := w.values.Save(ctx, av); err != nil {
		return snap, fmt.Errorf("save attribute value: %w", err)
	}
	// A media overwrite replaces the object key in place; GC the blob the old
	// value pointed at (when it actually changed).
	if before.Value.DataType() == valueobjects.DataTypeMedia &&
		before.Value.Media().ObjectKey != snap.Value.Media().ObjectKey {
		w.i.gcMediaAfterCommit(w.tx, before.ID, before.Value)
	}
	w.c.CollectEvents(evts...)
	w.c.RecordChange(activity.Change{
		Entity:   domainvalue.AggregateType,
		EntityID: av.ID().String(),
		Action:   activity.ActionUpdated,
		Before:   before,
		After:    snap,
	})
	return snap, nil
}

// insert adds a new value row.
func (w *valueWrite) insert(ctx context.Context, scope valueobjects.Scope, v valueobjects.Value) (domainvalue.Snapshot, error) {
	av, evts, err := domainvalue.New(w.def, w.entityType, w.entityID, scope, v, w.i.now())
	if err != nil {
		return domainvalue.Snapshot{}, err
	}
	if err := w.values.Save(ctx, av); err != nil {
		return domainvalue.Snapshot{}, fmt.Errorf("save attribute value: %w", err)
	}
	// Keep the import prefetch cache in step with this insert, so a later row
	// in the same chunk touching the same entity sees the value just written
	// (upsert/append decisions stay correct without a re-read).
	w.i.recordImportedValue(ctx, w.entityID, av)

	snap := av.Snapshot()
	w.c.CollectEvents(evts...)
	w.c.RecordChange(activity.Change{
		Entity:   domainvalue.AggregateType,
		EntityID: av.ID().String(),
		Action:   activity.ActionCreated,
		After:    snap,
	})
	return snap, nil
}
