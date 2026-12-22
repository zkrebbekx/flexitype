// Package gql serves a read-only GraphQL API whose schema mirrors a tenant's
// live type definitions: each entity type becomes an object, each attribute a
// field, and each relationship a nested Relay connection resolved through the
// batched repositories (no N+1). Top-level fields and relationship fields are
// Relay connections — edges/node/cursor plus pageInfo and totalCount — paged
// with first/after. The schema is built per tenant and per caller-permission
// set (an attribute the caller may not read is not a field, so introspection
// never leaks it) and is rebuilt whenever the tenant's persisted schema version
// changes, so a definition change made on any replica propagates to every
// replica (issue #192). FQL is exposed as a filter argument on each top-level
// field.
package gql

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/graphql-go/graphql"
	"github.com/graphql-go/graphql/gqlerrors"
	"github.com/graphql-go/graphql/language/ast"
	"github.com/graphql-go/graphql/language/parser"
	"github.com/graphql-go/graphql/language/source"

	"github.com/zkrebbekx/flexitype/application"
	appquery "github.com/zkrebbekx/flexitype/application/query"
	apprelationship "github.com/zkrebbekx/flexitype/application/relationship"
	apptypedef "github.com/zkrebbekx/flexitype/application/typedef"
	"github.com/zkrebbekx/flexitype/application/uow"
	domainattribute "github.com/zkrebbekx/flexitype/domain/attribute"
	domainerrors "github.com/zkrebbekx/flexitype/domain/errors"
	domainrelationship "github.com/zkrebbekx/flexitype/domain/relationship"
	domaintypedef "github.com/zkrebbekx/flexitype/domain/typedef"
	"github.com/zkrebbekx/flexitype/domain/valueobjects"
	"github.com/zkrebbekx/flexitype/internal/xerr"
	"github.com/zkrebbekx/flexitype/pkg/db"
	"github.com/zkrebbekx/flexitype/pkg/events"
)

// The Relay connection field names.
const (
	fieldEdges  = "edges"
	fieldNode   = "node"
	fieldCursor = "cursor"
)

// Error kinds that this file returns. Test for them with errors.Is.
var (
	errQueryTooComplex = errors.New("query too complex")
	errGraphql         = errors.New("graphql")
)

// Limits bound query cost.
const (
	maxRelDepth    = 6                // nested relationship-connection hops
	defaultFirst   = 50               // connection page size when unspecified
	maxFirst       = 200              // hard cap on a connection page
	typeListLimit  = 500              // schema-build enumeration page size
	maxRelChildren = 500              // per-parent relationship fan-out cap
	maxQueryFields = 2000             // total field selections in one document
	execTimeout    = 30 * time.Second // whole-query execution budget
)

// checkQueryCost bounds a document's total field-selection count before any
// resolution runs. The relationship-depth cap limits nesting, but not width:
// a field aliased K times per level, or thousands of aliased top-level
// connections, expands into K+K^2+... field nodes — each a full FQL/DB
// execution. Counting selections (expanding fragment spreads) rejects such an
// amplified document up front. A syntactically invalid query passes here and is
// reported by graphql.Do.
func checkQueryCost(query string) error {
	doc, ok := parseQuery(query)
	if !ok {
		return nil
	}
	c := fieldCounter{frags: map[string]*ast.FragmentDefinition{}}
	for _, d := range doc.Definitions {
		if f, ok := d.(*ast.FragmentDefinition); ok {
			c.frags[f.Name.Value] = f
		}
	}
	for _, d := range doc.Definitions {
		if op, ok := d.(*ast.OperationDefinition); ok {
			c.walk(op.SelectionSet, 0)
		}
	}
	if c.total > maxQueryFields {
		return xerr.New(errQueryTooComplex, "query too complex: over %d total field selections", maxQueryFields)
	}
	return nil
}

// fieldCounter counts the field selections of a query document, with
// fragment spreads expanded.
type fieldCounter struct {
	frags map[string]*ast.FragmentDefinition
	total int
}

// walk counts the fields under sel. depth guards against cyclic fragment
// spreads; a total over the limit stops the walk early.
func (c *fieldCounter) walk(sel *ast.SelectionSet, depth int) {
	if sel == nil || depth > 64 || c.total > maxQueryFields {
		return
	}
	for _, s := range sel.Selections {
		switch n := s.(type) {
		case *ast.Field:
			c.total++
			c.walk(n.SelectionSet, depth+1)
		case *ast.InlineFragment:
			c.walk(n.SelectionSet, depth+1)
		case *ast.FragmentSpread:
			if f := c.frags[n.Name.Value]; f != nil {
				c.walk(f.SelectionSet, depth+1)
			}
		}
		if c.total > maxQueryFields {
			return
		}
	}
}

// parseQuery parses a GraphQL document. It reports false for a syntax error,
// which graphql.Do reports to the caller later.
func parseQuery(query string) (*ast.Document, bool) {
	doc, err := parser.Parse(parser.ParseParams{Source: source.NewSource(&source.Source{Body: []byte(query)})})
	return doc, err == nil
}

