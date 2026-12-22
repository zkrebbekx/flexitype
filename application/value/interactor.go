// Package value holds the attribute-value usecases, including the Set flow
// that validates values against the definition, its constraints and every
// matched attribute dependency before writing.
package value

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"time"

	"github.com/zkrebbekx/flexitype/application/activity"
	"github.com/zkrebbekx/flexitype/application/appctx"
	"github.com/zkrebbekx/flexitype/application/fieldacl"
	apptypedef "github.com/zkrebbekx/flexitype/application/typedef"
	appunit "github.com/zkrebbekx/flexitype/application/unit"
	"github.com/zkrebbekx/flexitype/application/uow"
	domainattribute "github.com/zkrebbekx/flexitype/domain/attribute"
	domaindependency "github.com/zkrebbekx/flexitype/domain/dependency"
	domainerrors "github.com/zkrebbekx/flexitype/domain/errors"
	domainrelationship "github.com/zkrebbekx/flexitype/domain/relationship"
	domaintypedef "github.com/zkrebbekx/flexitype/domain/typedef"
	domainvalue "github.com/zkrebbekx/flexitype/domain/value"
	"github.com/zkrebbekx/flexitype/domain/valueobjects"
	"github.com/zkrebbekx/flexitype/pkg/db"
	"github.com/zkrebbekx/flexitype/pkg/ulid"
)

// maxBatchItems caps one batch write so a single request can't hold a
// transaction open unboundedly.
const maxBatchItems = 1000

// Interactor implements the attribute-value usecases.
type Interactor struct {
	uow      uow.UnitOfWork
	typeDefs domaintypedef.Repository
	attrs    domainattribute.Repository
	values   domainvalue.Repository
	// reads is the value read-model port: the paginated lists and projection
	// loads the usecases serve outside a write transaction. It is the same
	// backend struct as values; the in-transaction reads (uniqueness counts,
	// upsert lookups) instead go through values.WithTx(tx) bound to the unit of
	// work, so they observe its uncommitted writes.
	reads appctx.ValueReader
	deps  domaindependency.Repository
	links domainrelationship.Repository
	blobs blobStore
	units unitStore
	// transactor opens the SHORT post-commit transaction media-blob GC runs
	// in: the per-key lock, the reference recount and the blob delete are one
	// locked unit, so the recount cannot race an in-flight adoption. Nil
	// disables blob GC (with nil blobs there is nothing to delete anyway).
	transactor db.Transactor
	now        func() time.Time
	// onCleanupError surfaces a swallowed media-GC cleanup failure (a blob that
	// could not be deleted after an archived, overwritten or rejected-upload
	// value). Nil-safe: wired from the factory like the other observers.
	onCleanupError func(error)
}

// unitStore resolves the unit family a quantity attribute pins, for
// converting a magnitude to its base unit. Nil disables quantity writes.
type unitStore interface {
	Get(ctx context.Context, tenant valueobjects.TenantID, id ulid.ID) (appunit.Family, error)
}

// blobStore is the subset of the object-storage port the value interactor
// needs for media uploads, archival cleanup and the adoption liveness probe.
// Nil disables media.
type blobStore interface {
	Put(ctx context.Context, key string, r io.Reader, mime string) error
	Open(ctx context.Context, key string) (io.ReadCloser, string, error)
	Delete(ctx context.Context, key string) error
}

// Config carries the value interactor's optional collaborators. Passing them at
// construction (instead of post-construction setters) makes NewInteractor total:
// a constructed interactor is always fully wired, never a representable
// half-wired state. Every field is optional and nil-safe.
type Config struct {
	// Blobs is the object store backing media attributes; nil disables media.
	Blobs blobStore
	// Transactor opens the short locked transaction post-commit blob GC runs
	// in (see Interactor.gcMediaKey). Nil disables blob GC.
	Transactor db.Transactor
	// UnitFamilies backs quantity attributes; nil disables quantity writes.
	UnitFamilies unitStore
	// OnCleanupError surfaces a swallowed media-GC cleanup failure. Nil-safe.
	OnCleanupError func(error)
}

// NewInteractor wires the attribute-value usecases. Required collaborators are
// positional; optional ones arrive through cfg so the returned interactor is
// always fully wired.
func NewInteractor(u uow.UnitOfWork, typeDefs domaintypedef.Repository, attrs domainattribute.Repository, values domainvalue.Repository, reads appctx.ValueReader, deps domaindependency.Repository, links domainrelationship.Repository, cfg Config) *Interactor {
	return &Interactor{
		uow:            u,
		typeDefs:       typeDefs,
		attrs:          attrs,
		values:         values,
		reads:          reads,
		deps:           deps,
		links:          links,
		blobs:          cfg.Blobs,
		transactor:     cfg.Transactor,
		units:          cfg.UnitFamilies,
		onCleanupError: cfg.OnCleanupError,
		now:            uow.UTCNow,
	}
}

