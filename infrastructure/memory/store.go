// Package memory implements every flexitype repository port in process
// memory: no database, no migrations. It powers the browser playground and
// gives embedding consumers a zero-dependency test double with the same
// semantics as the PostgreSQL implementation (soft archiving, hierarchies,
// pagination, FQL). Writes apply to the shared maps immediately, but the
// memory transactor honours the commit-hook contract (activity, events) AND
// keeps a per-transaction undo journal, so a rollback reverses exactly the keys
// that transaction wrote — leaving a concurrently interleaved transaction's
// committed writes intact, matching PostgreSQL atomicity.
package memory

import (
	"cmp"
	"context"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/zkrebbekx/flexitype/application"
	"github.com/zkrebbekx/flexitype/application/activity"
	"github.com/zkrebbekx/flexitype/application/uow"
	domainattribute "github.com/zkrebbekx/flexitype/domain/attribute"
	domaindependency "github.com/zkrebbekx/flexitype/domain/dependency"
	domainrelationship "github.com/zkrebbekx/flexitype/domain/relationship"
	domaintypedef "github.com/zkrebbekx/flexitype/domain/typedef"
	domainvalue "github.com/zkrebbekx/flexitype/domain/value"
	"github.com/zkrebbekx/flexitype/pkg/db"
)

// Store is the shared in-memory state every repository views.
type Store struct {
	mu sync.RWMutex

	typeDefs   map[string]domaintypedef.Snapshot
	attrs      map[string]domainattribute.Snapshot
	values     map[string]domainvalue.Snapshot
	deps       map[string]domaindependency.Snapshot
	relDefs    map[string]domainrelationship.DefinitionSnapshot
	rels       map[string]domainrelationship.Snapshot
	activities []activity.Entry
	searchDocs map[string]searchDoc // key: tenant + "\x00" + entity
	// schemaVersions is the per-tenant schema version, bumped on any definition
	// (type/attribute/relationship) write, mirroring the Postgres trigger of
	// migration 000020 (issue #192). It backs the GraphQL engine's schema-cache
	// staleness check. Memory mode is single-process, so it only has to move on
	// a definition change. It is deliberately NOT journalled: a rolled-back
	// definition write leaving the counter advanced only causes a harmless
	// schema rebuild, never a stale schema.
	schemaVersions map[string]uint64

	// mediaKeyMu guards mediaKeyHeld, the set of media object keys currently
	// locked by an open transaction (LockMediaKey). It mirrors the advisory
	// lock the PostgreSQL backend takes: adoption and blob GC of one object
	// key serialize on it, and the owning transaction releases it at commit
	// or rollback — before the post-commit hooks run, so a GC hook of the
	// same transaction can take the lock (matching pg_advisory_xact_lock,
	// which releases at COMMIT).
	mediaKeyMu   sync.Mutex
	mediaKeyHeld map[string]struct{}
}

type searchDoc struct {
	tenant string
	typeID string
	entity string
	values map[string][]string
	text   string
}

// NewStore creates an empty in-memory store.
func NewStore() *Store {
	return &Store{
		typeDefs:       map[string]domaintypedef.Snapshot{},
		attrs:          map[string]domainattribute.Snapshot{},
		values:         map[string]domainvalue.Snapshot{},
		deps:           map[string]domaindependency.Snapshot{},
		relDefs:        map[string]domainrelationship.DefinitionSnapshot{},
		rels:           map[string]domainrelationship.Snapshot{},
		searchDocs:     map[string]searchDoc{},
		schemaVersions: map[string]uint64{},
		mediaKeyHeld:   map[string]struct{}{},
	}
}

// schemaVersionReader serves the persisted per-tenant schema version so the
// GraphQL engine's cross-replica cache check works identically over the memory
// backend (issue #192).
type schemaVersionReader struct{ s *Store }

func (r *schemaVersionReader) SchemaVersion(ctx context.Context) (uint64, error) {
	tenant := uow.TenantFromContext(ctx)
	r.s.mu.RLock()
	defer r.s.mu.RUnlock()
	return r.s.schemaVersions[tenant.String()], nil
}

// Repositories returns the full repository set over this store, including
// the in-process FQL executor.
func (s *Store) Repositories() application.Repositories {
	// One value repository serves both the aggregate write port (Values) and
	// the read-model port (ValueReader): the same struct implements both.
	values := &valueRepo{s: s}
	return application.Repositories{
		TypeDefinitions:         &typeDefRepo{s: s},
		Attributes:              &attrRepo{s: s},
		Values:                  values,
		ValueReader:             values,
		Dependencies:            &depRepo{s: s},
		RelationshipDefinitions: &relDefRepo{s: s},
		Relationships:           &relRepo{s: s},
		Query:                   &queryRepo{s},
		SchemaVersions:          &schemaVersionReader{s},
	}
}

// ActivityLog returns the in-memory audit log.
func (s *Store) ActivityLog() activity.Log { return &activityLog{s} }

