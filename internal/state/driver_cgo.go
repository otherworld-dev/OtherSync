//go:build (android && amd64) || cgosqlite

package state

import _ "github.com/mattn/go-sqlite3"

// driverName is the database/sql driver the store opens: SQLite's own C code,
// built with cgo. Only 64-bit x86 Android uses it. The pure-Go driver runs on a
// port of musl that makes the old x86_64 system calls (lstat, mkdir, open and
// so on), and Android kills an app for making them. The C code goes through
// Android's own libc, which doesn't.
//
// Both drivers read and write the same database file. The cgosqlite tag selects
// this one on any platform, to run the tests against it:
// CGO_ENABLED=1 go test -tags cgosqlite ./internal/state
const driverName = "sqlite3"
