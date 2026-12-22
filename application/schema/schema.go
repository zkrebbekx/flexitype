// Package schema exports and imports a tenant's schema — its type
// definitions, attribute definitions, relationship definitions and
// dependencies — as one JSON bundle keyed entirely by internal name (never
// by ID), so a bundle is portable across instances. Import is idempotent:
// it creates only what is missing (matched by internal name), so re-running
// a bundle is safe and a partial import can be completed by re-running.
package schema

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	appattribute "github.com/zkrebbekx/flexitype/application/attribute"
	appdependency "github.com/zkrebbekx/flexitype/application/dependency"
	apprelationship "github.com/zkrebbekx/flexitype/application/relationship"
	apptypedef "github.com/zkrebbekx/flexitype/application/typedef"
	appunit "github.com/zkrebbekx/flexitype/application/unit"
	domainattribute "github.com/zkrebbekx/flexitype/domain/attribute"
	domaindependency "github.com/zkrebbekx/flexitype/domain/dependency"
	domainerrors "github.com/zkrebbekx/flexitype/domain/errors"
	domainrelationship "github.com/zkrebbekx/flexitype/domain/relationship"
	domaintypedef "github.com/zkrebbekx/flexitype/domain/typedef"
	"github.com/zkrebbekx/flexitype/domain/valueobjects"
	"github.com/zkrebbekx/flexitype/pkg/db"
)

// jsonNull is the JSON text of a null, which marks an absent document.
const (
	jsonNull = "null"
)

// BundleVersion is the current bundle schema version.
const BundleVersion = 1

// Bundle is a portable, name-keyed snapshot of a tenant's schema.
type Bundle struct {
	Version                 int                      `json:"version"`
	UnitFamilies            []UnitFamily             `json:"unit_families,omitempty"`
	Types                   []Type                   `json:"types"`
	Attributes              []Attribute              `json:"attributes"`
	RelationshipDefinitions []RelationshipDefinition `json:"relationship_definitions"`
	Dependencies            []Dependency             `json:"dependencies"`
}

// UnitFamily is a quantity attribute's unit family, referenced from
// attributes by Name so a bundle stays ID-free and portable.
type UnitFamily struct {
	Name     string             `json:"name"`
	BaseUnit string             `json:"base_unit"`
	Units    map[string]float64 `json:"units"`
}

// Type is a type definition; Extends names the parent type (empty for a
// root).
type Type struct {
	InternalName string `json:"internal_name"`
	DisplayName  string `json:"display_name"`
	Description  string `json:"description,omitempty"`
	Extends      string `json:"extends,omitempty"`
}

// Attribute is an attribute definition anchored to its declaring type by
// name. UnitFamily names a bundle unit family (for quantity attributes);
// Computed carries the computed-attribute spec verbatim.
type Attribute struct {
	Type         string          `json:"type"`
	InternalName string          `json:"internal_name"`
	DisplayName  string          `json:"display_name"`
	Description  string          `json:"description,omitempty"`
	DataType     string          `json:"data_type"`
	Required     bool            `json:"required"`
	MultiValued  bool            `json:"multi_valued"`
	Unique       bool            `json:"unique"`
	Localizable  bool            `json:"localizable,omitempty"`
	Scopable     bool            `json:"scopable,omitempty"`
	UnitFamily   string          `json:"unit_family,omitempty"`
	DisplayUnit  string          `json:"display_unit,omitempty"`
	Computed     json.RawMessage `json:"computed,omitempty"`
	Constraints  json.RawMessage `json:"constraints,omitempty"`
	DefaultValue json.RawMessage `json:"default_value,omitempty"`
	Group        string          `json:"group,omitempty"`
	SortOrder    int             `json:"sort_order,omitempty"`
	HelpText     string          `json:"help_text,omitempty"`
}

// RelationshipDefinition references its endpoint types by name.
type RelationshipDefinition struct {
	InternalName        string `json:"internal_name"`
	DisplayName         string `json:"display_name"`
	Description         string `json:"description,omitempty"`
	Kind                string `json:"kind"`
	ParentType          string `json:"parent_type"`
	ChildType           string `json:"child_type"`
	ParentLabel         string `json:"parent_label,omitempty"`
	ChildLabel          string `json:"child_label,omitempty"`
	ParentVersionPolicy string `json:"parent_version_policy"`
	ChildVersionPolicy  string `json:"child_version_policy"`
	MinChildren         *int   `json:"min_children,omitempty"`
	MaxChildren         *int   `json:"max_children,omitempty"`
	MinParents          *int   `json:"min_parents,omitempty"`
	MaxParents          *int   `json:"max_parents,omitempty"`
}

