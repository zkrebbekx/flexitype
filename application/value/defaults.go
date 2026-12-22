package value

import (
	"context"
	"time"

	apptypedef "github.com/zkrebbekx/flexitype/application/typedef"
	"github.com/zkrebbekx/flexitype/application/uow"
	domainattribute "github.com/zkrebbekx/flexitype/domain/attribute"
	domainerrors "github.com/zkrebbekx/flexitype/domain/errors"
	domaintypedef "github.com/zkrebbekx/flexitype/domain/typedef"
	"github.com/zkrebbekx/flexitype/domain/valueobjects"
	"github.com/zkrebbekx/flexitype/pkg/db"
)

// AppliedDefault names one attribute a run seeded, and the value it wrote.
type AppliedDefault struct {
	AttributeDefinitionID string `json:"attribute_definition_id"`
	InternalName          string `json:"internal_name"`
	Value                 string `json:"value"`
}

// ApplyDefaultsOutput reports what one run seeded.
type ApplyDefaultsOutput struct {
	EntityID string `json:"entity_id"`
	// Applied lists the attributes this run wrote, in schema order.
	Applied []AppliedDefault `json:"applied"`
	// Skipped counts the declared defaults the entity already satisfied.
	Skipped int `json:"skipped"`
}

// ApplyDefaults writes every declared default the entity does not already
// hold, resolving a dynamic default (now, today, a relative period) at the
// moment of the call.
//
// It exists because a declared default did nothing at all. Defaults were
// decoded, validated, stored, cloned, exported and rendered in the console,
// and DefaultFor had no caller outside its own tests: an attribute declared
// with `today` and required never received a value, and completeness scored
// it absent forever, with nothing reporting the gap.
//
// The rules it applies:
//
//   - Only the BASE scope is seeded. A default has no locale or channel, so
//     inventing one per scope would guess at a schema the author did not
//     write.
//   - An attribute that already holds a live value at the base scope is
//     left alone, whatever its value. Seeding is not repair.
//   - A COMPUTED attribute is skipped. Its value is derived, and the first
//     recompute would overwrite whatever a default put there.
//   - Every write goes through the ordinary value path, so validation,
//     constraints, dependencies, uniqueness, activity, events and the
//     computed materializer all behave exactly as they do for a written
//     value. A default that violates its own constraints is reported rather
//     than forced.
//
// Applying is EXPLICIT: it seeds one entity when called. Seeding implicitly
// on the write that creates an entity would put a probe on the hottest path
// and change what every existing deployment writes, which is a decision for
// the deployment rather than for this function.
func (i *Interactor) ApplyDefaults(ctx context.Context, rawTypeDefID, rawEntityID string) (*ApplyDefaultsOutput, error) {
	typeID, err := valueobjects.ParseTypeDefinitionID(rawTypeDefID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}
	entityID, err := valueobjects.ParseEntityID(rawEntityID)
	if err != nil {
		return nil, domainerrors.NewValidation(err.Error())
	}
	t, err := i.typeDefs.Get(ctx, typeID)
	if err != nil {
		return nil, err
	}
	err = uow.EnsureTenant(ctx, t.TenantID(), "type_definition", rawTypeDefID)
	if err != nil {
		return nil, err
	}

	candidates, err := i.defaultCandidates(ctx, t)
	if err != nil {
		return nil, err
	}
	held, err := i.heldBaseValues(ctx, t.TenantID(), entityID)
	if err != nil {
		return nil, err
	}

	out := &ApplyDefaultsOutput{EntityID: rawEntityID, Applied: []AppliedDefault{}}
	var pending []domainattribute.Snapshot
	for i := range candidates {
		s := &candidates[i]
		if held[s.ID.String()] {
			out.Skipped++
			continue
		}
		pending = append(pending, *s)
	}
	if len(pending) == 0 {
		return out, nil
	}

	now := i.now()
	err = i.uow.Execute(ctx, func(tx db.Transactor, c *uow.Collector) error {
		out.Applied = out.Applied[:0]
		for k := range pending {
			applied, ok, aerr := i.applyDefault(ctx, tx, c, &pending[k], now, rawEntityID, rawTypeDefID)
			if aerr != nil {
				return aerr
			}
			if ok {
				out.Applied = append(out.Applied, applied)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// defaultCandidates is the type's attributes that declare a default and are
// not computed. It covers the whole chain, nearest declaration first, so a
// subtype that redeclares a name keeps its own default.
func (i *Interactor) defaultCandidates(ctx context.Context, t *domaintypedef.TypeDefinition) ([]domainattribute.Snapshot, error) {
	chain, err := apptypedef.Chain(ctx, i.typeDefs, t)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var candidates []domainattribute.Snapshot
	for _, link := range chain {
		attrs, err := domainattribute.ListAllForType(ctx, i.attrs, link.ID())
		if err != nil {
			return nil, err
		}
		for _, a := range attrs {
			s := a.Snapshot()
			if seen[s.InternalName] {
				continue
			}
			seen[s.InternalName] = true
			if s.DefaultValue != nil && s.Computed == nil {
				candidates = append(candidates, s)
			}
		}
	}
	return candidates, nil
}

// heldBaseValues is the set of attribute ids the entity holds a base-scope
// value for. A scoped value does not satisfy the base one.
func (i *Interactor) heldBaseValues(ctx context.Context, tenant valueobjects.TenantID, entityID valueobjects.EntityID) (map[string]bool, error) {
	current, err := i.reads.ListByEntities(ctx, tenant, []valueobjects.EntityID{entityID})
	if err != nil {
		return nil, err
	}
	held := map[string]bool{}
	for _, av := range current {
		if av.Scope().Locale == "" && av.Scope().Channel == "" {
			held[av.AttributeDefinitionID().String()] = true
		}
	}
	return held, nil
}

// applyDefault writes one attribute's default. It reports false when the
// default resolves to no value.
func (i *Interactor) applyDefault(ctx context.Context, tx db.Transactor, c *uow.Collector, s *domainattribute.Snapshot, now time.Time, rawEntityID, rawTypeDefID string) (AppliedDefault, bool, error) {
	def := domainattribute.Rehydrate(*s)
	v, err := def.DefaultFor(now)
	if err != nil {
		return AppliedDefault{}, false, domainerrors.NewValidation("cannot resolve the default",
			"attribute", s.InternalName, "error", err.Error())
	}
	if v.IsZero() {
		return AppliedDefault{}, false, nil
	}
	raw, err := v.MarshalJSON()
	if err != nil {
		return AppliedDefault{}, false, err
	}
	_, err = i.setWithin(ctx, tx, c, SetInput{
		AttributeDefinitionID: s.ID.String(),
		EntityID:              rawEntityID,
		TypeDefinitionID:      rawTypeDefID,
		Value:                 raw,
	})
	if err != nil {
		return AppliedDefault{}, false, err
	}
	return AppliedDefault{
		AttributeDefinitionID: s.ID.String(),
		InternalName:          s.InternalName,
		Value:                 v.String(),
	}, true, nil
}
