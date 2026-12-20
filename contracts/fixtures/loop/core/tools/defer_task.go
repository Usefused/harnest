// Tool defer_task queues background_note using the native Harnest effect protocol.
package tools

import "github.com/usefused/harnest/sdk/go/harnest"

// DeferTaskInput carries the note text forwarded to the background task.
type DeferTaskInput struct {
	Note string `json:"note" desc:"Note text to defer"`
}

// DeferTask asks Harnest to queue background_note after this tool succeeds.
var DeferTask = harnest.NewTool(func(ctx *harnest.Ctx, in DeferTaskInput) (any, error) {
	ctx.DeferTask("background_note", map[string]string{"note": in.Note})
	return map[string]string{"status": "queued"}, nil
})