// Dependency references its two attributes by type + attribute name.
type Dependency struct {
	SourceType      string          `json:"source_type"`
	SourceAttribute string          `json:"source_attribute"`
	TargetType      string          `json:"target_type"`
	TargetAttribute string          `json:"target_attribute"`
	Conditions      json.RawMessage `json:"conditions"`
	Effect          json.RawMessage `json:"effect"`
	Description     string          `json:"description,omitempty"`
}

// Interactor orchestrates the schema usecases over the aggregate
// interactors, reusing their validated create paths on import.
type Interactor struct {
	typeDefs *apptypedef.Interactor
	attrs    *appattribute.Interactor
	rels     *apprelationship.Interactor
	deps     *appdependency.Interactor
	// units carries quantity unit families through export/import and clone;
	// nil when unit families are disabled.
	units *appunit.Interactor
}

// NewInteractor wires the schema usecases. units (nil-able) makes quantity
// unit families portable in bundles.
func NewInteractor(typeDefs *apptypedef.Interactor, attrs *appattribute.Interactor, rels *apprelationship.Interactor, deps *appdependency.Interactor, units *appunit.Interactor) *Interactor {
	return &Interactor{typeDefs: typeDefs, attrs: attrs, rels: rels, deps: deps, units: units}
}

// Export gathers the caller's tenant schema into a bundle.
func (i *Interactor) Export(ctx context.Context) (*Bundle, error) {
	bundle := &Bundle{Version: BundleVersion}

	// Unit families first — quantity attributes reference them by name.
	unitNameByID, err := i.exportUnits(ctx, bundle)
	if err != nil {
		return nil, err
	}

	// Types (entity kind only — relationship attribute-set companions are
	// recreated implicitly when their relationship definition imports).
	types, err := i.allTypes(ctx)
	if err != nil {
		return nil, err
	}
	typeByID := make(map[string]string, len(types)) // type id -> internal name
	for k := range types {
		typeByID[types[k].ID.String()] = types[k].InternalName
	}
	for k := range types {
		t := &types[k]
		if t.Kind != domaintypedef.KindEntity {
			continue
		}
		bundle.Types = append(bundle.Types, bundleType(t, typeByID))
		if err := i.exportAttributes(ctx, bundle, t, unitNameByID); err != nil {
			return nil, err
		}
	}

	if err := i.exportRelationships(ctx, bundle, typeByID); err != nil {
		return nil, err
	}
	if err := i.exportDependencies(ctx, bundle); err != nil {
		return nil, err
	}
	return bundle, nil
}

// pageAll reads every page of a list, 200 items at a time.
func pageAll[T any](fetch func(db.PageArgs) ([]T, db.PageInfo, error)) ([]T, error) {
	var all []T
	var cursor *string
	for {
		items, info, err := fetch(db.PageArgs{Limit: new(200), Cursor: cursor})
		if err != nil {
			return nil, err
		}
		all = append(all, items...)
		if !info.HasNextPage {
			return all, nil
		}
		cursor = info.NextCursor
	}
}

// bundleType is the bundle entry of one entity type.
func bundleType(t *domaintypedef.Snapshot, typeByID map[string]string) Type {
	bt := Type{InternalName: t.InternalName, DisplayName: t.DisplayName, Description: t.Description}
	if t.ExtendsID != nil {
		bt.Extends = typeByID[t.ExtendsID.String()]
	}
	return bt
}

// bundleAttribute is the bundle entry of one attribute. A rule that does not
// marshal is left out of the entry.
func bundleAttribute(typeName string, a *domainattribute.Snapshot, unitNameByID map[string]string) Attribute {
	ba := Attribute{
		Type:         typeName,
		InternalName: a.InternalName,
		DisplayName:  a.DisplayName,
		Description:  a.Description,
		DataType:     a.DataType.String(),
		Required:     a.Required,
		MultiValued:  a.MultiValued,
		Unique:       a.Unique,
		Localizable:  a.Localizable,
		Scopable:     a.Scopable,
		DisplayUnit:  a.DisplayUnit,
		Group:        a.Group,
		SortOrder:    a.SortOrder,
		HelpText:     a.HelpText,
	}
	if a.UnitFamilyID != "" {
		ba.UnitFamily = unitNameByID[a.UnitFamilyID]
	}
	ba.Computed, ba.Constraints, ba.DefaultValue = attributeRules(a)
	return ba
}

