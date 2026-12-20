// Tool defer_task queues background_note using the unit effect protocol.
package tools

import "github.com/usefused/harnest/sdk/go/unit"

// DeferTaskInput carries the note text forwarded to the background task.
type DeferTaskInput struct {
	Note string `json:"note" desc:"Note text to defer"`
}

// DeferTask asks Harnest to queue background_note after this tool succeeds.
var DeferTask = unit.Tool(func(ctx *unit.Ctx, in DeferTaskInput) (any, error) {
	ctx.DeferTask("background_note", map[string]string{"note": in.Note})
	return map[string]string{"status": "queued"}, nil
})
