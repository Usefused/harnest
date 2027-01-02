// App-level describe.app support: optional app description provider, stable
// failure kinds, and the RunWith entry point (see sdk/protocol/PROTOCOL.md).
package unit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	// KindUnsupportedOp is the failure kind for an op this library does not implement.
	KindUnsupportedOp = "unsupported_op"
	// KindUnsupportedVersion is the failure kind for a protocol version this library does not speak.
	KindUnsupportedVersion = "unsupported_version"
	// KindAppDescription is the failure kind when the app description provider fails.
	KindAppDescription = "app_description_failed"
)

// Option tunes optional protocol behaviour of RunWith.
type Option func(*dispatcher)

// WithAppDescription registers the provider that answers describe.app. The
// provider returns any JSON-serialisable value shaped like the AppDescription
// in sdk/protocol/PROTOCOL.md; returning nil reports app as null. Without this
// option a worker is unit-only and answers describe.app with app: null.
func WithAppDescription(provider func() (any, error)) Option {
	return func(d *dispatcher) { d.appDescription = provider }
}

// RunWith serves the registered units like Run, applying options such as
// WithAppDescription.
func RunWith(options []Option, units ...Registration) {
	// A transport failure is fatal for the worker; Harnest restarts or reports it.
	if err := Serve(os.Stdin, os.Stdout, options, units...); err != nil {
		os.Stderr.WriteString("harnest unit: " + err.Error() + "\n")
		os.Exit(1)
	}
}

// Serve runs the protocol loop over arbitrary streams until in reaches EOF.
// It is the testable core of Run and RunWith; unit logs still go to stderr.
func Serve(in io.Reader, out io.Writer, options []Option, units ...Registration) error {
	return serve(newDispatcher(units, os.Stderr, options...), in, out)
}

// describeApp answers describe.app: the unit catalogue plus the app description.
func (d *dispatcher) describeApp(id string) response {
	base := d.describe(id)
	// Unit declaration problems fail describe.app exactly as they fail describe.
	if base.Failed != nil {
		return base
	}
	app, err := d.appJSON()
	// A broken provider must fail loudly rather than advertise a unit-only worker.
	if err != nil {
		return failedKind(id, fmt.Errorf("app description failed: %w", err), KindAppDescription)
	}
	base.Describe.App = &app
	return base
}

// appJSON runs the provider (if any) and encodes its value, mapping nil to null.
func (d *dispatcher) appJSON() (raw json.RawMessage, err error) {
	// Unit-only workers have no provider and report a null app.
	if d.appDescription == nil {
		return json.RawMessage("null"), nil
	}
	// A panicking provider becomes an ordinary error instead of killing the worker.
	defer func() {
		if value := recover(); value != nil {
			raw, err = nil, fmt.Errorf("provider panicked: %v", value)
		}
	}()
	value, err := d.appDescription()
	if err != nil {
		return nil, err
	}
	return encodeNoEscape(value)
}

// encodeNoEscape marshals value without HTML escaping and without a trailing newline.
func encodeNoEscape(value any) (json.RawMessage, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	// Encoding failures (channels, cycles, NaN) are reported to the caller.
	if err := encoder.Encode(value); err != nil {
		return nil, fmt.Errorf("not JSON-serialisable: %w", err)
	}
	return json.RawMessage(strings.TrimRight(buffer.String(), "\n")), nil
}

// failedKind builds a non-retryable failed response carrying a stable kind.
func failedKind(id string, err error, kind string) response {
	return response{V: protocolVersion, ID: id, Failed: &failure{Message: err.Error(), Kind: kind}}
}
