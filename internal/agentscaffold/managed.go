// Package agentscaffold provides shared naming and placeholder model constants for Harnest agent scaffolds.
package agentscaffold

import (
	"strings"
	"unicode"
)

// ExampleModel and ExampleBaseURL are the placeholder model settings new agents
// start with so they validate and compile offline before a provider is configured.
const (
	ExampleModel   = "your-model"
	ExampleBaseURL = "https://models.example.invalid/v1"
)

// Identifier returns an underscore-safe form of a validated kebab-case deployment name.
func Identifier(deploymentName string) string {
	return strings.ReplaceAll(deploymentName, "-", "_")
}

// Title renders a deployment name as a human-readable display name.
func Title(deploymentName string) string {
	words := strings.Split(deploymentName, "-")
	for index, word := range words {
		// Preserve spacing cleanly by skipping empty segments from leading/repeated hyphens.
		if word == "" {
			continue
		}
		letters := []rune(word)
		letters[0] = unicode.ToUpper(letters[0])
		words[index] = string(letters)
	}
	return strings.Join(words, " ")
}
