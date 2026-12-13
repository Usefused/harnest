// nightly_reconcile: a Go cron job that owns its own queued task.

package cron

import "github.com/usefused/harnest/sdk/go/unit"

// Reconcile yesterday's refunds with the payment provider.
var NightlyReconcile = unit.Cron("0 2 * * *", func(ctx *unit.Ctx) (any, error) {
	ctx.Log("info", "reconciling refunds")
	return map[string]int{"checked": 0}, nil
}).MaxRetries(2)
