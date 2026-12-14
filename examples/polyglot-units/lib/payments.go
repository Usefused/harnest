// Package lib holds Go code shared by this agent's units.
package lib

import "strings"

// RefundReference builds a stable reference for one refund call.
func RefundReference(orderID, callID string) string {
	if len(callID) > 8 {
		callID = callID[:8]
	}
	return "RF-" + strings.ToUpper(orderID) + "-" + callID
}
