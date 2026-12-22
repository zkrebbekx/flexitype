package value

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/zkrebbekx/flexitype/application/activity"
	"github.com/zkrebbekx/flexitype/application/appctx"
	"github.com/zkrebbekx/flexitype/application/uow"
	domainattribute "github.com/zkrebbekx/flexitype/domain/attribute"
	domainerrors "github.com/zkrebbekx/flexitype/domain/errors"
	domainvalue "github.com/zkrebbekx/flexitype/domain/value"
	"github.com/zkrebbekx/flexitype/domain/valueobjects"
	"github.com/zkrebbekx/flexitype/pkg/db"
)

// Mutation is one deferred value change collected in a change-set: a scoped
// value set, or the removal of a scoped value.
type Mutation struct {
	Kind                  string          `json:"kind"` // set | remove
	AttributeDefinitionID string          `json:"attribute_definition_id"`
	EntityID              string          `json:"entity_id"`
	TypeDefinitionID      string          `json:"type_definition_id,omitempty"`
	Locale                string          `json:"locale,omitempty"`
	Channel               string          `json:"channel,omitempty"`
	Value                 json.RawMessage `json:"value,omitempty"`
	// Redacted marks a mutation whose value was masked by the field ACL on
	// read. The skeleton is still reported, so a reviewer sees that the
	// change exists; the value is not.
	Redacted bool `json:"redacted,omitempty"`
	// Erased marks a mutation whose value was PERMANENTLY removed by a
	// right-to-erasure purge. Redacted is a per-caller view; this is a
	// property of the stored record.
	Erased bool `json:"erased,omitempty"`
}

// The supported mutation kinds.
const (
	MutationSet    = "set"
	MutationRemove = "remove"
)

// ApplyMutations applies a batch of value mutations in one unit of work:
// either every mutation lands (with its events and activity) or the whole
// batch rolls back. The first failing mutation's error is returned, so a
// change-set publish is atomic and reports why it failed.
func (i *Interactor) ApplyMutations(ctx context.Context, muts []Mutation) error {
	if len(muts) == 0 {
		return nil
	}
	tenant := uow.TenantFromContext(ctx)
	// Canonical entity order (see lockorder.go). A change-set publish applies
	// mutations in insertion order, so two publishes over the same entities
	// deadlocked on the entity-summary rows — 40 rounds out of 40 in the
	// reported reproduction. The index an error reports is still the caller's.
	order := canonicalOrder(muts, func(m Mutation) string { return m.EntityID })
	return i.uow.Execute(ctx, func(tx db.Transactor, c *uow.Collector) error {
		for _, idx := range order {
			m := muts[idx]
			switch m.Kind {
			case MutationSet:
				_, err := i.setWithin(ctx, tx, c, SetInput{
					AttributeDefinitionID: m.AttributeDefinitionID,
					EntityID:              m.EntityID,
					TypeDefinitionID:      m.TypeDefinitionID,
					Locale:                m.Locale,
					Channel:               m.Channel,
					Value:                 m.Value,
				})
				if err != nil {
					return &batchItemError{index: idx, err: err}
				}
			case MutationRemove:
				if err := i.removeScopedWithin(ctx, tx, c, tenant, m); err != nil {
					return &batchItemError{index: idx, err: err}
				}
			default:
				return &batchItemError{index: idx, err: domainerrors.NewValidation("unknown mutation kind", "kind", m.Kind)}
			}
		}
		return nil
	})
}

// Preview returns an entity's live values with a change-set's mutations
// overlaid in memory — the live data is untouched. Set mutations override
// or add a value for their scope; remove mutations drop it.
func (i *Interactor) Preview(ctx context.Context, rawTypeID, rawEntityID string, muts []Mutation) ([]domainvalue.Snapshot, error) {
	live, err := i.ListByEntity(ctx, rawTypeID, rawEntityID)
	if err != nil {
		return nil, err
	}
	// Key live values by (attribute, locale, channel).
	type key struct{ attr, locale, channel string }
	byKey := map[key]domainvalue.Snapshot{}
	order := []key{}
	for j := range live {
		s := &live[j]
		k := key{s.AttributeDefinitionID.String(), s.Locale, s.Channel}
		if _, ok := byKey[k]; !ok {
			order = append(order, k)
		}
		byKey[k] = *s
	}
	for k := range muts {
		m := &muts[k]
		if m.EntityID != rawEntityID {
			continue
		}
		k := key{m.AttributeDefinitionID, m.Locale, m.Channel}
		switch m.Kind {
		case MutationRemove:
			delete(byKey, k)
		case MutationSet:
			snap, err := i.previewSet(ctx, m, rawEntityID)
			if err != nil {
				return nil, err
			}
			if _, ok := byKey[k]; !ok {
				order = append(order, k)
			}
			byKey[k] = snap
		}
	}
	out := make([]domainvalue.Snapshot, 0, len(byKey))
	for _, k := range order {
		if s, ok := byKey[k]; ok {
			out = append(out, s)
		}
	}
	return out, nil
}

