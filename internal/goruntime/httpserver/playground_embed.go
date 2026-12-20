//go:build !harnest_slim || harnest_Playground

// Package httpserver embeds browser assets only in Playground-enabled launchers.
package httpserver

import playground "harnest.dev/harnest/src/harnest/_playground"

// init supplies the packaged UI when the caller has no filesystem override.
func init() { embeddedPlayground = playground.Files }
