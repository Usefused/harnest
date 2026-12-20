// Tool pick_color asks the connected client to choose a color from the given palette.
package tools

import "github.com/usefused/harnest/sdk/go/unit"

// PickColorInput names the palette presented to the connected client tool.
type PickColorInput struct {
	Palette string `json:"palette" desc:"Palette name for client color selection"`
}

// PickColor declares a client-hosted tool that pauses the run until the client replies.
var PickColor = unit.WithClientTool[PickColorInput]().ClientTool()
