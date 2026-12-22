package gql

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	. "github.com/smartystreets/goconvey/convey"

	"github.com/zkrebbekx/flexitype/application/uow"
	domainerrors "github.com/zkrebbekx/flexitype/domain/errors"
	"github.com/zkrebbekx/flexitype/pkg/events"
)

// Errors that this file's tests inject.
var (
	errPqRelationFlexitypeAttributeValue = errors.New("pq: relation \"flexitype_attribute_value\" does not exist")
)

func TestEngineSubscriberContract(t *testing.T) {
	Convey("Given the engine acting as an internal-projection subscriber", t, func() {
		e := NewEngine()

		Convey("When it is asked to identify itself", func() {
			Convey("Then it reports a stable subscriber name", func() {
				So(e.Name(), ShouldEqual, "graphql-schema")
			})
		})

		Convey("When its event subscriptions are inspected", func() {
			types := e.EventTypes()

			Convey("Then it subscribes to every definition-changing event", func() {
				So(len(types), ShouldEqual, 12)
				So(types, ShouldContain, events.Type("flexitype.type_definition.created"))
				So(types, ShouldContain, events.Type("flexitype.attribute_definition.archived"))
			})
		})

		Convey("When a definition event arrives for a tenant", func() {
			e.mu.Lock()
			e.memo["acme"] = versionMemo{version: 7, fetchedAt: e.now()}
			e.mu.Unlock()

			err := e.Handle(context.Background(), events.Envelope{TenantID: "acme"})

			Convey("Then that tenant's version memo is dropped so it re-reads at once", func() {
				So(err, ShouldBeNil)
				e.mu.Lock()
				_, ok := e.memo["acme"]
				e.mu.Unlock()
				So(ok, ShouldBeFalse)
			})
		})

		Convey("When an event arrives with no tenant", func() {
			e.mu.Lock()
			e.memo["acme"] = versionMemo{version: 7, fetchedAt: e.now()}
			e.mu.Unlock()

			err := e.Handle(context.Background(), events.Envelope{})

			Convey("Then it is ignored and no memo is disturbed", func() {
				So(err, ShouldBeNil)
				e.mu.Lock()
				_, ok := e.memo["acme"]
				e.mu.Unlock()
				So(ok, ShouldBeTrue)
			})
		})
	})
}

func TestResultErr(t *testing.T) {
	Convey("Given an engine-level failure that must not reach resolution", t, func() {
		var observed []error
		e := NewEngine(WithErrorObserver(func(err error) { observed = append(observed, err) }))

		Convey("When an infrastructure error is turned into a GraphQL result", func() {
			res := e.fail(errPqRelationFlexitypeAttributeValue)

			Convey("Then the detail is masked, as it is on the REST surface", func() {
				So(res.Errors, ShouldHaveLength, 1)
				So(res.Errors[0].Message, ShouldEqual, "internal error")
				So(res.Errors[0].Message, ShouldNotContainSubstring, "flexitype_attribute_value")
				So(res.Data, ShouldBeNil)
			})

			Convey("Then the observer is told, so the detail is not simply lost", func() {
				// A pre-execution failure was masked WITHOUT notifying the
				// observer, though its godoc promises it reports every error
				// masked on its way out — so an operator saw "internal error"
				// with nothing naming the cause.
				So(observed, ShouldHaveLength, 1)
				So(observed[0].Error(), ShouldContainSubstring, "flexitype_attribute_value")
			})
		})

		Convey("When a domain error is turned into a GraphQL result", func() {
			res := e.fail(domainerrors.NewValidation("query exceeds the cost budget"))

			Convey("Then its client-facing message survives and nothing is reported", func() {
				So(res.Errors, ShouldHaveLength, 1)
				So(res.Errors[0].Message, ShouldEqual, "query exceeds the cost budget")
				So(observed, ShouldBeEmpty)
			})
		})
	})
}

