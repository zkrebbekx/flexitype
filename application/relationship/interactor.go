// Package relationship holds the relationship usecases: defining
// relationship types between entity types (with their own attribute sets
// and inheritance) and linking entities under them.
package relationship

import (
	"context"
	"fmt"
	"time"

	"github.com/zkrebbekx/flexitype/application/activity"
	apptypedef "github.com/zkrebbekx/flexitype/application/typedef"
	"github.com/zkrebbekx/flexitype/application/uow"
	domainerrors "github.com/zkrebbekx/flexitype/domain/errors"
	domainrelationship "github.com/zkrebbekx/flexitype/domain/relationship"
	domaintypedef "github.com/zkrebbekx/flexitype/domain/typedef"
	"github.com/zkrebbekx/flexitype/domain/valueobjects"
	"github.com/zkrebbekx/flexitype/pkg/db"
	"github.com/zkrebbekx/flexitype/pkg/events"
)

// maxInheritanceDepth bounds extends-chain walks; deeper chains indicate a
// modelling mistake (or a cycle that slipped past creation-time checks).
const maxInheritanceDepth = 10

// Interactor implements the relationship usecases.
type Interactor struct {
	uow      uow.UnitOfWork
	typeDefs domaintypedef.Repository
	defs     domainrelationship.DefinitionRepository
	links    domainrelationship.Repository
	now      func() time.Time
}

// NewInteractor wires the relationship usecases.
func NewInteractor(u uow.UnitOfWork, typeDefs domaintypedef.Repository, defs domainrelationship.DefinitionRepository, links domainrelationship.Repository) *Interactor {
	return &Interactor{uow: u, typeDefs: typeDefs, defs: defs, links: links, now: uow.UTCNow}
}

// CreateDefinitionInput holds data for creating a relationship definition.
type CreateDefinitionInput struct {
	InternalName string
	DisplayName  string
	Description  string
	// Kind is directed (default) or symmetric.
	Kind                string
	ParentTypeID        string
	ChildTypeID         string
	ParentLabel         string
	ChildLabel          string
	ExtendsID           string
	ParentVersionPolicy string
	ChildVersionPolicy  string
	// Cardinality bounds (nil = unbounded).
	MinChildren *int
	MaxChildren *int
	MinParents  *int
	MaxParents  *int
}

// CreateDefinition creates a relationship definition together with its
// hidden attribute-set type, in one transaction.
func (i *Interactor) CreateDefinition(ctx context.Context, in CreateDefinitionInput) (*domainrelationship.DefinitionSnapshot, error) {
	parentTypeID, err := valueobjects.ParseTypeDefinitionID(in.ParentTypeID)
	if err != nil {
		return nil, domainerrors.NewValidation("parent type: " + err.Error())
	}
	childTypeID, err := valueobjects.ParseTypeDefinitionID(in.ChildTypeID)
	if err != nil {
		return nil, domainerrors.NewValidation("child type: " + err.Error())
	}
	tenant := uow.TenantFromContext(ctx)

	var snap domainrelationship.DefinitionSnapshot
	err = i.uow.Execute(ctx, func(tx db.Transactor, c *uow.Collector) error {
		var cerr error
		snap, cerr = i.createDefinitionWithin(ctx, tx, c, tenant, parentTypeID, childTypeID, in)
		return cerr
	})
	if err != nil {
		return nil, err
	}
	return &snap, nil
}

// definitionEnds is what a new relationship definition refers to.
type definitionEnds struct {
	parent, child *domaintypedef.TypeDefinition
	extends       *domainrelationship.Definition
}

