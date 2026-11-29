// Package testrace keeps the processes a test binary starts from sleeping a
// second on their way out.
//
// A binary built with -race sleeps one second when it exits with status 0, so
// that a late report has time to print. The suites here start race-built
// processes by the hundred and wait for each: their own binary re-executed as
// a helper, and the protocol peer standing in for an agent. Every one of those
// waits paid the second.
//
// Import it for its side effect from a test file, or from a package only tests
// use:
//
//	import _ "github.com/codefly-dev/cli/internal/testrace"
//
// It adds atexit_sleep_ms=0 to GORACE in this process's environment. The race
// runtime reads GORACE once, when a process starts, so the test binary itself
// has already read its own and keeps the pause: what its goroutines race on at
// exit is reported as before. Only the processes it starts afterwards inherit
// the option. What is given up is a report that would have appeared only in
// the last second of one of those.
//
// Options already in GORACE are kept (halt_on_error, log_path, ...); the
// option is appended, and a later option wins.
package testrace

import (
	"os"
	"strings"
)

const (
	variable = "GORACE"
	noPause  = "atexit_sleep_ms=0"
)

func init() {
	_ = os.Setenv(variable, Value(os.Getenv(variable)))
}

// Value is the GORACE a started process gets, given this process's own.
func Value(current string) string {
	current = strings.TrimSpace(current)
	switch {
	case current == "":
		return noPause
	case strings.HasSuffix(current, noPause):
		return current
	}
	return current + " " + noPause
}
