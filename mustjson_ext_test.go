package flexitype_test

import "encoding/json"

// mustJSON encodes v for a test fixture. A value that cannot be encoded is a
// broken test, so it panics, and the test framework reports the panic as a
// failure.
func mustJSON(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