// attributeRules is an attribute's computed definition, constraints and
// default as JSON. A rule that is absent, or that does not marshal, is nil.
func attributeRules(a *domainattribute.Snapshot) (computed, constraints, defaultValue json.RawMessage) {
	if a.Computed != nil {
		if raw, err := json.Marshal(a.Computed); err == nil {
			computed = raw
		}
	}
	if raw, err := json.Marshal(a.Constraints); err == nil && string(raw) != jsonNull {
		constraints = raw
	}
	if a.DefaultValue != nil {
		if raw, err := json.Marshal(a.DefaultValue); err == nil {
			defaultValue = raw
		}
	}
	return computed, constraints, defaultValue
}

// dependencyRules is a dependency's conditions and effect as JSON. A part
// that does not marshal is nil.
func dependencyRules(d *domaindependency.Snapshot) (conditions, effect json.RawMessage) {
	if raw, err := json.Marshal(d.Conditions); err == nil {
		conditions = raw
	}
	if raw, err := json.Marshal(d.Effect); err == nil {
		effect = raw
	}
	return conditions, effect
}

type attrLoc struct{ typeName, attrName string }

// ImportResult reports what an import created versus skipped (already
// present), per object kind.
type ImportResult struct {
	Types                   KindCount `json:"types"`
	Attributes              KindCount `json:"attributes"`
	RelationshipDefinitions KindCount `json:"relationship_definitions"`
	Dependencies            KindCount `json:"dependencies"`
}

// KindCount tallies created and skipped objects of one kind.
type KindCount struct {
	Created int `json:"created"`
	Skipped int `json:"skipped"`
}

// Import applies a bundle idempotently: it creates objects missing by
// internal name and skips those already present, in dependency order
// (types, attributes, relationship definitions, dependencies). It is not a
// single transaction — re-running completes a partial import.
func (i *Interactor) Import(ctx context.Context, bundle *Bundle) (*ImportResult, error) {
	if bundle == nil {
		return nil, domainerrors.NewValidation("bundle is required")
	}
	if bundle.Version != BundleVersion {
		return nil, domainerrors.NewValidation("unsupported bundle version", "version", bundle.Version, "supported", BundleVersion)
	}
	im := &schemaImport{i: i, res: &ImportResult{}}
	var err error

	// 0. Unit families — quantity attributes resolve their family by name.
	im.unitIDByName, err = i.importUnitFamilies(ctx, bundle.UnitFamilies)
	if err != nil {
		return nil, err
	}
	// 1. Types, parents before children.
	if err := im.types(ctx, bundle.Types); err != nil {
		return nil, err
	}
	// 2. Attributes.
	if err := im.attributes(ctx, bundle.Attributes); err != nil {
		return nil, err
	}
	// 3. Relationship definitions.
	if err := im.relationships(ctx, bundle.RelationshipDefinitions); err != nil {
		return nil, err
	}
	// 4. Dependencies.
	if err := im.dependencies(ctx, bundle.Dependencies); err != nil {
		return nil, err
	}
	return im.res, nil
}

// exportDependencies adds the dependencies to the bundle, each attribute id
// resolved to type.attr by name. A dependency whose attribute is archived or
// missing is left out.
func (i *Interactor) exportDependencies(ctx context.Context, bundle *Bundle) error {
	attrRef, err := i.attributeRefs(ctx)
	if err != nil {
		return err
	}
	deps, err := i.allDependencies(ctx)
	if err != nil {
		return err
	}
	for k := range deps {
		d := &deps[k]
		src, srcOK := attrRef[d.SourceAttributeID.String()]
		tgt, tgtOK := attrRef[d.TargetAttributeID.String()]
		if !srcOK || !tgtOK {
			continue // attribute archived or missing; skip dangling dep
		}
		bd := Dependency{
			SourceType: src.typeName, SourceAttribute: src.attrName,
			TargetType: tgt.typeName, TargetAttribute: tgt.attrName,
			Description: d.Description,
		}
		bd.Conditions, bd.Effect = dependencyRules(d)
		bundle.Dependencies = append(bundle.Dependencies, bd)
	}
	return nil
}

