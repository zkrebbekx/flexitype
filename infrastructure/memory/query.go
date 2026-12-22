package memory

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"unicode"

	"github.com/zkrebbekx/flexitype/application/query"
	"github.com/zkrebbekx/flexitype/domain/attribute"
	domainvalue "github.com/zkrebbekx/flexitype/domain/value"
	"github.com/zkrebbekx/flexitype/domain/valueobjects"
	"github.com/zkrebbekx/flexitype/internal/xerr"
	"github.com/zkrebbekx/flexitype/pkg/db"
	"github.com/zkrebbekx/flexitype/pkg/fql"
)

// Error kinds that this file returns. Test for them with errors.Is.
var (
	errUnknownStringMatch   = errors.New("unknown string match")
	errUnsupportedBoundNode = errors.New("unsupported bound node")
	errUnsupportedOperator  = errors.New("unsupported operator")
)

// queryRepo evaluates bound FQL trees directly against the store — the
// in-process twin of the SQL compiler. Semantics mirror PostgreSQL:
// conditions are EXISTS over live values, traversals correlate through
// live relationships, matches() probes the search projection.
type queryRepo struct{ s *Store }

// evalScope identifies "the current entity" during evaluation.
type evalScope struct {
	tenant string
	entity string
	typeID string // declared type; resolved lazily inside traversals
	link   string // enclosing relationship id ("" at root)
	// query is the locale/channel selecting scoped-attribute values; base
	// (zero) matches unscoped values.
	query valueobjects.Scope
}

func (r *queryRepo) Search(_ context.Context, tenant valueobjects.TenantID, rootTypeIDs []valueobjects.TypeDefinitionID, node query.BoundNode, scope valueobjects.Scope, page db.Page) ([]domainvalue.EntitySummary, int, error) {
	wanted := make(map[string]bool, len(rootTypeIDs))
	for _, id := range rootTypeIDs {
		wanted[id.String()] = true
	}

	r.s.mu.RLock()
	defer r.s.mu.RUnlock()

	// Aggregate live values into candidate entities, as the SQL base query does.
	agg := map[string]*domainvalue.EntitySummary{}
	for _, snap := range r.s.values {
		if snap.TenantID != tenant || snap.ArchivedAt != nil || !wanted[snap.TypeDefinitionID.String()] {
			continue
		}
		key := snap.TypeDefinitionID.String() + "\x00" + snap.EntityID.String()
		e := agg[key]
		if e == nil {
			e = &domainvalue.EntitySummary{
				EntityID:         snap.EntityID,
				TypeDefinitionID: snap.TypeDefinitionID,
			}
			agg[key] = e
		}
		e.ValueCount++
		if snap.UpdatedAt.After(e.LastUpdatedAt) {
			e.LastUpdatedAt = snap.UpdatedAt
		}
	}

	var matched []domainvalue.EntitySummary
	for _, e := range agg {
		res, err := r.eval(node, evalScope{
			tenant: tenant.String(),
			entity: e.EntityID.String(),
			typeID: e.TypeDefinitionID.String(),
			query:  scope,
		})
		if err != nil {
			return nil, 0, err
		}
		// Only a definite TRUE selects the row — UNKNOWN (SQL NULL) and
		// FALSE both exclude, matching a Postgres WHERE clause.
		if res == triTrue {
			matched = append(matched, *e)
		}
	}

	// A SWEEP orders on the IMMUTABLE key, matching ListEntities and the SQL
	// implementation: last_updated_at changes on every write, so an entity
	// written mid-sweep jumps ahead of a newest-first cursor and is dropped.
	// The facet counts and a filtered CSV export are sweeps.
	if page.Stable {
		slices.SortFunc(matched, func(a, b domainvalue.EntitySummary) int {
			return cmp.Compare(a.EntityID.String(), b.EntityID.String())
		})
		pageItems, total, err := paginate(matched, page, entityIDKeyset(),
			func(e domainvalue.EntitySummary) []string { return []string{e.EntityID.String()} })
		if err != nil {
			return nil, 0, err
		}
		return pageItems, total, nil
	}

	slices.SortFunc(matched, func(a, b domainvalue.EntitySummary) int {
		return cmp.Or(b.LastUpdatedAt.Compare(a.LastUpdatedAt), cmp.Compare(a.EntityID.String(), b.EntityID.String()))
	})
	pageItems, total, err := paginate(matched, page, entityKeyset(), func(e domainvalue.EntitySummary) []string { return entityKey(e.LastUpdatedAt, e.EntityID.String()) })
	if err != nil {
		return nil, 0, err
	}
	return pageItems, total, nil
}

