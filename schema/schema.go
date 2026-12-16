// Package schema embeds the JSON Schema for .outpost.yml so the binary can
// print it (`outpostd config schema`) for editors and CI.
package schema

import _ "embed"

// JSON is the JSON Schema (draft 2020-12) for .outpost.yml.
//
//go:embed outpost.schema.json
var JSON []byte
