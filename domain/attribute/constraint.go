package attribute

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"

	domainerrors "github.com/zkrebbekx/flexitype/domain/errors"
	"github.com/zkrebbekx/flexitype/domain/valueobjects"
	"github.com/zkrebbekx/flexitype/internal/xerr"
)

// Error kinds that this file returns. Test for them with errors.Is.
var (
	errUnknownConstraintKind = errors.New("unknown constraint kind")
)

// Errors that this file returns. Test for them with errors.Is.
var (
	errMinLengthMissingN = errors.New("min_length missing n")
	errMaxLengthMissingN = errors.New("max_length missing n")
)

// ConstraintKind discriminates constraint types on the wire and in storage.
type ConstraintKind string

// The supported constraint kinds.
const (
	KindMinLength ConstraintKind = "min_length"
	KindMaxLength ConstraintKind = "max_length"
	KindMinValue  ConstraintKind = "min_value"
	KindMaxValue  ConstraintKind = "max_value"
	KindPattern   ConstraintKind = "pattern"
	KindOneOf     ConstraintKind = "one_of"
	KindMedia     ConstraintKind = "media"
)

// Constraint is a validation rule applied to attribute values. Each kind
// validates its own shape against the attribute's data type once at
// definition time, then checks values at write time.
type Constraint interface {
	// Kind identifies the constraint for storage and APIs.
	Kind() ConstraintKind

	// Validate checks the constraint is well-formed and applicable to the
	// attribute's data type.
	Validate(dt valueobjects.DataType) error

	// Check validates a value against the constraint.
	Check(v valueobjects.Value) error
}

// MinLength requires textual values of at least N runes.
type MinLength struct {
	N int `json:"n"`
}

// Kind implements Constraint.
func (c MinLength) Kind() ConstraintKind { return KindMinLength }

// Validate implements Constraint.
func (c MinLength) Validate(dt valueobjects.DataType) error {
	if !dt.IsTextual() {
		return domainerrors.NewValidation("min_length requires a textual data type", "data_type", dt.String())
	}
	if c.N < 0 {
		return domainerrors.NewValidation("min_length must not be negative", "n", c.N)
	}
	return nil
}

// Check implements Constraint.
func (c MinLength) Check(v valueobjects.Value) error {
	if v.Length() < c.N {
		return domainerrors.NewValidation(
			fmt.Sprintf("value must be at least %d characters", c.N),
			"constraint", string(KindMinLength), "length", v.Length(),
		)
	}
	return nil
}

// MaxLength limits textual values to at most N runes.
type MaxLength struct {
	N int `json:"n"`
}

// Kind implements Constraint.
func (c MaxLength) Kind() ConstraintKind { return KindMaxLength }

// Validate implements Constraint.
func (c MaxLength) Validate(dt valueobjects.DataType) error {
	if !dt.IsTextual() {
		return domainerrors.NewValidation("max_length requires a textual data type", "data_type", dt.String())
	}
	if c.N <= 0 {
		return domainerrors.NewValidation("max_length must be positive", "n", c.N)
	}
	return nil
}

// Check implements Constraint.
func (c MaxLength) Check(v valueobjects.Value) error {
	if v.Length() > c.N {
		return domainerrors.NewValidation(
			fmt.Sprintf("value must be at most %d characters", c.N),
			"constraint", string(KindMaxLength), "length", v.Length(),
		)
	}
	return nil
}

// MinValue bounds ordered values from below (inclusive).
type MinValue struct {
	Min valueobjects.Value `json:"min"`
}

// Kind implements Constraint.
func (c MinValue) Kind() ConstraintKind { return KindMinValue }

// Validate implements Constraint.
func (c MinValue) Validate(dt valueobjects.DataType) error {
	if !dt.IsOrdered() {
		return domainerrors.NewValidation("min_value requires an ordered data type", "data_type", dt.String())
	}
	if c.Min.DataType() != dt {
		return domainerrors.NewValidation("min_value operand type must match the attribute type",
			"operand_type", c.Min.DataType().String(), "data_type", dt.String())
	}
	return nil
}