// Engine builds and caches per-tenant GraphQL schemas and executes queries.
// It is safe for concurrent use.
//
// A tenant's schema is derived from its live definitions; each cached schema is
// keyed by tenant+access and tagged with the tenant's PERSISTED schema version
// (flexitype_schema_version, bumped by a trigger on any definition change —
// issue #192). Deriving staleness from that persisted version, rather than an
// in-process event counter, is what makes the cache correct across replicas:
// event delivery is once-per-cluster, but every replica reads the same
// persisted version. A short-TTL per-tenant memo keeps the common path off the
// database, and a definition event invalidates the writing replica's memo so it
// observes its own change at once. The schema cache is LRU-bounded so it cannot
// grow without limit.
type Engine struct {
	mu       sync.Mutex
	memo     map[string]versionMemo // tenant -> last-read persisted version
	memoTTL  time.Duration          // how long a memo entry is trusted
	cacheCap int                    // max cached schemas (LRU-evicted past it)
	ll       *recency               // LRU recency order; front = most recent
	cache    map[string]*cacheEntry // tenant|access -> entry in ll
	now      func() time.Time       // clock; swappable in tests
	// onError receives the original text of an error that was masked before
	// it reached the client, so the detail is logged rather than lost.
	onError func(error)
	// federation adds the subgraph contract (_service, _entities, @key).
	federation bool
}

// versionMemo caches a tenant's persisted schema version to spare a database
// read on every query; it is trusted for memoTTL, then re-read.
type versionMemo struct {
	version   uint64
	fetchedAt time.Time
}

// cacheEntry is one built schema tagged with the persisted version it was built
// against; it lives in the LRU list.
type cacheEntry struct {
	key    string
	gen    uint64
	schema graphql.Schema
	// prev and next link the entry into the recency list.
	prev, next *cacheEntry
}

// recency is a doubly linked list of cache entries, most recently used first.
// The links live in the entries, so the list needs no type assertion.
type recency struct {
	front, back *cacheEntry
	n           int
}

// Len returns the entry count.
func (l *recency) Len() int { return l.n }

// pushFront inserts an entry at the front.
func (l *recency) pushFront(e *cacheEntry) {
	e.prev, e.next = nil, l.front
	if l.front != nil {
		l.front.prev = e
	} else {
		l.back = e
	}
	l.front = e
	l.n++
}

// remove unlinks an entry.
func (l *recency) remove(e *cacheEntry) {
	if e.prev != nil {
		e.prev.next = e.next
	} else {
		l.front = e.next
	}
	if e.next != nil {
		e.next.prev = e.prev
	} else {
		l.back = e.prev
	}
	e.prev, e.next = nil, nil
	l.n--
}

// moveToFront makes an entry the most recently used.
func (l *recency) moveToFront(e *cacheEntry) {
	if l.front == e {
		return
	}
	l.remove(e)
	l.pushFront(e)
}

// Defaults balance a cross-replica staleness window against database load and
// memory: the memo re-reads a tenant's version at most every defaultMemoTTL, and
// at most defaultCacheCap (tenant|access) schemas are retained.
const (
	defaultMemoTTL  = 5 * time.Second
	defaultCacheCap = 256
)

// EngineOption configures an Engine.
type EngineOption func(*Engine)

// WithMemoTTL sets how long a tenant's persisted schema version is trusted
// before it is re-read. Zero forces a read on every query (used in tests to
// observe a cross-replica change deterministically).
func WithMemoTTL(d time.Duration) EngineOption { return func(e *Engine) { e.memoTTL = d } }

// WithCacheCap bounds the number of cached (tenant|access) schemas; the
// least-recently-used entry is evicted once the cap is exceeded. Non-positive
// values are ignored.
func WithCacheCap(n int) EngineOption {
	return func(e *Engine) {
		if n > 0 {
			e.cacheCap = n
		}
	}
}

// WithErrorObserver reports the original text of every error masked on its way
// out, so the detail stays available server-side.
func WithErrorObserver(fn func(error)) EngineOption {
	return func(e *Engine) { e.onError = fn }
}

// WithFederation exposes the endpoint as an Apollo-Federation subgraph:
// `_service { sdl }`, `_entities(representations:)` and `@key(fields:
// "entityId")` on every entity type. See federation.go.
//
// It is off by default. A federated schema carries three fields no standalone
// client asks for, and `_entities` is a batch read a non-federated deployment
// has no reason to expose.
func WithFederation() EngineOption {
	return func(e *Engine) { e.federation = true }
}

// NewEngine builds a GraphQL engine. The zero-argument form uses the defaults
// (5s version memo, 256-schema LRU) so existing call sites keep working.
func NewEngine(opts ...EngineOption) *Engine {
	e := &Engine{
		memo:     map[string]versionMemo{},
		memoTTL:  defaultMemoTTL,
		cacheCap: defaultCacheCap,
		ll:       &recency{},
		cache:    map[string]*cacheEntry{},
		now:      time.Now,
	}
	for _, opt := range opts {
		opt(e)
	}
	return e
}

// Name identifies the dispatcher subscriber.
func (e *Engine) Name() string { return "graphql-schema" }

// EventTypes are the definition events that invalidate a tenant's schema.
func (e *Engine) EventTypes() []events.Type {
	return []events.Type{
		domaintypedef.EventCreated, domaintypedef.EventUpdated,
		domaintypedef.EventArchived, domaintypedef.EventRestored,
		domainattribute.EventCreated, domainattribute.EventUpdated,
		domainattribute.EventArchived, domainattribute.EventRestored,
		domainrelationship.EventDefinitionCreated, domainrelationship.EventDefinitionUpdated,
		domainrelationship.EventDefinitionArchived, domainrelationship.EventDefinitionRestored,
	}
}

// Handle is a fast-path hint, not the correctness mechanism: on a definition
// event it drops the tenant's version memo so the replica that made the change
// re-reads the (now bumped) persisted version on its next query and rebuilds
// immediately, without waiting for the memo TTL. Replicas that never receive
// the event still converge, once their memo expires, via the persisted version
// alone — so correctness never depends on event delivery (issue #192).
func (e *Engine) Handle(_ context.Context, env events.Envelope) error {
	if env.TenantID == "" {
		return nil
	}
	e.mu.Lock()
	delete(e.memo, env.TenantID)
	e.mu.Unlock()
	return nil
}

