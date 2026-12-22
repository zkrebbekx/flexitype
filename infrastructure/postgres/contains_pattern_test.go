package postgres

import (
	"testing"

	. "github.com/smartystreets/goconvey/convey"
)

func TestContainsPatternEscapesLikeMetacharacters(t *testing.T) {
	Convey("Given needles for a substring match", t, func() {
		Convey("When a needle has no LIKE metacharacters", func() {
			Convey("Then it is only wrapped in wildcards", func() {
				So(containsPattern("café"), ShouldEqual, "%café%")
			})
		})

		Convey("When a needle has a backslash, a percent sign and an underscore", func() {
			Convey("Then each is escaped once", func() {
				So(containsPattern(`a\b%c_d`), ShouldEqual, `%a\\b\%c\_d%`)
			})
		})

		Convey("When a needle is empty", func() {
			Convey("Then it matches everything", func() {
				So(containsPattern(""), ShouldEqual, "%%")
			})
		})
	})
}