// Transactor returns a transactor honouring the pre/post/rollback hook
// contract. On rollback it replays the transaction's undo journal — restoring
// exactly the keys that transaction wrote — so a unit of work that writes then
// fails leaves no partial data (matching PostgreSQL's atomicity) WITHOUT
// disturbing the writes any other in-flight transaction has committed.
func (s *Store) Transactor() db.Transactor { return &transactor{store: s} }

// tryLockMediaKey claims one media-key lock when it is free.
func (s *Store) tryLockMediaKey(key string) bool {
	s.mediaKeyMu.Lock()
	defer s.mediaKeyMu.Unlock()
	if _, held := s.mediaKeyHeld[key]; held {
		return false
	}
	s.mediaKeyHeld[key] = struct{}{}
	return true
}

// lockMediaKey blocks until the media-key lock for key is claimed or ctx
// ends. Polling instead of parking keeps the wait cancellable: the PostgreSQL
// backend resolves a cross-transaction deadlock with the server's deadlock
// detector, and here the context deadline plays that role — a waiter never
// hangs past its context.
func (s *Store) lockMediaKey(ctx context.Context, key string) error {
	for {
		if s.tryLockMediaKey(key) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}

// releaseMediaKeys frees the media-key locks a finished transaction holds.
func (s *Store) releaseMediaKeys(j *undoJournal) {
	if j == nil || len(j.heldMediaKeys) == 0 {
		return
	}
	s.mediaKeyMu.Lock()
	defer s.mediaKeyMu.Unlock()
	for _, key := range j.heldMediaKeys {
		delete(s.mediaKeyHeld, key)
	}
	j.heldMediaKeys = nil
}

// bumpSchemaVersion advances a tenant's schema version. The definition-repo
// Save methods that call it already hold s.mu, so it takes no lock of its own.
func (s *Store) bumpSchemaVersion(tenant string) {
	s.schemaVersions[tenant]++
}

// The collection tags below name the map a journalled key belongs to, so the
// same id in two different collections gets two independent undo entries.
const (
	collTypeDefs   = "type_definitions"
	collAttrs      = "attributes"
	collValues     = "values"
	collDeps       = "dependencies"
	collRelDefs    = "relationship_definitions"
	collRels       = "relationships"
	collActivities = "activities"
)

// journalKey identifies one journalled store entry: its collection and its id.
type journalKey struct {
	coll string
	id   string
}

// undoJournal records how to reverse a single transaction's writes. On the
// FIRST mutation of a given key within the transaction it captures that key's
// prior value (or its absence); Rollback replays the entries to restore exactly
// those keys and Commit simply discards the journal.
//
// It replaces the old whole-store snapshot, which broke isolation — a rollback
// restored the ENTIRE store, silently erasing writes another interleaved
// transaction had already committed — and cost O(dataset) per write
// transaction. The journal touches only the keys a transaction actually wrote,
// so interleaved transactions no longer clobber one another and a write
// transaction is O(touched keys).
type undoJournal struct {
	seen  map[journalKey]struct{} // keys already captured (first-write-wins)
	undos []func()                // restore closures, replayed in reverse
	// heldMediaKeys lists the media object keys this transaction locked via
	// LockMediaKey. The transactor releases them at commit or rollback,
	// mirroring pg_advisory_xact_lock. A transaction is single-goroutine (like
	// the journal itself), so the slice needs no lock of its own.
	heldMediaKeys []string
}

// holdsMediaKey reports whether this transaction already locked key, making
// LockMediaKey re-entrant inside one transaction (as pg_advisory_xact_lock is).
func (j *undoJournal) holdsMediaKey(key string) bool {
	return slices.Contains(j.heldMediaKeys, key)
}

func newUndoJournal() *undoJournal {
	return &undoJournal{seen: map[journalKey]struct{}{}}
}

// captureMap records, once per transaction, the prior state of key id in map m
// before the caller overwrites or deletes it, so a rollback can put it back
// (its prior value, or a delete when it did not exist). The caller holds s.mu.
// A nil journal — a write made outside any transaction — is a no-op, since
// there is nothing to roll back to. The map header is captured, never
// reassigned, so restoring mutates the live store map in place.
func captureMap[V any](j *undoJournal, coll string, m map[string]V, id string) {
	if j == nil {
		return
	}
	k := journalKey{coll: coll, id: id}
	if _, done := j.seen[k]; done {
		return
	}
	j.seen[k] = struct{}{}
	prior, existed := m[id]
	j.undos = append(j.undos, func() {
		if existed {
			m[id] = prior
		} else {
			delete(m, id)
		}
	})
}

// captureActivities records the activity log's slice header at the first append
// in the transaction so a rollback truncates the appended entries back off. The
// log is append-only, so restoring the pre-append header is enough.
func captureActivities(j *undoJournal, s *Store) {
	if j == nil {
		return
	}
	k := journalKey{coll: collActivities}
	if _, done := j.seen[k]; done {
		return
	}
	j.seen[k] = struct{}{}
	prior := s.activities
	j.undos = append(j.undos, func() { s.activities = prior })
}

// rollback replays the journal under the store lock, restoring every captured
// key to its pre-transaction state (newest entry first).
func (s *Store) rollback(j *undoJournal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, v := range slices.Backward(j.undos) {
		v()
	}
}

// paginate returns the keyset page of a result set already sorted in the
// list's order: the items strictly after the cursor, over-fetched by one so
// the caller can detect a next page. cols is the ORDER BY spec the list pages
// on, and keyOf extracts an item's values for those columns. The cursor is
// compared by decoded key VALUE (not exact row identity), so a page stays
// correct even when the cursor row was updated or deleted between requests —
// matching the Postgres row-tuple predicate. The total is always returned; the
// application layer drops it unless requested.
//
// db.ValidateKeyset checks the cursor against cols, and paginate returns its
// error. The two backends therefore reject the same cursors: this one used to
// page from the top when the cursor decoded to the wrong number of values,
// while PostgreSQL failed on the cast, so the parity suites saw two different
// answers for one bad cursor.
func paginate[T any](items []T, page db.Page, cols []db.KeysetColumn, keyOf func(T) []string) (pageItems []T, total int, err error) {
	total = len(items)
	start := 0
	if page.Cursor != "" {
		cur, err := db.ValidateKeyset(cols, page.Cursor)
		if err != nil {
			return nil, 0, err
		}
		desc := make([]bool, len(cols))
		for i, c := range cols {
			desc[i] = c.Desc
		}
		// items are sorted in list order, so keyAfter is monotonic: find
		// the first item strictly after the cursor key.
		start = sort.Search(total, func(i int) bool {
			return keyAfter(keyOf(items[i]), cur, desc)
		})
	}
	if start >= total {
		return nil, total, nil
	}
	end := start + page.Limit + 1 // over-fetch by one (keyset sentinel)
	if page.Limit <= 0 || end > total {
		end = total
	}
	return items[start:end], total, nil
}

// keyAfter reports whether row key a sorts strictly after cursor key b in the
// list's order (desc[i] flags a descending column), mirroring the SQL
// row-tuple comparison the Postgres backend uses. Timestamps are compared as
// their RFC3339Nano (UTC) strings, which order chronologically.
func keyAfter(a, b []string, desc []bool) bool {
	for i := range a {
		if i >= len(b) || a[i] == b[i] {
			continue
		}
		if i < len(desc) && desc[i] {
			return a[i] < b[i]
		}
		return a[i] > b[i]
	}
	return false // equal (or a is a prefix of b) → not strictly after
}

// The keyset specs below mirror the PostgreSQL backend's ORDER BY specs, so
// both backends validate a cursor against the same column count and the same
// value types. The Expr names are documentation only — this backend compares
// the decoded values in Go — but the Cast fields drive db.ValidateKeyset and
// must stay equal to the SQL casts.

// idKeyset is the single-column ascending keyset of every id-ordered list.
func idKeyset() []db.KeysetColumn { return []db.KeysetColumn{{Expr: "id"}} }

// entityKeyset orders entity lists newest-first, with the entity id as the
// ascending tiebreaker.
func entityKeyset() []db.KeysetColumn {
	return []db.KeysetColumn{
		{Expr: "last_updated_at", Desc: true, Cast: "::timestamptz"},
		{Expr: "entity_id"},
	}
}

// entityIDKeyset orders a stable full sweep on the immutable entity id.
func entityIDKeyset() []db.KeysetColumn { return []db.KeysetColumn{{Expr: "entity_id"}} }

// activityKeyset orders the activity log newest-first, with the id as the
// descending tiebreaker.
func activityKeyset() []db.KeysetColumn {
	return []db.KeysetColumn{
		{Expr: "occurred_at", Desc: true, Cast: "::timestamptz"},
		{Expr: "id", Desc: true},
	}
}

// idKey is the keyset key for an id-ordered (ascending) list.
func idKey(id string) []string { return []string{id} }

// entityKey is the composite keyset key for entity lists ordered by
// last-updated (descending) with the entity id as the ascending tiebreaker.
func entityKey(lastUpdated time.Time, entityID string) []string {
	return []string{db.KeysetTime(lastUpdated), entityID}
}

// entryKey is the composite keyset key for the activity log, ordered by
// occurred-at then id (both descending — newest first).
func entryKey(e activity.Entry) []string {
	return []string{db.KeysetTime(e.OccurredAt), e.ID.String()}
}

// sortByID orders snapshots by an id-extracting function for stable pages.
func sortByID[T any](items []T, id func(T) string) {
	slices.SortFunc(items, func(a, b T) int {
		return cmp.Compare(id(a), id(b))
	})
}

// matchNames reports whether name is in the filter list (empty = all).
func matchNames(names []string, name string) bool {
	if len(names) == 0 {
		return true
	}
	return slices.Contains(names, name)
}

// containsFold is a case-insensitive substring test.
func containsFold(haystack, needle string) bool {
	return strings.Contains(strings.ToLower(haystack), strings.ToLower(needle))
}