// Result is a GraphQL execution result: data plus any errors, ready to
// serialize as the GraphQL response body.
type Result = graphql.Result

// Execute runs a GraphQL query against the caller's tenant schema. The context
// must already carry the tenant, actor and access (the API middleware sets
// them); the interactors are read from it.
func (e *Engine) Execute(ctx context.Context, query string, variables map[string]any) *Result {
	// A pre-execution failure goes through the SAME masking and the same
	// observer as a resolver failure. resultErr masked these without telling
	// the observer, so the one promise its godoc makes — that it reports
	// every error masked on its way out — did not hold for the errors raised
	// before graphql.Do was reached, and an operator saw "internal error"
	// with nothing anywhere naming the cause.
	inter := application.FromContext(ctx)
	if inter == nil {
		return e.fail(errNoInteractorsOnContext)
	}
	if err := checkQueryCost(query); err != nil {
		return e.fail(err)
	}
	schema, err := e.schemaFor(ctx, inter)
	if err != nil {
		return e.fail(err)
	}
	// Bound total execution: a costly query cannot run indefinitely holding a
	// goroutine and database connections.
	ctx, cancel := context.WithTimeout(ctx, execTimeout)
	defer cancel()
	return sanitize(graphql.Do(graphql.Params{
		Schema:         schema,
		RequestString:  query,
		VariableValues: variables,
		Context:        ctx,
	}), e.onError)
}

// fail turns a pre-execution error into a masked result, reporting the
// original to the observer exactly as sanitize does for a resolver error.
func (e *Engine) fail(err error) *Result {
	res := resultErr(err)
	// FormatError does not set Path, which is how a resolver error is told
	// apart from a parse error; set it so these read as execution errors and
	// are masked rather than passed through.
	for i := range res.Errors {
		res.Errors[i].Path = []any{"query"}
	}
	return sanitize(res, e.onError)
}

// sanitize replaces every non-domain error message with a generic one, and
// reports the original to the observer instead.
//
// The REST surface already collapses an unclassified error into "internal
// error" with a 500; GraphQL returned graphql.Do's result verbatim, so a
// resolver that wrapped an infrastructure error surfaced its message intact —
// SQL fragments, table and column names, constraint names. The same underlying
// failure was therefore reconnaissance through one surface and nothing through
// the other, and hardening either one gave false confidence about the pair.
//
// A domain error keeps its message: those are the client-facing validation and
// not-found messages the API contract is written in, and they are the same
// strings REST returns.
func sanitize(res *graphql.Result, onError func(error)) *graphql.Result {
	if res == nil {
		return nil
	}
	for i, ge := range res.Errors {
		if _, ok := errors.AsType[*domainerrors.Error](unwrapLocated(ge.OriginalError())); ok {
			continue
		}
		if isGraphQLClientError(ge) {
			continue
		}
		if onError != nil {
			onError(xerr.New(errGraphql, "graphql: %s", ge.Message))
		}
		res.Errors[i].Message = "internal error"
	}
	return res
}

// unwrapLocated peels the located wrapper graphql-go puts around every error a
// resolver returns.
//
// The executor wraps a resolver error in *gqlerrors.Error to attach the field
// path, and that type carries its cause in an OriginalError field with no
// Unwrap method — so errors.As stops at the wrapper. Every domain error a
// resolver raised therefore reached the client as "internal error": a
// not-found read as a server fault, and a validation message the caller needed
// in order to fix its own request was replaced by nothing. Peeling the wrapper
// first restores the same client-facing messages REST returns.
func unwrapLocated(err error) error {
	for {
		var located *gqlerrors.Error
		if !errors.As(err, &located) || located.OriginalError == nil {
			return err
		}
		err = located.OriginalError
	}
}

// isGraphQLClientError reports whether an error came from parsing or
// validating the query rather than from executing it. Those messages describe
// the caller's own query — an unknown field, a syntax error — so masking them
// would make the API unusable while protecting nothing.
func isGraphQLClientError(ge gqlerrors.FormattedError) bool {
	return ge.OriginalError() == nil || len(ge.Locations) > 0 && len(ge.Path) == 0
}

// schemaFor returns the tenant+access schema, rebuilding when the tenant's
// persisted schema version has moved past the cached entry's, or when this
// permission set has not been seen. The version is read through the
// request-scoped interactors (the same handle buildSchema uses) and memoised
// per tenant for a short TTL to keep the hot path off the database.
func (e *Engine) schemaFor(ctx context.Context, inter *application.Interactors) (graphql.Schema, error) {
	tenant := uow.TenantFromContext(ctx).String()
	key := tenant + "|" + accessSignature(uow.AccessFromContext(ctx))

	gen, gotVersion := e.versionFor(ctx, inter, tenant)

	e.mu.Lock()
	cached, ok := e.cacheGet(key)
	e.mu.Unlock()
	switch {
	case ok && gotVersion && cached.gen == gen:
		// Cache hit at the current version.
		return cached.schema, nil
	case ok && !gotVersion:
		// The version read failed: never fail the query over a stale-check miss
		// — reuse the last good schema for this key rather than rebuild blindly.
		return cached.schema, nil
	}

	schema, err := e.buildSchema(ctx, inter)
	if err != nil {
		return graphql.Schema{}, err
	}
	e.mu.Lock()
	e.cachePut(key, gen, schema)
	e.mu.Unlock()
	return schema, nil
}

