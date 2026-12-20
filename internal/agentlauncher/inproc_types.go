// Types for linking authored Go packages directly into a single in-process Harnest launcher executable.
package agentlauncher

// InProcessGoApp supplies a staged Go module directory and generated cmd/harnest-agent overlay file for single-binary compilation.
type InProcessGoApp struct {
	ModuleDir         string
	MainOverlaySource string
}