// tri is a three-valued truth (Kleene) logic value, mirroring SQL's
// boolean-with-NULL semantics so the in-memory evaluator agrees with the
// PostgreSQL compiler on which rows a query selects.
type tri int

const (
	triFalse tri = iota
	triTrue
	triUnknown
)

// triOf converts a two-valued result. The bool is data, not a control flag.
//
//nolint:revive // flag-parameter: Go has no branch-free bool conversion.
func triOf(b bool) tri {
	if b {
		return triTrue
	}
	return triFalse
}

// eval runs one bound node against the current scope, returning a
// three-valued result. Callers hold the store read lock.
func (r *queryRepo) eval(node query.BoundNode, s evalScope) (tri, error) {
	switch n := node.(type) {
	case *query.BoundLogical:
		return r.evalLogical(n, s)

	case *query.BoundNot:
		res, err := r.eval(n.Expr, s)
		switch res {
		case triTrue:
			return triFalse, err
		case triFalse:
			return triTrue, err
		default:
			return triUnknown, err // NOT NULL = NULL
		}

	case *query.BoundType:
		member := slices.ContainsFunc(n.TypeIDs, func(id valueobjects.TypeDefinitionID) bool {
			return id.String() == s.typeID
		})
		return triOf(member != n.Negate), nil

	case *query.BoundCompare:
		return r.evalCompare(n, s)

	case *query.BoundIn:
		for _, snap := range r.scopedValues(valueTarget{n.Attr, n.Link}, s) {
			if slices.ContainsFunc(n.Values, snap.Value.Equal) {
				return triTrue, nil
			}
		}
		return triFalse, nil

	case *query.BoundRange:
		return r.evalRange(n, s)

	case *query.BoundHas:
		return triOf(len(r.scopedValues(valueTarget{n.Attr, n.Link}, s)) > 0), nil

	case *query.BoundStringMatch:
		return r.evalStringMatch(n, s)

	case *query.BoundMatches:
		return r.evalMatches(n, s), nil

	case *query.BoundTraversal:
		return r.evalTraversal(n, s)

	default:
		return triFalse, xerr.New(errUnsupportedBoundNode, "unsupported bound node %T", node)
	}
}

// evalLogical is Kleene AND/OR: AND is false if any operand is false, else
// unknown if any is unknown, else true; OR is the dual.
func (r *queryRepo) evalLogical(n *query.BoundLogical, s evalScope) (tri, error) {
	anyUnknown := false
	for _, expr := range n.Exprs {
		res, err := r.eval(expr, s)
		if err != nil {
			return triFalse, err
		}
		if n.Op == fql.OpAnd && res == triFalse {
			return triFalse, nil
		}
		if n.Op == fql.OpOr && res == triTrue {
			return triTrue, nil
		}
		if res == triUnknown {
			anyUnknown = true
		}
	}
	if anyUnknown {
		return triUnknown, nil
	}
	return triOf(n.Op == fql.OpAnd), nil
}

// evalRange reports whether any scoped value lies within [Lo, Hi].
func (r *queryRepo) evalRange(n *query.BoundRange, s evalScope) (tri, error) {
	for _, snap := range r.scopedValues(valueTarget{n.Attr, n.Link}, s) {
		lo, err := snap.Value.Compare(n.Lo)
		if err != nil {
			return triFalse, err
		}
		hi, err := snap.Value.Compare(n.Hi)
		if err != nil {
			return triFalse, err
		}
		if lo >= 0 && hi <= 0 {
			return triTrue, nil
		}
	}
	return triFalse, nil
}

// evalStringMatch reports whether any scoped value's text matches.
func (r *queryRepo) evalStringMatch(n *query.BoundStringMatch, s evalScope) (tri, error) {
	for _, snap := range r.scopedValues(valueTarget{n.Attr, n.Link}, s) {
		ok, err := stringMatches(n.Kind, snap.Value.Text(), n.Value)
		if err != nil {
			return triFalse, err
		}
		if ok {
			return triTrue, nil
		}
	}
	return triFalse, nil
}

// stringMatches applies one string-match kind.
func stringMatches(kind fql.StringMatchKind, text, want string) (bool, error) {
	switch kind {
	case fql.MatchContains:
		return strings.Contains(text, want), nil
	case fql.MatchIContains:
		return containsFold(text, want), nil
	case fql.MatchIEquals:
		return strings.EqualFold(text, want), nil
	default:
		return false, xerr.New(errUnknownStringMatch, "unknown string match %q", kind)
	}
}