// versionFor returns the tenant's persisted schema version, memoised for
// memoTTL. The bool is false only when the version had to be read (memo empty or
// expired) and that read failed; callers then fall back to the cached schema
// rather than surface the error.
func (e *Engine) versionFor(ctx context.Context, inter *application.Interactors, tenant string) (uint64, bool) {
	now := e.now()
	e.mu.Lock()
	m, ok := e.memo[tenant]
	fresh := ok && e.memoTTL > 0 && now.Sub(m.fetchedAt) < e.memoTTL
	e.mu.Unlock()
	if fresh {
		return m.version, true
	}

	v, err := inter.SchemaVersion(ctx)
	if err != nil {
		// Leave any prior memo untouched; report the miss so schemaFor falls
		// back to the cached schema.
		return 0, false
	}
	e.mu.Lock()
	e.memo[tenant] = versionMemo{version: v, fetchedAt: now}
	e.mu.Unlock()
	return v, true
}

// cacheGet returns key's cache entry and marks it most-recently-used. The
// caller holds e.mu.
func (e *Engine) cacheGet(key string) (cacheEntry, bool) {
	ent, ok := e.cache[key]
	if !ok {
		return cacheEntry{}, false
	}
	e.ll.moveToFront(ent)
	return *ent, true
}

// cachePut inserts or refreshes key's schema, marks it most-recently-used and
// evicts the least-recently-used entry once the cap is exceeded. The caller
// holds e.mu.
func (e *Engine) cachePut(key string, gen uint64, schema graphql.Schema) {
	if ent, ok := e.cache[key]; ok {
		ent.gen = gen
		ent.schema = schema
		e.ll.moveToFront(ent)
		return
	}
	ent := &cacheEntry{key: key, gen: gen, schema: schema}
	e.ll.pushFront(ent)
	e.cache[key] = ent
	if e.cacheCap > 0 && e.ll.Len() > e.cacheCap {
		if oldest := e.ll.back; oldest != nil {
			e.ll.remove(oldest)
			delete(e.cache, oldest.key)
		}
	}
}

// accessSignature keys the schema cache by the caller's readable-attribute set
// so introspection stays permission-scoped without rebuilding per request.
//
// EVERY field of Access enters the key, Default included. An empty Attr map
// used to sign as "open" whatever the default was, so uow.DenyAll() —
// Access{Default: PermNone} with no per-attribute entries, which is what an
// account naming a deleted role resolves to — collided with an unrestricted
// principal. Whichever arrived first warmed the cache for both: a deny-all
// caller was served the unrestricted schema, disclosing every restricted
// attribute name, or an unrestricted caller was served an empty one and every
// query failed. Two callers get one schema only when the same permissions
// produce it.
//
// The result is HASHED so the key stays bounded however many attributes a
// policy names.
func accessSignature(a uow.Access) string {
	if a.Admin {
		// Admin grants everything (uow.Access.CanRead), so its own map and
		// default do not shape the schema and every admin shares one.
		sum := sha256.Sum256([]byte("admin"))
		return hex.EncodeToString(sum[:])
	}
	parts := make([]string, 0, len(a.Attr)+1)
	parts = append(parts, "default="+string(a.Default))
	attrs := make([]string, 0, len(a.Attr))
	for name, perm := range a.Attr {
		attrs = append(attrs, name+":"+string(perm))
	}
	slices.Sort(attrs)
	parts = append(parts, attrs...)
	sum := sha256.Sum256([]byte(strings.Join(parts, ",")))
	return hex.EncodeToString(sum[:])
}

// resultErr builds a single-error result. It is used for pre-execution
// failures — a missing context, a query over the cost budget, a schema build
// error — so it sanitizes on the same rule Execute applies to resolver errors.
func resultErr(err error) *graphql.Result {
	return &graphql.Result{Errors: []gqlerrors.FormattedError{gqlerrors.FormatError(err)}}
}

// ---- schema construction ----

type attrMeta struct {
	attrID   string
	dataType valueobjects.DataType
	multi    bool
}

type relMeta struct {
	defID          string
	otherType      string // internal name of the type at the other end
	entityIsParent bool   // this type sits on the parent side
	symmetric      bool
}

type typeMeta struct {
	internalName string
	attrByField  map[string]attrMeta
	relByField   map[string]relMeta
}

// connectionArgs are the Relay forward-pagination arguments shared by every
// connection field.
func connectionArgs() graphql.FieldConfigArgument {
	return graphql.FieldConfigArgument{
		"first": &graphql.ArgumentConfig{Type: graphql.Int, Description: "page size (default 50, max 200)"},
		"after": &graphql.ArgumentConfig{Type: graphql.String, Description: "opaque cursor: return items after it"},
	}
}

// filteredConnectionArgs adds an FQL filter to connectionArgs.
func filteredConnectionArgs() graphql.FieldConfigArgument {
	args := connectionArgs()
	args["filter"] = &graphql.ArgumentConfig{Type: graphql.String, Description: "FQL filter expression"}
	return args
}

