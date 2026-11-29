// Package testhome gives a test binary a home and a temporary directory of its
// own.
//
// A good part of what the CLI does is machine-wide by design. The stale
// process-group sweep (pkg/processgroup, and core's registry under it) finds
// its records through os.UserHomeDir, not CODEFLY_HOME, and terminates groups
// whose owner is gone; every engine.NewWorkspaceHost runs it, and so does every
// MCP server, control plane and `codefly run` built on one. The agent socket
// sweep works on os.TempDir. A test that reaches either with the developer's
// own HOME and TMPDIR is working on the developer's processes: two runs of
// pkg/control and pkg/mcp did exactly that before this package existed.
//
// Import it for its side effect from one test file of every package whose test
// binary links pkg/processgroup:
//
//	import _ "github.com/codefly-dev/cli/internal/testhome"
//
// pkg/conformance's TestEveryTestBinaryThatCanSweepProcessesIsolatesItsHome
// holds that list complete, so a new package cannot be added without it.
//
// What moves: HOME and TMPDIR point into a directory of this test binary's
// own, and CODEFLY_HOME and the XDG base directories are unset so they follow
// HOME. What stays: the Go caches and settings (GOCACHE, GOMODCACHE, GOPATH,
// GOENV), the Docker client configuration and the npm cache are pinned to
// where they were, because the tests build peers and helper binaries and must
// keep doing it from warm caches.
//
// What a test sets on purpose is kept, in the test and in what it starts: the
// first binary to isolate marks the environment, and a child that finds the
// mark (a test binary re-executed as a helper process) changes nothing.
package testhome

// Isolated marks an environment this package has already isolated. Its value
// is the directory holding the home and the temporary directory.
const Isolated = "CODEFLY_TEST_HOME_ISOLATED"