// Check implements Constraint.
func (c MinValue) Check(v valueobjects.Value) error {
	cmp, err := v.Compare(c.Min)
	if err != nil {
		return domainerrors.NewValidation(err.Error())
	}
	if cmp < 0 {
		return domainerrors.NewValidation(
			"value must be at least "+c.Min.String(),
			"constraint", string(KindMinValue),
		)
	}
	return nil
}

// MaxValue bounds ordered values from above (inclusive).
type MaxValue struct {
	Max valueobjects.Value `json:"max"`
}

// Kind implements Constraint.
func (c MaxValue) Kind() ConstraintKind { return KindMaxValue }

// Validate implements Constraint.
func (c MaxValue) Validate(dt valueobjects.DataType) error {
	if !dt.IsOrdered() {
		return domainerrors.NewValidation("max_value requires an ordered data type", "data_type", dt.String())
	}
	if c.Max.DataType() != dt {
		return domainerrors.NewValidation("max_value operand type must match the attribute type",
			"operand_type", c.Max.DataType().String(), "data_type", dt.String())
	}
	return nil
}

// Check implements Constraint.
func (c MaxValue) Check(v valueobjects.Value) error {
	cmp, err := v.Compare(c.Max)
	if err != nil {
		return domainerrors.NewValidation(err.Error())
	}
	if cmp > 0 {
		return domainerrors.NewValidation(
			"value must be at most "+c.Max.String(),
			"constraint", string(KindMaxValue),
		)
	}
	return nil
}

// Pattern requires textual values to match an anchored RE2 expression: the
// expression must match the WHOLE value, not a substring of it.
//
// Anchoring is applied at compile time by wrapping the author's expression in
// \A(?:...)\z, so an expression that already anchors itself is unaffected and
// an alternation cannot bind to only part of the value.
//
// The doc promised anchoring and the check used unanchored MatchString, which
// reports whether the string CONTAINS a match. An administrator declaring
// [A-Z]{2}[0-9]{6} on an identifier therefore accepted "junk XX123456 junk"
// and any pasted text containing such a substring, so malformed identifiers
// entered data that routing, integrations and compliance reports depend on.
type Pattern struct {
	Expr string `json:"expr"`
	// Substring opts out of anchoring, so the expression matches anywhere in
	// the value. It exists for expressions written under the old behaviour —
	// a prefix rule such as `^SKU-` means "starts with" only if the match may
	// end early — so those authors are not stranded by the anchored default.
	//
	// It is `substring` rather than `anchored` deliberately: the zero value of
	// a bool is false, so a constraint that says nothing gets the safe,
	// documented semantics.
	Substring bool `json:"substring,omitempty"`

	compiled *regexp.Regexp
}

// Kind implements Constraint.
func (c Pattern) Kind() ConstraintKind { return KindPattern }

// Validate implements Constraint.
func (c Pattern) Validate(dt valueobjects.DataType) error {
	if !dt.IsTextual() {
		return domainerrors.NewValidation("pattern requires a textual data type", "data_type", dt.String())
	}
	if _, err := regexp.Compile(c.pattern()); err != nil {
		return domainerrors.NewValidation("invalid pattern", "expr", c.Expr, "error", err.Error())
	}
	return nil
}

// Check implements Constraint.
func (c Pattern) Check(v valueobjects.Value) error {
	re := c.compiled
	if re == nil {
		var err error
		re, err = regexp.Compile(c.pattern())
		if err != nil {
			return domainerrors.NewValidation("invalid pattern", "expr", c.Expr)
		}
	}
	if !re.MatchString(v.Text()) {
		return domainerrors.NewValidation(
			"value does not match pattern "+c.Expr,
			"constraint", string(KindPattern),
		)
	}
	return nil
}

// pattern returns the expression to compile: anchored unless the author asked
// for substring matching. The non-capturing group keeps a top-level
// alternation from binding to only one end — `a|b` becomes \A(?:a|b)\z, not
// \Aa|b\z.
func (c Pattern) pattern() string {
	if c.Substring {
		return c.Expr
	}
	return `\A(?:` + c.Expr + `)\z`
}

// OneOf restricts values to an allowed set. Mandatory for enum attributes.
type OneOf struct {
	Values []valueobjects.Value `json:"values"`
}

