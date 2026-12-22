// Package search maintains the entity search projection: one document per
// entity, rebuilt whenever the entity's values change. The indexer is an
// internal-projection subscriber, maintained synchronously in the originating
// unit of work's post-commit in BOTH delivery modes (never on the outbox
// relay), so a written entity is immediately findable via matches() in the
// writing request regardless of WithOutbox (issue #211). Rebuild-on-event
// makes it idempotent — safe under the computed-attribute recompute loop and
// any retry.
package search

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/zkrebbekx/flexitype/application/appctx"
	"github.com/zkrebbekx/flexitype/application/uow"
	domaintypedef "github.com/zkrebbekx/flexitype/domain/typedef"
	domainvalue "github.com/zkrebbekx/flexitype/domain/value"
	"github.com/zkrebbekx/flexitype/domain/valueobjects"
	"github.com/zkrebbekx/flexitype/pkg/db"
	"github.com/zkrebbekx/flexitype/pkg/events"
)

// EntityDocument is the flattened search projection of one entity.
type EntityDocument struct {
	TenantID         valueobjects.TenantID
	TypeDefinitionID valueobjects.TypeDefinitionID
	EntityID         valueobjects.EntityID
	// Values maps attribute internal names to the entity's value strings. It
	// is the stored document, so it carries EVERY value.
	Values map[string][]string
	// SearchableValues is the subset matches() indexes per attribute: the
	// textual values only.
	//
	// It is separate from Values because the two answer different questions.
	// Indexing every rendering per attribute made a field-restricted principal
	// able to find an entity by a number that an admin could not — the
	// entity-level Text has always been textual-only, so the privilege ran
	// backwards. Both index sets are now built from one rule.
	SearchableValues map[string][]string
	// Text is the searchable flattening (entity id + every textual value).
	Text      string
	UpdatedAt time.Time
}

// DocumentStore persists the projection. It extends the canonical
// appctx.SearchStore erasure port (Remove, PurgeTenant) with the projection
// write the indexer needs, so the erasure methods keep a single definition.
type DocumentStore interface {
	Upsert(ctx context.Context, doc EntityDocument) error
	appctx.SearchStore
}

// Indexer rebuilds entity documents from value events.
type Indexer struct {
	newRepos func() appctx.Repositories
	store    DocumentStore
	now      func() time.Time
}

// NewIndexer builds the indexer. newRepos supplies fresh repositories per
// rebuild (the indexer runs outside any request scope).
func NewIndexer(newRepos func() appctx.Repositories, store DocumentStore) *Indexer {
	return &Indexer{newRepos: newRepos, store: store, now: uow.UTCNow}
}

// Name implements events.Handler.
func (i *Indexer) Name() string { return "search-indexer" }

// EventTypes lists the events the indexer subscribes to.
func EventTypes() []events.Type {
	return []events.Type{domainvalue.EventSet, domainvalue.EventUpdated, domainvalue.EventRemoved}
}

// valuePayload is the slice of the value-event payloads the indexer needs.
type valuePayload struct {
	TenantID         string `json:"tenant_id"`
	TypeDefinitionID string `json:"type_definition_id"`
	EntityID         string `json:"entity_id"`
}

// Handle implements events.Handler: any value change rebuilds the whole
// entity document.
func (i *Indexer) Handle(ctx context.Context, env events.Envelope) error {
	var p valuePayload
	if err := json.Unmarshal(env.Payload, &p); err != nil {
		return fmt.Errorf("decode value event payload: %w", err)
	}
	tenant, err := valueobjects.ParseTenantID(p.TenantID)
	if err != nil {
		return err
	}
	typeID, err := valueobjects.ParseTypeDefinitionID(p.TypeDefinitionID)
	if err != nil {
		return err
	}
	entityID, err := valueobjects.ParseEntityID(p.EntityID)
	if err != nil {
		return err
	}
	return i.Rebuild(ctx, tenant, typeID, entityID)
}

