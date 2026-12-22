package valueobjects

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/mail"
	"net/url"
	"regexp"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/zkrebbekx/flexitype/internal/xerr"
)

// Error kinds that this file returns. Test for them with errors.Is.
var (
	errInvalidDecimal     = errors.New("invalid decimal")
	errURLExceeds         = errors.New("url exceeds")
	errInvalidURL         = errors.New("invalid url")
	errEmailExceeds       = errors.New("email exceeds")
	errInvalidEmail       = errors.New("invalid email")
	errExpectedIntegerGot = errors.New("expected integer, got")
	errExpectedNumberGot  = errors.New("expected number, got")
	errCannotCompare      = errors.New("cannot compare")
	errCorruptDecimal     = errors.New("corrupt decimal")
	errDataType           = errors.New("data type")
)

// Errors that this file returns. Test for them with errors.Is.
var (
	errInvalidJSONDocument            = errors.New("invalid json document")
	errMediaValueRequiresObjectKey    = errors.New("media value requires an object_key")
	errMediaValueRequiresMimeType     = errors.New("media value requires a mime type")
	errMediaSizeMustBeNon             = errors.New("media size must be non-negative")
	errQuantityRequiresMagnitude      = errors.New("quantity requires a magnitude")
	errQuantityRequiresUnit           = errors.New("quantity requires a unit")
	errEnumValueMustNotBe             = errors.New("enum value must not be empty")
	errExpectedIntegerGotQuotedString = errors.New("expected integer, got a quoted string")
	errExpectedNumberGotQuotedString  = errors.New("expected number, got a quoted string")
	errExpectedDecimalStringOrNumber  = errors.New("expected decimal string or number")
)

// Wire formats for temporal values.
const (
	DateFormat = "2006-01-02"
	TimeFormat = "15:04:05"
)

const (
	maxURLLength     = 2048
	maxEmailLength   = 320
	maxDecimalLength = 40
)

var decimalPattern = regexp.MustCompile(`^[+-]?\d+(\.\d+)?$`)

// Value is an immutable, strongly-typed attribute value: a tagged union
// across every DataType. Construct through the typed constructors or
// ParseValue; the zero Value means "absent".
type Value struct {
	dataType DataType
	boolVal  bool
	intVal   int64
	floatVal float64
	textVal  string
	timeVal  time.Time
	jsonVal  json.RawMessage
}

// NewBoolValue builds a bool value.
func NewBoolValue(b bool) Value {
	return Value{dataType: DataTypeBool, boolVal: b}
}

// NewStringValue builds a string value.
func NewStringValue(s string) Value {
	return Value{dataType: DataTypeString, textVal: s}
}

// NewTextValue builds a long-form text value. It is stored and compared
// exactly as a string; only the declared type differs, which is what tells a
// renderer to draw a text area.
func NewTextValue(s string) Value {
	return Value{dataType: DataTypeText, textVal: s}
}

// NewEnumValue builds an enum member value. Membership of the allowed set
// is enforced by the attribute definition's OneOf constraint.
func NewEnumValue(s string) Value {
	return Value{dataType: DataTypeEnum, textVal: s}
}

// NewIntegerValue builds an integer value.
func NewIntegerValue(i int64) Value {
	return Value{dataType: DataTypeInteger, intVal: i}
}

// NewFloatValue builds a float value.
func NewFloatValue(f float64) Value {
	return Value{dataType: DataTypeFloat, floatVal: f}
}

// NewDecimalValue builds an arbitrary-precision decimal from its canonical
// string form, e.g. "1234.560000".
func NewDecimalValue(s string) (Value, error) {
	if len(s) > maxDecimalLength || !decimalPattern.MatchString(s) {
		return Value{}, xerr.New(errInvalidDecimal, "invalid decimal %q", s)
	}
	return Value{dataType: DataTypeDecimal, textVal: s}, nil
}