// previewSet is the value a set mutation would store, parsed against its
// attribute's data type.
func (i *Interactor) previewSet(ctx context.Context, m *Mutation, rawEntityID string) (domainvalue.Snapshot, error) {
	defID, err := valueobjects.ParseAttributeDefinitionID(m.AttributeDefinitionID)
	if err != nil {
		return domainvalue.Snapshot{}, domainerrors.NewValidation(err.Error())
	}
	def, err := i.attrs.Get(ctx, defID)
	if err != nil {
		return domainvalue.Snapshot{}, err
	}
	v, err := valueobjects.ParseValue(def.DataType(), m.Value)
	if err != nil {
		return domainvalue.Snapshot{}, domainerrors.NewValidation(err.Error())
	}
	return domainvalue.Snapshot{
		AttributeDefinitionID: defID,
		EntityID:              valueobjects.EntityID(rawEntityID),
		Locale:                m.Locale,
		Channel:               m.Channel,
		Value:                 v,
	}, nil
}

// removeScopedWithin archives the live value identified by (entity,
// attribute, locale, channel) inside an existing unit of work.
func (i *Interactor) removeScopedWithin(ctx context.Context, tx db.Transactor, c *uow.Collector, tenant valueobjects.TenantID, m Mutation) error {
	defID, err := valueobjects.ParseAttributeDefinitionID(m.AttributeDefinitionID)
	if err != nil {
		return domainerrors.NewValidation(err.Error())
	}
	entityID, err := valueobjects.ParseEntityID(m.EntityID)
	if err != nil {
		return domainerrors.NewValidation(err.Error())
	}
	// Authorize before touching data: the attribute must belong to the caller's
	// tenant (a change-set mutation carrying another tenant's ids must not
	// archive its values on publish) and be writable by the principal.
	def, err := i.attrs.WithTx(tx).Get(ctx, defID)
	if err != nil {
		return err
	}
	err = uow.EnsureTenant(ctx, def.TenantID(), domainattribute.AggregateType, m.AttributeDefinitionID)
	if err != nil {
		return err
	}
	if !uow.AccessFromContext(ctx).CanWrite(def.InternalName()) {
		return domainerrors.NewForbidden("not permitted to write this attribute", "attribute", def.InternalName())
	}

	values := i.values.WithTx(tx)
	reads, err := appctx.ReaderOf(values)
	if err != nil {
		return err
	}
	existing, err := reads.FindByDefinitionAndEntity(ctx, defID, entityID)
	if err != nil {
		return fmt.Errorf("load value to remove: %w", err)
	}
	for _, av := range existing {
		if av.TenantID() != tenant {
			continue // defence in depth: never cross tenant, even by id collision
		}
		if av.Scope().Locale != m.Locale || av.Scope().Channel != m.Channel {
			continue
		}
		before := av.Snapshot()
		evts, err := av.Remove(i.now())
		if err != nil {
			return err
		}
		if err := values.Save(ctx, av); err != nil {
			return fmt.Errorf("archive value: %w", err)
		}
		i.gcMediaAfterCommit(tx, before.ID, before.Value)
		// Same gate as Remove: a mutation that takes a demanded value away
		// leaves the state a write would have been refused for, and a change
		// set publishing that removal must not be the way around it.
		if !def.IsComputed() {
			i.noteRemoval(c, tx, entityRef{
				tenant: av.TenantID(),
				typeID: av.TypeDefinitionID(),
				entity: av.EntityID(),
			}, av)
		}
		c.CollectEvents(evts...)
		c.RecordChange(activity.Change{
			Entity:   domainvalue.AggregateType,
			EntityID: av.ID().String(),
			Action:   activity.ActionRemoved,
			Before:   before,
		})
	}
	return nil
}
