package postgres

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/graph-gophers/dataloader/v7"
	"github.com/lib/pq"

	domainattribute "github.com/zkrebbekx/flexitype/domain/attribute"
	domainerrors "github.com/zkrebbekx/flexitype/domain/errors"
	"github.com/zkrebbekx/flexitype/domain/valueobjects"
	"github.com/zkrebbekx/flexitype/pkg/db"
	"github.com/zkrebbekx/flexitype/pkg/ulid"
)

// Errors that this file returns. Test for them with errors.Is.
var (
	errAttributeDefinitionRepositoryGetForUpdateRequires = errors.New("attribute definition repository: GetForUpdate requires a transaction")
)

const attrColumns = `id, tenant_id, type_definition_id, internal_name, display_name, description,
	data_type, required, multi_valued, is_unique, localizable, scopable, unit_family_id, display_unit, computed, constraints, default_value, version,
	created_at, updated_at, archived_at, attr_group, sort_order, help_text`

type attrRow struct {
	ID               ulid.ID      `db:"id"`
	TenantID         string       `db:"tenant_id"`
	TypeDefinitionID ulid.ID      `db:"type_definition_id"`
	InternalName     string       `db:"internal_name"`
	DisplayName      string       `db:"display_name"`
	Description      string       `db:"description"`
	DataType         string       `db:"data_type"`
	Required         bool         `db:"required"`
	MultiValued      bool         `db:"multi_valued"`
	IsUnique         bool         `db:"is_unique"`
	Localizable      bool         `db:"localizable"`
	Scopable         bool         `db:"scopable"`
	UnitFamilyID     string       `db:"unit_family_id"`
	DisplayUnit      string       `db:"display_unit"`
	Computed         []byte       `db:"computed"`
	Constraints      []byte       `db:"constraints"`
	DefaultValue     []byte       `db:"default_value"`
	Version          int          `db:"version"`
	CreatedAt        time.Time    `db:"created_at"`
	UpdatedAt        time.Time    `db:"updated_at"`
	ArchivedAt       sql.NullTime `db:"archived_at"`
	Group            string       `db:"attr_group"`
	SortOrder        int          `db:"sort_order"`
	HelpText         string       `db:"help_text"`
}

func (r attrRow) snapshot() (domainattribute.Snapshot, error) {
	var constraints domainattribute.Constraints
	if len(r.Constraints) > 0 {
		if err := json.Unmarshal(r.Constraints, &constraints); err != nil {
			return domainattribute.Snapshot{}, fmt.Errorf("decode constraints for %s: %w", r.ID, err)
		}
	}
	var defaultValue *valueobjects.Default
	if len(r.DefaultValue) > 0 && string(r.DefaultValue) != "null" {
		var d valueobjects.Default
		if err := json.Unmarshal(r.DefaultValue, &d); err != nil {
			return domainattribute.Snapshot{}, fmt.Errorf("decode default value for %s: %w", r.ID, err)
		}
		defaultValue = &d
	}
	var computed *domainattribute.Computed
	if len(r.Computed) > 0 && string(r.Computed) != "null" {
		var cmp domainattribute.Computed
		if err := json.Unmarshal(r.Computed, &cmp); err != nil {
			return domainattribute.Snapshot{}, fmt.Errorf("decode computed for %s: %w", r.ID, err)
		}
		computed = &cmp
	}
	return domainattribute.Snapshot{
		ID:               valueobjects.AttributeDefinitionID{ID: r.ID},
		TenantID:         valueobjects.TenantID(r.TenantID),
		TypeDefinitionID: valueobjects.TypeDefinitionID{ID: r.TypeDefinitionID},
		InternalName:     r.InternalName,
		DisplayName:      r.DisplayName,
		Description:      r.Description,
		DataType:         valueobjects.DataType(r.DataType),
		Required:         r.Required,
		MultiValued:      r.MultiValued,
		Unique:           r.IsUnique,
		Localizable:      r.Localizable,
		Scopable:         r.Scopable,
		UnitFamilyID:     r.UnitFamilyID,
		DisplayUnit:      r.DisplayUnit,
		Computed:         computed,
		Constraints:      constraints,
		DefaultValue:     defaultValue,
		Version:          r.Version,
		CreatedAt:        r.CreatedAt,
		UpdatedAt:        r.UpdatedAt,
		ArchivedAt:       timePtr(r.ArchivedAt),
		Group:            r.Group,
		SortOrder:        r.SortOrder,
		HelpText:         r.HelpText,
	}, nil
}