// NewDateValue builds a date value; the time-of-day portion is discarded.
func NewDateValue(t time.Time) Value {
	y, m, d := t.Date()
	return Value{dataType: DataTypeDate, timeVal: time.Date(y, m, d, 0, 0, 0, 0, time.UTC)}
}

// NewTimeValue builds a time-of-day value; the date portion is discarded.
func NewTimeValue(t time.Time) Value {
	return Value{dataType: DataTypeTime, timeVal: time.Date(0, 1, 1, t.Hour(), t.Minute(), t.Second(), 0, time.UTC)}
}

// NewDateTimeValue builds a datetime value in UTC.
func NewDateTimeValue(t time.Time) Value {
	return Value{dataType: DataTypeDateTime, timeVal: t.UTC()}
}

// NewURLValue builds a validated absolute URL value.
func NewURLValue(s string) (Value, error) {
	if len(s) > maxURLLength {
		return Value{}, xerr.New(errURLExceeds, "url exceeds %d characters", maxURLLength)
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return Value{}, xerr.New(errInvalidURL, "invalid url %q: must be absolute", s)
	}
	return Value{dataType: DataTypeURL, textVal: s}, nil
}

// NewEmailValue builds a validated email address value.
func NewEmailValue(s string) (Value, error) {
	if len(s) > maxEmailLength {
		return Value{}, xerr.New(errEmailExceeds, "email exceeds %d characters", maxEmailLength)
	}
	addr, err := mail.ParseAddress(s)
	if err != nil || addr.Address != s {
		return Value{}, xerr.New(errInvalidEmail, "invalid email %q", s)
	}
	return Value{dataType: DataTypeEmail, textVal: s}, nil
}

// NewJSONValue builds a JSON document value, stored in compact form.
func NewJSONValue(raw json.RawMessage) (Value, error) {
	if !json.Valid(raw) {
		return Value{}, errInvalidJSONDocument
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, raw); err != nil {
		return Value{}, fmt.Errorf("compact json: %w", err)
	}
	return Value{dataType: DataTypeJSON, jsonVal: json.RawMessage(buf.Bytes())}, nil
}

// MediaMeta describes a stored file/image. The bytes live in object storage;
// this metadata is the attribute value.
type MediaMeta struct {
	ObjectKey string `json:"object_key"`
	MIME      string `json:"mime"`
	Size      int64  `json:"size"`
	Checksum  string `json:"checksum,omitempty"`
	Filename  string `json:"filename,omitempty"`
}

// NewMediaValue builds a media value from its metadata JSON. The object key,
// MIME type and a non-negative size are required — the caller (an upload
// handler) has already put the bytes in storage.
func NewMediaValue(raw json.RawMessage) (Value, error) {
	var m MediaMeta
	if err := json.Unmarshal(raw, &m); err != nil {
		return Value{}, fmt.Errorf("decode media metadata: %w", err)
	}
	if m.ObjectKey == "" {
		return Value{}, errMediaValueRequiresObjectKey
	}
	if m.MIME == "" {
		return Value{}, errMediaValueRequiresMimeType
	}
	if m.Size < 0 {
		return Value{}, errMediaSizeMustBeNon
	}
	canonical, err := json.Marshal(m)
	if err != nil {
		return Value{}, fmt.Errorf("encode media metadata: %w", err)
	}
	return Value{dataType: DataTypeMedia, jsonVal: canonical}, nil
}

// NewQuantityValue builds a quantity value. base is the magnitude expressed
// in the unit family's base unit (the caller resolves the conversion factor
// from the tenant's unit registry).
func NewQuantityValue(magnitude, unit string, base float64) (Value, error) {
	if magnitude == "" {
		return Value{}, errQuantityRequiresMagnitude
	}
	if unit == "" {
		return Value{}, errQuantityRequiresUnit
	}
	payload, err := json.Marshal(struct {
		Magnitude string `json:"magnitude"`
		Unit      string `json:"unit"`
	}{magnitude, unit})
	if err != nil {
		return Value{}, err
	}
	return Value{dataType: DataTypeQuantity, floatVal: base, jsonVal: payload}, nil
}

