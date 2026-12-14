// Validates user-owned build and launch settings for protocol programs.

package engine

import (
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strings"

	"harnest.dev/harnest/schemas"
)

var unitLanguageName = regexp.MustCompile("^[a-z][a-z0-9_-]{0,62}$")
var unitSuffix = regexp.MustCompile("^[.][a-z][a-z0-9_-]*$")

// validateUnitProgram requires an explicit artifact before accepting a custom language.
func validateUnitProgram(name string, settings CompiledUnitProcess) error {
	if !unitLanguageName.MatchString(name) {
		return fmt.Errorf("invalid unit language name")
	}
	if settings.Artifact == "" {
		if !schemas.KnownUnitLanguage(name) {
			return fmt.Errorf("unknown unit language, supply an artifact")
		}
		if settings.customSettings() {
			return fmt.Errorf("custom settings require an artifact")
		}
		return nil
	}
	if !validUnitPath(settings.Artifact) || (settings.SourceDir != "" && !validUnitPath(settings.SourceDir)) {
		return fmt.Errorf("artifact and sourceDir must be project-relative paths")
	}
	return validateUnitArguments(settings)
}

// customSettings distinguishes builder overrides from process-only defaults.
func (settings CompiledUnitProcess) customSettings() bool {
	return settings.Build != nil || settings.Command != nil || settings.Suffixes != nil || settings.SourceDir != ""
}

// validUnitPath keeps filesystem checks portable across compiler and target operating systems.
func validUnitPath(value string) bool {
	if value == "." || !fs.ValidPath(value) || strings.ContainsAny(value, "\\:\x00\r\n") {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if ignoredDirectories[part] || ignoredBundleFile(part) || part == "node_modules" {
			return false
		}
	}
	return true
}

// validateUnitArguments preserves token boundaries when the compiler relocates the program.
func validateUnitArguments(settings CompiledUnitProcess) error {
	for _, args := range [][]string{settings.Build, settings.Command, settings.Suffixes} {
		if args != nil && len(args) == 0 {
			return fmt.Errorf("commands and suffix lists cannot be empty")
		}
		for _, arg := range args {
			if arg == "" || strings.ContainsAny(arg, "\x00\r\n") {
				return fmt.Errorf("expected nonempty single-line arguments")
			}
		}
	}
	if settings.Command != nil && !slices.Contains(settings.Command, "{artifact}") {
		return fmt.Errorf("command must include a separate {artifact} argument")
	}
	return nil
}

// validateUnitSuffixes rejects ambiguous discovery across built-in and custom programs.
func validateUnitSuffixes(units CompiledUnits) error {
	owners := map[string]string{".py": "Python", ".unit": "Harnest"}
	for name, settings := range units {
		suffixes := settings.Suffixes
		if suffixes == nil && !schemas.KnownUnitLanguage(name) {
			suffixes = []string{"." + name}
		}
		for _, suffix := range suffixes {
			owner := schemas.UnitSourceLanguage(suffix)
			if owner == "" {
				owner = owners[suffix]
			}
			if !unitSuffix.MatchString(suffix) || (owner != "" && owner != name) {
				return fmt.Errorf("spec.units.%s: invalid or conflicting suffix %q", name, suffix)
			}
			owners[suffix] = name
		}
	}
	return nil
}
