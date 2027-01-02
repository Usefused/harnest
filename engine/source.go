// Lets the CLI load an agent whose content lives partly outside its own folder, such as one made from a pack.

package engine

import "sync/atomic"

// SourceResolver maps the folder that a user edits to the folder that holds the complete agent.
// It returns the same folder for an ordinary agent.
type SourceResolver func(project string) (string, error)

var sourceResolver atomic.Pointer[SourceResolver]

// SetSourceResolver installs the resolver that LoadBundle uses. Without one, every folder is complete.
func SetSourceResolver(resolver SourceResolver) {
	sourceResolver.Store(&resolver)
}

// resolveSource returns the canonical folder that LoadBundle must read for project.
func resolveSource(project string) (string, error) {
	resolver := sourceResolver.Load()
	// Library callers and tests load folders directly.
	if resolver == nil || *resolver == nil {
		return project, nil
	}
	source, err := (*resolver)(project)
	if err != nil || source == project {
		return project, err
	}
	return resolveBundleDirectory(source)
}
