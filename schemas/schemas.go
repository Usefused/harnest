// Package schemas gives Go code the same published JSON schemas users validate
// their files against, so the CLI and engine never keep their own copies.
package schemas

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"slices"
)

//go:embed extension.schema.json
var extensionSchema []byte

// extensionCapabilities is the closed capability vocabulary of extension.yaml.
// The Python compiler's EXTENSION_CAPABILITIES is checked against the same enum
// by test_manifest_schema_uses_runtime_capability_vocabulary.
var extensionCapabilities = mustEnum(extensionSchema)

// KnownExtensionCapability reports whether an extension manifest may declare name.
func KnownExtensionCapability(name string) bool {
	_, known := extensionCapabilities[name]
	return known
}

// mustEnum reads properties.capabilities.items.enum; a malformed embedded schema
// is a build defect, so it fails at startup rather than accepting everything.
func mustEnum(document []byte) map[string]struct{} {
	var schema struct {
		Properties struct {
			Capabilities struct {
				Items struct {
					Enum []string `json:"enum"`
				} `json:"items"`
			} `json:"capabilities"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(document, &schema); err != nil {
		panic(fmt.Sprintf("schemas: decode extension.schema.json: %v", err))
	}
	values := schema.Properties.Capabilities.Items.Enum
	if len(values) == 0 {
		panic("schemas: extension.schema.json declares no capabilities")
	}
	set := make(map[string]struct{}, len(values))
	for _, value := range values {
		set[value] = struct{}{}
	}
	return set
}

//go:embed config.schema.json
var configSchema []byte

// schemaProperty projects just the registry fields out of the recursive JSON schema.
type schemaProperty struct {
	Properties map[string]schemaProperty `json:"properties"`
	Suffixes   []string                  `json:"x-suffixes"`
}

var unitLanguages = readUnitLanguages()

// readUnitLanguages reads the built-in builders shared with the Python compiler.
func readUnitLanguages() map[string]schemaProperty {
	var schema schemaProperty
	if err := json.Unmarshal(configSchema, &schema); err != nil {
		panic(fmt.Sprintf("schemas: decode config.schema.json: %v", err))
	}
	languages := schema.Properties["spec"].Properties["units"].Properties
	if len(languages) == 0 {
		panic("schemas: config.schema.json declares no unit languages")
	}
	return languages
}

// KnownUnitLanguage reports whether Harnest supplies the builder.
func KnownUnitLanguage(name string) bool {
	_, ok := unitLanguages[name]
	return ok
}

// UnitSourceSuffix recognizes every compiled language's source files.
func UnitSourceSuffix(suffix string) bool {
	return UnitSourceLanguage(suffix) != ""
}

// UnitSourceLanguage returns the built-in owner so custom programs cannot steal its files.
func UnitSourceLanguage(suffix string) string {
	for name, language := range unitLanguages {
		if slices.Contains(language.Suffixes, suffix) {
			return name
		}
	}
	return ""
}
