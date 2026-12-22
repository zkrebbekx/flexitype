package schema

import (
	"context"
	"fmt"

	appattribute "github.com/zkrebbekx/flexitype/application/attribute"
	appdependency "github.com/zkrebbekx/flexitype/application/dependency"
	apptypedef "github.com/zkrebbekx/flexitype/application/typedef"
	domainerrors "github.com/zkrebbekx/flexitype/domain/errors"
	domaintypedef "github.com/zkrebbekx/flexitype/domain/typedef"
)

// CloneInput names the source type and the new type's identity.
type CloneInput struct {
	SourceTypeID string
	InternalName string
	DisplayName  string
}

// CloneResult is the created type plus what was copied.
type CloneResult struct {
	Type         *domaintypedef.Snapshot `json:"type"`
	Attributes   int                     `json:"attributes"`
	Dependencies int                     `json:"dependencies"`
}

// Clone creates an independent new type from an existing one, copying its
// declared attributes (every field, including quantity unit family, computed
// spec and constraints) and the dependencies whose endpoints both belong to
// the source type. It does NOT copy values, and it does NOT copy the source's
// hierarchy position — the clone is a fresh root. Internal-name collisions are
// rejected by the underlying create paths.
func (i *Interactor) Clone(ctx context.Context, in CloneInput) (*CloneResult, error) {
	if in.InternalName == "" {
		return nil, domainerrors.NewValidation("clone requires a new internal name")
	}
	source, err := i.typeDefs.Get(ctx, in.SourceTypeID)
	if err != nil {
		return nil, err
	}

	displayName := in.DisplayName
	if displayName == "" {
		displayName = source.DisplayName
	}
	// A fresh root: extends is intentionally left empty (hierarchy not copied).
	created, err := i.typeDefs.Create(ctx, apptypedef.CreateInput{
		InternalName: in.InternalName,
		DisplayName:  displayName,
		Description:  source.Description,
	})
	if err != nil {
		return nil, err
	}

	// Copy declared attributes; remember source-attr-id → new-attr-id so
	// intra-type dependencies can be rewired onto the clone.
	newAttrIDBySourceID, err := i.cloneAttributes(ctx, source.ID.String(), created.ID.String())
	if err != nil {
		return nil, err
	}
	attrCount := len(newAttrIDBySourceID)
	depCount, err := i.cloneDependencies(ctx, newAttrIDBySourceID)
	if err != nil {
		return nil, err
	}

	return &CloneResult{Type: created, Attributes: attrCount, Dependencies: depCount}, nil
}

// cloneAttributes copies the attributes the source type declares onto the
// new type. It returns the new attribute id by source attribute id.
func (i *Interactor) cloneAttributes(ctx context.Context, sourceTypeID, newTypeID string) (map[string]string, error) {
	attrs, err := i.typeAttributes(ctx, sourceTypeID)
	if err != nil {
		return nil, err
	}
	newIDs := make(map[string]string, len(attrs))
	for k := range attrs {
		a := &attrs[k]
		computed, constraints, defaultValue := attributeRules(a)
		// Same tenant, so the source's unit-family id is valid verbatim.
		newAttr, err := i.attrs.Create(ctx, appattribute.CreateInput{
			TypeDefinitionID: newTypeID,
			InternalName:     a.InternalName,
			DisplayName:      a.DisplayName,
			Description:      a.Description,
			DataType:         a.DataType.String(),
			Required:         a.Required,
			MultiValued:      a.MultiValued,
			Unique:           a.Unique,
			Localizable:      a.Localizable,
			Scopable:         a.Scopable,
			UnitFamilyID:     a.UnitFamilyID,
			DisplayUnit:      a.DisplayUnit,
			Computed:         computed,
			Constraints:      constraints,
			DefaultValue:     defaultValue,
			Group:            a.Group,
			SortOrder:        a.SortOrder,
			HelpText:         a.HelpText,
		})
		if err != nil {
			return nil, fmt.Errorf("clone attribute %q: %w", a.InternalName, err)
		}
		newIDs[a.ID.String()] = newAttr.ID.String()
	}
	return newIDs, nil
}

// cloneDependencies copies the dependencies whose source and target
// attributes both belong to the cloned type, rewired onto the new attribute
// ids. It returns the number copied.
func (i *Interactor) cloneDependencies(ctx context.Context, newIDs map[string]string) (int, error) {
	deps, err := i.allDependencies(ctx)
	if err != nil {
		return 0, err
	}
	count := 0
	for k := range deps {
		d := &deps[k]
		srcNew, sOK := newIDs[d.SourceAttributeID.String()]
		tgtNew, tOK := newIDs[d.TargetAttributeID.String()]
		if !sOK || !tOK {
			continue // cross-type dependency; not part of this type's clone
		}
		conditions, effect := dependencyRules(d)
		_, err := i.deps.Create(ctx, appdependency.CreateInput{
			SourceAttributeID: srcNew,
			TargetAttributeID: tgtNew,
			Conditions:        conditions,
			Effect:            effect,
			Description:       d.Description,
		})
		if err != nil {
			return count, fmt.Errorf("clone dependency: %w", err)
		}
		count++
	}
	return count, nil
}