// attrListFilter is the cleansed JSON dataloader key for attribute List
// queries; unique keys become UNION ALL arms.
type attrListFilter struct {
	Tenant           string   `json:"tenant"`
	TypeDefinitionID string   `json:"type_definition_id,omitempty"`
	InternalNames    []string `json:"internal_names,omitempty"`
	DataTypes        []string `json:"data_types,omitempty"`
	UnitFamilyID     string   `json:"unit_family_id,omitempty"`
	IncludeArchived  bool     `json:"include_archived,omitempty"`
	Limit            int      `json:"limit"`
	Cursor           string   `json:"cursor,omitempty"`
}

func (f attrListFilter) key() (string, error) {
	slices.Sort(f.InternalNames)
	slices.Sort(f.DataTypes)
	b, err := json.Marshal(f)
	if err != nil {
		return "", fmt.Errorf("encode list filter: %w", err)
	}
	return string(b), nil
}

func (f attrListFilter) where() (clauses []string, clauseArgs []any) {
	where := []string{tenantFilter}
	args := []any{f.Tenant}
	if !f.IncludeArchived {
		where = append(where, notArchived)
	}
	if f.TypeDefinitionID != "" {
		where = append(where, "type_definition_id = ?")
		args = append(args, f.TypeDefinitionID)
	}
	if len(f.InternalNames) > 0 {
		where = append(where, "internal_name = ANY(?)")
		args = append(args, pq.Array(f.InternalNames))
	}
	if len(f.DataTypes) > 0 {
		where = append(where, "data_type = ANY(?)")
		args = append(args, pq.Array(f.DataTypes))
	}
	if f.UnitFamilyID != "" {
		where = append(where, "unit_family_id = ?")
		args = append(args, f.UnitFamilyID)
	}
	return where, args
}

func (f attrListFilter) arm(key string) (query string, queryArgs []any, err error) {
	where, filterArgs := f.where()
	args := append([]any{key}, filterArgs...)
	where, args, err = keysetWhere(where, args, idKeyset(), f.Cursor)
	if err != nil {
		return "", nil, err
	}
	args = append(args, f.Limit+1)

	query = `(SELECT ?::text AS loader_key, ` + attrColumns + `
	 FROM flexitype_attribute_definition
	 WHERE ` + strings.Join(where, " AND ") + `
	 ORDER BY id
	 LIMIT ?)`
	return query, args, nil
}

func (f attrListFilter) countQuery() (query string, queryArgs []any) {
	where, args := f.where()
	return `SELECT count(*) FROM flexitype_attribute_definition WHERE ` + strings.Join(where, " AND "), args
}

type attributeDefinitionRepository struct {
	q          db.QueryExecer
	inTx       bool
	byID       *dataloader.Loader[string, domainattribute.Snapshot]
	byName     *dataloader.Loader[nameKey, domainattribute.Snapshot]
	byTypePage *dataloader.Loader[pageKey, pagedResult[domainattribute.Snapshot]]
	byList     *dataloader.Loader[string, pagedResult[domainattribute.Snapshot]]
}

// NewAttributeDefinitionRepository builds a dataloader-backed repository
// over the pool.
func NewAttributeDefinitionRepository(q db.QueryExecer) domainattribute.Repository {
	r := &attributeDefinitionRepository{q: q}
	r.byID = newLoader(r.batchByID)
	r.byName = newLoader(r.batchByName)
	r.byTypePage = newLoader(r.batchByTypePage)
	r.byList = newLoader(r.batchList)
	return r
}

// WithTx binds the repository to a transaction, bypassing loader caches.
func (r *attributeDefinitionRepository) WithTx(tx db.Tx) domainattribute.Repository {
	return &attributeDefinitionRepository{q: txExecer(tx), inTx: true}
}

func (r *attributeDefinitionRepository) Get(ctx context.Context, id valueobjects.AttributeDefinitionID) (*domainattribute.Definition, error) {
	if r.inTx {
		return r.getDirect(ctx, id, noLock)
	}
	snap, err := load(ctx, r.byID, id.String())
	if err != nil {
		return nil, err
	}
	if snap.ID.IsZero() {
		return nil, domainerrors.NewNotFound(domainattribute.AggregateType, id.String())
	}
	return domainattribute.Rehydrate(snap), nil
}