// loadDefinitionEnds loads the two endpoint types and the extended
// definition, if any. Each must be in the caller's tenant.
func loadDefinitionEnds(ctx context.Context, typeDefs domaintypedef.Repository, defs domainrelationship.DefinitionRepository, parentTypeID, childTypeID valueobjects.TypeDefinitionID, in CreateDefinitionInput) (definitionEnds, error) {
	var ends definitionEnds
	var err error
	ends.parent, err = typeDefs.Get(ctx, parentTypeID)
	if err != nil {
		return ends, err
	}
	err = uow.EnsureTenant(ctx, ends.parent.TenantID(), "type_definition", in.ParentTypeID)
	if err != nil {
		return ends, err
	}
	ends.child, err = typeDefs.Get(ctx, childTypeID)
	if err != nil {
		return ends, err
	}
	err = uow.EnsureTenant(ctx, ends.child.TenantID(), "type_definition", in.ChildTypeID)
	if err != nil {
		return ends, err
	}
	if in.ExtendsID == "" {
		return ends, nil
	}
	extendsID, err := valueobjects.ParseRelationshipDefinitionID(in.ExtendsID)
	if err != nil {
		return ends, domainerrors.NewValidation("extends: " + err.Error())
	}
	ends.extends, err = defs.Get(ctx, extendsID)
	if err != nil {
		return ends, err
	}
	err = uow.EnsureTenant(ctx, ends.extends.TenantID(), domainrelationship.DefinitionAggregateType, in.ExtendsID)
	return ends, err
}

// UpdateDefinitionInput holds data for updating a relationship definition.
type UpdateDefinitionInput struct {
	ID                  string
	DisplayName         string
	Description         string
	ParentLabel         string
	ChildLabel          string
	ParentVersionPolicy string
	ChildVersionPolicy  string
	MinChildren         *int
	MaxChildren         *int
	MinParents          *int
	MaxParents          *int

	// Version, when set, is the version the CALLER read. The update is
	// written only if the stored version still matches, and a conflict is
	// reported otherwise.
	//
	// It is a pointer so that omitting it keeps last-write-wins, which is what
	// an existing caller depends on. This request is a FULL REPLACE, so
	// without it two operators editing one record each write the whole record
	// and the later write silently erases the earlier one — including fields
	// that operator never looked at.
	Version *int
}

