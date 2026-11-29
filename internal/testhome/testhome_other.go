//go:build !unix

package testhome

// The machine-wide sweeps this package keeps tests away from are Unix
// process-group and Unix-socket sweeps; there is nothing to isolate elsewhere.