// HandleBatch implements events.BatchHandler. It coalesces one commit's value
// events per (tenant, type, entity) so each touched entity's document is
// rebuilt once, not once per value event — a row that sets ten attributes
// emits ten events but its document need only be flattened a single time.
func (i *Indexer) HandleBatch(ctx context.Context, envs []events.Envelope) error {
	type key struct{ tenant, typeID, entityID string }
	seen := make(map[key]struct{}, len(envs))
	order := make([]key, 0, len(envs))
	var errs []error

	for i := range envs {
		env := &envs[i]
		var p valuePayload
		if err := json.Unmarshal(env.Payload, &p); err != nil {
			errs = append(errs, fmt.Errorf("decode value event payload: %w", err))
			continue
		}
		k := key{tenant: p.TenantID, typeID: p.TypeDefinitionID, entityID: p.EntityID}
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		order = append(order, k)
	}

	for _, k := range order {
		tenant, err := valueobjects.ParseTenantID(k.tenant)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		typeID, err := valueobjects.ParseTypeDefinitionID(k.typeID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		entityID, err := valueobjects.ParseEntityID(k.entityID)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := i.Rebuild(ctx, tenant, typeID, entityID); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Rebuild recomputes one entity's document from its live values, removing
// the document when none remain.
func (i *Indexer) Rebuild(ctx context.Context, tenant valueobjects.TenantID, typeID valueobjects.TypeDefinitionID, entityID valueobjects.EntityID) error {
	repos := i.newRepos()

	values, err := repos.ValueReader.ListByEntity(ctx, domainvalue.EntityKey{
		TenantID:         tenant,
		TypeDefinitionID: typeID,
		EntityID:         entityID,
	})
	if err != nil {
		return fmt.Errorf("load entity values: %w", err)
	}
	if len(values) == 0 {
		return i.store.Remove(ctx, tenant, entityID)
	}

	attrIDs := make([]valueobjects.AttributeDefinitionID, 0, len(values))
	seen := map[string]bool{}
	for _, v := range values {
		id := v.AttributeDefinitionID()
		if !seen[id.String()] {
			seen[id.String()] = true
			attrIDs = append(attrIDs, id)
		}
	}
	attrs, err := repos.Attributes.GetMany(ctx, attrIDs)
	if err != nil {
		return fmt.Errorf("load attribute definitions: %w", err)
	}
	names := make(map[string]string, len(attrs))
	for _, a := range attrs {
		names[a.ID().String()] = a.InternalName()
	}

	doc := EntityDocument{
		TenantID:         tenant,
		TypeDefinitionID: typeID,
		EntityID:         entityID,
		Values:           make(map[string][]string, len(names)),
		SearchableValues: make(map[string][]string, len(names)),
		UpdatedAt:        i.now(),
	}
	var text strings.Builder
	text.WriteString(entityID.String())
	for _, v := range values {
		name := names[v.AttributeDefinitionID().String()]
		rendered := v.Value().String()
		doc.Values[name] = append(doc.Values[name], rendered)
		if v.Value().DataType().IsTextual() {
			text.WriteString(" " + rendered)
			doc.SearchableValues[name] = append(doc.SearchableValues[name], rendered)
		}
	}
	doc.Text = text.String()

	return i.store.Upsert(ctx, doc)
}

// Reindex rebuilds every entity document — bootstrap and disaster
// recovery. It walks every entity type and every entity page.
func (i *Indexer) Reindex(ctx context.Context, tenant valueobjects.TenantID) (int, error) {
	repos := i.newRepos()

	types, _, err := repos.TypeDefinitions.List(ctx, domaintypedef.Filter{TenantID: tenant}, db.Page{Limit: 500})
	if err != nil {
		return 0, err
	}

	count := 0
	for _, t := range types {
		// A reindex is a full sweep: page on the immutable key so an entity
		// written mid-sweep cannot jump ahead of the cursor and be left out
		// of the index — which is the one thing a reindex exists to prevent.
		page := db.Page{Limit: 200, Stable: true}
		for {
			entities, _, err := repos.ValueReader.ListEntities(ctx, tenant,
				[]valueobjects.TypeDefinitionID{t.ID()}, page)
			if err != nil {
				return count, err
			}
			if len(entities) == 0 {
				break
			}
			for _, e := range entities {
				if err := i.Rebuild(ctx, tenant, e.TypeDefinitionID, e.EntityID); err != nil {
					return count, fmt.Errorf("rebuild %s: %w", e.EntityID, err)
				}
				count++
			}
			// The repository over-fetches by one; a short page is the last one.
			if len(entities) <= page.Limit {
				break
			}
			page.Cursor = db.EncodeKeyset(entities[len(entities)-1].EntityID.String())
		}
	}
	return count, nil
}
