// Package demo seeds a small, feature-covering dataset: a type hierarchy
// (product → e-bike), attributes with constraints, entity values, a
// relationship with link attributes and a dependency — enough to explore
// every console screen and FQL construct. Used by the browser playground.
package demo

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/zkrebbekx/flexitype/application"
	appattribute "github.com/zkrebbekx/flexitype/application/attribute"
	apprelationship "github.com/zkrebbekx/flexitype/application/relationship"
	apptypedef "github.com/zkrebbekx/flexitype/application/typedef"
	appvalue "github.com/zkrebbekx/flexitype/application/value"
)

// The names of the demo suppliers.
const (
	supplierAcme    = "acme-cycles"
	supplierPacific = "pacific-parts"
)

// Seed loads the demo dataset through the regular usecases, so activity
// log, events and the search index all populate exactly as they would in
// production.
func Seed(ctx context.Context, i *application.Interactors) error {
	var d demoSchema
	if err := d.seedProducts(ctx, i); err != nil {
		return err
	}
	if err := d.seedSuppliers(ctx, i); err != nil {
		return err
	}
	if err := d.seedValues(ctx, i); err != nil {
		return err
	}
	return d.seedLinks(ctx, i)
}

// demoSchema holds the ids of the demo types, attributes and relationship
// definition.
type demoSchema struct {
	product, ebike, supplier             string
	name, price, category, motor, region string
	suppliedBy                           string
}

// seedProducts creates the product and e-bike types and their attributes.
func (d *demoSchema) seedProducts(ctx context.Context, i *application.Interactors) error {
	product, err := i.TypeDefinitions().Create(ctx, apptypedef.CreateInput{
		InternalName: "product",
		DisplayName:  "Product",
		Description:  "Anything the shop sells.",
	})
	if err != nil {
		return fmt.Errorf("seed product type: %w", err)
	}
	d.product = product.ID.String()
	attrs := []struct {
		dst *string
		in  appattribute.CreateInput
	}{
		{&d.name, appattribute.CreateInput{InternalName: "name", DisplayName: "Name", DataType: "string", Required: true}},
		{&d.price, appattribute.CreateInput{InternalName: "price", DisplayName: "Price", DataType: "decimal"}},
		{&d.category, appattribute.CreateInput{
			InternalName: "category",
			DisplayName:  "Category",
			DataType:     "enum",
			Constraints: json.RawMessage(`[{"kind":"one_of","values":[
			{"type":"enum","value":"city"},{"type":"enum","value":"road"},
			{"type":"enum","value":"mountain"},{"type":"enum","value":"cargo"}]}]`),
		}},
	}
	for k := range attrs {
		a := &attrs[k]
		if *a.dst, err = createAttribute(ctx, i, d.product, a.in); err != nil {
			return err
		}
	}

	ebike, err := i.TypeDefinitions().Create(ctx, apptypedef.CreateInput{
		InternalName: "e_bike",
		DisplayName:  "E-Bike",
		Description:  "Electrified product line; inherits every product attribute.",
		ExtendsID:    d.product,
	})
	if err != nil {
		return fmt.Errorf("seed e_bike type: %w", err)
	}
	d.ebike = ebike.ID.String()
	d.motor, err = createAttribute(ctx, i, d.ebike, appattribute.CreateInput{
		InternalName: "motor_power_w",
		DisplayName:  "Motor power (W)",
		DataType:     "integer",
	})
	return err
}

// seedSuppliers creates the supplier type, its attribute and the
// supplied_by relationship definition.
func (d *demoSchema) seedSuppliers(ctx context.Context, i *application.Interactors) error {
	supplier, err := i.TypeDefinitions().Create(ctx, apptypedef.CreateInput{
		InternalName: "supplier",
		DisplayName:  "Supplier",
	})
	if err != nil {
		return fmt.Errorf("seed supplier type: %w", err)
	}
	d.supplier = supplier.ID.String()
	d.region, err = createAttribute(ctx, i, d.supplier, appattribute.CreateInput{
		InternalName: "region",
		DisplayName:  "Region",
		DataType:     "string",
	})
	if err != nil {
		return err
	}
	suppliedBy, err := i.Relationships().CreateDefinition(ctx, apprelationship.CreateDefinitionInput{
		InternalName: "supplied_by",
		DisplayName:  "Supplied by",
		Description:  "Which supplier delivers a product.",
		ParentTypeID: d.product,
		ChildTypeID:  d.supplier,
	})
	if err != nil {
		return fmt.Errorf("seed supplied_by definition: %w", err)
	}
	d.suppliedBy = suppliedBy.ID.String()
	return nil
}

// createAttribute creates one attribute on a type and returns its id.
func createAttribute(ctx context.Context, i *application.Interactors, typeID string, in appattribute.CreateInput) (string, error) {
	in.TypeDefinitionID = typeID
	a, err := i.Attributes().Create(ctx, in)
	if err != nil {
		return "", fmt.Errorf("seed %s attribute: %w", in.InternalName, err)
	}
	return a.ID.String(), nil
}

// seedValues writes the demo products and suppliers.
func (d *demoSchema) seedValues(ctx context.Context, i *application.Interactors) error {
	type row struct {
		entity, typeID string
		attrs          map[string]any
	}
	rows := []row{
		{"sku-city-01", d.product, map[string]any{
			d.name: "City Cruiser", d.price: "799.00", d.category: "city",
		}},
		{"sku-road-01", d.product, map[string]any{
			d.name: "Road Racer", d.price: "1499.00", d.category: "road",
		}},
		{"sku-ebike-01", d.ebike, map[string]any{
			d.name: "Trail Blazer E", d.price: "3299.00",
			d.category: "mountain", d.motor: 750,
		}},
		{"sku-ebike-02", d.ebike, map[string]any{
			d.name: "Cargo Hauler E", d.price: "4599.00",
			d.category: "cargo", d.motor: 500,
		}},
		{supplierAcme, d.supplier, map[string]any{d.region: "EU"}},
		{supplierPacific, d.supplier, map[string]any{d.region: "APAC"}},
	}
	for _, r := range rows {
		for attrID, v := range r.attrs {
			if err := setValue(ctx, i, attrID, r.entity, r.typeID, v); err != nil {
				return fmt.Errorf("seed value for %s: %w", r.entity, err)
			}
		}
	}
	return nil
}

// setValue writes one demo value.
func setValue(ctx context.Context, i *application.Interactors, attrID, entityID, typeID string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = i.Values().Set(ctx, appvalue.SetInput{
		AttributeDefinitionID: attrID,
		EntityID:              entityID,
		TypeDefinitionID:      typeID,
		Value:                 raw,
	})
	return err
}

// seedLinks links each demo product to its supplier.
func (d *demoSchema) seedLinks(ctx context.Context, i *application.Interactors) error {
	links := [][2]string{
		{"sku-city-01", supplierAcme},
		{"sku-road-01", supplierAcme},
		{"sku-ebike-01", supplierPacific},
		{"sku-ebike-02", supplierPacific},
	}
	for _, l := range links {
		_, err := i.Relationships().Link(ctx, apprelationship.LinkInput{
			DefinitionID: d.suppliedBy,
			ParentEntity: l[0],
			ChildEntity:  l[1],
		})
		if err != nil {
			return fmt.Errorf("seed link %s→%s: %w", l[0], l[1], err)
		}
	}
	return nil
}