// Media decodes the media metadata payload (media values only).
func (v Value) Media() MediaMeta {
	var m MediaMeta
	_ = json.Unmarshal(v.jsonVal, &m)
	return m
}

// Quantity is a magnitude with a unit. Base is the magnitude converted to
// the family's base unit; comparisons and constraints use it, while
// Magnitude/Unit are kept for display and round-trip.
type Quantity struct {
	Magnitude string  `json:"magnitude"`
	Unit      string  `json:"unit"`
	Base      float64 `json:"base"`
}

// Quantity decodes the magnitude/unit payload and pairs it with the stored
// base (quantity values only).
func (v Value) Quantity() Quantity {
	var q Quantity
	_ = json.Unmarshal(v.jsonVal, &q)
	q.Base = v.floatVal
	return q
}

// jsonIsString reports whether a raw JSON scalar is a quoted string.
//
// encoding/json will unmarshal "5" straight into a json.Number, so without
// this check an integer or float attribute silently accepted a string where
// its schema declares a number — the declared type stopped meaning anything at
// the boundary. Decimal is deliberately exempt: it accepts a string form to
// avoid float rounding (see its arm below).
func jsonIsString(raw json.RawMessage) bool {
	for _, b := range raw {
		switch b {
		case ' ', '\t', '\n', '\r':
			continue
		default:
			return b == '"'
		}
	}
	return false
}

// ParseValue decodes a raw JSON scalar into a typed Value according to the
// declared data type. This is the single entry point for values arriving
// over the API.
func ParseValue(dt DataType, raw json.RawMessage) (Value, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()

	switch dt {
	case DataTypeBool:
		var b bool
		if err := dec.Decode(&b); err != nil {
			return Value{}, fmt.Errorf("expected boolean: %w", err)
		}
		return NewBoolValue(b), nil
	case DataTypeString, DataTypeText, DataTypeEnum, DataTypeURL, DataTypeEmail:
		return parseTextual(dt, dec)
	case DataTypeInteger:
		return parseInteger(dec, raw)
	case DataTypeFloat:
		return parseFloat(dec, raw)
	case DataTypeDecimal:
		return parseDecimal(dec)
	case DataTypeDate, DataTypeTime, DataTypeDateTime:
		return parseTemporal(dt, dec)
	case DataTypeJSON:
		return NewJSONValue(raw)
	case DataTypeMedia:
		return NewMediaValue(raw)
	case DataTypeQuantity:
		return parseQuantity(raw)
	default:
		return Value{}, xerr.New(errUnknownDataType, "unknown data type %q", dt)
	}
}

// parseTextual decodes a JSON string into a value of a textual data type.
func parseTextual(dt DataType, dec *json.Decoder) (Value, error) {
	s, err := decodeString(dec)
	if err != nil {
		return Value{}, err
	}
	switch dt {
	case DataTypeString:
		return NewStringValue(s), nil
	case DataTypeText:
		return NewTextValue(s), nil
	case DataTypeEnum:
		if s == "" {
			return Value{}, errEnumValueMustNotBe
		}
		return NewEnumValue(s), nil
	case DataTypeURL:
		return NewURLValue(s)
	case DataTypeEmail:
		return NewEmailValue(s)
	default:
		return Value{}, xerr.New(errUnknownDataType, "unknown data type %q", dt)
	}
}

// parseInteger decodes a JSON number into an integer value. A quoted number
// is refused.
func parseInteger(dec *json.Decoder, raw json.RawMessage) (Value, error) {
	if jsonIsString(raw) {
		return Value{}, errExpectedIntegerGotQuotedString
	}
	var n json.Number
	if err := dec.Decode(&n); err != nil {
		return Value{}, fmt.Errorf("expected integer: %w", err)
	}
	i, err := n.Int64()
	if err != nil {
		return Value{}, xerr.New(errExpectedIntegerGot, "expected integer, got %q", n.String())
	}
	return NewIntegerValue(i), nil
}