// exportRelationships adds the relationship definitions to the bundle.
func (i *Interactor) exportRelationships(ctx context.Context, bundle *Bundle, typeByID map[string]string) error {
	rels, err := pageAll(func(p db.PageArgs) ([]domainrelationship.DefinitionSnapshot, db.PageInfo, error) {
		out, err := i.rels.ListDefinitions(ctx, apprelationship.DefinitionListInput{Page: p})
		if err != nil {
			return nil, db.PageInfo{}, err
		}
		return out.Items, out.PageInfo, nil
	})
	if err != nil {
		return err
	}
	for k := range rels {
		r := &rels[k]
		bundle.RelationshipDefinitions = append(bundle.RelationshipDefinitions, RelationshipDefinition{
			InternalName:        r.InternalName,
			DisplayName:         r.DisplayName,
			Description:         r.Description,
			Kind:                string(r.Kind),
			ParentType:          typeByID[r.ParentTypeID.String()],
			ChildType:           typeByID[r.ChildTypeID.String()],
			ParentLabel:         r.ParentLabel,
			ChildLabel:          r.ChildLabel,
			ParentVersionPolicy: string(r.ParentVersionPolicy),
			ChildVersionPolicy:  string(r.ChildVersionPolicy),
			MinChildren:         r.MinChildren,
			MaxChildren:         r.MaxChildren,
			MinParents:          r.MinParents,
			MaxParents:          r.MaxParents,
		})
	}
	return nil
}

// allDependencies is every dependency of the tenant.
func (i *Interactor) allDependencies(ctx context.Context) ([]domaindependency.Snapshot, error) {
	return pageAll(func(p db.PageArgs) ([]domaindependency.Snapshot, db.PageInfo, error) {
		out, err := i.deps.List(ctx, appdependency.ListInput{Page: p})
		if err != nil {
			return nil, db.PageInfo{}, err
		}
		return out.Items, out.PageInfo, nil
	})
}

// exportAttributes adds the attributes a type owns to the bundle.
func (i *Interactor) exportAttributes(ctx context.Context, bundle *Bundle, t *domaintypedef.Snapshot, unitNameByID map[string]string) error {
	attrs, err := i.typeAttributes(ctx, t.ID.String())
	if err != nil {
		return err
	}
	for k := range attrs {
		bundle.Attributes = append(bundle.Attributes, bundleAttribute(t.InternalName, &attrs[k], unitNameByID))
	}
	return nil
}

// exportUnits adds the unit families to the bundle and returns their names
// by id.
func (i *Interactor) exportUnits(ctx context.Context, bundle *Bundle) (map[string]string, error) {
	unitNameByID := map[string]string{}
	if i.units == nil {
		return unitNameByID, nil
	}
	families, err := i.units.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, f := range families {
		unitNameByID[f.ID.String()] = f.Name
		bundle.UnitFamilies = append(bundle.UnitFamilies, UnitFamily{
			Name: f.Name, BaseUnit: f.BaseUnit, Units: f.Units,
		})
	}
	return unitNameByID, nil
}

// schemaImport is one bundle import in progress: the ids of what exists,
// by name, and the tally of what it created and skipped.
type schemaImport struct {
	i             *Interactor
	res           *ImportResult
	unitIDByName  map[string]string
	typeIDByName  map[string]string
	attrIDs       map[string]string // "type.attr" -> attribute id
	attrFamilyIDs map[string]string // attribute id -> unit family id
}

// types creates the bundle's types that are missing, parents before
// children.
func (im *schemaImport) types(ctx context.Context, types []Type) error {
	var err error
	im.typeIDByName, err = im.i.currentTypeIDs(ctx)
	if err != nil {
		return err
	}
	ordered, err := topoSortTypes(types)
	if err != nil {
		return err
	}
	for _, t := range ordered {
		if _, exists := im.typeIDByName[t.InternalName]; exists {
			im.res.Types.Skipped++
			continue
		}
		in := apptypedef.CreateInput{InternalName: t.InternalName, DisplayName: t.DisplayName, Description: t.Description}
		if t.Extends != "" {
			parentID, ok := im.typeIDByName[t.Extends]
			if !ok {
				return domainerrors.NewValidation("type extends an unknown type", "type", t.InternalName, "extends", t.Extends)
			}
			in.ExtendsID = parentID
		}
		snap, serr := im.i.typeDefs.Create(ctx, in)
		if serr != nil {
			return fmt.Errorf("import type %q: %w", t.InternalName, serr)
		}
		im.typeIDByName[t.InternalName] = snap.ID.String()
		im.res.Types.Created++
	}
	return nil
}