// buildSchema reads the caller's live, readable schema and assembles a GraphQL
// schema mirroring it, with Relay connections.
func (e *Engine) buildSchema(ctx context.Context, inter *application.Interactors) (graphql.Schema, error) {
	types, err := listEntityTypes(ctx, inter)
	if err != nil {
		return graphql.Schema{}, err
	}
	typeByID := make(map[string]string, len(types))
	for i := range types {
		t := &types[i]
		typeByID[t.ID.String()] = t.InternalName
	}

	metas, err := typeMetas(ctx, inter, types)
	if err != nil {
		return graphql.Schema{}, err
	}

	if err := addRelationshipFields(ctx, inter, typeByID, metas); err != nil {
		return graphql.Schema{}, err
	}

	pageInfo := pageInfoObject()

	// Objects reference each other (and their own connections), so build the
	// object, edge and connection types with lazy thunks over shared maps.
	objects := make(map[string]*graphql.Object, len(metas))
	connections := make(map[string]*graphql.Object, len(metas))
	for name := range metas {
		objects[name] = graphql.NewObject(graphql.ObjectConfig{
			Name:   typeName(name),
			Fields: fieldsThunk(name, metas, connections),
		})
	}
	for name := range metas {
		connections[name] = connectionObject(name, objects[name], pageInfo)
	}

	rootFields := graphql.Fields{
		// Always present so the Query type is non-empty even for an empty
		// tenant, and as a lightweight schema-discovery aid.
		"_schemaTypes": &graphql.Field{
			Type: graphql.NewList(graphql.NewNonNull(graphql.String)),
			Resolve: func(graphql.ResolveParams) (any, error) {
				names := make([]string, 0, len(metas))
				for n := range metas {
					names = append(names, n)
				}
				slices.Sort(names)
				return names, nil
			},
		},
	}
	for name := range metas {
		internal := name
		rootFields[internal] = &graphql.Field{
			Type:    connections[internal],
			Args:    filteredConnectionArgs(),
			Resolve: rootResolve(internal, metas),
		}
	}
	if e.federation {
		addFederationFields(rootFields, metas, objects)
	}

	return graphql.NewSchema(graphql.SchemaConfig{
		Query: graphql.NewObject(graphql.ObjectConfig{Name: "Query", Fields: rootFields}),
	})
}

// typeMetas reads each type's effective attributes into the field metadata
// the resolvers use.
func typeMetas(ctx context.Context, inter *application.Interactors, types []domaintypedef.Snapshot) (map[string]typeMeta, error) {
	metas := make(map[string]typeMeta, len(types))
	for k := range types {
		t := &types[k]
		effs, err := inter.TypeDefinitions().EffectiveAttributes(ctx, t.ID.String())
		if err != nil {
			return nil, err
		}
		tm := typeMeta{internalName: t.InternalName, attrByField: map[string]attrMeta{}, relByField: map[string]relMeta{}}
		for i := range effs {
			a := &effs[i].Attribute
			tm.attrByField[a.InternalName] = attrMeta{attrID: a.ID.String(), dataType: a.DataType, multi: a.MultiValued}
		}
		metas[t.InternalName] = tm
	}
	return metas, nil
}

// connectionObject builds the Relay edge and connection types of one object
// type.
func connectionObject(name string, obj, pageInfo *graphql.Object) *graphql.Object {
	edge := graphql.NewObject(graphql.ObjectConfig{
		Name: typeName(name) + "Edge",
		Fields: graphql.Fields{
			fieldNode:   &graphql.Field{Type: obj},
			fieldCursor: &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		},
	})
	return graphql.NewObject(graphql.ObjectConfig{
		Name: typeName(name) + "Connection",
		Fields: graphql.Fields{
			fieldEdges: &graphql.Field{Type: graphql.NewList(edge)},
			"pageInfo": &graphql.Field{Type: graphql.NewNonNull(pageInfo)},
			// Nullable: the total is computed only when this field is selected.
			"totalCount": &graphql.Field{Type: graphql.Int, Description: "total matching rows; computed only when requested"},
		},
	})
}

// pageInfoObject builds the shared Relay PageInfo type.
func pageInfoObject() *graphql.Object {
	return graphql.NewObject(graphql.ObjectConfig{
		Name: "PageInfo",
		Fields: graphql.Fields{
			"hasNextPage":     &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean)},
			"hasPreviousPage": &graphql.Field{Type: graphql.NewNonNull(graphql.Boolean)},
			"startCursor":     &graphql.Field{Type: graphql.String},
			"endCursor":       &graphql.Field{Type: graphql.String},
		},
	})
}

func listEntityTypes(ctx context.Context, inter *application.Interactors) ([]domaintypedef.Snapshot, error) {
	var out []domaintypedef.Snapshot
	var cursor *string
	for {
		page, err := inter.TypeDefinitions().List(ctx, apptypedef.ListInput{Page: db.PageArgs{Limit: new(typeListLimit), Cursor: cursor}})
		if err != nil {
			return nil, err
		}
		for i := range page.Items {
			t := &page.Items[i]
			if t.Kind == domaintypedef.KindEntity && t.ArchivedAt == nil {
				out = append(out, *t)
			}
		}
		if !page.PageInfo.HasNextPage {
			break
		}
		cursor = page.PageInfo.NextCursor
	}
	return out, nil
}

// addRelationshipFields adds a nested-selectable connection field on each
// endpoint type for every live relationship definition.
func addRelationshipFields(ctx context.Context, inter *application.Interactors, typeByID map[string]string, metas map[string]typeMeta) error {
	var cursor *string
	for {
		page, err := inter.Relationships().ListDefinitions(ctx, apprelationship.DefinitionListInput{Page: db.PageArgs{Limit: new(typeListLimit), Cursor: cursor}})
		if err != nil {
			return err
		}
		for i := range page.Items {
			d := &page.Items[i]
			if d.ArchivedAt != nil {
				continue
			}
			parent := typeByID[d.ParentTypeID.String()]
			child := typeByID[d.ChildTypeID.String()]
			if d.Kind == domainrelationship.KindSymmetric {
				name := sanitizeName(firstNonEmpty(d.InternalName))
				addRelField(metas, parent, name, relMeta{defID: d.ID.String(), otherType: child, symmetric: true})
				continue
			}
			addRelField(metas, parent, sanitizeName(firstNonEmpty(d.ChildLabel, d.InternalName)),
				relMeta{defID: d.ID.String(), otherType: child, entityIsParent: true})
			addRelField(metas, child, sanitizeName(firstNonEmpty(d.ParentLabel, d.InternalName)),
				relMeta{defID: d.ID.String(), otherType: parent, entityIsParent: false})
		}
		if !page.PageInfo.HasNextPage {
			break
		}
		cursor = page.PageInfo.NextCursor
	}
	return nil
}