// parseFloat decodes a JSON number into a float value. A quoted number is
// refused.
func parseFloat(dec *json.Decoder, raw json.RawMessage) (Value, error) {
	if jsonIsString(raw) {
		return Value{}, errExpectedNumberGotQuotedString
	}
	var n json.Number
	if err := dec.Decode(&n); err != nil {
		return Value{}, fmt.Errorf("expected number: %w", err)
	}
	f, err := n.Float64()
	if err != nil {
		return Value{}, xerr.New(errExpectedNumberGot, "expected number, got %q", n.String())
	}
	return NewFloatValue(f), nil
}

// parseDecimal accepts both "12.50" (preferred: no float rounding) and 12.50.
func parseDecimal(dec *json.Decoder) (Value, error) {
	var decoded any
	if err := dec.Decode(&decoded); err != nil {
		return Value{}, fmt.Errorf("expected decimal: %w", err)
	}
	switch v := decoded.(type) {
	case string:
		return NewDecimalValue(v)
	case json.Number:
		return NewDecimalValue(v.String())
	default:
		return Value{}, errExpectedDecimalStringOrNumber
	}
}

// parseTemporal decodes a JSON string into a date, time or datetime value.
func parseTemporal(dt DataType, dec *json.Decoder) (Value, error) {
	s, err := decodeString(dec)
	if err != nil {
		return Value{}, err
	}
	switch dt {
	case DataTypeDate:
		t, err := time.Parse(DateFormat, s)
		if err != nil {
			return Value{}, fmt.Errorf("expected date %q: %w", DateFormat, err)
		}
		return NewDateValue(t), nil
	case DataTypeTime:
		t, err := time.Parse(TimeFormat, s)
		if err != nil {
			return Value{}, fmt.Errorf("expected time %q: %w", TimeFormat, err)
		}
		return NewTimeValue(t), nil
	case DataTypeDateTime:
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			return Value{}, fmt.Errorf("expected RFC 3339 datetime: %w", err)
		}
		return NewDateTimeValue(t), nil
	default:
		return Value{}, xerr.New(errUnknownDataType, "unknown data type %q", dt)
	}
}

// parseQuantity decodes a {magnitude, unit} object into a quantity value.
func parseQuantity(raw json.RawMessage) (Value, error) {
	var q struct {
		Magnitude string  `json:"magnitude"`
		Unit      string  `json:"unit"`
		Base      float64 `json:"base"`
	}
	if err := json.Unmarshal(raw, &q); err != nil {
		return Value{}, fmt.Errorf("expected a quantity {magnitude, unit}: %w", err)
	}
	return NewQuantityValue(q.Magnitude, q.Unit, q.Base)
}

func decodeString(dec *json.Decoder) (string, error) {
	var s string
	if err := dec.Decode(&s); err != nil {
		return "", fmt.Errorf("expected string: %w", err)
	}
	return s, nil
}

// DataType returns the value's declared type.
func (v Value) DataType() DataType { return v.dataType }

// IsZero reports whether the value is absent.
func (v Value) IsZero() bool { return v.dataType == "" }

// Bool returns the boolean payload (bool values only).
func (v Value) Bool() bool { return v.boolVal }

// Int returns the integer payload (integer values only).
func (v Value) Int() int64 { return v.intVal }

// Float returns the float payload (float values only).
func (v Value) Float() float64 { return v.floatVal }

// Text returns the textual payload (string, enum, url, email and decimal).
func (v Value) Text() string { return v.textVal }

// Time returns the temporal payload (date, time and datetime values).
func (v Value) Time() time.Time { return v.timeVal }

// JSON returns the raw document payload (json values only).
func (v Value) JSON() json.RawMessage { return v.jsonVal }

// Length is the rune count of textual values, used by length constraints.
func (v Value) Length() int { return utf8.RuneCountInString(v.textVal) }

