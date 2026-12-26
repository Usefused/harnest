// Package main verifies the Go fixture in a fresh in-process runtime.
package main

import (
	"context"
	"harnest.dev/harnest/cmd/harnest/testdata/parity"
	"harnest.dev/harnest/embedded"
	"io"
	"net/http"
	"os"
	"strings"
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
	streamed, ui := false, false
	result, err := rt.Run(ctx, embedded.RunRequest{SessionID: "s", UserID: "ada", Input: "hello"}, func(e embedded.StreamEvent) {
		streamed = streamed || e.Type == "text.delta"
		ui = ui || e.Type == "ui.event"
	})
	// A streaming provider must also support callers without a listener.
	plain, plainErr := rt.Run(ctx, embedded.RunRequest{SessionID: "second", UserID: "ada", Input: "hello"}, nil)
	checkListener(rt)
	checkEvaluation(ctx, rt)
	checkFormats(ctx, rt)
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
	if !streamed || !ui || result.OutputText != "answer!" {
		panic(result.OutputText + " " + result.ErrorMessage)
	}
}

// checkFormats requires the same terminal status and streamed deltas as the project CLI.
func checkFormats(ctx context.Context, rt *embedded.Runtime) {
	for _, format := range []string{"text", "json", "ndjson"} {
		var out strings.Builder
		err := rt.RunTo(ctx, embedded.RunRequest{SessionID: "s", UserID: "ada", Input: "hello"}, format, &out)
		// Require emission of a final answer for all formats.
		if err != nil || !strings.Contains(out.String(), "answer!") {
			panic("missing " + format + " answer")
		}
		// Event lines are reserved for NDJSON.
		if strings.Contains(out.String(), "text.delta") != (format == "ndjson") {
			panic("unexpected " + format + " stream")
		}
	}
}

// checkEvaluation exercises offline scoring against the live Go host after normal turns.
func checkEvaluation(ctx context.Context, rt *embedded.Runtime) {
	report, err := rt.Evaluate(ctx, embedded.Evaluation{Set: []byte(os.Getenv("PARITY_SET")), UserID: "ada", Config: embedded.EvaluationConfig{Trajectory: "strict"}})
	// Require an actual evaluated case instead of an empty success.
	if err != nil || report.Trajectory != "strict" || report.Summary.PassedCases != 1 {
		panic("offline evaluation failed")
	}
}

// checkListener verifies a real HTTP request reaches the embedded application provider.
func checkListener(rt *embedded.Runtime) {
	base, err := rt.Serve(embedded.ListenOptions{})
	// Failure to bind a loopback socket is a parity failure.
	if err != nil {
		panic(err)
	}
	request, err := http.NewRequest("GET", base+"/fixture", nil)
	// Require a valid URL from the listener.
	if err != nil {
		panic(err)
	}
	request.Header.Set("X-User", "ada")
	response, err := http.DefaultClient.Do(request)
	// Connection errors must not be hidden by the direct runner.
	if err != nil {
		panic(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	// Status and response bytes both cross the provider boundary.
	if err != nil || response.StatusCode != 201 || string(data) != "ok" {
		panic("embedded route failed: " + string(data))
	}
	checkHTTPRun(base)
}

// checkHTTPRun triggers the embedded worker's online scoring and delivery.
func checkHTTPRun(base string) {
	request, err := http.NewRequest("POST", base+"/responses", strings.NewReader(`{"sessionId":"s","input":"hello"}`))
	// Require the same authentication and body as the compiled host.
	if err != nil {
		panic(err)
	}
	request.Header.Set("X-User", "ada")
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	// A dropped connection is a failed turn.
	if err != nil {
		panic(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	// A terminal error can be represented inside an HTTP success response.
	if err != nil || response.StatusCode != 200 || !strings.Contains(string(data), "answer!") {
		panic("embedded HTTP turn failed: " + string(data))
	}
}