// addRelField registers a relationship field, avoiding collisions with
// attribute fields or earlier relationship fields on the same type.
func addRelField(metas map[string]typeMeta, typeInternal, field string, rm relMeta) {
	tm, ok := metas[typeInternal]
	if !ok || field == "" || rm.otherType == "" {
		return
	}
	if _, taken := tm.attrByField[field]; taken {
		field += "_rel"
	}
	if _, taken := tm.relByField[field]; taken {
		return
	}
	tm.relByField[field] = rm
}

// nodeID returns the entity ID that buildNodes stores on every node. It
// returns "" for a map without one.
func nodeID(n map[string]any) string {
	id, _ := n["entityId"].(string)
	return id
}

// fieldsThunk lazily builds an object's fields once every connection exists.
func fieldsThunk(typeInternal string, metas map[string]typeMeta, connections map[string]*graphql.Object) graphql.FieldsThunk {
	return func() graphql.Fields {
		tm := metas[typeInternal]
		fields := graphql.Fields{
			"entityId": &graphql.Field{Type: graphql.NewNonNull(graphql.String)},
		}
		for field, am := range tm.attrByField {
			fields[field] = &graphql.Field{Type: gqlType(am)}
		}
		for field, rm := range tm.relByField {
			if conn, ok := connections[rm.otherType]; ok {
				fields[field] = &graphql.Field{Type: conn, Args: connectionArgs()}
			}
		}
		return fields
	}
}

// ---- resolution (batched: no N+1) ----

// rootResolve runs the FQL filter (or lists all) for a top-level connection,
// then materializes the whole selected subtree in batched passes.
func rootResolve(typeInternal string, metas map[string]typeMeta) graphql.FieldResolveFn {
	return func(p graphql.ResolveParams) (any, error) {
		inter := application.FromContext(p.Context)
		if inter == nil {
			return nil, errNoInteractorsOnContext
		}
		connSels := selectionsFromInfo(p.Info)
		nodeSels := nodeSelections(connSels)
		if relationshipDepth(nodeSels, typeInternal, metas) > maxRelDepth {
			// A domain validation error, so the caller is told what is wrong
			// with its own query. A bare error was masked to "internal
			// error", while the federation path reported the real cause for
			// the same condition — two answers to one question.
			return nil, domainerrors.NewValidation(
				fmt.Sprintf("query exceeds max relationship depth of %d", maxRelDepth))
		}
		filter, _ := p.Args["filter"].(string)
		first := clampFirst(p.Args["first"])
		after, _ := p.Args["after"].(string)
		wantTotal := selectionHasField(connSels, "totalCount")

		page, err := topLevelPage(p.Context, inter, typeInternal, filter, first, after, wantTotal)
		if err != nil {
			return nil, err
		}
		nodes, err := buildNodes(p.Context, inter, typeInternal, page.ids, nodeSels, metas)
		if err != nil {
			return nil, err
		}
		edges := make([]map[string]any, 0, len(nodes))
		for _, n := range nodes {
			edges = append(edges, map[string]any{fieldNode: n, fieldCursor: page.cursorByID[nodeID(n)]})
		}
		return connection(edges, page.info.HasNextPage, after != "", page.info.TotalCount), nil
	}
}

// topPage is one page of a top-level connection: the entity IDs in order,
// each entity's cursor, and the page info.
type topPage struct {
	ids        []string
	cursorByID map[string]string
	info       db.PageInfo
}

// topLevelPage resolves one page of a top-level field via the FQL filter, or —
// when the filter is empty — every entity of the type (descendants included).
// The page is keyset-paginated; each entity's opaque cursor rides back in
// cursorByID, and the total is present in the PageInfo only when requested.
func topLevelPage(ctx context.Context, inter *application.Interactors, typeInternal, filter string, first int, after string, wantTotal bool) (topPage, error) {
	var ids []string
	pa := db.PageArgs{Limit: &first, WantTotal: wantTotal}
	if after != "" {
		pa.Cursor = &after
	}
	cursorByID := map[string]string{}
	if strings.TrimSpace(filter) == "" {
		td, terr := inter.TypeDefinitions().GetByInternalName(ctx, typeInternal)
		if terr != nil {
			return topPage{}, terr
		}
		// The stable listing: a connection pages over many requests, and the
		// newest-first order keys on last_updated_at, which every write
		// moves — so an entity written mid-page jumped the cursor and was
		// skipped.
		out, lerr := inter.Values().ListEntitiesStable(ctx, td.ID.String(), true, pa)
		if lerr != nil {
			return topPage{}, lerr
		}
		ids = make([]string, 0, len(out.Items))
		for _, e := range out.Items {
			ids = append(ids, e.EntityID)
			// The cursor must encode the SAME key the listing orders on, or
			// the next page compares an entity id against a timestamp and
			// matches everything. The stable listing orders on the entity id
			// alone.
			cursorByID[e.EntityID] = db.EncodeKeyset(e.EntityID)
		}
		return topPage{ids, cursorByID, out.PageInfo}, nil
	}
	out, qerr := inter.Query().Execute(ctx, appquery.ExecuteInput{Type: typeInternal, Query: filter, Page: pa})
	if qerr != nil {
		return topPage{}, qerr
	}
	ids = make([]string, 0, len(out.Items))
	for _, r := range out.Items {
		ids = append(ids, r.EntityID)
		cursorByID[r.EntityID] = db.EncodeKeyset(db.KeysetTime(r.LastUpdatedAt), r.EntityID)
	}
	return topPage{ids, cursorByID, out.PageInfo}, nil
}

