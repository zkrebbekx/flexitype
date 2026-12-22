// Package httpapi exposes flexitype's usecases as a versioned REST API for
// the standalone service. Handlers stay thin: decode, call an interactor,
// map the result.
package httpapi

import (
	"encoding/json"
	"errors"
	"net/http"

	domainerrors "github.com/zkrebbekx/flexitype/domain/errors"
	"github.com/zkrebbekx/flexitype/pkg/logger"
)

// keyItems is the JSON key of a list response.
const (
	keyItems = "items"
)

// errorBody is the wire form of every API error.
type errorBody struct {
	Error errorDetail `json:"error"`
}

// writeJSON encodes v before it writes the header, so a value that cannot be
// encoded becomes a 500 and not a success status with a broken body.
func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	if v == nil {
		w.WriteHeader(code)
		return
	}
	body, err := json.Marshal(v)
	if err != nil {
		code = http.StatusInternalServerError
		body = []byte(`{"error":{"code":"INTERNAL","message":"internal error"}}`)
	}
	w.WriteHeader(code)
	_, _ = w.Write(append(body, '\n'))
}

// writeItems writes a 200 {"items": [...]} list response, guaranteeing a JSON
// array: a nil slice would marshal to null and break clients that read
// `.items` as an array (see the saved-views regression).
func writeItems[T any](w http.ResponseWriter, items []T) {
	if items == nil {
		items = []T{}
	}
	writeJSON(w, http.StatusOK, map[string]any{keyItems: items})
}

// writeError maps domain error codes onto HTTP statuses.
func writeError(w http.ResponseWriter, log *logger.Logger, err error) {
	var body errorBody
	body.Error.Code = "INTERNAL"
	body.Error.Message = "internal error"
	status := http.StatusInternalServerError

	if domainErr, ok := errors.AsType[*domainerrors.Error](err); ok {
		body.Error.Code = string(domainErr.Code)
		body.Error.Message = domainErr.Message
		body.Error.Details = domainErr.Details
		switch domainErr.Code {
		case domainerrors.CodeValidation, domainerrors.CodeDependency:
			status = http.StatusUnprocessableEntity
		case domainerrors.CodeNotFound:
			status = http.StatusNotFound
		case domainerrors.CodeConflict:
			status = http.StatusConflict
		case domainerrors.CodeArchived:
			status = http.StatusGone
		case domainerrors.CodeForbidden:
			status = http.StatusForbidden
		}
	} else if log != nil {
		log.Error().Err(err).Msg("request failed")
	}

	writeJSON(w, status, body)
}

// maxJSONBody caps a JSON request body so a single request cannot exhaust
// memory by decoding an unbounded array/object. Multipart uploads (media,
// import) set their own, larger limits and do not go through decode.
const maxJSONBody = 4 << 20 // 4 MiB

// decode strictly parses a JSON request body into dst, bounding its size.
func decode(r *http.Request, dst any) error {
	// nil ResponseWriter: MaxBytesReader still returns a *MaxBytesError on
	// overrun, it just cannot hint the server to close the connection.
	r.Body = http.MaxBytesReader(nil, r.Body, maxJSONBody)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			return domainerrors.NewValidation("request body too large", "max_bytes", maxJSONBody)
		}
		return domainerrors.NewValidation("invalid request body", "error", err.Error())
	}
	return nil
}

// errorDetail is the error object of an API error response.
type errorDetail struct {
	Code    string         `json:"code"`
	Message string         `json:"message"`
	Details map[string]any `json:"details,omitempty"`
}