// attributes creates the bundle's attributes that are missing.
func (im *schemaImport) attributes(ctx context.Context, attrs []Attribute) error {
	var err error
	im.attrIDs, im.attrFamilyIDs, err = im.i.currentAttributeIDs(ctx, im.typeIDByName)
	if err != nil {
		return err
	}
	for k := range attrs {
		a := &attrs[k]
		typeID, ok := im.typeIDByName[a.Type]
		if !ok {
			return domainerrors.NewValidation("attribute references an unknown type", "attribute", a.InternalName, "type", a.Type)
		}
		if _, exists := im.attrIDs[a.Type+"."+a.InternalName]; exists {
			im.res.Attributes.Skipped++
			continue
		}
		unitFamilyID := ""
		if a.UnitFamily != "" {
			id, ok := im.unitIDByName[a.UnitFamily]
			if !ok {
				return domainerrors.NewValidation("attribute references an unknown unit family",
					"attribute", a.InternalName, "unit_family", a.UnitFamily)
			}
			unitFamilyID = id
		}
		snap, snapErr := im.i.attrs.Create(ctx, appattribute.CreateInput{
			TypeDefinitionID: typeID,
			InternalName:     a.InternalName,
			DisplayName:      a.DisplayName,
			Description:      a.Description,
			DataType:         a.DataType,
			Required:         a.Required,
			MultiValued:      a.MultiValued,
			Unique:           a.Unique,
			Localizable:      a.Localizable,
			Scopable:         a.Scopable,
			UnitFamilyID:     unitFamilyID,
			DisplayUnit:      a.DisplayUnit,
			Computed:         a.Computed,
			Constraints:      a.Constraints,
			DefaultValue:     a.DefaultValue,
			Group:            a.Group,
			SortOrder:        a.SortOrder,
			HelpText:         a.HelpText,
		})
		if snapErr != nil {
			return fmt.Errorf("import attribute %q.%q: %w", a.Type, a.InternalName, snapErr)
		}
		im.attrIDs[a.Type+"."+a.InternalName] = snap.ID.String()
		im.attrFamilyIDs[snap.ID.String()] = snap.UnitFamilyID
		im.res.Attributes.Created++
	}
	return nil
}

// relationships creates the bundle's relationship definitions that are
// missing.
func (im *schemaImport) relationships(ctx context.Context, rels []RelationshipDefinition) error {
	relNames, err := im.i.currentRelationshipNames(ctx)
	if err != nil {
		return err
	}
	for k := range rels {
		r := &rels[k]
		if relNames[r.InternalName] {
			im.res.RelationshipDefinitions.Skipped++
			continue
		}
		parentID, pOK := im.typeIDByName[r.ParentType]
		childID, cOK := im.typeIDByName[r.ChildType]
		if !pOK || !cOK {
			return domainerrors.NewValidation("relationship references an unknown type", "relationship", r.InternalName)
		}
		_, err := im.i.rels.CreateDefinition(ctx, apprelationship.CreateDefinitionInput{
			InternalName:        r.InternalName,
			DisplayName:         r.DisplayName,
			Description:         r.Description,
			Kind:                r.Kind,
			ParentTypeID:        parentID,
			ChildTypeID:         childID,
			ParentLabel:         r.ParentLabel,
			ChildLabel:          r.ChildLabel,
			ParentVersionPolicy: r.ParentVersionPolicy,
			ChildVersionPolicy:  r.ChildVersionPolicy,
			MinChildren:         r.MinChildren,
			MaxChildren:         r.MaxChildren,
			MinParents:          r.MinParents,
			MaxParents:          r.MaxParents,
		})
		if err != nil {
			return fmt.Errorf("import relationship %q: %w", r.InternalName, err)
		}
		relNames[r.InternalName] = true
		im.res.RelationshipDefinitions.Created++
	}
	return nil
}

