package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/zkrebbekx/flexitype/application/savedview"
	domainerrors "github.com/zkrebbekx/flexitype/domain/errors"
	"github.com/zkrebbekx/flexitype/domain/valueobjects"
	"github.com/zkrebbekx/flexitype/pkg/db"
	"github.com/zkrebbekx/flexitype/pkg/ulid"
)

type savedViewStore struct {
	q db.QueryExecer
}

// NewSavedViewStore builds the saved-view store over the pool.
func NewSavedViewStore(q db.QueryExecer) savedview.Store {
	return &savedViewStore{q: q}
}

type savedViewRow struct {
	ID        ulid.ID   `db:"id"`
	TenantID  string    `db:"tenant_id"`
	Name      string    `db:"name"`
	RootType  string    `db:"root_type"`
	Query     string    `db:"query"`
	Columns   []byte    `db:"columns"`
	Sort      string    `db:"sort"`
	CreatedAt time.Time `db:"created_at"`
	UpdatedAt time.Time `db:"updated_at"`
	Version   int       `db:"version"`
}

func (r savedViewRow) toView() (savedview.View, error) {
	cols := []string{}
	if len(r.Columns) > 0 {
		if err := json.Unmarshal(r.Columns, &cols); err != nil {
			return savedview.View{}, fmt.Errorf("decode columns for %s: %w", r.ID, err)
		}
	}
	return savedview.View{
		ID:        r.ID,
		TenantID:  valueobjects.TenantID(r.TenantID),
		Name:      r.Name,
		RootType:  r.RootType,
		Query:     r.Query,
		Columns:   cols,
		Sort:      r.Sort,
		CreatedAt: r.CreatedAt,
		UpdatedAt: r.UpdatedAt,
		Version:   r.Version,
	}, nil
}

func (s *savedViewStore) Create(ctx context.Context, v savedview.View) error {
	cols, err := json.Marshal(v.Columns)
	if err != nil {
		return fmt.Errorf("encode columns: %w", err)
	}
	_, err = s.q.ExecContext(ctx, bind(
		`INSERT INTO flexitype_saved_view
		   (id, tenant_id, name, root_type, query, columns, sort, created_at, updated_at, version)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`),
		v.ID, v.TenantID.String(), v.Name, v.RootType, v.Query, jsonbParam(cols), v.Sort,
		v.CreatedAt, v.UpdatedAt, maxInt(v.Version, 1))
	if err != nil {
		// A duplicate name is a caller conflict, not a server fault. The
		// in-memory store has always answered 409 here; without this
		// translation Postgres answered 500 for the same request, so the
		// backend decided the status code.
		if violates(err, "flexitype_saved_view_tenant_id_name_key") {
			return domainerrors.NewConflict("a view with this name already exists", "name", v.Name)
		}
		if isUniqueViolation(err) {
			return domainerrors.NewConflict("a view with this id already exists", "id", v.ID.String())
		}
		return fmt.Errorf("insert saved view: %w", err)
	}
	return nil
}

// Update is a compare-and-swap on version: a caller holding a stale read gets
// a conflict rather than overwriting whatever landed in between.
func (s *savedViewStore) Update(ctx context.Context, v savedview.View) error {
	cols, err := json.Marshal(v.Columns)
	if err != nil {
		return fmt.Errorf("encode columns: %w", err)
	}
	res, err := s.q.ExecContext(ctx, bind(
		`UPDATE flexitype_saved_view
		    SET name = ?, root_type = ?, query = ?, columns = ?, sort = ?, updated_at = ?,
		        version = version + 1
		  WHERE id = ? AND tenant_id = ? AND version = ?`),
		v.Name, v.RootType, v.Query, jsonbParam(cols), v.Sort, v.UpdatedAt,
		v.ID, v.TenantID.String(), maxInt(v.Version, 1))
	if err != nil {
		// Update writes the NAME, so it meets the same unique index Create
		// does — renaming a view onto another view's name raised 23505 here
		// and became a 500. Create translated it and Update did not, which is
		// the half-fix that made one operation a conflict and the identical
		// clash a server fault.
		if violates(err, "flexitype_saved_view_tenant_id_name_key") {
			return domainerrors.NewConflict("a view with this name already exists", "name", v.Name)
		}
		return fmt.Errorf("update saved view: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update saved view: %w", err)
	}
	if n == 0 {
		// Either the view is gone or another writer moved it on. Both are
		// reported the same way: re-read and retry.
		return domainerrors.NewConflict(
			"the saved view was modified by someone else; re-read it and retry", "id", v.ID.String())
	}
	return nil
}

// maxInt keeps a zero version — a caller that built a View by hand — from
// failing the compare-and-swap against a row that starts at 1.
func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func (s *savedViewStore) Delete(ctx context.Context, tenant valueobjects.TenantID, id ulid.ID) error {
	_, err := s.q.ExecContext(ctx, bind(
		`DELETE FROM flexitype_saved_view WHERE id = ? AND tenant_id = ?`), id, tenant.String())
	if err != nil {
		return fmt.Errorf("delete saved view: %w", err)
	}
	return nil
}

func (s *savedViewStore) Get(ctx context.Context, tenant valueobjects.TenantID, id ulid.ID) (savedview.View, error) {
	var row savedViewRow
	err := s.q.GetContext(ctx, &row, bind(
		`SELECT id, tenant_id, name, root_type, query, columns, sort, created_at, updated_at, version
		 FROM flexitype_saved_view WHERE id = ? AND tenant_id = ?`), id, tenant.String())
	if isNoRows(err) {
		return savedview.View{}, domainerrors.NewNotFound("saved_view", id.String())
	}
	if err != nil {
		return savedview.View{}, fmt.Errorf("get saved view: %w", err)
	}
	return row.toView()
}

func (s *savedViewStore) List(ctx context.Context, tenant valueobjects.TenantID) ([]savedview.View, error) {
	var rows []savedViewRow
	err := s.q.SelectContext(ctx, &rows, bind(
		`SELECT id, tenant_id, name, root_type, query, columns, sort, created_at, updated_at, version
		 FROM flexitype_saved_view WHERE tenant_id = ? ORDER BY name`), tenant.String())
	if err != nil {
		return nil, fmt.Errorf("list saved views: %w", err)
	}
	out := make([]savedview.View, 0, len(rows))
	for i := range rows {
		r := &rows[i]
		v, err := r.toView()
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, nil
}