// UpdateDefinition mutates a relationship definition.
func (i *Interactor) UpdateDefinition(ctx context.Context, in UpdateDefinitionInput) (*domainrelationship.DefinitionSnapshot, error) {
	id, err := valueobjects.ParseRelationshipDefinitionID(in.ID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}

	var snap domainrelationship.DefinitionSnapshot
	err = i.uow.Execute(ctx, func(tx db.Transactor, c *uow.Collector) (err error) {
		defs := i.defs.WithTx(tx)

		def, err := defs.GetForUpdate(ctx, id)
		if err != nil {
			return err
		}
		err = uow.EnsureTenant(ctx, def.TenantID(), domainrelationship.DefinitionAggregateType, in.ID)
		if err != nil {
			return err
		}
		before := def.Snapshot()

		// COMPARE-AND-SWAP against the version the caller read, before the
		// change is applied.
		if in.Version != nil && *in.Version != before.Version {
			return domainerrors.NewConflict(
				"the relationship definition was modified by someone else; reload it and retry",
				"relationship_definition_id", in.ID,
				"expected_version", *in.Version,
				"actual_version", before.Version)
		}

		evts, err := def.Update(domainrelationship.UpdateDefinitionInput{
			DisplayName:         in.DisplayName,
			Description:         in.Description,
			ParentLabel:         in.ParentLabel,
			ChildLabel:          in.ChildLabel,
			ParentVersionPolicy: domainrelationship.VersionPolicy(in.ParentVersionPolicy),
			ChildVersionPolicy:  domainrelationship.VersionPolicy(in.ChildVersionPolicy),
			MinChildren:         in.MinChildren,
			MaxChildren:         in.MaxChildren,
			MinParents:          in.MinParents,
			MaxParents:          in.MaxParents,
		}, i.now())
		if err != nil {
			return err
		}
		snap = def.Snapshot()
		if len(evts) == 0 {
			return nil
		}
		if err := defs.Save(ctx, def); err != nil {
			return fmt.Errorf("save relationship definition: %w", err)
		}

		c.CollectEvents(evts...)
		c.RecordChange(activity.Change{
			Entity:   domainrelationship.DefinitionAggregateType,
			EntityID: def.ID().String(),
			Action:   activity.ActionUpdated,
			Before:   before,
			After:    snap,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &snap, nil
}

// ArchiveDefinition soft-deletes a relationship definition.
func (i *Interactor) ArchiveDefinition(ctx context.Context, rawID string) (*domainrelationship.DefinitionSnapshot, error) {
	return i.transitionDefinition(ctx, rawID, activity.ActionArchived)
}

// RestoreDefinition reverses an ArchiveDefinition.
func (i *Interactor) RestoreDefinition(ctx context.Context, rawID string) (*domainrelationship.DefinitionSnapshot, error) {
	return i.transitionDefinition(ctx, rawID, activity.ActionRestored)
}

// GetDefinition loads one relationship definition by ID.
func (i *Interactor) GetDefinition(ctx context.Context, rawID string) (*domainrelationship.DefinitionSnapshot, error) {
	id, err := valueobjects.ParseRelationshipDefinitionID(rawID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}
	def, err := i.defs.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := uow.EnsureTenant(ctx, def.TenantID(), domainrelationship.DefinitionAggregateType, rawID); err != nil {
		return nil, err
	}
	snap := def.Snapshot()
	return &snap, nil
}

// DefinitionListInput holds filter and pagination arguments.
type DefinitionListInput struct {
	TypeDefinitionID string
	IncludeArchived  bool
	Page             db.PageArgs
}

// DefinitionListOutput is one page of relationship definitions.
type DefinitionListOutput struct {
	Items    []domainrelationship.DefinitionSnapshot
	PageInfo db.PageInfo
}

// ListDefinitions returns a filtered, paginated set of relationship
// definitions.
func (i *Interactor) ListDefinitions(ctx context.Context, in DefinitionListInput) (*DefinitionListOutput, error) {
	page, err := in.Page.Resolve()
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}

	filter := domainrelationship.DefinitionFilter{
		TenantID:        uow.TenantFromContext(ctx),
		IncludeArchived: in.IncludeArchived,
	}
	if in.TypeDefinitionID != "" {
		filter.TypeDefinitionIDs, err = i.chainIDs(ctx, in.TypeDefinitionID)
		if err != nil {
			return nil, err
		}
	}

	items, total, err := i.defs.List(ctx, filter, page)
	if err != nil {
		return nil, err
	}

	items, info := db.KeysetPage(page, items, db.KeysetTotal(page, total), func(d *domainrelationship.Definition) string {
		return db.EncodeKeyset(d.ID().String())
	})
	out := &DefinitionListOutput{
		Items:    make([]domainrelationship.DefinitionSnapshot, 0, len(items)),
		PageInfo: info,
	}
	for _, d := range items {
		out.Items = append(out.Items, d.Snapshot())
	}
	return out, nil
}

// AttributeSets resolves a definition's effective attribute-set chain: its
// own attribute set first, then each inherited ancestor's, base-most last.
// Consumers fetch attributes for every returned type to render the full
// link schema.
func (i *Interactor) AttributeSets(ctx context.Context, rawID string) ([]string, error) {
	id, err := valueobjects.ParseRelationshipDefinitionID(rawID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}

	var sets []string
	seen := make(map[string]bool)
	for depth := range maxInheritanceDepth {
		def, err := i.defs.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if depth == 0 {
			if err := uow.EnsureTenant(ctx, def.TenantID(), domainrelationship.DefinitionAggregateType, rawID); err != nil {
				return nil, err
			}
		}
		if seen[def.ID().String()] {
			return nil, domainerrors.NewValidation("relationship definition inheritance forms a cycle",
				"definition", def.ID().String())
		}
		seen[def.ID().String()] = true
		sets = append(sets, def.AttributeSetID().String())

		if def.ExtendsID() == nil {
			return sets, nil
		}
		id = *def.ExtendsID()
	}
	return nil, domainerrors.NewValidation("relationship definition inheritance exceeds the supported depth")
}

// LinkInput holds data for linking two entities.
type LinkInput struct {
	DefinitionID  string
	ParentEntity  string
	ChildEntity   string
	ParentVersion *int
	ChildVersion  *int
}

// Requirement is one unmet relationship-cardinality minimum for an entity.
type Requirement struct {
	DefinitionID   string `json:"definition_id"`
	DefinitionName string `json:"definition_name"`
	Side           string `json:"side"` // "children" or "parents"
	Required       int    `json:"required"`
	Current        int    `json:"current"`
}

// RelationshipRequirements reports the definitions whose minimum-cardinality
// is unmet for an entity — mirroring the dependency Restricted pattern for
// relationships. rawTypeID is the entity's declared type; both sides of
// every definition touching it are checked.
func (i *Interactor) RelationshipRequirements(ctx context.Context, entityID string) ([]Requirement, error) {
	entity, err := valueobjects.ParseEntityID(entityID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}
	tenant := uow.TenantFromContext(ctx)
	defs, _, err := i.defs.List(ctx, domainrelationship.DefinitionFilter{TenantID: tenant}, db.Page{Limit: 500})
	if err != nil {
		return nil, err
	}

	out := []Requirement{}
	for _, def := range defs {
		asParent, asChild, err := i.links.CountLiveLinks(ctx, def.ID(), entity)
		if err != nil {
			return nil, err
		}
		if def.IsSymmetric() {
			if m := def.MinChildren(); m != nil && asParent+asChild < *m {
				out = append(out, Requirement{def.ID().String(), def.DisplayName(), "links", *m, asParent + asChild})
			}
			continue
		}
		if m := def.MinChildren(); m != nil && asParent < *m {
			out = append(out, Requirement{def.ID().String(), def.DisplayName(), "children", *m, asParent})
		}
		if m := def.MinParents(); m != nil && asChild < *m {
			out = append(out, Requirement{def.ID().String(), def.DisplayName(), "parents", *m, asChild})
		}
	}
	return out, nil
}

// enforceCardinality rejects a link that would push either endpoint past
// its per-side maximum. For symmetric definitions the children bounds apply
// to the total links touching each entity (unordered peers).
func enforceCardinality(
	ctx context.Context,
	links domainrelationship.Repository,
	def *domainrelationship.Definition,
	defID valueobjects.RelationshipDefinitionID,
	parent, child valueobjects.EntityID,
) error {
	// This is a read followed by a write, which would admit two concurrent
	// link creates past the same bound under READ COMMITTED. It is safe only
	// because Link took a row lock on the relationship definition, in this same
	// transaction, before calling here: every link create under this definition
	// serializes on that row, so the second create's counts observe the first
	// one's committed link. Removing or weakening that lock reintroduces the
	// race, and the violation it admits is permanent — there is no
	// reconciliation pass, and downstream code is entitled to assume a bound
	// the schema declares. TestConcurrencyInvariantsPostgres pins the invariant.
	pAsParent, pAsChild, err := links.CountLiveLinks(ctx, defID, parent)
	if err != nil {
		return err
	}
	cAsParent, cAsChild, err := links.CountLiveLinks(ctx, defID, child)
	if err != nil {
		return err
	}

	if def.IsSymmetric() {
		return symmetricCardinality(def.MaxChildren(), parent, child, pAsParent+pAsChild, cAsParent+cAsChild)
	}

	if m := def.MaxChildren(); m != nil && pAsParent >= *m {
		return cardinalityError("max_children", *m, parent.String())
	}
	if m := def.MaxParents(); m != nil && cAsChild >= *m {
		return cardinalityError("max_parents", *m, child.String())
	}
	return nil
}

// symmetricCardinality checks a symmetric link against its max_links bound.
// A symmetric link counts on both ends, whichever side holds it.
func symmetricCardinality(limit *int, parent, child valueobjects.EntityID, parentLinks, childLinks int) error {
	if limit == nil {
		return nil
	}
	if parentLinks >= *limit {
		return cardinalityError("max_links", *limit, parent.String())
	}
	if childLinks >= *limit {
		return cardinalityError("max_links", *limit, child.String())
	}
	return nil
}

func cardinalityError(constraint string, limit int, entity string) error {
	return domainerrors.NewValidation(
		"relationship cardinality exceeded",
		"constraint", constraint, "limit", limit, "entity", entity)
}

// Link creates a live link between two entities under a definition,
// enforcing the one-live-link-per-pair guard and cardinality bounds.
func (i *Interactor) Link(ctx context.Context, in LinkInput) (*domainrelationship.Snapshot, error) {
	defID, err := valueobjects.ParseRelationshipDefinitionID(in.DefinitionID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}
	parent, err := valueobjects.ParseEntityID(in.ParentEntity)
	if err != nil {
		return nil, domainerrors.NewValidation("parent: " + err.Error())
	}
	child, err := valueobjects.ParseEntityID(in.ChildEntity)
	if err != nil {
		return nil, domainerrors.NewValidation("child: " + err.Error())
	}

	var snap domainrelationship.Snapshot
	err = i.uow.Execute(ctx, func(tx db.Transactor, c *uow.Collector) (err error) {
		defs := i.defs.WithTx(tx)
		links := i.links.WithTx(tx)

		// Lock the definition: link validity depends on its policies.
		def, err := defs.GetForUpdate(ctx, defID)
		if err != nil {
			return err
		}
		err = uow.EnsureTenant(ctx, def.TenantID(), domainrelationship.DefinitionAggregateType, in.DefinitionID)
		if err != nil {
			return err
		}

		if def.IsSymmetric() && child.String() < parent.String() {
			// Match the domain's canonical order so the one-live-link
			// guard holds for the unordered pair.
			parent, child = child, parent
		}

		err = checkLinkAllowed(ctx, links, def, defID, parent, child)
		if err != nil {
			return err
		}

		rel, evts, err := domainrelationship.Link(domainrelationship.LinkInput{
			Definition:    def,
			ParentEntity:  parent,
			ChildEntity:   child,
			ParentVersion: in.ParentVersion,
			ChildVersion:  in.ChildVersion,
		}, i.now())
		if err != nil {
			return err
		}
		if err := links.Save(ctx, rel); err != nil {
			return fmt.Errorf("save relationship: %w", err)
		}

		snap = rel.Snapshot()
		c.CollectEvents(evts...)
		c.RecordChange(activity.Change{
			Entity:   domainrelationship.AggregateType,
			EntityID: rel.ID().String(),
			Action:   activity.ActionCreated,
			After:    snap,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &snap, nil
}

// checkLinkAllowed refuses a second live link between the pair and a link
// past the definition's cardinality bounds.
func checkLinkAllowed(ctx context.Context, links domainrelationship.Repository, def *domainrelationship.Definition, defID valueobjects.RelationshipDefinitionID, parent, child valueobjects.EntityID) error {
	existing, err := links.FindLive(ctx, defID, parent, child)
	if err != nil {
		return err
	}
	if existing != nil {
		return domainerrors.NewConflict("these entities are already linked under this definition",
			"relationship_id", existing.ID().String())
	}
	// Enforce cardinality under the definition lock (which serializes
	// concurrent links, so max can't be exceeded by a race).
	return enforceCardinality(ctx, links, def, defID, parent, child)
}

// Unlink archives a relationship.
func (i *Interactor) Unlink(ctx context.Context, rawID string) (*domainrelationship.Snapshot, error) {
	id, err := valueobjects.ParseRelationshipID(rawID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}

	var snap domainrelationship.Snapshot
	err = i.uow.Execute(ctx, func(tx db.Transactor, c *uow.Collector) (err error) {
		links := i.links.WithTx(tx)

		rel, err := links.GetForUpdate(ctx, id)
		if err != nil {
			return err
		}
		err = uow.EnsureTenant(ctx, rel.TenantID(), domainrelationship.AggregateType, rawID)
		if err != nil {
			return err
		}
		before := rel.Snapshot()

		evts, err := rel.Unlink(i.now())
		if err != nil {
			return err
		}
		if err := links.Save(ctx, rel); err != nil {
			return fmt.Errorf("save relationship: %w", err)
		}

		snap = rel.Snapshot()
		c.CollectEvents(evts...)
		c.RecordChange(activity.Change{
			Entity:   domainrelationship.AggregateType,
			EntityID: rel.ID().String(),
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

// Get loads one relationship by ID.
func (i *Interactor) Get(ctx context.Context, rawID string) (*domainrelationship.Snapshot, error) {
	id, err := valueobjects.ParseRelationshipID(rawID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}
	rel, err := i.links.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if err := uow.EnsureTenant(ctx, rel.TenantID(), domainrelationship.AggregateType, rawID); err != nil {
		return nil, err
	}
	snap := rel.Snapshot()
	return &snap, nil
}

// EntityLink pairs a link with its definition for inspector rendering.
type EntityLink struct {
	Relationship domainrelationship.Snapshot           `json:"relationship"`
	Definition   domainrelationship.DefinitionSnapshot `json:"definition"`
	// Role is "parent" or "child": which side the queried entity occupies.
	Role string `json:"role"`
}

// ListByEntity loads every live link touching one entity, with definitions
// resolved (definition loads batch through the dataloader).
func (i *Interactor) ListByEntity(ctx context.Context, rawEntityID string) ([]EntityLink, error) {
	entityID, err := valueobjects.ParseEntityID(rawEntityID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}
	tenant := uow.TenantFromContext(ctx)

	rels, err := i.links.ListByEntity(ctx, domainrelationship.EntityLinksKey{TenantID: tenant, EntityID: entityID})
	if err != nil {
		return nil, err
	}

	out := make([]EntityLink, 0, len(rels))
	for _, rel := range rels {
		def, err := i.defs.Get(ctx, rel.DefinitionID())
		if err != nil {
			return nil, err
		}
		role := "child"
		if rel.ParentEntityID() == entityID {
			role = "parent"
		}
		out = append(out, EntityLink{Relationship: rel.Snapshot(), Definition: def.Snapshot(), Role: role})
	}
	return out, nil
}

// LinkWindowInput describes one relationship field's per-parent windowed child
// page for the GraphQL resolver: the definition, the direction the field faces,
// and the Relay page (first/after/totalCount) applied PER parent.
type LinkWindowInput struct {
	DefinitionID string
	Side         domainrelationship.LinkSide
	First        int
	After        string
	WantTotal    bool
}

// RelPage is one parent's windowed page of related entity ids for the GraphQL
// resolver: the opposite entity ids in cursor order, whether a further page
// exists, and the full fan-out count (set only when totalCount was requested).
type RelPage struct {
	Others  []string
	HasMore bool
	Total   *int
}

// WindowedLinks returns, for each parent entity, a keyset page of the opposite
// endpoints of one relationship definition in one direction — the no-N+1,
// no-full-materialization path the GraphQL resolver uses to attach a nested
// relationship connection. Windowing and the definition/direction filter happen
// in the repository (one query per relationship field), so a first:N page over
// many parents never loads every child. Parent ids that fail to parse are
// skipped rather than failing the whole batch (they cannot be link endpoints).
func (i *Interactor) WindowedLinks(ctx context.Context, in LinkWindowInput, rawParents []string) (map[string]RelPage, error) {
	defID, err := valueobjects.ParseRelationshipDefinitionID(in.DefinitionID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}
	selves := make([]valueobjects.EntityID, 0, len(rawParents))
	for _, raw := range rawParents {
		id, perr := valueobjects.ParseEntityID(raw)
		if perr != nil {
			continue
		}
		selves = append(selves, id)
	}

	window := domainrelationship.LinkWindow{
		TenantID:     uow.TenantFromContext(ctx),
		DefinitionID: defID,
		Side:         in.Side,
		Page:         db.Page{Limit: in.First, Cursor: in.After, WantTotal: in.WantTotal},
	}
	pages, err := i.links.WindowedLinks(ctx, window, selves)
	if err != nil {
		return nil, err
	}

	out := make(map[string]RelPage, len(pages))
	for self, page := range pages {
		others := make([]string, 0, len(page.Others))
		for _, o := range page.Others {
			others = append(others, o.String())
		}
		out[self.String()] = RelPage{Others: others, HasMore: page.HasMore, Total: page.Total}
	}
	return out, nil
}

// ListInput holds filter and pagination arguments for List.
type ListInput struct {
	DefinitionID    string
	ParentEntityID  string
	ChildEntityID   string
	IncludeArchived bool
	Page            db.PageArgs
}

// ListOutput is one page of relationships.
type ListOutput struct {
	Items    []domainrelationship.Snapshot
	PageInfo db.PageInfo
}

// List returns a filtered, paginated set of relationships.
func (i *Interactor) List(ctx context.Context, in ListInput) (*ListOutput, error) {
	page, err := in.Page.Resolve()
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}

	filter := domainrelationship.Filter{
		TenantID:        uow.TenantFromContext(ctx),
		IncludeArchived: in.IncludeArchived,
	}
	if in.DefinitionID != "" {
		if filter.DefinitionID, err = valueobjects.ParseRelationshipDefinitionID(in.DefinitionID); err != nil {
			return nil, domainerrors.NewValidation(err.Error())
		}
	}
	if in.ParentEntityID != "" {
		if filter.ParentEntityID, err = valueobjects.ParseEntityID(in.ParentEntityID); err != nil {
			return nil, domainerrors.NewValidation(err.Error())
		}
	}
	if in.ChildEntityID != "" {
		if filter.ChildEntityID, err = valueobjects.ParseEntityID(in.ChildEntityID); err != nil {
			return nil, domainerrors.NewValidation(err.Error())
		}
	}

	items, total, err := i.links.List(ctx, filter, page)
	if err != nil {
		return nil, err
	}

	items, info := db.KeysetPage(page, items, db.KeysetTotal(page, total), func(rel *domainrelationship.Relationship) string {
		return db.EncodeKeyset(rel.ID().String())
	})
	out := &ListOutput{
		Items:    make([]domainrelationship.Snapshot, 0, len(items)),
		PageInfo: info,
	}
	for _, rel := range items {
		out.Items = append(out.Items, rel.Snapshot())
	}
	return out, nil
}

// chainIDs is the ids of a type and its ancestors. Endpoints are
// polymorphic: a subtype participates in every relationship its ancestors
// do, so a filter by type matches the whole chain.
func (i *Interactor) chainIDs(ctx context.Context, rawTypeID string) ([]valueobjects.TypeDefinitionID, error) {
	typeID, err := valueobjects.ParseTypeDefinitionID(rawTypeID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}
	t, err := i.typeDefs.Get(ctx, typeID)
	if err != nil {
		return nil, err
	}
	err = uow.EnsureTenant(ctx, t.TenantID(), "type_definition", rawTypeID)
	if err != nil {
		return nil, err
	}
	chain, err := apptypedef.Chain(ctx, i.typeDefs, t)
	if err != nil {
		return nil, err
	}
	ids := make([]valueobjects.TypeDefinitionID, 0, len(chain))
	for _, link := range chain {
		ids = append(ids, link.ID())
	}
	return ids, nil
}

// createDefinitionWithin creates a relationship definition inside the
// caller's unit of work.
func (i *Interactor) createDefinitionWithin(ctx context.Context, tx db.Transactor, c *uow.Collector, tenant valueobjects.TenantID, parentTypeID, childTypeID valueobjects.TypeDefinitionID, in CreateDefinitionInput) (domainrelationship.DefinitionSnapshot, error) {
	typeDefs := i.typeDefs.WithTx(tx)
	defs := i.defs.WithTx(tx)

	existing, err := defs.GetByInternalName(ctx, tenant, in.InternalName)
	if err != nil && !domainerrors.IsNotFound(err) {
		return domainrelationship.DefinitionSnapshot{}, fmt.Errorf("check internal name: %w", err)
	}
	if existing != nil {
		return domainrelationship.DefinitionSnapshot{}, domainerrors.NewConflict("internal name already in use", "internal_name", in.InternalName)
	}
	ends, err := loadDefinitionEnds(ctx, typeDefs, defs, parentTypeID, childTypeID, in)
	if err != nil {
		return domainrelationship.DefinitionSnapshot{}, err
	}

	// The hidden companion type that carries this definition's attributes;
	// link values anchor to it with the relationship ID as the entity.
	attrSet, setEvents, err := domaintypedef.NewAttributeSet(
		tenant, "rel_"+in.InternalName+"_attrs", in.DisplayName+" (link attributes)", i.now())
	if err != nil {
		return domainrelationship.DefinitionSnapshot{}, err
	}
	err = typeDefs.Save(ctx, attrSet)
	if err != nil {
		return domainrelationship.DefinitionSnapshot{}, fmt.Errorf("save attribute set: %w", err)
	}

	def, defEvents, err := domainrelationship.NewDefinition(domainrelationship.NewDefinitionInput{
		TenantID:            tenant,
		InternalName:        in.InternalName,
		DisplayName:         in.DisplayName,
		Description:         in.Description,
		Kind:                domainrelationship.Kind(in.Kind),
		ParentType:          ends.parent,
		ChildType:           ends.child,
		ParentLabel:         in.ParentLabel,
		ChildLabel:          in.ChildLabel,
		AttributeSet:        attrSet,
		Extends:             ends.extends,
		ParentVersionPolicy: domainrelationship.VersionPolicy(in.ParentVersionPolicy),
		ChildVersionPolicy:  domainrelationship.VersionPolicy(in.ChildVersionPolicy),
		MinChildren:         in.MinChildren,
		MaxChildren:         in.MaxChildren,
		MinParents:          in.MinParents,
		MaxParents:          in.MaxParents,
	}, i.now())
	if err != nil {
		return domainrelationship.DefinitionSnapshot{}, err
	}
	err = defs.Save(ctx, def)
	if err != nil {
		return domainrelationship.DefinitionSnapshot{}, fmt.Errorf("save relationship definition: %w", err)
	}

	snap := def.Snapshot()
	c.CollectEvents(setEvents...)
	c.CollectEvents(defEvents...)
	c.RecordChange(activity.Change{
		Entity:   domainrelationship.DefinitionAggregateType,
		EntityID: def.ID().String(),
		Action:   activity.ActionCreated,
		After:    snap,
	})
	return snap, nil
}

func (i *Interactor) transitionDefinition(ctx context.Context, rawID string, action activity.Action) (*domainrelationship.DefinitionSnapshot, error) {
	id, err := valueobjects.ParseRelationshipDefinitionID(rawID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}

	var snap domainrelationship.DefinitionSnapshot
	err = i.uow.Execute(ctx, func(tx db.Transactor, c *uow.Collector) (err error) {
		defs := i.defs.WithTx(tx)

		def, err := defs.GetForUpdate(ctx, id)
		if err != nil {
			return err
		}
		err = uow.EnsureTenant(ctx, def.TenantID(), domainrelationship.DefinitionAggregateType, rawID)
		if err != nil {
			return err
		}
		before := def.Snapshot()

		var evts []events.Event
		switch action {
		case activity.ActionArchived:
			evts, err = def.Archive(i.now())
		default:
			evts, err = def.Restore(i.now())
		}
		if err != nil {
			return err
		}
		if err := defs.Save(ctx, def); err != nil {
			return fmt.Errorf("save relationship definition: %w", err)
		}

		snap = def.Snapshot()
		c.CollectEvents(evts...)
		c.RecordChange(activity.Change{
			Entity:   domainrelationship.DefinitionAggregateType,
			EntityID: def.ID().String(),
			Action:   action,
			Before:   before,
			After:    snap,
		})
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &snap, nil
}