// dependencies creates the bundle's dependencies that are missing. They are
// matched by the whole rule: source, target, canonical conditions and
// canonical effect. The endpoint pair alone is not a key. A cascading
// picklist is by construction several rules on one source→target pair, one
// per source value, and a pair key silently skipped every rule on the pair
// after the first.
func (im *schemaImport) dependencies(ctx context.Context, deps []Dependency) error {
	existingDeps, err := im.i.currentDependencyKeys(ctx)
	if err != nil {
		return err
	}
	familyByID, err := im.i.currentUnitFamilies(ctx)
	if err != nil {
		return err
	}
	for k := range deps {
		d := &deps[k]
		srcID, sOK := im.attrIDs[d.SourceType+"."+d.SourceAttribute]
		tgtID, tOK := im.attrIDs[d.TargetType+"."+d.TargetAttribute]
		if !sOK || !tOK {
			return domainerrors.NewValidation("dependency references an unknown attribute", "source", d.SourceType+"."+d.SourceAttribute, "target", d.TargetType+"."+d.TargetAttribute)
		}
		key, rule, err := bundleDependencyKeys(*d, srcID, tgtID, im.attrFamilyIDs, familyByID)
		if err != nil {
			return fmt.Errorf("import dependency %s->%s: %w", d.SourceType+"."+d.SourceAttribute, d.TargetType+"."+d.TargetAttribute, err)
		}
		// Identity is the RULE — source, target and conditions — not the rule
		// plus its effect.
		//
		// Keying on the effect too meant a bundle whose rule the tenant already
		// had, configured differently, was read as a rule the tenant did not
		// have: import created a second one alongside. The resolver then merged
		// the pair into the stricter of the two, so re-applying a template
		// after someone had tuned one of its rules silently changed what the
		// tenant enforced, permanently and with no way back through templates.
		//
		// Skipping is the conservative answer. Import creates what is missing;
		// it has never updated, and overwriting a rule an operator deliberately
		// tuned would be worse than leaving it. Cascading picklists are
		// unaffected: several rules on one pair differ in their CONDITIONS,
		// which are part of the identity.
		if existingDeps[key] || existingDeps[rule] {
			im.res.Dependencies.Skipped++
			continue
		}
		_, err = im.i.deps.Create(ctx, appdependency.CreateInput{
			SourceAttributeID: srcID,
			TargetAttributeID: tgtID,
			Conditions:        d.Conditions,
			Effect:            d.Effect,
			Description:       d.Description,
		})
		if err != nil {
			return fmt.Errorf("import dependency %s->%s: %w", d.SourceType+"."+d.SourceAttribute, d.TargetType+"."+d.TargetAttribute, err)
		}
		existingDeps[key] = true
		existingDeps[rule] = true
		im.res.Dependencies.Created++
	}
	return nil
}

// attributeRefs maps every attribute id to its (type name, attribute name).
func (i *Interactor) attributeRefs(ctx context.Context) (map[string]attrLoc, error) {
	types, err := i.allTypes(ctx)
	if err != nil {
		return nil, err
	}
	refs := map[string]attrLoc{}
	for k := range types {
		t := &types[k]
		attrs, err := i.typeAttributes(ctx, t.ID.String())
		if err != nil {
			return nil, err
		}
		for j := range attrs {
			refs[attrs[j].ID.String()] = attrLoc{typeName: t.InternalName, attrName: attrs[j].InternalName}
		}
	}
	return refs, nil
}

// allTypes is every type of the tenant, of every kind.
func (i *Interactor) allTypes(ctx context.Context) ([]domaintypedef.Snapshot, error) {
	return pageAll(func(p db.PageArgs) ([]domaintypedef.Snapshot, db.PageInfo, error) {
		out, err := i.typeDefs.List(ctx, apptypedef.ListInput{Page: p})
		if err != nil {
			return nil, db.PageInfo{}, err
		}
		return out.Items, out.PageInfo, nil
	})
}

// typeAttributes is every attribute a type declares itself.
func (i *Interactor) typeAttributes(ctx context.Context, typeID string) ([]domainattribute.Snapshot, error) {
	return pageAll(func(p db.PageArgs) ([]domainattribute.Snapshot, db.PageInfo, error) {
		out, err := i.attrs.ListByTypeDefinition(ctx, typeID, p)
		if err != nil {
			return nil, db.PageInfo{}, err
		}
		return out.Items, out.PageInfo, nil
	})
}

// importUnitFamilies creates each bundle unit family that is not already
// present (matched by name), returning name→id for every family the tenant
// now has. A bundle carrying families when unit support is disabled is a
// validation error.
func (i *Interactor) importUnitFamilies(ctx context.Context, families []UnitFamily) (map[string]string, error) {
	idByName := map[string]string{}
	if i.units == nil {
		if len(families) > 0 {
			return nil, domainerrors.NewValidation("bundle declares unit families but unit support is disabled in this deployment")
		}
		return idByName, nil
	}
	existing, err := i.units.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, f := range existing {
		idByName[f.Name] = f.ID.String()
	}
	for _, f := range families {
		if _, ok := idByName[f.Name]; ok {
			continue
		}
		created, err := i.units.Create(ctx, appunit.CreateInput{
			Name: f.Name, BaseUnit: f.BaseUnit, Units: f.Units,
		})
		if err != nil {
			return nil, fmt.Errorf("import unit family %q: %w", f.Name, err)
		}
		idByName[f.Name] = created.ID.String()
	}
	return idByName, nil
}

func (i *Interactor) currentTypeIDs(ctx context.Context) (map[string]string, error) {
	ids := map[string]string{}
	cursor := (*string)(nil)
	for {
		out, err := i.typeDefs.List(ctx, apptypedef.ListInput{Page: db.PageArgs{Limit: new(200), Cursor: cursor}})
		if err != nil {
			return nil, err
		}
		for i := range out.Items {
			t := &out.Items[i]
			ids[t.InternalName] = t.ID.String()
		}
		if !out.PageInfo.HasNextPage {
			break
		}
		cursor = out.PageInfo.NextCursor
	}
	return ids, nil
}

