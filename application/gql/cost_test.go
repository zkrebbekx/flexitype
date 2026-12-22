package gql

import (
	"fmt"
	"strings"
	"testing"

	. "github.com/smartystreets/goconvey/convey"
)

func TestCheckQueryCost(t *testing.T) {
	Convey("Given a document over the field-selection budget is rejected", t, func() {
		var b strings.Builder
		b.WriteString("{")
		for i := range maxQueryFields + 10 {
			fmt.Fprintf(&b, " f%d", i)
		}
		b.WriteString(" }")
		err := checkQueryCost(b.String())
		So(err, ShouldNotBeNil)
		So(err.Error(), ShouldContainSubstring, "too complex")
	})

	Convey("Given a normal query passes", t, func() {
		So(checkQueryCost("{ product { edges { node { id name } } pageInfo { hasNextPage } } }"), ShouldBeNil)
	})

	Convey("Given a syntactically invalid query is left for graphql.Do", t, func() {
		So(checkQueryCost("{ this is not valid"), ShouldBeNil)
	})

	Convey("Given a cyclic fragment spread terminates (does not hang)", t, func() {
		q := "{ p { ...A } } fragment A on X { a ...B } fragment B on X { b ...A }"
		So(checkQueryCost(q), ShouldBeNil) // returns without hanging
	})
}
