//go:build !harnest_slim || harnest_SQLite

// Package store registers the SQLite driver only for agents that use SQLite storage.
package store

import _ "modernc.org/sqlite"