// currentAttributeIDs returns the tenant's attribute IDs keyed by
// "type.attribute" name, plus each attribute's unit-family ID keyed by
// attribute ID (empty when the attribute has none). The family map lets the
// dependency step rebase a bundle rule's quantity operands the way the
// create path does.
func (i *Interactor) currentAttributeIDs(ctx context.Context, typeIDByName map[string]string) (attrIDByName, familyIDByAttr map[string]string, err error) {
	ids := map[string]string{}
	familyIDs := map[string]string{}
	for name, typeID := range typeIDByName {
		cursor := (*string)(nil)
		for {
			out, err := i.attrs.ListByTypeDefinition(ctx, typeID, db.PageArgs{Limit: new(200), Cursor: cursor})
			if err != nil {
				return nil, nil, err
			}
			for i := range out.Items {
				a := &out.Items[i]
				ids[name+"."+a.InternalName] = a.ID.String()
				familyIDs[a.ID.String()] = a.UnitFamilyID
			}
			if !out.PageInfo.HasNextPage {
				break
			}
			cursor = out.PageInfo.NextCursor
		}
	}
	return ids, familyIDs, nil
}

func (i *Interactor) currentRelationshipNames(ctx context.Context) (map[string]bool, error) {
	names := map[string]bool{}
	cursor := (*string)(nil)
	for {
		out, err := i.rels.ListDefinitions(ctx, apprelationship.DefinitionListInput{Page: db.PageArgs{Limit: new(200), Cursor: cursor}})
		if err != nil {
			return nil, err
		}
		for i := range out.Items {
			r := &out.Items[i]
			names[r.InternalName] = true
		}
		if !out.PageInfo.HasNextPage {
			break
		}
		cursor = out.PageInfo.NextCursor
	}
	return names, nil
}

// currentDependencyKeys returns the rule key of every dependency the tenant
// already has. The stored conditions and effect are already rebased, so
// marshalling them yields the canonical form directly.
func (i *Interactor) currentDependencyKeys(ctx context.Context) (map[string]bool, error) {
	keys := map[string]bool{}
	cursor := (*string)(nil)
	for {
		out, err := i.deps.List(ctx, appdependency.ListInput{Page: db.PageArgs{Limit: new(200), Cursor: cursor}})
		if err != nil {
			return nil, err
		}
		for i := range out.Items {
			d := &out.Items[i]
			key, err := dependencyRuleKey(d.SourceAttributeID.String(), d.TargetAttributeID.String(), d.Conditions, d.Effect)
			if err != nil {
				return nil, err
			}
			keys[key] = true
			rule, err := dependencyIdentityKey(d.SourceAttributeID.String(), d.TargetAttributeID.String(), d.Conditions)
			if err != nil {
				return nil, err
			}
			keys[rule] = true
		}
		if !out.PageInfo.HasNextPage {
			break
		}
		cursor = out.PageInfo.NextCursor
	}
	return keys, nil
}

// currentUnitFamilies returns the tenant's unit families keyed by ID, or an
// empty map when unit support is disabled.
func (i *Interactor) currentUnitFamilies(ctx context.Context) (map[string]appunit.Family, error) {
	byID := map[string]appunit.Family{}
	if i.units == nil {
		return byID, nil
	}
	families, err := i.units.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, f := range families {
		byID[f.ID.String()] = f
	}
	return byID, nil
}

// bundleDependencyKey decodes a bundle rule through the domain
// unmarshallers, rebases its quantity operands the way the create path
// does, and returns the rule's idempotency key. Without the rebase a
// hand-authored quantity operand with an absent or wrong base never matches
// the stored rule, and every re-import creates one more copy.
func bundleDependencyKeys(d Dependency, srcID, tgtID string, attrFamilyIDs map[string]string, familyByID map[string]appunit.Family) (ruleKey, identityKey string, err error) {
	var conditions []domaindependency.Condition
	if len(d.Conditions) > 0 && string(d.Conditions) != jsonNull {
		if err = json.Unmarshal(d.Conditions, &conditions); err != nil {
			return "", "", domainerrors.NewValidation("invalid conditions", "error", err.Error())
		}
	}
	var effect domaindependency.Effect
	if len(d.Effect) > 0 && string(d.Effect) != jsonNull {
		if err = json.Unmarshal(d.Effect, &effect); err != nil {
			return "", "", domainerrors.NewValidation("invalid effect", "error", err.Error())
		}
	}
	err = appdependency.RebaseRuleOperands(conditions, &effect,
		rebaseFunc(attrFamilyIDs[srcID], familyByID),
		rebaseFunc(attrFamilyIDs[tgtID], familyByID))
	if err != nil {
		return "", "", err
	}
	key, err := dependencyRuleKey(srcID, tgtID, conditions, effect)
	if err != nil {
		return "", "", err
	}
	rule, err := dependencyIdentityKey(srcID, tgtID, conditions)
	if err != nil {
		return "", "", err
	}
	return key, rule, nil
}