// Kind implements Constraint.
func (c OneOf) Kind() ConstraintKind { return KindOneOf }

// Validate implements Constraint.
func (c OneOf) Validate(dt valueobjects.DataType) error {
	if len(c.Values) == 0 {
		return domainerrors.NewValidation("one_of requires at least one allowed value")
	}
	for _, v := range c.Values {
		if v.DataType() != dt {
			return domainerrors.NewValidation("one_of member type must match the attribute type",
				"member_type", v.DataType().String(), "data_type", dt.String())
		}
	}
	return nil
}

// Check implements Constraint.
func (c OneOf) Check(v valueobjects.Value) error {
	if slices.ContainsFunc(c.Values, v.Equal) {
		return nil
	}
	return domainerrors.NewValidation("value is not in the allowed set",
		"constraint", string(KindOneOf), "value", v.String())
}

// MediaConstraint bounds a media attribute's uploads by MIME type and size.
type MediaConstraint struct {
	// AllowedMIME is the set of accepted MIME types; empty accepts any.
	AllowedMIME []string `json:"mime,omitempty"`
	// MaxSize is the maximum size in bytes; 0 is unbounded.
	MaxSize int64 `json:"max_size,omitempty"`
}

// Kind implements Constraint.
func (c MediaConstraint) Kind() ConstraintKind { return KindMedia }

// Validate implements Constraint.
func (c MediaConstraint) Validate(dt valueobjects.DataType) error {
	if dt != valueobjects.DataTypeMedia {
		return domainerrors.NewValidation("media constraint requires a media attribute", "data_type", dt.String())
	}
	if c.MaxSize < 0 {
		return domainerrors.NewValidation("media max_size must be non-negative")
	}
	return nil
}

// Check implements Constraint.
func (c MediaConstraint) Check(v valueobjects.Value) error {
	m := v.Media()
	if len(c.AllowedMIME) > 0 {
		ok := slices.Contains(c.AllowedMIME, m.MIME)
		if !ok {
			return domainerrors.NewValidation("media type is not allowed",
				"constraint", string(KindMedia), "mime", m.MIME)
		}
	}
	if c.MaxSize > 0 && m.Size > c.MaxSize {
		return domainerrors.NewValidation("media exceeds the maximum size",
			"constraint", string(KindMedia), "size", m.Size, "max_size", c.MaxSize)
	}
	return nil
}

// Constraints is an ordered set of constraints with self-describing JSON
// encoding for JSONB storage and the API.
type Constraints []Constraint

type constraintJSON struct {
	Kind      ConstraintKind    `json:"kind"`
	N         *int              `json:"n,omitempty"`
	Value     json.RawMessage   `json:"value,omitempty"`
	Expr      string            `json:"expr,omitempty"`
	Substring bool              `json:"substring,omitempty"`
	Values    []json.RawMessage `json:"values,omitempty"`
	MIME      []string          `json:"mime,omitempty"`
	MaxSize   *int64            `json:"max_size,omitempty"`
}

// MarshalJSON encodes each constraint with a kind discriminator and typed
// value operands.
func (cs Constraints) MarshalJSON() ([]byte, error) {
	out := make([]constraintJSON, 0, len(cs))
	for _, c := range cs {
		var cj constraintJSON
		cj.Kind = c.Kind()
		switch t := c.(type) {
		case MinLength:
			n := t.N
			cj.N = &n
		case MaxLength:
			n := t.N
			cj.N = &n
		case MinValue:
			typed, err := t.Min.MarshalTyped()
			if err != nil {
				return nil, err
			}
			cj.Value = typed
		case MaxValue:
			typed, err := t.Max.MarshalTyped()
			if err != nil {
				return nil, err
			}
			cj.Value = typed
		case Pattern:
			cj.Expr, cj.Substring = t.Expr, t.Substring
		case OneOf:
			for _, v := range t.Values {
				typed, err := v.MarshalTyped()
				if err != nil {
					return nil, err
				}
				cj.Values = append(cj.Values, typed)
			}
		case MediaConstraint:
			cj.MIME = t.AllowedMIME
			if t.MaxSize > 0 {
				size := t.MaxSize
				cj.MaxSize = &size
			}
		default:
			return nil, xerr.New(errUnknownConstraintKind, "unknown constraint kind %q", c.Kind())
		}
		out = append(out, cj)
	}
	return json.Marshal(out)
}

