//go:build !(android && amd64) && !cgosqlite

package state

import _ "modernc.org/sqlite"

// driverName is the database/sql driver the store opens: the pure-Go one, so
// the project cross-compiles without cgo.
const driverName = "sqlite"
