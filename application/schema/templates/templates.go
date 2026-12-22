// Package templates ships curated starter schema bundles, embedded in the
// binary, that a tenant can apply in one call to bootstrap a working schema.
// Each template reuses the portable schema-bundle format (see application/
// schema), so a template is just a named, in-repo bundle.
package templates

import (
	"cmp"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	appschema "github.com/zkrebbekx/flexitype/application/schema"
	"github.com/zkrebbekx/flexitype/internal/xerr"
)

//go:embed *.json
var files embed.FS

// Template is a curated starter schema plus its human-facing metadata.
type Template struct {
	Name        string            `json:"name"`
	Title       string            `json:"title"`
	Description string            `json:"description"`
	Bundle      *appschema.Bundle `json:"bundle"`
}

// Summary is a template's metadata without its bundle body, for listings.
type Summary struct {
	Name        string `json:"name"`
	Title       string `json:"title"`
	Description string `json:"description"`
}

// errTemplate is the kind of a malformed embedded template.
var errTemplate = errors.New("malformed template")

// registry is parsed at package init, so a malformed embedded template stops
// the binary at boot instead of failing a later request.
var registry = mustLoad() //nolint:gochecknoglobals // Parsed once at boot; read-only after.

// mustLoad parses every embedded template at startup; a malformed template is
// a programming error (the content is curated and in-repo), so it panics.
func mustLoad() map[string]Template {
	out, err := load()
	if err != nil {
		// The templates are embedded in the binary, so a bad one is a build
		// defect: stop at boot rather than fail a later request.
		// ast-grep-ignore: no-panic-in-library
		panic(err)
	}
	return out
}

// load parses every embedded template.
func load() (map[string]Template, error) {
	entries, err := files.ReadDir(".")
	if err != nil {
		return nil, fmt.Errorf("templates: read embedded dir: %w", err)
	}
	out := make(map[string]Template, len(entries))
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		raw, err := files.ReadFile(e.Name())
		if err != nil {
			return nil, fmt.Errorf("templates: read %s: %w", e.Name(), err)
		}
		var t Template
		if err := json.Unmarshal(raw, &t); err != nil {
			return nil, fmt.Errorf("templates: parse %s: %w", e.Name(), err)
		}
		if t.Name == "" || t.Bundle == nil {
			return nil, xerr.New(errTemplate, "templates: %s missing name or bundle", e.Name())
		}
		if _, dup := out[t.Name]; dup {
			return nil, xerr.New(errTemplate, "templates: duplicate template name %q", t.Name)
		}
		out[t.Name] = t
	}
	return out, nil
}

// List returns every template's metadata, sorted by name.
func List() []Summary {
	out := make([]Summary, 0, len(registry))
	for _, t := range registry {
		out = append(out, Summary{Name: t.Name, Title: t.Title, Description: t.Description})
	}
	slices.SortFunc(out, func(x, y Summary) int {
		return cmp.Compare(x.Name, y.Name)
	})
	return out
}

// Get returns one template by name.
func Get(name string) (Template, bool) {
	t, ok := registry[name]
	return t, ok
}