// String renders the value for humans and logs.
func (v Value) String() string {
	switch v.dataType {
	case DataTypeBool:
		return strconv.FormatBool(v.boolVal)
	case DataTypeInteger:
		return strconv.FormatInt(v.intVal, 10)
	case DataTypeFloat:
		return strconv.FormatFloat(v.floatVal, 'g', -1, 64)
	case DataTypeDate:
		return v.timeVal.Format(DateFormat)
	case DataTypeTime:
		return v.timeVal.Format(TimeFormat)
	case DataTypeDateTime:
		return v.timeVal.Format(time.RFC3339Nano)
	case DataTypeJSON:
		return string(v.jsonVal)
	case DataTypeMedia:
		return v.Media().ObjectKey
	case DataTypeQuantity:
		q := v.Quantity()
		return q.Magnitude + " " + q.Unit
	default:
		return v.textVal
	}
}

// MarshalJSON renders the natural JSON form of the value.
func (v Value) MarshalJSON() ([]byte, error) {
	switch v.dataType {
	case DataTypeBool:
		return json.Marshal(v.boolVal)
	case DataTypeInteger:
		return json.Marshal(v.intVal)
	case DataTypeFloat:
		return json.Marshal(v.floatVal)
	case DataTypeJSON, DataTypeMedia:
		return v.jsonVal, nil
	case DataTypeQuantity:
		q := v.Quantity()
		return json.Marshal(q)
	case "":
		return []byte("null"), nil
	default:
		return json.Marshal(v.String())
	}
}

// typedValueJSON is the self-describing persisted form of a Value, used
// wherever a value must round-trip through storage without external type
// context (defaults, constraint operands, dependency conditions).
type typedValueJSON struct {
	Type  DataType        `json:"type"`
	Value json.RawMessage `json:"value"`
}

// MarshalTyped encodes the value with its data type so it can be decoded
// without external context.
func (v Value) MarshalTyped() (json.RawMessage, error) {
	if v.IsZero() {
		return json.RawMessage("null"), nil
	}
	natural, err := v.MarshalJSON()
	if err != nil {
		return nil, err
	}
	return json.Marshal(typedValueJSON{Type: v.dataType, Value: natural})
}

// UnmarshalTypedValue decodes the self-describing form written by
// MarshalTyped.
func UnmarshalTypedValue(raw json.RawMessage) (Value, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return Value{}, nil
	}
	var w typedValueJSON
	if err := json.Unmarshal(raw, &w); err != nil {
		return Value{}, fmt.Errorf("decode typed value: %w", err)
	}
	return ParseValue(w.Type, w.Value)
}

// Equal reports whether two values have the same type and content. Decimals
// compare numerically ("1.50" equals "1.5").
func (v Value) Equal(other Value) bool {
	if v.dataType != other.dataType {
		return false
	}
	switch v.dataType {
	case DataTypeDecimal:
		cmp, err := v.Compare(other)
		return err == nil && cmp == 0
	case DataTypeJSON:
		// Compare structurally (key order and whitespace insensitive) to match
		// Postgres jsonb equality, so uniqueness agrees across both backends.
		return equalJSON(v.jsonVal, other.jsonVal)
	case DataTypeMedia:
		return bytes.Equal(v.jsonVal, other.jsonVal)
	case DataTypeDate, DataTypeTime, DataTypeDateTime:
		return v.timeVal.Equal(other.timeVal)
	case DataTypeBool:
		return v.boolVal == other.boolVal
	case DataTypeInteger:
		return v.intVal == other.intVal
	case DataTypeFloat, DataTypeQuantity:
		return v.floatVal == other.floatVal
	default:
		return v.textVal == other.textVal
	}
}

