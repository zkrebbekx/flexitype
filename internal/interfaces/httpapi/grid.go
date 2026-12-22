package httpapi

import (
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/zkrebbekx/flexitype/application"
	appquery "github.com/zkrebbekx/flexitype/application/query"
	"github.com/zkrebbekx/flexitype/pkg/db"
)

// maxFacetScan caps how many result-set entities a facet request collects.
const maxFacetScan = 5000

// gridEntities returns a page of a type's entities with the chosen attribute
// values projected as columns — one list/query round-trip plus one batched
// value load, no N+1. `attributes` chooses the value columns; `query` (FQL)
// filters the rows.
func (s *server) gridEntities(w http.ResponseWriter, r *http.Request) {
	typeID := chi.URLParam(r, "typeDefinitionID")
	attributes := splitCSVParam(strings.TrimSpace(r.URL.Query().Get("attributes")))

	ids, pageInfo, err := s.gridPage(r, typeID)
	if err != nil {
		writeError(w, s.log, err)
		return
	}

	out, err := application.FromContext(r.Context()).Values().GridRows(r.Context(), typeID, attributes, ids)
	if err != nil {
		writeError(w, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"columns":   out.Columns,
		"rows":      out.Rows,
		"page_info": pageInfo,
	})
}

// gridPage resolves one page of entity ids and its page info: the FQL result
// set when `query` is present, otherwise the type's entity list.
func (s *server) gridPage(r *http.Request, typeID string) ([]string, db.PageInfo, error) {
	app := application.FromContext(r.Context())
	q := strings.TrimSpace(r.URL.Query().Get("query"))
	if q == "" {
		out, err := app.Values().ListEntities(r.Context(), typeID, boolQuery(r, "include_descendants"), pageArgs(r))
		if err != nil {
			return nil, db.PageInfo{}, err
		}
		ids := make([]string, 0, len(out.Items))
		for _, it := range out.Items {
			ids = append(ids, it.EntityID)
		}
		return ids, out.PageInfo, nil
	}

	t, err := app.TypeDefinitions().Get(r.Context(), typeID)
	if err != nil {
		return nil, db.PageInfo{}, err
	}
	out, err := app.Query().Execute(r.Context(), appquery.ExecuteInput{
		Type: t.InternalName, Query: q, Page: pageArgs(r),
	})
	if err != nil {
		return nil, db.PageInfo{}, err
	}
	ids := make([]string, 0, len(out.Items))
	for _, it := range out.Items {
		ids = append(ids, it.EntityID)
	}
	return ids, out.PageInfo, nil
}

// entityFacets returns value counts for the chosen attributes across the
// current result set (the FQL filter, if any), for rendering clickable
// facets that narrow the query.
func (s *server) entityFacets(w http.ResponseWriter, r *http.Request) {
	typeID := chi.URLParam(r, "typeDefinitionID")
	attributes := splitCSVParam(strings.TrimSpace(r.URL.Query().Get("attributes")))

	ids, err := s.resolveEntitySet(r, typeID)
	if err != nil {
		writeError(w, s.log, err)
		return
	}
	out, err := application.FromContext(r.Context()).Values().Facets(r.Context(), typeID, attributes, ids)
	if err != nil {
		writeError(w, s.log, err)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// resolveEntitySet collects the whole result set's entity ids (capped): the
// FQL matches when `query` is present, otherwise all of the type's entities.
//
// The sweep pages with ListEntitiesStable, not the newest-first listing. The
// presentation order pages on last_updated_at, which every write moves — so
// an entity written mid-sweep jumped ahead of the cursor and was omitted from
// the facet counts, which then disagreed with the grid beside them. Order is
// irrelevant to an aggregation; stability is not.
func (s *server) resolveEntitySet(r *http.Request, typeID string) ([]string, error) {
	app := application.FromContext(r.Context())
	limit := 500
	q := strings.TrimSpace(r.URL.Query().Get("query"))

	var ids []string
	var cursor *string
	for {
		page := db.PageArgs{Limit: &limit, Cursor: cursor}
		var items []string
		var next *string
		var err error
		if q == "" {
			items, next, err = listedEntityPage(r, app, typeID, page)
		} else {
			items, next, err = queriedEntityPage(r, app, typeID, q, page)
		}
		if err != nil {
			return nil, err
		}
		ids = append(ids, items...)
		if next == nil || len(ids) >= maxFacetScan {
			break
		}
		cursor = next
	}
	return ids, nil
}

// listedEntityPage reads one page of a type's entity ids in stable order.
func listedEntityPage(r *http.Request, app *application.Interactors, typeID string, page db.PageArgs) (ids []string, next *string, err error) {
	out, err := app.Values().ListEntitiesStable(r.Context(), typeID, boolQuery(r, "include_descendants"), page)
	if err != nil {
		return nil, nil, err
	}
	for _, it := range out.Items {
		ids = append(ids, it.EntityID)
	}
	return ids, out.PageInfo.NextCursor, nil
}

// queriedEntityPage reads one page of the entity ids that match q.
func queriedEntityPage(r *http.Request, app *application.Interactors, typeID, q string, page db.PageArgs) (ids []string, next *string, err error) {
	t, err := app.TypeDefinitions().Get(r.Context(), typeID)
	if err != nil {
		return nil, nil, err
	}
	// A facet count is a sweep: stable ordering, so an entity written
	// mid-count is not dropped from the totals shown beside the grid.
	out, err := app.Query().Execute(r.Context(), appquery.ExecuteInput{
		Type: t.InternalName, Query: q, Stable: true, Page: page,
	})
	if err != nil {
		return nil, nil, err
	}
	for _, it := range out.Items {
		ids = append(ids, it.EntityID)
	}
	return ids, out.PageInfo.NextCursor, nil
}