// evalMatches runs a full-text match against the entity's search document.
// A principal that reads everything searches the whole document. A
// restricted one searches ONLY the attributes it may read, plus the entity
// id, which is not an attribute and carries no value.
func (r *queryRepo) evalMatches(n *query.BoundMatches, s evalScope) tri {
	doc, ok := r.s.searchDocs[s.tenant+"\x00"+s.entity]
	if !ok {
		return triFalse
	}
	if n.Attrs == nil {
		return triOf(matchesText(doc.text, n.Query))
	}
	readable := []string{doc.entity}
	for _, name := range n.Attrs {
		readable = append(readable, doc.values[name]...)
	}
	return triOf(matchesText(strings.Join(readable, " "), n.Query))
}

func (r *queryRepo) evalCompare(n *query.BoundCompare, s evalScope) (tri, error) {
	snaps := r.scopedValues(valueTarget{n.Attr, n.Link}, s)

	switch n.Func {
	case fql.FuncMin, fql.FuncMax:
		// SQL compiles these to a scalar subquery: min/max over no rows is
		// NULL, and NULL compared to anything is NULL (UNKNOWN) — which,
		// unlike FALSE, stays excluded even under NOT.
		if len(snaps) == 0 {
			return triUnknown, nil
		}
		best, err := extremeValue(snaps, n.Func)
		if err != nil {
			return triFalse, err
		}
		ok, err := compareValues(best, n.Value, n.Op)
		return triOf(ok), err

	case fql.FuncCount:
		// count() over no rows is 0, not NULL — a definite comparison.
		ok, err := compareInts(int64(len(snaps)), n.Value.Int(), n.Op)
		return triOf(ok), err

	case fql.FuncLength:
		return anyValue(snaps, func(v valueobjects.Value) (bool, error) {
			return compareInts(int64(v.Length()), n.Value.Int(), n.Op)
		})

	default:
		return anyValue(snaps, func(v valueobjects.Value) (bool, error) {
			return compareValues(v, n.Value, n.Op)
		})
	}
}

// extremeValue returns the least (FuncMin) or greatest (FuncMax) of the
// values. snaps must not be empty.
func extremeValue(snaps []domainvalue.Snapshot, fn fql.AggFunc) (valueobjects.Value, error) {
	best := snaps[0].Value
	for i := range snaps[1:] {
		snap := &snaps[1:][i]
		order, err := snap.Value.Compare(best)
		if err != nil {
			return valueobjects.Value{}, err
		}
		if (fn == fql.FuncMin && order < 0) || (fn == fql.FuncMax && order > 0) {
			best = snap.Value
		}
	}
	return best, nil
}

// anyValue reports whether pred holds for any of the values. It stops at
// the first error.
func anyValue(snaps []domainvalue.Snapshot, pred func(valueobjects.Value) (bool, error)) (tri, error) {
	for i := range snaps {
		ok, err := pred(snaps[i].Value)
		if err != nil {
			return triFalse, err
		}
		if ok {
			return triTrue, nil
		}
	}
	return triFalse, nil
}

func (r *queryRepo) evalTraversal(n *query.BoundTraversal, s evalScope) (tri, error) {
	for _, rel := range r.s.rels {
		if rel.TenantID.String() != s.tenant || rel.ArchivedAt != nil ||
			!rel.DefinitionID.Equals(n.Def.ID) {
			continue
		}

		far, ok := farEnd(n.Direction, s.entity, rel.ParentEntityID.String(), rel.ChildEntityID.String())
		if !ok {
			continue
		}

		// A relationship can outlive its counterpart: removing an entity's
		// last value makes it invisible at the root, but the relationship
		// stays live. Skip such value-less "ghost" counterparts, mirroring
		// the Postgres entity-summary guard (issue #475). declaredType
		// returns "" exactly when the counterpart has no live values, so
		// this also removes the type-negation divergence (Postgres yielded
		// NULL for a ghost's type, memory yielded "").
		farType := r.declaredType(s.tenant, far)
		if farType == "" {
			continue
		}

		res, err := r.eval(n.Inner, evalScope{
			tenant: s.tenant,
			entity: far,
			typeID: farType,
			link:   rel.ID.String(),
			query:  s.query,
		})
		if err != nil {
			return triFalse, err
		}
		// The traversal is an EXISTS over counterparts: any counterpart
		// satisfying the inner expression makes it true, matching SQL.
		if res == triTrue {
			return triTrue, nil
		}
	}
	return triFalse, nil
}

