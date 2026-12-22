package valueobjects

import (
	"errors"

	"github.com/zkrebbekx/flexitype/internal/xerr"
)

// Error kinds that this file returns. Test for them with errors.Is.
var (
	errUnknownDataType = errors.New("unknown data type")
)

// DataType enumerates the soft types an attribute definition can declare.
type DataType string

// The supported soft data types.
const (
	DataTypeBool   DataType = "bool"
	DataTypeString DataType = "string"
	// DataTypeText is long-form text. It stores exactly as DataTypeString
	// does and accepts the same constraints; it differs in ONE declared
	// thing, which is that the value is long, so a renderer picks a
	// multi-line control rather than guessing from max_length.
	//
	// The distinction is what lets a client draw a correct form from the
	// schema alone, which is the promise the soft-typing API makes.
	DataTypeText     DataType = "text"
	DataTypeInteger  DataType = "integer"
	DataTypeFloat    DataType = "float"
	DataTypeDecimal  DataType = "decimal"
	DataTypeDate     DataType = "date"
	DataTypeTime     DataType = "time"
	DataTypeDateTime DataType = "datetime"
	DataTypeEnum     DataType = "enum"
	DataTypeURL      DataType = "url"
	DataTypeEmail    DataType = "email"
	DataTypeJSON     DataType = "json"
	// DataTypeMedia stores a reference to a file/image in object storage:
	// the value is metadata (object key, mime, size, checksum, filename),
	// never the bytes.
	DataTypeMedia DataType = "media"
	// DataTypeQuantity is a magnitude with a unit (10 kg, 250 mm). Values
	// normalize to a base unit for comparison; the original unit is kept
	// for display.
	DataTypeQuantity DataType = "quantity"
)

// ParseDataType validates a data type name.
func ParseDataType(s string) (DataType, error) {
	dt := DataType(s)
	if !dt.known() {
		return "", xerr.New(errUnknownDataType, "unknown data type %q", s)
	}
	return dt, nil
}

// String returns the data type name.
func (d DataType) String() string { return string(d) }

// IsTextual reports whether values of this type are backed by text and
// support length/pattern constraints.
func (d DataType) IsTextual() bool {
	switch d {
	case DataTypeString, DataTypeText, DataTypeEnum, DataTypeURL, DataTypeEmail:
		return true
	default:
		return false
	}
}

// IsOrdered reports whether values of this type have a total order and
// support min/max value and range constraints.
func (d DataType) IsOrdered() bool {
	switch d {
	case DataTypeInteger, DataTypeFloat, DataTypeDecimal, DataTypeDate, DataTypeTime, DataTypeDateTime, DataTypeQuantity:
		return true
	default:
		return false
	}
}

// IsTemporal reports whether values of this type carry a timestamp and
// support dynamic (relative-time) defaults and conditions.
func (d DataType) IsTemporal() bool {
	switch d {
	case DataTypeDate, DataTypeTime, DataTypeDateTime:
		return true
	default:
		return false
	}
}

// known reports whether d is one of the declared data types.
func (d DataType) known() bool {
	switch d {
	case DataTypeBool,
		DataTypeString,
		DataTypeText,
		DataTypeInteger,
		DataTypeFloat,
		DataTypeDecimal,
		DataTypeDate,
		DataTypeTime,
		DataTypeDateTime,
		DataTypeEnum,
		DataTypeURL,
		DataTypeEmail,
		DataTypeJSON,
		DataTypeMedia,
		DataTypeQuantity:
		return true
	}
	return false
}
