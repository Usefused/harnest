// describe.app support: the language-neutral AppDescription shared by --emit-ir,
// --serve-units, and the in-process unit runner for Harnest by Fused.
package harnest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/usefused/harnest/sdk/go/internal/unit"
)

// AppDescription is the app field of a describe.app response. It flattens the
// IR-equivalent fields (apiVersion, metadata, entrypoint, models, agents, ...)
// next to the runtime capabilities. The IR (agent-ir.json) is every field
// except capabilities, serialised deterministically and stamped with Digest.
type AppDescription struct {
	IRDocument
	// Digest is "sha256:" plus the hash of the canonical IR JSON (this
	// description minus digest and capabilities).
	Digest       string          `json:"digest,omitempty"`
	Capabilities AppCapabilities `json:"capabilities"`
}

// Description derives the describe.app payload from the manifest --emit-ir prints,
// so both outputs always come from one BuildManifest call.
func (m *AppManifest) Description() (*AppDescription, error) {
	digest, err := irDigest(m.IR)
	// A digest failure means the IR is not JSON-serialisable; surface it.
	if err != nil {
		return nil, err
	}
	return &AppDescription{IRDocument: m.IR, Digest: digest, Capabilities: m.Capabilities}, nil
}

// BuildAppDescription compiles root and everything registered on r into the
// describe.app payload.
func (r *Registry) BuildAppDescription(root any) (*AppDescription, error) {
	manifest, err := r.BuildManifest(root)
	// Propagate lowering errors exactly as --emit-ir does.
	if err != nil {
		return nil, err
	}
	return manifest.Description()
}

// AppDescriptionProvider adapts BuildAppDescription for unit.WithAppDescription.
func (r *Registry) AppDescriptionProvider(root any) func() (any, error) {
	return func() (any, error) { return r.BuildAppDescription(root) }
}

// irDigest hashes doc as sorted-key compact JSON, matching the Python IR
// emitter's canonical form (sorted keys, no spaces, unescaped UTF-8).
func irDigest(doc IRDocument) (string, error) {
	encoded, err := encodeCompact(doc)
	if err != nil {
		return "", err
	}
	var generic any
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	// UseNumber keeps numeric text exactly as the IR emitted it.
	decoder.UseNumber()
	if err := decoder.Decode(&generic); err != nil {
		return "", fmt.Errorf("harnest: canonicalise IR: %w", err)
	}
	// Re-encoding the generic tree sorts every object's keys.
	canonical, err := encodeCompact(generic)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// encodeCompact marshals value without HTML escaping or a trailing newline.
func encodeCompact(value any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	// Surface unserialisable values (channels, NaN) to the caller.
	if err := encoder.Encode(value); err != nil {
		return nil, fmt.Errorf("harnest: encode JSON: %w", err)
	}
	return []byte(strings.TrimRight(buffer.String(), "\n")), nil
}

// serveUnitsLoop runs this program as a protocol worker over stdin/stdout:
// every registered unit plus describe.app backed by BuildAppDescription.
func (r *Registry) serveUnitsLoop(root any, in io.Reader, out io.Writer) error {
	// Register root-owned tools first so they appear in the describe catalogue.
	if err := r.registerRootResources(root); err != nil {
		return err
	}
	registrations, _ := collectUnitRegistrations(r)
	options := []unit.Option{unit.WithAppDescription(r.AppDescriptionProvider(root))}
	return unit.Serve(in, out, options, registrations...)
}

// serveUnitsContext runs serveUnitsLoop and stops waiting when ctx ends.
func (r *Registry) serveUnitsContext(ctx context.Context, root any, in io.Reader, out io.Writer) error {
	done := make(chan error, 1)
	go func() { done <- r.serveUnitsLoop(root, in, out) }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		// Cancellation abandons the blocked stdin read; the process is exiting anyway.
		return ctx.Err()
	}
}
