// Task background_note records a deferred note in the loop task runtime.
package tasks

import "github.com/usefused/harnest/sdk/go/harnest"

// BackgroundNoteInput carries the deferred note payload.
type BackgroundNoteInput struct {
	Note string `json:"note" desc:"Note text to record"`
}

// BackgroundNote completes immediately with the submitted note payload.
var BackgroundNote = harnest.NewTask(func(_ *harnest.Ctx, in BackgroundNoteInput) (any, error) {
	return map[string]string{"note": in.Note, "status": "completed"}, nil
}).Queue("default").MaxRetries(1)
