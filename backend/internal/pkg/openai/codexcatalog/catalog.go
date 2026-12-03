// Package codexcatalog contains the model descriptors shipped by openai/codex
// at rust-v0.173.0 (fcff6f6317b59220fa4a928b10c8f75cc706960d).
package codexcatalog

import (
	_ "embed"
	"encoding/json"
	"sync"
)

const Version = "0.173.0"

//go:embed models.json
var bundled []byte

type descriptor struct {
	Slug             string `json:"slug"`
	SupportVerbosity *bool  `json:"support_verbosity"`
	raw              json.RawMessage
}

var descriptors = sync.OnceValue(func() map[string]descriptor {
	var catalog struct{ Models []json.RawMessage }
	if err := json.Unmarshal(bundled, &catalog); err != nil {
		panic(err)
	}
	bySlug := make(map[string]descriptor, len(catalog.Models))
	for _, model := range catalog.Models {
		var d descriptor
		if err := json.Unmarshal(model, &d); err != nil {
			panic(err)
		}
		d.raw = model
		bySlug[d.Slug] = d
	}
	return bySlug
})

// Lookup returns the read-only bundled descriptor. Membership in the bundle
// supplies metadata only. Each account's upstream catalog controls availability.
func Lookup(slug string) json.RawMessage { return descriptors()[slug].raw }

// SupportsVerbosity reports the model's native capability when it is known.
func SupportsVerbosity(slug string) (supported, known bool) {
	value := descriptors()[slug].SupportVerbosity
	if value == nil {
		return false, false
	}
	return *value, true
}