// farEnd returns the other end of a link from entity, in the traversal's
// direction. It reports false when the link does not leave entity in that
// direction.
func farEnd(dir fql.Direction, entity, parent, child string) (string, bool) {
	switch dir {
	case fql.DirAny:
		// linked(): match either end, evaluate the opposite one.
		switch entity {
		case parent:
			return child, true
		case child:
			return parent, true
		default:
			return "", false
		}
	case fql.DirParent:
		return parent, child == entity
	default:
		return child, parent == entity
	}
}

// valueTarget is the attribute that a query node reads, and whether the node
// reads it on the linked entity instead of the current one.
type valueTarget struct {
	attr attribute.Snapshot
	link bool
}

// scopedValues returns the current scope's live values of one attribute.
// Link-scoped attributes anchor on the enclosing relationship's id.
//
// The query scope pins each dimension separately, mirroring the SQL
// compiler's valueScope. Locale narrows only a localizable attribute.
// Channel narrows only a scopable one. The write path stores an empty
// string in a dimension the attribute does not carry, so pinning that
// dimension too would exclude every value of a single-dimension attribute
// (issue #474).
// Link attributes ignore scope entirely — that keeps the pre-existing
// behavior, stated here as a deliberate choice.
func (r *queryRepo) scopedValues(t valueTarget, s evalScope) []domainvalue.Snapshot {
	attr := t.attr
	entity := s.entity
	if t.link {
		entity = s.link
	}
	attrDefID := attr.ID.String()
	var out []domainvalue.Snapshot
	for _, snap := range r.s.values {
		if snap.TenantID.String() != s.tenant || snap.EntityID.String() != entity ||
			snap.AttributeDefinitionID.String() != attrDefID || snap.ArchivedAt != nil {
			continue
		}
		if !t.link {
			if attr.Localizable && snap.Locale != s.query.Locale {
				continue
			}
			if attr.Scopable && snap.Channel != s.query.Channel {
				continue
			}
		}
		out = append(out, snap)
	}
	return out
}

// declaredType resolves an entity's declared type from any of its live
// value rows, as the SQL counterpart-type subquery does.
func (r *queryRepo) declaredType(tenant, entity string) string {
	for _, snap := range r.s.values {
		if snap.TenantID.String() == tenant && snap.EntityID.String() == entity && snap.ArchivedAt == nil {
			return snap.TypeDefinitionID.String()
		}
	}
	return ""
}

// compareValues applies a comparison operator to two typed values.
// Equality uses Value.Equal; ordering uses Value.Compare with a lexical
// fallback for textual types, matching the SQL text column behaviour.
func compareValues(a, b valueobjects.Value, op fql.CompareOp) (bool, error) {
	switch op {
	case fql.CmpEq:
		return a.Equal(b), nil
	case fql.CmpNeq:
		return !a.Equal(b), nil
	case fql.CmpGt, fql.CmpGte, fql.CmpLt, fql.CmpLte, fql.CmpIsa:
	}

	order, err := a.Compare(b)
	if err != nil {
		if !a.DataType().IsTextual() {
			return false, err
		}
		order = strings.Compare(a.Text(), b.Text())
	}
	switch op {
	case fql.CmpGt:
		return order > 0, nil
	case fql.CmpGte:
		return order >= 0, nil
	case fql.CmpLt:
		return order < 0, nil
	case fql.CmpLte:
		return order <= 0, nil
	default:
		return false, xerr.New(errUnsupportedOperator, "unsupported operator %q", op)
	}
}

func compareInts(a, b int64, op fql.CompareOp) (bool, error) {
	switch op {
	case fql.CmpEq:
		return a == b, nil
	case fql.CmpNeq:
		return a != b, nil
	case fql.CmpGt:
		return a > b, nil
	case fql.CmpGte:
		return a >= b, nil
	case fql.CmpLt:
		return a < b, nil
	case fql.CmpLte:
		return a <= b, nil
	default:
		return false, xerr.New(errUnsupportedOperator, "unsupported operator %q", op)
	}
}

// matchesText approximates plainto_tsquery('simple', q): every word of the
// query must appear as a whole word in the document text, case-insensitive.
func matchesText(docText, queryText string) bool {
	queryWords := tokenize(queryText)
	if len(queryWords) == 0 {
		return false
	}
	docWords := map[string]bool{}
	for _, w := range tokenize(docText) {
		docWords[w] = true
	}
	for _, w := range queryWords {
		if !docWords[w] {
			return false
		}
	}
	return true
}

func tokenize(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}