// dependencyIdentityKey identifies the RULE — which attribute's values decide
// what, about which other attribute — without its effect.
//
// Two entries sharing this key are one rule configured two ways, never two
// rules. The effect is deliberately absent: it is what an operator tunes, and
// a tuned rule must still be recognised as the rule the bundle already
// created.
func dependencyIdentityKey(srcID, tgtID string, conditions []domaindependency.Condition) (string, error) {
	condJSON, err := json.Marshal(conditions)
	if err != nil {
		return "", err
	}
	condCanon, err := canonicalizeJSON(condJSON)
	if err != nil {
		return "", err
	}
	return "rule|" + srcID + "->" + tgtID + "|" + string(condCanon), nil
}

// rebaseFunc returns the operand rebase for one attribute: appunit.Rebase
// against the attribute's unit family, or the identity when the attribute
// has no resolvable family. In the identity case the create path rejects a
// quantity rule with its own validation error, so the key never has to
// match a stored one.
func rebaseFunc(familyID string, familyByID map[string]appunit.Family) func(valueobjects.Value) (valueobjects.Value, error) {
	fam, ok := familyByID[familyID]
	if familyID == "" || !ok {
		return func(v valueobjects.Value) (valueobjects.Value, error) { return v, nil }
	}
	return func(v valueobjects.Value) (valueobjects.Value, error) { return appunit.Rebase(fam, v) }
}

// dependencyRuleKey builds the import idempotency key for one dependency
// rule: the source attribute ID, the target attribute ID, the canonical
// conditions JSON and the canonical effect JSON. The description does not
// participate: two rules that differ only in description are one rule.
//
// The conditions and the effect pass through the domain marshallers, so
// every operand takes its stored, self-describing form. canonicalizeJSON
// then sorts every object's keys, so a hand-authored bundle and an exported
// bundle produce one key for one rule. Array order participates: two "in"
// conditions whose members differ only in order produce two keys, and the
// import then creates a legal duplicate rule — it never silently skips a
// distinct one.
func dependencyRuleKey(srcID, tgtID string, conditions []domaindependency.Condition, effect domaindependency.Effect) (string, error) {
	condJSON, err := json.Marshal(conditions)
	if err != nil {
		return "", err
	}
	effJSON, err := json.Marshal(effect)
	if err != nil {
		return "", err
	}
	condCanon, err := canonicalizeJSON(condJSON)
	if err != nil {
		return "", err
	}
	effCanon, err := canonicalizeJSON(effJSON)
	if err != nil {
		return "", err
	}
	return srcID + "->" + tgtID + "|" + string(condCanon) + "|" + string(effCanon), nil
}

// canonicalizeJSON re-encodes a JSON document deterministically: object keys
// sort and insignificant whitespace drops. Numbers decode as json.Number,
// so they keep their exact source digits and a large integer cannot
// collapse into a neighbouring key through a float64 round-trip.
func canonicalizeJSON(raw []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var doc any
	if err := dec.Decode(&doc); err != nil {
		return nil, err
	}
	return json.Marshal(doc)
}

// topoSortTypes orders types so a parent always precedes its subtypes.
func topoSortTypes(types []Type) ([]Type, error) {
	byName := make(map[string]Type, len(types))
	for _, t := range types {
		byName[t.InternalName] = t
	}
	var ordered []Type
	visited := map[string]int{} // 0 unseen, 1 in-progress, 2 done
	var visit func(name string) error
	visit = func(name string) error {
		switch visited[name] {
		case 2:
			return nil
		case 1:
			return domainerrors.NewValidation("type inheritance cycle detected", "type", name)
		}
		t, ok := byName[name]
		if !ok {
			return nil // extends an existing (already-imported) type
		}
		visited[name] = 1
		if t.Extends != "" {
			if err := visit(t.Extends); err != nil {
				return err
			}
		}
		visited[name] = 2
		ordered = append(ordered, t)
		return nil
	}
	for _, t := range types {
		if err := visit(t.InternalName); err != nil {
			return nil, err
		}
	}
	return ordered, nil
}