// buildNodes materializes a set of entities of one type into node maps,
// batch-loading their values and — for each selected relationship field —
// their related entities as a nested connection. Each level runs a bounded
// number of queries regardless of the entity count, so there is no N+1.
func buildNodes(ctx context.Context, inter *application.Interactors, typeInternal string, entityIDs []string, nodeSels []selection, metas map[string]typeMeta) ([]map[string]any, error) {
	tm, ok := metas[typeInternal]
	if !ok || len(entityIDs) == 0 {
		return []map[string]any{}, nil
	}

	vals, err := inter.Values().ListByEntities(ctx, entityIDs)
	if err != nil {
		return nil, err
	}
	byEntity := make(map[string]map[string][]valueobjects.Value, len(entityIDs))
	for i := range vals {
		v := &vals[i]
		eid := v.EntityID.String()
		m := byEntity[eid]
		if m == nil {
			m = map[string][]valueobjects.Value{}
			byEntity[eid] = m
		}
		aid := v.AttributeDefinitionID.String()
		m[aid] = append(m[aid], v.Value)
	}

	nodes := make([]map[string]any, 0, len(entityIDs))
	nodeByID := make(map[string]map[string]any, len(entityIDs))
	for _, eid := range entityIDs {
		node := map[string]any{"entityId": eid}
		vm := byEntity[eid]
		for field, am := range tm.attrByField {
			node[field] = projectValues(vm[am.attrID], am)
		}
		nodeByID[eid] = node
		nodes = append(nodes, node)
	}

	for _, sel := range nodeSels {
		rm, isRel := tm.relByField[sel.name]
		if !isRel {
			continue
		}
		if err := attachRelationship(ctx, inter, sel, rm, entityIDs, nodeByID, metas); err != nil {
			return nil, err
		}
	}
	return nodes, nil
}

// attachRelationship windows one relationship for every parent entity — one
// query, filtered by the relationship definition and paged PER parent in SQL —
// and attaches the resulting connection of related nodes to each parent node.
// It fetches only first+1 related entities per parent (the +1 drives
// hasNextPage) rather than loading every child and slicing, so a first:N page
// over many parents never materializes the whole fan-out.
func attachRelationship(ctx context.Context, inter *application.Interactors, sel selection, rm relMeta, entityIDs []string, nodeByID map[string]map[string]any, metas map[string]typeMeta) error {
	first := clampFirst(sel.args["first"])
	after := argString(sel.args["after"])
	wantTotal := selectionHasField(sel.sub, "totalCount")

	// The schema already knows this field's definition and which side of the
	// link the parent entity sits on, so the window is filtered on both in SQL.
	side := domainrelationship.ChildSide
	switch {
	case rm.symmetric:
		side = domainrelationship.EitherSide
	case rm.entityIsParent:
		side = domainrelationship.ParentSide
	}
	pages, err := inter.Relationships().WindowedLinks(ctx, apprelationship.LinkWindowInput{
		DefinitionID: rm.defID,
		Side:         side,
		First:        first,
		After:        after,
		WantTotal:    wantTotal,
	}, entityIDs)
	if err != nil {
		return err
	}

	// Collect the deduped union of related entity ids across parents (each
	// parent contributes at most first+1), build their nodes once (the batched
	// recursion continues from here), then attach each parent's page.
	childNodes, err := buildNodes(ctx, inter, rm.otherType, unionOfOthers(entityIDs, pages), nodeSelections(sel.sub), metas)
	if err != nil {
		return err
	}
	childByID := make(map[string]map[string]any, len(childNodes))
	for _, cn := range childNodes {
		if id, ok := cn["entityId"].(string); ok {
			childByID[id] = cn
		}
	}

	for _, eid := range entityIDs {
		page := pages[eid]
		edges := make([]map[string]any, 0, len(page.Others))
		for _, cid := range page.Others {
			if cn := childByID[cid]; cn != nil {
				// Keyset the child entity id so the cursor shape matches the
				// top-level connections' nested cursors.
				edges = append(edges, map[string]any{fieldNode: cn, fieldCursor: db.EncodeKeyset(cid)})
			}
		}
		var total *int
		if wantTotal {
			total = cappedTotal(page.Total)
		}
		nodeByID[eid][sel.name] = connection(edges, page.HasMore, after != "", total)
	}
	return nil
}

// unionOfOthers is the deduped union of related entity ids across parents,
// in first-seen order. Each parent contributes at most first+1.
func unionOfOthers(entityIDs []string, pages map[string]apprelationship.RelPage) []string {
	seen := map[string]bool{}
	var all []string
	for _, eid := range entityIDs {
		for _, cid := range pages[eid].Others {
			if !seen[cid] {
				seen[cid] = true
				all = append(all, cid)
			}
		}
	}
	return all
}

// cappedTotal is a connection's reported size. A missing total counts as
// zero. maxRelChildren stays the documented upper bound on a relationship
// connection's reported size, so a pathological fan-out cannot claim an
// unbounded total.
func cappedTotal(total *int) *int {
	t := 0
	if total != nil {
		t = *total
	}
	t = min(t, maxRelChildren)
	return &t
}

// connection assembles a Relay connection from pre-built edges. total is nil
// unless the caller selected the totalCount field.
func connection(edges []map[string]any, hasNext, hasPrev bool, total *int) map[string]any {
	var startCursor, endCursor any
	if len(edges) > 0 {
		startCursor = edges[0][fieldCursor]
		endCursor = edges[len(edges)-1][fieldCursor]
	}
	conn := map[string]any{
		fieldEdges: edges,
		"pageInfo": map[string]any{
			"hasNextPage":     hasNext,
			"hasPreviousPage": hasPrev,
			"startCursor":     startCursor,
			"endCursor":       endCursor,
		},
	}
	if total != nil {
		conn["totalCount"] = *total
	} else {
		conn["totalCount"] = nil
	}
	return conn
}

