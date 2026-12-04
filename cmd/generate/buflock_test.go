package generate

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// writeTestBufLock commits testdata/buflock/name as protoDir's buf.lock: a
// real lock buf wrote, pinning fixed commits, so a fixture resolves the same
// dependencies whatever the registry serves today.
func writeTestBufLock(t *testing.T, protoDir, name string) {
	t.Helper()
	lock, err := os.ReadFile(filepath.Join("testdata", "buflock", name))
	require.NoError(t, err)
	writeTestFile(t, filepath.Join(protoDir, "buf.lock"), string(lock))
}

func TestVerifyBufLock(t *testing.T) {
	const protovalidate = "buf.build/bufbuild/protovalidate"
	cases := []struct {
		name     string
		bufYAML  string
		lock     string
		noLock   bool
		unpinned []string
	}{
		{name: "no buf.yaml"},
		{name: "no deps", bufYAML: "version: v2\nmodules:\n  - path: .\n"},
		{name: "v2 lock pins the dep", bufYAML: "version: v2\ndeps:\n  - " + protovalidate + "\n", lock: "protovalidate-511051f7.v2.lock"},
		{name: "v1 lock pins every dep, a ref is ignored", bufYAML: "version: v1\ndeps:\n  - buf.build/googleapis/googleapis\n  - " + protovalidate + ":v1.0.0\n", lock: "googleapis-protovalidate.v1.lock"},
		{name: "no lock", bufYAML: "version: v2\ndeps:\n  - " + protovalidate + "\n", noLock: true, unpinned: []string{protovalidate}},
		{name: "stale lock", bufYAML: "version: v1\ndeps:\n  - buf.build/googleapis/googleapis\n  - " + protovalidate + "\n", lock: "googleapis.v1.lock", unpinned: []string{protovalidate}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.bufYAML != "" {
				writeTestFile(t, filepath.Join(dir, "buf.yaml"), tc.bufYAML)
			}
			if tc.lock != "" {
				writeTestBufLock(t, dir, tc.lock)
			}
			err := verifyBufLock(dir)
			if tc.unpinned == nil {
				require.NoError(t, err)
				return
			}
			var lockErr *bufLockError
			require.ErrorAs(t, err, &lockErr)
			require.Equal(t, tc.noLock, lockErr.NoLock)
			require.Equal(t, tc.unpinned, lockErr.Unpinned)
			require.Contains(t, err.Error(), "codefly generate proto --update-deps")
		})
	}
}

// Contract generation never resolves a dependency the committed lock does not
// pin: a tree with dependencies and no lock is refused before buf runs, rather
// than built against whatever the registry serves (#1444).
func TestCompileProtoDirRefusesATreeWithoutItsLock(t *testing.T) {
	dir := t.TempDir()
	writeTestFile(t, filepath.Join(dir, "buf.yaml"), "version: v2\ndeps:\n  - buf.build/bufbuild/protovalidate\n")
	_, _, err := compileProtoDir(t.Context(), dir, false)
	var lockErr *bufLockError
	require.ErrorAs(t, err, &lockErr)
	require.True(t, lockErr.NoLock)
	_, statErr := os.Stat(filepath.Join(dir, "buf.lock"))
	require.True(t, errors.Is(statErr, os.ErrNotExist), "a refused tree gains no lock")
}

// `generate proto` moves the lock only when asked, or to create the lock a
// tree with dependencies has never had.
func TestProtoDependencyUpdate(t *testing.T) {
	bufYAML := "version: v2\ndeps:\n  - buf.build/bufbuild/protovalidate\n"
	t.Run("a pinning lock is used as committed", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, "buf.yaml"), bufYAML)
		writeTestBufLock(t, dir, "protovalidate-511051f7.v2.lock")
		update, err := protoDependencyUpdate(dir, false)
		require.NoError(t, err)
		require.False(t, update)
	})
	t.Run("--update-deps updates", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, "buf.yaml"), bufYAML)
		writeTestBufLock(t, dir, "protovalidate-511051f7.v2.lock")
		update, err := protoDependencyUpdate(dir, true)
		require.NoError(t, err)
		require.True(t, update)
	})
	t.Run("a missing lock is created", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, "buf.yaml"), bufYAML)
		update, err := protoDependencyUpdate(dir, false)
		require.NoError(t, err)
		require.True(t, update)
	})
	t.Run("a stale lock is an error", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, "buf.yaml"), "version: v1\ndeps:\n  - buf.build/googleapis/googleapis\n  - buf.build/bufbuild/protovalidate\n")
		writeTestBufLock(t, dir, "googleapis.v1.lock")
		_, err := protoDependencyUpdate(dir, false)
		var lockErr *bufLockError
		require.ErrorAs(t, err, &lockErr)
		require.False(t, lockErr.NoLock)
	})
	t.Run("no deps, nothing to resolve", func(t *testing.T) {
		dir := t.TempDir()
		writeTestFile(t, filepath.Join(dir, "buf.yaml"), "version: v2\n")
		update, err := protoDependencyUpdate(dir, false)
		require.NoError(t, err)
		require.False(t, update)
	})
}