// UnmarshalJSON is the inverse of MarshalJSON.
func (cs *Constraints) UnmarshalJSON(b []byte) error {
	var raw []constraintJSON
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	out := make(Constraints, 0, len(raw))
	for i := range raw {
		c, err := raw[i].constraint()
		if err != nil {
			return err
		}
		out = append(out, c)
	}
	*cs = out
	return nil
}

// constraint decodes one wire constraint.
func (cj *constraintJSON) constraint() (Constraint, error) {
	switch cj.Kind {
	case KindMinLength:
		if cj.N == nil {
			return nil, errMinLengthMissingN
		}
		return MinLength{N: *cj.N}, nil
	case KindMaxLength:
		if cj.N == nil {
			return nil, errMaxLengthMissingN
		}
		return MaxLength{N: *cj.N}, nil
	case KindMinValue:
		v, err := valueobjects.UnmarshalTypedValue(cj.Value)
		if err != nil {
			return nil, fmt.Errorf("min_value operand: %w", err)
		}
		return MinValue{Min: v}, nil
	case KindMaxValue:
		v, err := valueobjects.UnmarshalTypedValue(cj.Value)
		if err != nil {
			return nil, fmt.Errorf("max_value operand: %w", err)
		}
		return MaxValue{Max: v}, nil
	case KindPattern:
		p := Pattern{Expr: cj.Expr, Substring: cj.Substring}
		compiled, err := regexp.Compile(p.pattern())
		if err != nil {
			return nil, fmt.Errorf("pattern %q: %w", cj.Expr, err)
		}
		p.compiled = compiled
		return p, nil
	case KindOneOf:
		values := make([]valueobjects.Value, 0, len(cj.Values))
		for _, rv := range cj.Values {
			v, err := valueobjects.UnmarshalTypedValue(rv)
			if err != nil {
				return nil, fmt.Errorf("one_of member: %w", err)
			}
			values = append(values, v)
		}
		return OneOf{Values: values}, nil
	case KindMedia:
		mc := MediaConstraint{AllowedMIME: cj.MIME}
		if cj.MaxSize != nil {
			mc.MaxSize = *cj.MaxSize
		}
		return mc, nil
	default:
		return nil, xerr.New(errUnknownConstraintKind, "unknown constraint kind %q", cj.Kind)
	}
}

// Validate checks every constraint against the data type and rejects
// duplicate kinds.
func (cs Constraints) Validate(dt valueobjects.DataType) error {
	seen := make(map[ConstraintKind]struct{}, len(cs))
	for _, c := range cs {
		if _, dup := seen[c.Kind()]; dup {
			return domainerrors.NewValidation("duplicate constraint", "kind", string(c.Kind()))
		}
		seen[c.Kind()] = struct{}{}
		if err := c.Validate(dt); err != nil {
			return err
		}
	}
	return nil
}

// Check validates a value against every constraint.
func (cs Constraints) Check(v valueobjects.Value) error {
	for _, c := range cs {
		if err := c.Check(v); err != nil {
			return err
		}
	}
	return nil
}

// RebaseConstraint returns c with every value it carries passed through
// rebase. Only min_value, max_value and one_of carry values; any other
// constraint is returned unchanged. The caller uses it to convert quantity
// operands to a unit family's base unit.
func RebaseConstraint(c Constraint, rebase func(valueobjects.Value) (valueobjects.Value, error)) (Constraint, error) {
	switch cc := c.(type) {
	case MinValue:
		nv, err := rebase(cc.Min)
		if err != nil {
			return nil, err
		}
		return MinValue{Min: nv}, nil
	case MaxValue:
		nv, err := rebase(cc.Max)
		if err != nil {
			return nil, err
		}
		return MaxValue{Max: nv}, nil
	case OneOf:
		vals := make([]valueobjects.Value, len(cc.Values))
		for i, v := range cc.Values {
			nv, err := rebase(v)
			if err != nil {
				return nil, err
			}
			vals[i] = nv
		}
		return OneOf{Values: vals}, nil
	default:
		return c, nil
	}
}
