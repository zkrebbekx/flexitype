package postgres

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/graph-gophers/dataloader/v7"
	"github.com/jmoiron/sqlx"

	domainattribute "github.com/zkrebbekx/flexitype/domain/attribute"
	domaindependency "github.com/zkrebbekx/flexitype/domain/dependency"
	domainrelationship "github.com/zkrebbekx/flexitype/domain/relationship"
	domaintypedef "github.com/zkrebbekx/flexitype/domain/typedef"
	domainvalue "github.com/zkrebbekx/flexitype/domain/value"
	"github.com/zkrebbekx/flexitype/pkg/db"
)

// pagedResult carries one page of rows plus the total row count for the
// filter, so callers build pagination metadata without a second query.
type pagedResult[T any] struct {
	Items []T
	Total int
}

// mapBatchFunc is the fetch shape the repositories implement: batched keys
// in, key→value map out. Missing keys resolve through miss.
type mapBatchFunc[K comparable, V any] func(ctx context.Context, keys []K) (map[K]V, error)

// newLoader adapts a map-based batch fetch onto graph-gophers/dataloader,
// aligning results with keys as the library requires. Loaders are
// request-scoped: the built-in cache dies with the repository set.
func newLoader[K comparable, V any](fetch mapBatchFunc[K, V]) *dataloader.Loader[K, V] {
	batch := func(ctx context.Context, keys []K) []*dataloader.Result[V] {
		out := make([]*dataloader.Result[V], len(keys))
		fetched, err := fetch(ctx, keys)
		for i, k := range keys {
			if err != nil {
				out[i] = &dataloader.Result[V]{Error: err}
				continue
			}
			// Missing keys resolve to the zero value; repositories map that
			// onto their own not-found semantics.
			out[i] = &dataloader.Result[V]{Data: fetched[k]}
		}
		return out
	}
	return dataloader.NewBatchedLoader(batch,
		dataloader.WithWait[K, V](2*time.Millisecond),
		dataloader.WithBatchCapacity[K, V](500),
	)
}

// load resolves one key through a loader (Load returns a thunk).
func load[K comparable, V any](ctx context.Context, l *dataloader.Loader[K, V], key K) (V, error) {
	return l.Load(ctx, key)()
}

// bind rewrites ? placeholders into PostgreSQL $N form. Queries are built
// with ? and sqlx args; no hand-counted placeholder arithmetic.
func bind(query string) string {
	return sqlx.Rebind(sqlx.DOLLAR, query)
}

// listFilter is a list filter that compiles to one arm of a UNION ALL batch.
type listFilter interface {
	arm(key string) (query string, queryArgs []any, err error)
}

// unionOfArms decodes each loader key into a filter of type F and joins the
// filters' arms into one UNION ALL statement.
func unionOfArms[F listFilter](keys []string) (query string, args []any, err error) {
	arms := make([]string, 0, len(keys))
	for _, key := range keys {
		var f F
		if err := json.Unmarshal([]byte(key), &f); err != nil {
			return "", nil, fmt.Errorf("decode list key: %w", err)
		}
		arm, armArgs, err := f.arm(key)
		if err != nil {
			return "", nil, err
		}
		arms = append(arms, arm)
		args = append(args, armArgs...)
	}
	return strings.Join(arms, "\nUNION ALL\n"), args, nil
}

// keyedRow is one row of a batched list: it knows the loader key it answers
// and how to become a snapshot.
type keyedRow[R any, S any] interface {
	*R
	loaderKey() string
	loaded() (S, error)
}

// groupByLoaderKey groups batched rows into one page per loader key.
func groupByLoaderKey[R any, S any, PR keyedRow[R, S]](rows []R, keys int) (map[string]pagedResult[S], error) {
	out := make(map[string]pagedResult[S], keys)
	for i := range rows {
		row := PR(&rows[i])
		snap, err := row.loaded()
		if err != nil {
			return nil, err
		}
		pr := out[row.loaderKey()]
		pr.Items = append(pr.Items, snap)
		out[row.loaderKey()] = pr
	}
	return out, nil
}

// pageFor resolves one key. Inside a transaction it reads directly, so the
// read sees the transaction's own writes; outside one it goes through the
// request's loader, which batches concurrent keys into one statement.
//
//nolint:revive // flag-parameter: inTx is the repository's state, which every caller passes as r.inTx.
func pageFor[K comparable, V any](ctx context.Context, inTx bool, batch mapBatchFunc[K, V], l *dataloader.Loader[K, V], key K) (V, error) {
	if !inTx {
		return load(ctx, l, key)
	}
	fetched, err := batch(ctx, []K{key})
	if err != nil {
		var zero V
		return zero, err
	}
	return fetched[key], nil
}

// rehydratedPage turns a page of snapshots into aggregates and adds the
// total row count when the page asks for it.
func rehydratedPage[S any, A any](ctx context.Context, q db.QueryExecer, page db.Page, result pagedResult[S], rehydrate func(S) A, count func() (string, []any)) (items []A, total int, err error) {
	items = make([]A, 0, len(result.Items))
	for i := range result.Items {
		items = append(items, rehydrate(result.Items[i]))
	}
	total, err = countIf(ctx, q, page, count)
	if err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// loaderRowOf is what groupByLoaderKey needs from one batched row.
type loaderRowOf[S any] interface {
	loaderKey() string
	loaded() (S, error)
}

// The keyed rows implement loaderRowOf. Some snapshots cannot fail; their
// loaded method still returns an error to match the interface.
var (
	_ loaderRowOf[domainattribute.Snapshot]              = (*attrRowKeyed)(nil)
	_ loaderRowOf[domainvalue.Snapshot]                  = (*valueRowKeyed)(nil)
	_ loaderRowOf[domaindependency.Snapshot]             = (*dependencyRowKeyed)(nil)
	_ loaderRowOf[domainrelationship.DefinitionSnapshot] = (*relDefRowKeyed)(nil)
	_ loaderRowOf[domainrelationship.Snapshot]           = (*relRowKeyed)(nil)
	_ loaderRowOf[domaintypedef.Snapshot]                = (*typeDefRowKeyed)(nil)
)

// idString is the text of an id, or "" for the zero id.
func idString[T interface {
	IsZero() bool
	String() string
}](id T) string {
	if id.IsZero() {
		return ""
	}
	return id.String()
}