func projectValues(vals []valueobjects.Value, am attrMeta) any {
	if am.multi {
		out := make([]any, 0, len(vals))
		for _, v := range vals {
			out = append(out, projectScalar(v, am.dataType))
		}
		return out
	}
	if len(vals) == 0 {
		return nil
	}
	return projectScalar(vals[0], am.dataType)
}

func projectScalar(v valueobjects.Value, dt valueobjects.DataType) any {
	switch dt {
	case valueobjects.DataTypeBool:
		return v.Bool()
	case valueobjects.DataTypeInteger:
		return int(v.Int())
	case valueobjects.DataTypeFloat:
		return v.Float()
	default:
		return v.String()
	}
}

func gqlType(am attrMeta) graphql.Output {
	base := gqlScalar(am.dataType)
	if am.multi {
		return graphql.NewList(base)
	}
	return base
}

func gqlScalar(dt valueobjects.DataType) *graphql.Scalar {
	switch dt {
	case valueobjects.DataTypeBool:
		return graphql.Boolean
	case valueobjects.DataTypeInteger:
		return graphql.Int
	case valueobjects.DataTypeFloat:
		return graphql.Float
	default:
		return graphql.String
	}
}

// ---- selection-set walking + helpers ----

type selection struct {
	name string
	args map[string]any
	sub  []selection
}

func selectionsFromInfo(info graphql.ResolveInfo) []selection {
	if len(info.FieldASTs) == 0 {
		return nil
	}
	return collectSelections(info.FieldASTs[0].SelectionSet, info.Fragments, info.VariableValues)
}

func collectSelections(set *ast.SelectionSet, fragments map[string]ast.Definition, vars map[string]any) []selection {
	if set == nil {
		return nil
	}
	var out []selection
	for _, sel := range set.Selections {
		switch s := sel.(type) {
		case *ast.Field:
			out = append(out, selection{
				name: s.Name.Value,
				args: argValues(s.Arguments, vars),
				sub:  collectSelections(s.SelectionSet, fragments, vars),
			})
		case *ast.InlineFragment:
			out = append(out, collectSelections(s.SelectionSet, fragments, vars)...)
		case *ast.FragmentSpread:
			if def, ok := fragments[s.Name.Value].(*ast.FragmentDefinition); ok {
				out = append(out, collectSelections(def.SelectionSet, fragments, vars)...)
			}
		}
	}
	return out
}

// nodeSelections digs the node-level field selections out of a connection's
// selection set: connection → edges → node → <fields>.
func nodeSelections(connSels []selection) []selection {
	for _, s := range connSels {
		if s.name != fieldEdges {
			continue
		}
		for _, e := range s.sub {
			if e.name == fieldNode {
				return e.sub
			}
		}
	}
	return nil
}

// relationshipDepth counts the deepest chain of nested relationship
// connections in a node's selection, independent of the edges/node wrappers.
func relationshipDepth(nodeSels []selection, typeInternal string, metas map[string]typeMeta) int {
	tm, ok := metas[typeInternal]
	if !ok {
		return 0
	}
	d := 0
	for _, s := range nodeSels {
		rm, isRel := tm.relByField[s.name]
		if !isRel {
			continue
		}
		child := 1 + relationshipDepth(nodeSelections(s.sub), rm.otherType, metas)
		if child > d {
			d = child
		}
	}
	return d
}

func argValues(args []*ast.Argument, vars map[string]any) map[string]any {
	if len(args) == 0 {
		return nil
	}
	out := make(map[string]any, len(args))
	for _, a := range args {
		out[a.Name.Value] = argValue(a.Value, vars)
	}
	return out
}

func argValue(v ast.Value, vars map[string]any) any {
	switch n := v.(type) {
	case *ast.IntValue:
		if i, err := strconv.Atoi(n.Value); err == nil {
			return i
		}
	case *ast.StringValue:
		return n.Value
	case *ast.BooleanValue:
		return n.Value
	case *ast.Variable:
		return vars[n.Name.Value]
	}
	return nil
}

func argString(v any) string {
	s, _ := v.(string)
	return s
}

func clampFirst(v any) int {
	n, ok := v.(int)
	if !ok || n <= 0 {
		return defaultFirst
	}
	if n > maxFirst {
		return maxFirst
	}
	return n
}

// selectionHasField reports whether a field with the given name is directly
// selected — used to compute the total only when totalCount is requested.
func selectionHasField(sels []selection, name string) bool {
	for _, s := range sels {
		if s.name == name {
			return true
		}
	}
	return false
}

// typeName renders a type's GraphQL object name (PascalCase of the internal
// name) so it is distinct from the lowercase root query fields.
func typeName(internal string) string {
	parts := strings.Split(internal, "_")
	var b strings.Builder
	for _, p := range parts {
		if p == "" {
			continue
		}
		b.WriteString(strings.ToUpper(p[:1]))
		b.WriteString(p[1:])
	}
	if b.Len() == 0 {
		return "Type"
	}
	return b.String()
}

// sanitizeName coerces a label into a valid GraphQL field name.
func sanitizeName(s string) string {
	var b strings.Builder
	for i, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r == '_':
			b.WriteRune(r)
		case r >= '0' && r <= '9' && i > 0:
			b.WriteRune(r)
		case r == ' ' || r == '-':
			b.WriteRune('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return ""
	}
	if c := out[0]; c >= '0' && c <= '9' {
		out = "_" + out
	}
	return strings.ToLower(out)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
