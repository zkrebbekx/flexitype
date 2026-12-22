package demo_test

import (
	"context"
	"testing"

	. "github.com/smartystreets/goconvey/convey"

	"github.com/zkrebbekx/flexitype"
	apptypedef "github.com/zkrebbekx/flexitype/application/typedef"
	"github.com/zkrebbekx/flexitype/application/uow"
	"github.com/zkrebbekx/flexitype/domain/valueobjects"
	"github.com/zkrebbekx/flexitype/internal/demo"
)

func TestSeed(t *testing.T) {
	Convey("Given an empty in-memory service", t, func() {
		ctx := uow.WithTenant(context.Background(), valueobjects.DefaultTenant)
		it := flexitype.NewInMemory().Interactors(ctx)

		Convey("When the demo dataset is seeded", func() {
			err := demo.Seed(ctx, it)

			Convey("Then it succeeds and creates the three types", func() {
				So(err, ShouldBeNil)
				types, listErr := it.TypeDefinitions().List(ctx, apptypedef.ListInput{})
				So(listErr, ShouldBeNil)
				names := make([]string, 0, len(types.Items))
				for _, ty := range types.Items {
					names = append(names, ty.InternalName)
				}
				So(names, ShouldContain, "product")
				So(names, ShouldContain, "e_bike")
				So(names, ShouldContain, "supplier")
			})
		})
	})
}