// EqualityKey returns a string with the property that two values of the same
// data type are Equal if and only if their keys are identical. A caller that
// must GROUP values — counting how many entities share one value, say —
// groups by this instead of comparing every pair with Equal.
//
// It exists because the obvious key, String(), is a RENDERING rather than an
// identity. String() keeps a decimal's trailing zeros ("1.5" against "1.50")
// and a quantity's authored unit ("5 kg" against "5000 g"), so two values
// that Equal treats as one counted as two. The make-unique guard grouped on
// the rendering while the write path compared with Equal, so the guard
// admitted a flip whose data the write path then rejected forever.
//
// The data type prefixes the key, because Equal is false across types.
func (v Value) EqualityKey() string {
	prefix := string(v.dataType) + "\x1f"
	switch v.dataType {
	case DataTypeDecimal:
		// Numeric identity, matching Compare: 1.5, 1.50 and 1.500 share one
		// key. A decimal that does not parse cannot be compared either, so
		// its raw text stands in and it groups only with itself.
		if r, ok := new(big.Rat).SetString(v.textVal); ok {
			return prefix + r.RatString()
		}
		return prefix + v.textVal
	case DataTypeJSON:
		if c, err := canonicalJSON(v.jsonVal); err == nil {
			return prefix + string(c)
		}
		return prefix + string(v.jsonVal)
	case DataTypeMedia:
		return prefix + string(v.jsonVal)
	case DataTypeDate, DataTypeTime, DataTypeDateTime:
		// The instant, normalized to UTC: Equal compares instants, and a
		// format applied to one instant is one string.
		return prefix + v.timeVal.UTC().Format(time.RFC3339Nano)
	case DataTypeBool:
		return prefix + strconv.FormatBool(v.boolVal)
	case DataTypeInteger:
		return prefix + strconv.FormatInt(v.intVal, 10)
	case DataTypeFloat, DataTypeQuantity:
		// A quantity's base magnitude, so 5 kg and 5000 g share one key.
		// The hexadecimal form is exact, so two float64 that compare equal
		// render identically — except for negative zero, normalized here.
		if v.floatVal == 0 {
			return prefix + "0"
		}
		return prefix + strconv.FormatFloat(v.floatVal, 'x', -1, 64)
	default:
		return prefix + v.textVal
	}
}

// equalJSON reports structural JSON equality: two documents that differ only
// in key order or whitespace are equal (matching Postgres jsonb). It falls
// back to a byte comparison when either side is not valid JSON.
func equalJSON(a, b []byte) bool {
	ca, ea := canonicalJSON(a)
	cb, eb := canonicalJSON(b)
	if ea != nil || eb != nil {
		return bytes.Equal(a, b)
	}
	return bytes.Equal(ca, cb)
}

// canonicalJSON re-encodes a JSON document into a canonical form (object keys
// sorted, insignificant whitespace removed) via a round-trip through any.
func canonicalJSON(b []byte) ([]byte, error) {
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return nil, err
	}
	return json.Marshal(v)
}

// Compare orders two values of the same ordered data type (-1, 0, 1).
func (v Value) Compare(other Value) (int, error) {
	if v.dataType != other.dataType {
		return 0, xerr.New(errCannotCompare, "cannot compare %s with %s", v.dataType, other.dataType)
	}
	switch v.dataType {
	case DataTypeInteger:
		return compareOrdered(v.intVal, other.intVal), nil
	case DataTypeFloat, DataTypeQuantity:
		// Quantities compare on their base-unit magnitude (value_float), so
		// 6000 g and 6 kg compare equal.
		return compareOrdered(v.floatVal, other.floatVal), nil
	case DataTypeDecimal:
		a, ok := new(big.Rat).SetString(v.textVal)
		if !ok {
			return 0, xerr.New(errCorruptDecimal, "corrupt decimal %q", v.textVal)
		}
		b, ok := new(big.Rat).SetString(other.textVal)
		if !ok {
			return 0, xerr.New(errCorruptDecimal, "corrupt decimal %q", other.textVal)
		}
		return a.Cmp(b), nil
	case DataTypeDate, DataTypeTime, DataTypeDateTime:
		return v.timeVal.Compare(other.timeVal), nil
	default:
		return 0, xerr.New(errDataType, "data type %s is not ordered", v.dataType)
	}
}

func compareOrdered[T int64 | float64](a, b T) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}