// TestCheckQueryCostFragmentExpansion covers the expansion cases cost_test.go
// does not: a spread that multiplies selections, an inline fragment, and a
// spread naming a fragment that was never defined.
func TestCheckQueryCostFragmentExpansion(t *testing.T) {
	Convey("Given the query-cost guard", t, func() {
		Convey("When selections are amplified through a fragment spread", func() {
			var b strings.Builder
			b.WriteString("fragment F on Product {")
			for i := range 60 {
				b.WriteString(" f")
				b.WriteString(strconv.Itoa(i))
				b.WriteString(": id")
			}
			b.WriteString(" }\n{")
			// Spreading the fragment many times multiplies the counted selections.
			for i := range 60 {
				b.WriteString(" p")
				b.WriteString(strconv.Itoa(i))
				b.WriteString(": products { ...F }")
			}
			b.WriteString(" }")

			Convey("Then the expanded selection count is what gets rejected", func() {
				So(checkQueryCost(b.String()), ShouldNotBeNil)
			})
		})

		Convey("When an inline fragment nests selections", func() {
			q := "{ node { ... on Product { id name } } }"

			Convey("Then its selections are counted without error for a small document", func() {
				So(checkQueryCost(q), ShouldBeNil)
			})
		})

		Convey("When a spread names a fragment that does not exist", func() {
			Convey("Then the guard tolerates it and defers to graphql.Do", func() {
				So(checkQueryCost("{ products { ...Missing } }"), ShouldBeNil)
			})
		})
	})
}

func TestAccessSignature(t *testing.T) {
	Convey("Given callers with different permission sets", t, func() {
		Convey("When the caller is an admin", func() {
			Convey("Then every admin shares one schema-cache key", func() {
				So(accessSignature(uow.Access{Admin: true}),
					ShouldEqual, accessSignature(uow.Access{Admin: true}))
				// An admin bypasses the field ACL, so its own map is moot.
				So(accessSignature(uow.Access{Admin: true, Attr: map[string]uow.Perm{"a": "read"}}),
					ShouldEqual, accessSignature(uow.Access{Admin: true}))
			})
		})

		Convey("When the caller restricts specific attributes", func() {
			sig := accessSignature(uow.Access{Attr: map[string]uow.Perm{
				"price": "none", "name": "read",
			}})

			Convey("Then the signature is deterministic regardless of map order", func() {
				// Same set, built in the other order, must key identically or
				// the cache would fragment per request.
				again := accessSignature(uow.Access{Attr: map[string]uow.Perm{
					"name": "read", "price": "none",
				}})
				So(again, ShouldEqual, sig)
			})

			Convey("Then the key is a fixed-width hash rather than the map", func() {
				So(len(sig), ShouldEqual, 64)
				So(sig, ShouldNotContainSubstring, "price")
			})
		})

		Convey("When two callers have different permission sets", func() {
			a := accessSignature(uow.Access{Attr: map[string]uow.Perm{"price": "none"}})
			b := accessSignature(uow.Access{Attr: map[string]uow.Perm{"price": "read"}})

			Convey("Then they key to different schemas so introspection stays scoped", func() {
				So(a, ShouldNotEqual, b)
			})
		})

		// An empty Attr map used to sign as "open" whatever Default was, so
		// uow.DenyAll() collided with an unrestricted principal: whichever
		// arrived first warmed the cache for both. A deny-all caller was
		// served the unrestricted schema, disclosing every restricted
		// attribute name — or an unrestricted caller was served an empty one
		// and every query failed.
		Convey("When a deny-all caller meets an unrestricted one", func() {
			denyAll := accessSignature(uow.DenyAll())
			open := accessSignature(uow.Access{})

			Convey("Then they never share a schema", func() {
				So(denyAll, ShouldNotEqual, open)
			})
		})

		Convey("When an allow-list and a deny-list name the same attributes", func() {
			denyList := accessSignature(uow.Access{Attr: map[string]uow.Perm{"name": "read"}})
			allowList := accessSignature(uow.Access{
				Default: uow.PermNone, Attr: map[string]uow.Perm{"name": "read"},
			})

			Convey("Then the default is part of the key", func() {
				So(denyList, ShouldNotEqual, allowList)
			})
		})
	})
}
