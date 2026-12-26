// Package main verifies the Go fixture in a fresh in-process runtime.
package main

import (
	"context"
	"harnest.dev/harnest/cmd/harnest/testdata/parity"
	"harnest.dev/harnest/embedded"
	"os"
)

// main requires both the streamed delta and the lifecycle-adjusted result.
func main() {
	agent.TracePath = os.Getenv("PARITY_TRACE")
	ctx := context.Background()
	rt, err := embedded.Start(ctx, agent.RootAgent, embedded.Options{BaseDir: os.Getenv("PARITY_TEMP")})
	// Registration errors are conformance failures.
	if err != nil {
		panic(err)
	}
	streamed := false
	result, err := rt.Run(ctx, embedded.RunRequest{SessionID: "s", UserID: "ada", Input: "hello"}, func(e embedded.StreamEvent) { streamed = streamed || e.Type == "text.delta" })
	// A streaming provider must also support callers without a listener.
	plain, plainErr := rt.Run(ctx, embedded.RunRequest{SessionID: "second", UserID: "ada", Input: "hello"}, nil)
	// Release resources while the application callbacks are alive.
	if closeErr := rt.Close(); closeErr != nil {
		panic(closeErr)
	}
	// Report failed turns before checking their content.
	if err != nil {
		panic(err)
	}
	// The provider can always emit a delta, even when there is no downstream subscriber.
	if plainErr != nil || plain.OutputText != "answer!" {
		panic("non-streaming model failed")
	}
	if !streamed || result.OutputText != "answer!" {
		panic(result.OutputText + " " + result.ErrorMessage)
	}
}
