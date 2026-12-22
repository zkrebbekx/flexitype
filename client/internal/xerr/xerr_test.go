package xerr_test

import (
	"errors"
	"testing"

	"github.com/zkrebbekx/flexitype/client/internal/xerr"
)

// This module is dependency-free, so its tests use the standard library's
// testing package.

var errKind = errors.New("kind")

// Given an error made with New, When it is printed and tested with
// errors.Is, Then the text is the formatted message only and it matches the
// kind.
func TestNew(t *testing.T) {
	t.Run("Given a kind and a formatted message", func(t *testing.T) {
		err := xerr.New(errKind, "client %q failed", "a")
		if got := err.Error(); got != `client "a" failed` {
			t.Fatalf("Error() = %q", got)
		}
		if !errors.Is(err, errKind) {
			t.Fatal("errors.Is(err, errKind) = false")
		}
	})
}
