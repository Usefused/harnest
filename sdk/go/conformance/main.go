// Command conformance serves the protocol conformance units so the shared
// fixtures in sdk/protocol/conformance can run against the Go library.
package main

import (
	"github.com/usefused/harnest/sdk/go/conformance/units"
	"github.com/usefused/harnest/sdk/go/unit"
)

func main() {
	unit.Run(units.All()...)
}