func (r *attributeDefinitionRepository) GetMany(ctx context.Context, ids []valueobjects.AttributeDefinitionID) ([]*domainattribute.Definition, error) {
	keys := make([]string, 0, len(ids))
	for _, id := range ids {
		keys = append(keys, id.String())
	}

	// One query for the whole key set, in or out of a transaction. Routing the
	// keys through the dataloader here would await each thunk before issuing
	// the next, so every key would close its own batch and pay the full batch
	// window — N round trips for a call whose contract is one. GetMany already
	// holds the complete key set, which is exactly what the loader exists to
	// accumulate.
	snaps, err := r.batchByID(ctx, keys)
	if err != nil {
		return nil, err
	}

	out := make([]*domainattribute.Definition, 0, len(keys))
	for _, k := range keys {
		snap, ok := snaps[k]
		if !ok || snap.ID.IsZero() {
			continue // absent by contract; the caller decides what a miss means
		}
		out = append(out, domainattribute.Rehydrate(snap))
	}
	return out, nil
}

func (r *attributeDefinitionRepository) GetForUpdate(ctx context.Context, id valueobjects.AttributeDefinitionID) (*domainattribute.Definition, error) {
	if !r.inTx {
		return nil, errAttributeDefinitionRepositoryGetForUpdateRequires
	}
	return r.getDirect(ctx, id, lockForUpdate)
}

func (r *attributeDefinitionRepository) GetByInternalName(ctx context.Context, typeDefID valueobjects.TypeDefinitionID, internalName string) (*domainattribute.Definition, error) {
	if r.inTx {
		return r.getByNameDirect(ctx, typeDefID, internalName)
	}

	snap, err := load(ctx, r.byName, nameKey{Scope: typeDefID.String(), Name: internalName})
	if err != nil {
		return nil, err
	}
	if snap.ID.IsZero() {
		return nil, domainerrors.NewNotFound(domainattribute.AggregateType, internalName)
	}
	return domainattribute.Rehydrate(snap), nil
}

func (r *attributeDefinitionRepository) ListByTypeDefinition(ctx context.Context, typeDefID valueobjects.TypeDefinitionID, page db.Page) ([]*domainattribute.Definition, int, error) {
	key := pageKey{Parent: typeDefID.String(), Limit: page.Limit, Cursor: page.Cursor, WantTotal: page.WantTotal}

	result, err := pageFor(ctx, r.inTx, r.batchByTypePage, r.byTypePage, key)
	if err != nil {
		return nil, 0, err
	}

	out := make([]*domainattribute.Definition, 0, len(result.Items))
	for i := range result.Items {
		snap := &result.Items[i]
		out = append(out, domainattribute.Rehydrate(*snap))
	}
	// The per-partition total was computed in the windowed batch only when the
	// page asked for it.
	return out, result.Total, nil
}

func (r *attributeDefinitionRepository) List(ctx context.Context, filter domainattribute.Filter, page db.Page) ([]*domainattribute.Definition, int, error) {
	dataTypes := make([]string, 0, len(filter.DataTypes))
	for _, dt := range filter.DataTypes {
		dataTypes = append(dataTypes, dt.String())
	}
	f := attrListFilter{
		Tenant:           filter.TenantID.String(),
		InternalNames:    filter.InternalNames,
		DataTypes:        dataTypes,
		UnitFamilyID:     filter.UnitFamilyID,
		IncludeArchived:  filter.IncludeArchived,
		Limit:            page.Limit,
		Cursor:           page.Cursor,
		TypeDefinitionID: idString(filter.TypeDefinitionID),
	}
	key, err := f.key()
	if err != nil {
		return nil, 0, err
	}

	result, err := pageFor(ctx, r.inTx, r.batchList, r.byList, key)
	if err != nil {
		return nil, 0, err
	}

	return rehydratedPage(ctx, r.q, page, result, domainattribute.Rehydrate, f.countQuery)
}