// SetInput holds data for writing one attribute value. Value is the raw
// JSON scalar, decoded against the attribute's data type.
type SetInput struct {
	AttributeDefinitionID string
	EntityID              string
	// TypeDefinitionID is the entity's declared type. Optional: it defaults
	// to the attribute's declaring type, and must be that type or one of
	// its descendants (inherited attributes anchor to the subtype).
	TypeDefinitionID string
	// Locale and Channel scope the value. Allowed only when the attribute
	// is localizable / scopable respectively; the value identity is
	// (entity, attribute, locale, channel).
	Locale  string
	Channel string
	Value   json.RawMessage
	// Internal marks a write from the computed-attribute materializer,
	// which is the only writer allowed to set a read-only computed value.
	Internal bool
	// fromUpload marks the write that UploadMedia performs after storing the
	// bytes. It is unexported deliberately: an API caller cannot set it, so
	// every media write from outside this package must name an object key the
	// tenant already owns, and inherits that key's stored metadata.
	fromUpload bool
}

// Set writes a value for an entity attribute: it locks the definition,
// decodes and validates the value (type, constraints, dependencies,
// uniqueness), then inserts a new value or updates the existing one for
// single-valued attributes.
func (i *Interactor) Set(ctx context.Context, in SetInput) (*domainvalue.Snapshot, error) {
	var snap domainvalue.Snapshot
	err := i.uow.Execute(ctx, func(tx db.Transactor, c *uow.Collector) error {
		s, err := i.setWithin(ctx, tx, c, in)
		if err != nil {
			return err
		}
		snap = s
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &snap, nil
}

// batchItemError points at which batch item failed while preserving the
// underlying error (and its domain code) via Unwrap, so the HTTP layer maps
// the status correctly.
type batchItemError struct {
	index int
	err   error
}

func (e *batchItemError) Error() string { return fmt.Sprintf("item %d: %s", e.index, e.err.Error()) }

func (e *batchItemError) Unwrap() error { return e.err }

// BatchSetInput sets several values in one transaction.
type BatchSetInput struct {
	Items []SetInput
}

// BatchSetOutput returns the written snapshots in input order.
type BatchSetOutput struct {
	Items []domainvalue.Snapshot
}

// SetBatch writes many values atomically: either every item is applied and
// its events fire, or the whole batch rolls back. The failing item's error
// (and its domain code) is preserved so callers get the real reason.
func (i *Interactor) SetBatch(ctx context.Context, in BatchSetInput) (*BatchSetOutput, error) {
	if len(in.Items) == 0 {
		return nil, domainerrors.NewValidation("at least one item is required")
	}
	if len(in.Items) > maxBatchItems {
		return nil, domainerrors.NewValidation("batch exceeds the maximum item count", "max", maxBatchItems)
	}

	// Apply in the canonical entity order every multi-entity write uses, so
	// two transactions touching the same entities take the entity-summary
	// rows in the same sequence. See lockorder.go.
	order := canonicalOrder(in.Items, func(it SetInput) string { return it.EntityID })

	out := &BatchSetOutput{Items: make([]domainvalue.Snapshot, len(in.Items))}
	err := i.uow.Execute(ctx, func(tx db.Transactor, c *uow.Collector) error {
		for _, idx := range order {
			s, err := i.setWithin(ctx, tx, c, in.Items[idx])
			if err != nil {
				return &batchItemError{index: idx, err: err}
			}
			out.Items[idx] = s
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// RemoveEntityOutput reports what an entity removal cascaded.
type RemoveEntityOutput struct {
	EntityID          string
	ValuesRemoved     int
	RelationshipsGone int
}

// RemoveEntity archives every live value of an entity and unlinks every
// live relationship touching it, in one unit of work with one event stream.
// An entity with no values and no links is reported NotFound.
func (i *Interactor) RemoveEntity(ctx context.Context, rawTypeDefID, rawEntityID string) (*RemoveEntityOutput, error) {
	typeDefID, err := valueobjects.ParseTypeDefinitionID(rawTypeDefID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}
	entityID, err := valueobjects.ParseEntityID(rawEntityID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}
	tenant := uow.TenantFromContext(ctx)

	out := &RemoveEntityOutput{EntityID: rawEntityID}
	err = i.uow.Execute(ctx, func(tx db.Transactor, c *uow.Collector) (err error) {
		out.ValuesRemoved, out.RelationshipsGone = 0, 0
		values := i.values.WithTx(tx)
		reads, err := appctx.ReaderOf(values) // read port bound to the same tx
		if err != nil {
			return err
		}
		links := i.links.WithTx(tx)

		vals, rels, err := entityRows(ctx, reads, links, domainvalue.EntityKey{
			TenantID: tenant, TypeDefinitionID: typeDefID, EntityID: entityID,
		})
		if err != nil {
			return err
		}

		// A cascade delete removes every value of the entity, so it needs write
		// permission on every attribute it touches. Without this check a
		// principal barred from writing one attribute could still erase that
		// attribute's values by removing the whole entity — the single-value
		// Remove and removeScopedWithin paths already enforce it.
		if err := i.assertWritableValues(ctx, vals); err != nil {
			return err
		}

		for _, av := range vals {
			if err := i.removeValue(ctx, tx, c, values, av); err != nil {
				return err
			}
			out.ValuesRemoved++
		}
		for _, rel := range rels {
			if err := i.unlinkRelationship(ctx, c, links, rel); err != nil {
				return err
			}
			out.RelationshipsGone++
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// entityRows loads an entity's live values and links. An entity with
// neither is not found.
func entityRows(ctx context.Context, reads appctx.ValueReader, links domainrelationship.Repository, key domainvalue.EntityKey) ([]*domainvalue.AttributeValue, []*domainrelationship.Relationship, error) {
	vals, err := reads.ListByEntity(ctx, key)
	if err != nil {
		return nil, nil, fmt.Errorf("list entity values: %w", err)
	}
	rels, err := links.ListByEntity(ctx, domainrelationship.EntityLinksKey{
		TenantID: key.TenantID, EntityID: key.EntityID,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("list entity links: %w", err)
	}
	if len(vals) == 0 && len(rels) == 0 {
		return nil, nil, domainerrors.NewNotFound("entity", key.EntityID.String())
	}
	return vals, rels, nil
}

// Remove archives a stored value.
func (i *Interactor) Remove(ctx context.Context, rawID string) (*domainvalue.Snapshot, error) {
	id, err := valueobjects.ParseAttributeValueID(rawID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}

	var snap domainvalue.Snapshot
	err = i.uow.Execute(ctx, func(tx db.Transactor, c *uow.Collector) (err error) {
		values := i.values.WithTx(tx)

		av, err := values.GetForUpdate(ctx, id)
		if err != nil {
			return err
		}
		err = uow.EnsureTenant(ctx, av.TenantID(), domainvalue.AggregateType, rawID)
		if err != nil {
			return err
		}
		// Field-level ACL: removing a value is a write; a principal that may not
		// write the attribute may not delete its value either.
		def, err := i.attrs.WithTx(tx).Get(ctx, av.AttributeDefinitionID())
		if err != nil {
			return err
		}
		if !uow.AccessFromContext(ctx).CanWrite(def.InternalName()) {
			return domainerrors.NewForbidden("not permitted to write this attribute", "attribute", def.InternalName())
		}
		before := av.Snapshot()

		evts, err := av.Remove(i.now())
		if err != nil {
			return err
		}
		if err := values.Save(ctx, av); err != nil {
			return fmt.Errorf("save attribute value: %w", err)
		}
		// Register the blob GC on the transaction, like every other archival
		// path. Removing it deleted the bytes unconditionally after the call
		// returned, so a key another value still referenced lost its bytes —
		// and a rolled-back removal deleted them anyway.
		i.gcMediaAfterCommit(tx, before.ID, before.Value)
		// Taking a value away can leave a demand unmet just as failing to write
		// one can, so a removal is checked on the TRANSITION it causes; see
		// noteRemoval.
		if !def.IsComputed() {
			i.noteRemoval(c, tx, entityRef{
				tenant: av.TenantID(),
				typeID: av.TypeDefinitionID(),
				entity: av.EntityID(),
			}, av)
		}

		snap = av.Snapshot()
		c.CollectEvents(evts...)
		c.RecordChange(activity.Change{
			Entity:   domainvalue.AggregateType,
			EntityID: av.ID().String(),
			Action:   activity.ActionRemoved,
			Before:   before,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &snap, nil
}

// Get loads one stored value by ID.
func (i *Interactor) Get(ctx context.Context, rawID string) (*domainvalue.Snapshot, error) {
	id, err := valueobjects.ParseAttributeValueID(rawID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}
	av, err := i.values.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	err = uow.EnsureTenant(ctx, av.TenantID(), domainvalue.AggregateType, rawID)
	if err != nil {
		return nil, err
	}
	// Field-level ACL: an unreadable attribute's value is invisible, not leaked
	// — the same contract ListByEntity/facets/the FQL binder enforce.
	def, err := i.attrs.Get(ctx, av.AttributeDefinitionID())
	if err != nil {
		return nil, err
	}
	if !uow.AccessFromContext(ctx).CanRead(def.InternalName()) {
		return nil, domainerrors.NewNotFound(domainvalue.AggregateType, rawID)
	}
	snap := av.Snapshot()
	return &snap, nil
}

// MediaKeyReadable reports whether the caller may download the blob behind
// objectKey. The media download handler calls it before streaming.
//
// Two conditions must hold. The caller's tenant must own a value referencing
// the key — object keys are shared-namespace ULIDs that leak into value
// payloads, exports and revision snapshots, so serving one without an
// ownership check is a cross-tenant file read (IDOR). And the caller must be
// able to read the OWNING attribute: the one whose value first referenced the
// key.
//
// Owning, not "any referencing attribute". Granting the download when any
// attribute referencing the key was readable meant a key could be laundered
// into readability by adopting it into a writable attribute. Adoption now
// requires read access on the owning attribute, which closes the way in; this
// closes the way out, so a row written before that rule cannot be used
// either.
//
// A caller who obtains a key for an attribute it may not read gets the same
// NotFound as for a key that does not exist.
func (i *Interactor) MediaKeyReadable(ctx context.Context, objectKey string) (bool, error) {
	owner, ok, err := i.values.MediaValueForKey(ctx, uow.TenantFromContext(ctx), objectKey)
	if err != nil || !ok {
		return false, err
	}
	return fieldacl.New(i.attrs).CanRead(ctx, owner.AttributeDefinitionID)
}

// MediaKeyBelongsToTenant reports whether an object key is recorded under a
// tenant, with no field-ACL check.
//
// It answers the one question a signed link needs: does this token's tenant
// own this object. The permission question was already asked when the link was
// minted (MediaKeyReadable), by a principal that no longer exists at
// redemption — the signature is the credential, and it carries no field
// permissions.
func (i *Interactor) MediaKeyBelongsToTenant(ctx context.Context, tenant valueobjects.TenantID, objectKey string) (bool, error) {
	_, ok, err := i.values.MediaValueForKey(ctx, tenant, objectKey)
	if err != nil {
		return false, err
	}
	return ok, nil
}

// ListByEntity loads every live value of one entity — the hydration hot
// path; concurrent calls for different entities batch into one query.
func (i *Interactor) ListByEntity(ctx context.Context, rawTypeDefID, rawEntityID string) ([]domainvalue.Snapshot, error) {
	typeDefID, err := valueobjects.ParseTypeDefinitionID(rawTypeDefID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}
	entityID, err := valueobjects.ParseEntityID(rawEntityID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}

	items, err := i.reads.ListByEntity(ctx, domainvalue.EntityKey{
		TenantID:         uow.TenantFromContext(ctx),
		TypeDefinitionID: typeDefID,
		EntityID:         entityID,
	})
	if err != nil {
		return nil, err
	}
	snaps := make([]domainvalue.Snapshot, 0, len(items))
	for _, av := range items {
		snaps = append(snaps, av.Snapshot())
	}
	return i.redactUnreadable(ctx, snaps)
}

// ListByEntities loads every live value held by any of the given entities in
// one query, with field-level access control applied. It powers batched
// projections such as the GraphQL resolver, where fanning out per entity
// would be an N+1.
func (i *Interactor) ListByEntities(ctx context.Context, rawEntityIDs []string) ([]domainvalue.Snapshot, error) {
	ids := make([]valueobjects.EntityID, 0, len(rawEntityIDs))
	for _, raw := range rawEntityIDs {
		id, err := valueobjects.ParseEntityID(raw)
		if err != nil {
			return nil, domainerrors.NewValidation(err.Error())
		}
		ids = append(ids, id)
	}
	items, err := i.reads.ListByEntities(ctx, uow.TenantFromContext(ctx), ids)
	if err != nil {
		return nil, err
	}
	snaps := make([]domainvalue.Snapshot, 0, len(items))
	for _, av := range items {
		snaps = append(snaps, av.Snapshot())
	}
	return i.redactUnreadable(ctx, snaps)
}

// EntitySummaryOutput is one entity-browser row.
type EntitySummaryOutput struct {
	EntityID         string    `json:"entity_id"`
	TypeDefinitionID string    `json:"type_definition_id"`
	ValueCount       int       `json:"value_count"`
	LastUpdatedAt    time.Time `json:"last_updated_at"`
}

// EntityListOutput is one page of the entity browser.
type EntityListOutput struct {
	Items    []EntitySummaryOutput
	PageInfo db.PageInfo
}

// ListEntitiesStable is ListEntities with the sweep ordering: every existing
// row exactly once, in id order, rather than newest-first. Use it for a full
// pass — a reindex, an export, a completeness score, a recompute — where a
// missed row is a defect and presentation order does not matter.
func (i *Interactor) ListEntitiesStable(ctx context.Context, rawTypeDefID string, includeDescendants bool, args db.PageArgs) (*EntityListOutput, error) {
	return i.listEntities(ctx, rawTypeDefID, includeDescendants, args, true)
}

// ListEntities pages the distinct entities holding live values of a type
// definition — the observability entry point for the admin console, ordered
// newest-first. With includeDescendants, entities of every subtype are
// included and each row carries its declared type.
//
// The ordering key is mutable, so a page is stable against inserts and
// deletes but not against a write to a row the caller has not reached yet.
// Use ListEntitiesStable for a full sweep.
func (i *Interactor) ListEntities(ctx context.Context, rawTypeDefID string, includeDescendants bool, args db.PageArgs) (*EntityListOutput, error) {
	return i.listEntities(ctx, rawTypeDefID, includeDescendants, args, false)
}

// ListInput holds filter and pagination arguments for List.
type ListInput struct {
	TypeDefinitionID      string
	AttributeDefinitionID string
	EntityID              string
	IncludeArchived       bool
	Page                  db.PageArgs
}

// ListOutput is one page of stored values.
type ListOutput struct {
	Items    []domainvalue.Snapshot
	PageInfo db.PageInfo
}

// List returns a filtered, paginated set of stored values.
func (i *Interactor) List(ctx context.Context, in ListInput) (*ListOutput, error) {
	page, err := in.Page.Resolve()
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}

	filter := domainvalue.Filter{
		TenantID:        uow.TenantFromContext(ctx),
		IncludeArchived: in.IncludeArchived,
	}
	if in.TypeDefinitionID != "" {
		if filter.TypeDefinitionID, err = valueobjects.ParseTypeDefinitionID(in.TypeDefinitionID); err != nil {
			return nil, domainerrors.NewValidation(err.Error())
		}
	}
	if in.AttributeDefinitionID != "" {
		if filter.AttributeDefinitionID, err = valueobjects.ParseAttributeDefinitionID(in.AttributeDefinitionID); err != nil {
			return nil, domainerrors.NewValidation(err.Error())
		}
	}
	if in.EntityID != "" {
		if filter.EntityID, err = valueobjects.ParseEntityID(in.EntityID); err != nil {
			return nil, domainerrors.NewValidation(err.Error())
		}
	}

	items, total, err := i.reads.List(ctx, filter, page)
	if err != nil {
		return nil, err
	}

	items, info := db.KeysetPage(page, items, db.KeysetTotal(page, total), func(av *domainvalue.AttributeValue) string {
		return db.EncodeKeyset(av.ID().String())
	})
	snaps := make([]domainvalue.Snapshot, 0, len(items))
	for _, av := range items {
		snaps = append(snaps, av.Snapshot())
	}
	// The field ACL applies here exactly as it does on every other value read
	// surface. The caller chooses attribute_definition_id and type_definition_id
	// as query parameters, so without this an unreadable attribute's values are
	// listable tenant-wide by asking for them directly.
	snaps, err = i.redactUnreadable(ctx, snaps)
	if err != nil {
		return nil, err
	}
	return &ListOutput{Items: snaps, PageInfo: info}, nil
}

// unlinkRelationship unlinks one relationship of an entity being removed.
func (i *Interactor) unlinkRelationship(ctx context.Context, c *uow.Collector, links domainrelationship.Repository, rel *domainrelationship.Relationship) error {
	before := rel.Snapshot()
	evts, err := rel.Unlink(i.now())
	if err != nil {
		return err
	}
	if err := links.Save(ctx, rel); err != nil {
		return fmt.Errorf("unlink relationship: %w", err)
	}
	c.CollectEvents(evts...)
	c.RecordChange(activity.Change{
		Entity:   domainrelationship.AggregateType,
		EntityID: rel.ID().String(),
		Action:   activity.ActionRemoved,
		Before:   before,
	})
	return nil
}

// removeValue archives one value of an entity being removed.
func (i *Interactor) removeValue(ctx context.Context, tx db.Transactor, c *uow.Collector, values domainvalue.Repository, av *domainvalue.AttributeValue) error {
	before := av.Snapshot()
	evts, err := av.Remove(i.now())
	if err != nil {
		return err
	}
	if err := values.Save(ctx, av); err != nil {
		return fmt.Errorf("archive value: %w", err)
	}
	i.gcMediaAfterCommit(tx, before.ID, before.Value)
	c.CollectEvents(evts...)
	c.RecordChange(activity.Change{
		Entity:   domainvalue.AggregateType,
		EntityID: av.ID().String(),
		Action:   activity.ActionRemoved,
		Before:   before,
	})
	return nil
}

// observeCleanup reports a swallowed cleanup failure to the configured
// observer. Nil-safe: without an observer the media-GC failure is simply
// dropped (best effort), so a delete hiccup never fails the surrounding write.
func (i *Interactor) observeCleanup(err error) {
	if i.onCleanupError != nil {
		i.onCleanupError(err)
	}
}

// setWithin performs one value write inside an existing unit of work,
// collecting its events and activity into c. Set and SetBatch share it so a
// batch runs every write in one transaction with identical validation.
func (i *Interactor) setWithin(ctx context.Context, tx db.Transactor, c *uow.Collector, in SetInput) (domainvalue.Snapshot, error) {
	defID, err := valueobjects.ParseAttributeDefinitionID(in.AttributeDefinitionID)
	if err != nil {
		return domainvalue.Snapshot{}, domainerrors.NewValidation(err.Error())
	}
	entityID, err := valueobjects.ParseEntityID(in.EntityID)
	if err != nil {
		return domainvalue.Snapshot{}, domainerrors.NewValidation(err.Error())
	}
	if len(in.Value) == 0 || string(in.Value) == "null" {
		return domainvalue.Snapshot{}, domainerrors.NewValidation("value is required")
	}
	w := &valueWrite{i: i, tx: tx, c: c, in: in, defID: defID, entityID: entityID}
	return w.run(ctx)
}

// checkDependencies resolves the effective schema for the target attribute
// given the entity's current source values and validates v against it.
func (i *Interactor) checkDependencies(
	ctx context.Context,
	tx db.Transactor,
	def *domainattribute.Definition,
	entityType valueobjects.TypeDefinitionID,
	entityID valueobjects.EntityID,
	v valueobjects.Value,
) error {
	deps := i.deps.WithTx(tx)
	reads, err := appctx.ReaderOf(i.values.WithTx(tx)) // read port bound to the same tx
	if err != nil {
		return err
	}

	targeting, err := i.targetingDependencies(ctx, deps, def.ID())
	if err != nil {
		return fmt.Errorf("load dependencies: %w", err)
	}
	if len(targeting) == 0 {
		return nil
	}

	entityValues, err := reads.ListByEntity(ctx, domainvalue.EntityKey{
		TenantID:         def.TenantID(),
		TypeDefinitionID: entityType,
		EntityID:         entityID,
	})
	if err != nil {
		return fmt.Errorf("load entity values: %w", err)
	}
	sourceValues := make(map[valueobjects.AttributeDefinitionID][]valueobjects.Value, len(entityValues))
	for _, av := range entityValues {
		sourceValues[av.AttributeDefinitionID()] = append(sourceValues[av.AttributeDefinitionID()], av.Value())
	}

	// The SAME resolver the read paths use, with the caller's context values
	// and the tenant-local day.
	//
	// This path used to call the context-free form: ctxValues was nil, so a
	// condition naming a ContextKey short-circuited to "no match" and the rule
	// never applied — while EffectiveSchema and Completeness, which do pass
	// them, reported the restriction. A write was accepted that the API had
	// just described as forbidden, which is the worst combination for a
	// validation feature: it looks configured and tested. The clock was UTC
	// here and tenant-local there, so a `today` rule near midnight disagreed
	// with itself for several hours a day.
	schema, err := domaindependency.ResolveEffectiveWithContext(
		def, targeting, sourceValues, uow.ContextValuesFromContext(ctx), uow.LocalNow(ctx))
	if err != nil {
		return fmt.Errorf("resolve effective schema: %w", err)
	}
	return schema.Check(v)
}

// lockDefinition loads and row-locks an attribute definition. During an import
// (an importCache on the context) the same definition is locked once per chunk
// transaction and the locked aggregate reused for every cell, so a chunk of
// rows sharing a column no longer re-locks that definition once per row.
// Definitions are only read in the write path, so sharing one aggregate is safe.
func (i *Interactor) lockDefinition(ctx context.Context, attrs domainattribute.Repository, defID valueobjects.AttributeDefinitionID) (*domainattribute.Definition, error) {
	c := importCacheFromContext(ctx)
	if c == nil {
		return attrs.GetForUpdate(ctx, defID)
	}
	if def, ok := c.defs[defID.String()]; ok {
		return def, nil
	}
	def, err := attrs.GetForUpdate(ctx, defID)
	if err != nil {
		return nil, err
	}
	c.defs[defID.String()] = def
	return def, nil
}

// targetingDependencies loads the dependencies whose effect applies to an
// attribute. Definitions and dependencies do not change during an import, so
// the result is memoized on the importCache and fetched at most once per target.
func (i *Interactor) targetingDependencies(ctx context.Context, deps domaindependency.Repository, targetID valueobjects.AttributeDefinitionID) ([]*domaindependency.Dependency, error) {
	c := importCacheFromContext(ctx)
	if c == nil {
		return deps.ListByTarget(ctx, targetID)
	}
	if d, ok := c.deps[targetID.String()]; ok {
		return d, nil
	}
	d, err := deps.ListByTarget(ctx, targetID)
	if err != nil {
		return nil, err
	}
	c.deps[targetID.String()] = d
	return d, nil
}

// existingValues returns the live values one entity holds for a definition.
// During an import it reads the prefetched-and-maintained per-entity value set
// (one ListByEntities per chunk) instead of a FindByDefinitionAndEntity query
// per cell.
func (i *Interactor) existingValues(ctx context.Context, reads appctx.ValueReader, defID valueobjects.AttributeDefinitionID, entityID valueobjects.EntityID) ([]*domainvalue.AttributeValue, error) {
	c := importCacheFromContext(ctx)
	if c == nil || c.existing == nil {
		return reads.FindByDefinitionAndEntity(ctx, defID, entityID)
	}
	var out []*domainvalue.AttributeValue
	for _, av := range c.existing[entityID.String()] {
		if av.AttributeDefinitionID().Equals(defID) {
			out = append(out, av)
		}
	}
	return out, nil
}

// recordImportedValue appends a value written during an import to the prefetch
// cache so subsequent cells of the same entity in the same chunk observe it. It
// is a no-op outside an import.
func (i *Interactor) recordImportedValue(ctx context.Context, entityID valueobjects.EntityID, av *domainvalue.AttributeValue) {
	if c := importCacheFromContext(ctx); c != nil && c.existing != nil {
		key := entityID.String()
		c.existing[key] = append(c.existing[key], av)
	}
}

// adoptMediaValue resolves a caller-supplied media reference to the value the
// tenant already stores for that object key. It rejects a key the tenant does
// not own OR the caller may not read, and discards the caller's metadata in
// favour of the stored copy.
//
// The READ CHECK is what stops a laundering attack. Ownership alone was a
// tenant check, while the download check granted the bytes if ANY referencing
// attribute was readable — so a principal restricted from `passport_scan`
// needed only write access to some other media attribute: adopt the
// restricted key into `avatar`, then download it. Object keys are not secret;
// the code's own comments note they leak into value payloads, exports and
// revision snapshots, so nothing had to be guessed.
//
// The bytes belong to the attribute that first referenced them, and that
// attribute governs both adoption and download.
func (i *Interactor) adoptMediaValue(ctx context.Context, values domainvalue.Repository, raw json.RawMessage) (valueobjects.Value, error) {
	declared, err := valueobjects.ParseValue(valueobjects.DataTypeMedia, raw)
	if err != nil {
		return valueobjects.Value{}, domainerrors.NewValidation(err.Error())
	}
	key := declared.Media().ObjectKey
	if key == "" {
		return valueobjects.Value{}, domainerrors.NewValidation("media value requires an object key")
	}
	unknownKey := domainerrors.NewValidation(
		"unknown media object key; upload the file through the media endpoint", "object_key", key)

	stored, ok, err := values.MediaValueForKey(ctx, uow.TenantFromContext(ctx), key)
	if err != nil {
		return valueobjects.Value{}, err
	}
	if !ok {
		// The same message whether the key belongs to another tenant or to
		// nobody, so ownership is not probeable from the error.
		return valueobjects.Value{}, unknownKey
	}
	readable, err := fieldacl.New(i.attrs).CanRead(ctx, stored.AttributeDefinitionID)
	if err != nil {
		return valueobjects.Value{}, err
	}
	if !readable {
		// Same error as an unknown key: a caller that may not read the owning
		// attribute learns nothing about whether the key exists.
		return valueobjects.Value{}, unknownKey
	}

	// The bytes must still exist before this write mints a live reference to
	// them. MediaValueForKey counts archived rows (ownership survives
	// archival), but blob GC counts only LIVE rows — so a key whose every
	// reference is archived may have had its blob deleted already, and
	// adopting it minted a live value whose download 404s.
	//
	// The check has to be race-free against GC, so it runs under the per-key
	// lock, held from here to this transaction's commit. GC recounts under the
	// same lock: either it waits for this adoption to commit and then sees the
	// new live row, or it deletes first and the probe below sees the bytes
	// gone. Skipped when no blob store is wired: without one no GC ever
	// deletes, so there is nothing to probe.
	if i.blobs != nil {
		if err := i.probeAdoptedBlob(ctx, values, key); err != nil {
			return valueobjects.Value{}, err
		}
	}
	return stored.Value, nil
}

// probeAdoptedBlob locks a media key and proves its bytes still exist when
// no live row references it.
func (i *Interactor) probeAdoptedBlob(ctx context.Context, values domainvalue.Repository, key string) error {
	if err := values.LockMediaKey(ctx, key); err != nil {
		return fmt.Errorf("lock media key: %w", err)
	}
	refs, err := values.MediaKeyRefCount(ctx, key, valueobjects.AttributeValueID{})
	if err != nil {
		return fmt.Errorf("count media references: %w", err)
	}
	if refs > 0 {
		return nil
	}
	// Only archived rows reference the key. The blob may survive (a GC
	// delete can fail), so probe storage rather than assume.
	rc, _, err := i.blobs.Open(ctx, key)
	if err != nil {
		return domainerrors.NewValidation(
			"media object key has no stored bytes; upload the file again", "object_key", key)
	}
	_ = rc.Close()
	return nil
}

// gcMediaAfterCommit schedules the blob backing an archived or overwritten
// media value for deletion once the surrounding transaction commits (best
// effort — a storage error never fails the write, but is surfaced to the
// cleanup observer). Registering on the transaction keeps GC correct across
// every archival path — overwrite, entity removal, mutation apply and snapshot
// restore — not just single-value Remove.
//
// The delete is reference-counted: a key another value row still references
// keeps its bytes. Without the count, two values sharing an object key meant
// removing either one deleted the blob out from under the other.
func (i *Interactor) gcMediaAfterCommit(tx db.Transactor, valueID valueobjects.AttributeValueID, v valueobjects.Value) {
	if i.blobs == nil || i.transactor == nil || v.DataType() != valueobjects.DataTypeMedia {
		return
	}
	key := v.Media().ObjectKey
	if key == "" {
		return
	}
	tx.OnPostCommit(func(ctx context.Context) error {
		if err := i.gcMediaKey(ctx, key, valueID); err != nil {
			// Never fail a committed write on a GC bookkeeping error.
			i.observeCleanup(fmt.Errorf("gc media blob %s: %w", key, err))
		}
		return nil
	})
}

// gcMediaKey deletes the blob behind key when no live value row other than
// exclude references it. The recount and the delete run in one SHORT
// transaction that holds the per-key media lock, so the count cannot miss an
// adoption in flight: the adopting transaction takes the same lock at its
// liveness check and holds it to its commit, so this recount either waits for
// that commit (and then sees the new live row) or completes before the
// adoption's probe (which then sees the bytes gone and rejects). An unlocked
// recount under READ COMMITTED deleted bytes a committed value referenced.
func (i *Interactor) gcMediaKey(ctx context.Context, key string, exclude valueobjects.AttributeValueID) error {
	return i.transactor.InTransaction(ctx, func(gcTx db.Transactor) error {
		values := i.values.WithTx(gcTx)
		if err := values.LockMediaKey(ctx, key); err != nil {
			return fmt.Errorf("lock media key: %w", err)
		}
		refs, err := values.MediaKeyRefCount(ctx, key, exclude)
		if err != nil {
			return fmt.Errorf("count media references: %w", err)
		}
		if refs > 0 {
			return nil // another value still points at these bytes
		}
		// Delete while the lock is still held: the commit below releases it.
		return i.blobs.Delete(ctx, key)
	})
}

// assertWritableValues rejects the operation unless the principal may write
// every attribute the values belong to. It reports the first offending
// attribute by internal name so the caller can see which permission is
// missing.
func (i *Interactor) assertWritableValues(ctx context.Context, vals []*domainvalue.AttributeValue) error {
	access := uow.AccessFromContext(ctx)
	if access.Admin || len(vals) == 0 {
		return nil
	}
	acl := fieldacl.New(i.attrs)
	ids := make([]valueobjects.AttributeDefinitionID, 0, len(vals))
	for _, av := range vals {
		ids = append(ids, av.AttributeDefinitionID())
	}
	writable, err := acl.Writable(ctx, ids)
	if err != nil {
		return err
	}
	names, err := acl.Names(ctx, ids)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if writable[id.String()] {
			continue
		}
		name := names[id.String()]
		if name == "" {
			name = id.String()
		}
		return domainerrors.NewForbidden("attribute " + name + " is not writable by this principal")
	}
	return nil
}

// redactUnreadable drops values of attributes the principal may not read.
// Admins (and unauthenticated development) keep everything.
func (i *Interactor) redactUnreadable(ctx context.Context, snaps []domainvalue.Snapshot) ([]domainvalue.Snapshot, error) {
	if uow.AccessFromContext(ctx).Admin {
		return snaps, nil
	}
	ids := make([]valueobjects.AttributeDefinitionID, 0, len(snaps))
	for i := range snaps {
		s := &snaps[i]
		ids = append(ids, s.AttributeDefinitionID)
	}
	// An attribute the repository cannot resolve is unreadable, not readable:
	// resolving is what proves the policy permits it. The shared resolver
	// applies that rule everywhere, so no surface can drift into treating an
	// unresolvable attribute as unrestricted.
	readable, err := fieldacl.New(i.attrs).Readable(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := snaps[:0]
	for i := range snaps {
		s := &snaps[i]
		if readable[s.AttributeDefinitionID.String()] {
			out = append(out, *s)
		}
	}
	return out, nil
}

//nolint:revive // flag-parameter: includeDescendants is an option of the released ListEntities API.
func (i *Interactor) listEntities(ctx context.Context, rawTypeDefID string, includeDescendants bool, args db.PageArgs, stable bool) (*EntityListOutput, error) {
	typeDefID, err := valueobjects.ParseTypeDefinitionID(rawTypeDefID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}
	page, err := args.Resolve()
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}
	page.Stable = stable

	typeIDs := []valueobjects.TypeDefinitionID{typeDefID}
	if includeDescendants {
		t, tErr := i.typeDefs.Get(ctx, typeDefID)
		if tErr != nil {
			return nil, tErr
		}
		descendants, tErr := apptypedef.Descendants(ctx, i.typeDefs, t)
		if tErr != nil {
			return nil, tErr
		}
		for _, d := range descendants {
			typeIDs = append(typeIDs, d.ID())
		}
	}

	items, total, err := i.reads.ListEntities(ctx, uow.TenantFromContext(ctx), typeIDs, page)
	if err != nil {
		return nil, err
	}

	items, info := db.KeysetPage(page, items, db.KeysetTotal(page, total), func(e domainvalue.EntitySummary) string {
		if page.Stable {
			// A sweep pages on the immutable key, so its cursor carries only
			// that. Mixing the two shapes would decode as the wrong ordering.
			return db.EncodeKeyset(e.EntityID.String())
		}
		return db.EncodeKeyset(db.KeysetTime(e.LastUpdatedAt), e.EntityID.String())
	})
	out := &EntityListOutput{
		Items:    make([]EntitySummaryOutput, 0, len(items)),
		PageInfo: info,
	}
	for _, e := range items {
		out.Items = append(out.Items, EntitySummaryOutput{
			EntityID:         e.EntityID.String(),
			TypeDefinitionID: e.TypeDefinitionID.String(),
			ValueCount:       e.ValueCount,
			LastUpdatedAt:    e.LastUpdatedAt,
		})
	}
	return out, nil
}