func (r *attributeDefinitionRepository) Save(ctx context.Context, a *domainattribute.Definition) error {
	s := a.Snapshot()

	constraints, err := json.Marshal(s.Constraints)
	if err != nil {
		return fmt.Errorf("encode constraints: %w", err)
	}
	var defaultValue []byte
	if s.DefaultValue != nil {
		if defaultValue, err = json.Marshal(s.DefaultValue); err != nil {
			return fmt.Errorf("encode default value: %w", err)
		}
	}
	var computed []byte
	if s.Computed != nil {
		if computed, err = json.Marshal(s.Computed); err != nil {
			return fmt.Errorf("encode computed: %w", err)
		}
	}

	_, err = r.q.ExecContext(ctx, bind(
		`INSERT INTO flexitype_attribute_definition
		   (id, tenant_id, type_definition_id, internal_name, display_name, description,
		    data_type, required, multi_valued, is_unique, localizable, scopable, unit_family_id, display_unit, computed, constraints, default_value, version,
		    created_at, updated_at, archived_at, attr_group, sort_order, help_text)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (id) DO UPDATE SET
		   display_name  = EXCLUDED.display_name,
		   description   = EXCLUDED.description,
		   required      = EXCLUDED.required,
		   multi_valued  = EXCLUDED.multi_valued,
		   is_unique     = EXCLUDED.is_unique,
		   localizable   = EXCLUDED.localizable,
		   scopable      = EXCLUDED.scopable,
		   unit_family_id = EXCLUDED.unit_family_id,
		   display_unit  = EXCLUDED.display_unit,
		   computed      = EXCLUDED.computed,
		   constraints   = EXCLUDED.constraints,
		   default_value = EXCLUDED.default_value,
		   version       = EXCLUDED.version,
		   updated_at    = EXCLUDED.updated_at,
		   archived_at   = EXCLUDED.archived_at,
		   attr_group    = EXCLUDED.attr_group,
		   sort_order    = EXCLUDED.sort_order,
		   help_text     = EXCLUDED.help_text`),
		s.ID.String(), s.TenantID.String(), s.TypeDefinitionID.String(), s.InternalName,
		s.DisplayName, s.Description, s.DataType.String(), s.Required, s.MultiValued,
		s.Unique, s.Localizable, s.Scopable, s.UnitFamilyID, s.DisplayUnit, jsonbParam(computed), jsonbParam(constraints), jsonbParam(defaultValue), s.Version, s.CreatedAt,
		s.UpdatedAt, nullableTime(s.ArchivedAt), s.Group, s.SortOrder, s.HelpText,
	)
	if err != nil {
		if violates(err, "uq_flexitype_attribute_definition_name") {
			return domainerrors.NewConflict(
				"an attribute with this internal name already exists on this type",
				"internal_name", s.InternalName)
		}
		return fmt.Errorf("save attribute definition: %w", err)
	}
	return nil
}

// getByNameDirect reads a live definition by name inside the transaction,
// so the read sees the transaction's own writes.
func (r *attributeDefinitionRepository) getByNameDirect(ctx context.Context, typeDefID valueobjects.TypeDefinitionID, internalName string) (*domainattribute.Definition, error) {
	query := bind(`SELECT ` + attrColumns + ` FROM flexitype_attribute_definition
	 WHERE type_definition_id = ? AND internal_name = ? AND archived_at IS NULL`)
	var row attrRow
	if err := r.q.GetContext(ctx, &row, query, typeDefID.String(), internalName); err != nil {
		if isNoRows(err) {
			return nil, domainerrors.NewNotFound(domainattribute.AggregateType, internalName)
		}
		return nil, fmt.Errorf("get attribute definition by name: %w", err)
	}
	snap, err := row.snapshot()
	if err != nil {
		return nil, err
	}
	return domainattribute.Rehydrate(snap), nil
}

func (r *attributeDefinitionRepository) batchByID(ctx context.Context, ids []string) (map[string]domainattribute.Snapshot, error) {
	var rows []attrRow
	query := bind(`SELECT ` + attrColumns + ` FROM flexitype_attribute_definition WHERE id = ANY(?)`)
	if err := r.q.SelectContext(ctx, &rows, query, pq.Array(ids)); err != nil {
		return nil, fmt.Errorf("batch attribute definitions by id: %w", err)
	}
	out := make(map[string]domainattribute.Snapshot, len(rows))
	for i := range rows {
		row := &rows[i]
		snap, err := row.snapshot()
		if err != nil {
			return nil, err
		}
		out[row.ID.String()] = snap
	}
	return out, nil
}

func (r *attributeDefinitionRepository) batchByName(ctx context.Context, keys []nameKey) (map[nameKey]domainattribute.Snapshot, error) {
	tuples := make([]string, 0, len(keys))
	args := make([]any, 0, len(keys)*2)
	for _, k := range keys {
		tuples = append(tuples, "(?, ?)")
		args = append(args, k.Scope, k.Name) // Scope carries the type definition ID here.
	}
	query := bind(`SELECT ` + attrColumns + ` FROM flexitype_attribute_definition
	 WHERE archived_at IS NULL AND (type_definition_id, internal_name) IN (` + strings.Join(tuples, ", ") + `)`)

	var rows []attrRow
	if err := r.q.SelectContext(ctx, &rows, query, args...); err != nil {
		return nil, fmt.Errorf("batch attribute definitions by name: %w", err)
	}
	out := make(map[nameKey]domainattribute.Snapshot, len(rows))
	for i := range rows {
		row := &rows[i]
		snap, err := row.snapshot()
		if err != nil {
			return nil, err
		}
		out[nameKey{Scope: row.TypeDefinitionID.String(), Name: row.InternalName}] = snap
	}
	return out, nil
}

// batchByTypePage collapses per-type-definition attribute pages into one
// windowed query per (limit, offset) group.
func (r *attributeDefinitionRepository) batchByTypePage(ctx context.Context, keys []pageKey) (map[pageKey]pagedResult[domainattribute.Snapshot], error) {
	out := make(map[pageKey]pagedResult[domainattribute.Snapshot], len(keys))

	for group, parents := range pageKeyGroups(keys) {
		limit, _ := strconv.Atoi(group[0])
		cursor := group[1]
		wantTotal := group[2] == "true"
		inner := []string{"type_definition_id = ANY(?)", notArchived}
		qargs := []any{pq.Array(parents)}
		inner, qargs, err := keysetWhere(inner, qargs, idKeyset(), cursor)
		if err != nil {
			return nil, err
		}
		query := bind(`SELECT * FROM (
		   SELECT ` + attrColumns + `,
		          row_number() OVER (PARTITION BY type_definition_id ORDER BY id) AS rn
		   FROM flexitype_attribute_definition
		   WHERE ` + strings.Join(inner, " AND ") + `
		 ) w
		 WHERE rn <= ?
		 ORDER BY type_definition_id, rn`)
		qargs = append(qargs, limit+1)

		var rows []struct {
			attrRow

			RN int `db:"rn"`
		}
		if err := r.q.SelectContext(ctx, &rows, query, qargs...); err != nil {
			return nil, fmt.Errorf("batch attributes by type definition: %w", err)
		}

		results := make(map[string]pagedResult[domainattribute.Snapshot], len(parents))
		for i := range rows {
			row := &rows[i]
			snap, err := row.snapshot()
			if err != nil {
				return nil, err
			}
			parent := row.TypeDefinitionID.String()
			pr := results[parent]
			pr.Items = append(pr.Items, snap)
			results[parent] = pr
		}

		// The count is per partition and independent of the keyset cursor, so
		// it is run once per group only when a caller asked for the total.
		totals := map[string]int{}
		if wantTotal {
			var trows []struct {
				TypeDefinitionID ulid.ID `db:"type_definition_id"`
				Count            int     `db:"count"`
			}
			err := r.q.SelectContext(ctx, &trows, bind(
				`SELECT type_definition_id, count(*) AS count FROM flexitype_attribute_definition
				 WHERE type_definition_id = ANY(?) AND archived_at IS NULL
				 GROUP BY type_definition_id`), pq.Array(parents))
			if err != nil {
				return nil, fmt.Errorf("count attributes by type definition: %w", err)
			}
			for _, t := range trows {
				totals[t.TypeDefinitionID.String()] = t.Count
			}
		}
		for _, parent := range parents {
			pr := results[parent]
			pr.Total = totals[parent]
			out[pageKey{Parent: parent, Limit: limit, Cursor: cursor, WantTotal: wantTotal}] = pr
		}
	}
	return out, nil
}

// batchList runs every unique filter key as one UNION ALL statement.
func (r *attributeDefinitionRepository) batchList(ctx context.Context, keys []string) (map[string]pagedResult[domainattribute.Snapshot], error) {
	query, args, err := unionOfArms[attrListFilter](keys)
	if err != nil {
		return nil, err
	}
	var rows []attrRowKeyed
	if err := r.q.SelectContext(ctx, &rows, bind(query), args...); err != nil {
		return nil, fmt.Errorf("batch list attribute definitions: %w", err)
	}
	return groupByLoaderKey[attrRowKeyed, domainattribute.Snapshot](rows, len(keys))
}

// attrRowKeyed is one row of a batched list, tagged with the loader key it answers.
type attrRowKeyed struct {
	attrRow

	LoaderKey string `db:"loader_key"`
}

func (r *attrRowKeyed) loaderKey() string { return r.LoaderKey }

func (r *attrRowKeyed) loaded() (domainattribute.Snapshot, error) { return r.snapshot() }

func (r *attributeDefinitionRepository) getDirect(ctx context.Context, id valueobjects.AttributeDefinitionID, lock rowLock) (*domainattribute.Definition, error) {
	query := `SELECT ` + attrColumns + ` FROM flexitype_attribute_definition WHERE id = ?`
	query += string(lock)
	var row attrRow
	if err := r.q.GetContext(ctx, &row, bind(query), id.String()); err != nil {
		if isNoRows(err) {
			return nil, domainerrors.NewNotFound(domainattribute.AggregateType, id.String())
		}
		return nil, fmt.Errorf("get attribute definition: %w", err)
	}
	snap, err := row.snapshot()
	if err != nil {
		return nil, err
	}
	return domainattribute.Rehydrate(snap), nil
}
