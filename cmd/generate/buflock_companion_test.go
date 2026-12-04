//go:build proto_companion_required

package generate

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// pinnedProtovalidateTree writes a proto tree importing protovalidate whose
// committed buf.lock pins commit 511051f7, older than the registry's newest:
// the module-platform-host shape that drifted in #1444.
func pinnedProtovalidateTree(t *testing.T) (dir string, lock []byte) {
	t.Helper()
	dir = t.TempDir()
	writeTestFile(t, filepath.Join(dir, "buf.yaml"), "version: v2\ndeps:\n  - buf.build/bufbuild/protovalidate\n")
	writeTestBufLock(t, dir, "protovalidate-511051f7.v2.lock")
	writeTestFile(t, filepath.Join(dir, "acme", "v1", "item.proto"), `syntax = "proto3";
package acme.v1;
option go_package = "example.com/acme/gen;gen";
import "buf/validate/validate.proto";
message Item { string id = 1 [(buf.validate.field).string.uuid = true]; }
`)
	lock, err := os.ReadFile(filepath.Join(dir, "buf.lock"))
	require.NoError(t, err)
	return dir, lock
}

// The contract carries protovalidate as the lock pins it. Commit 511051f7
// documents the uuid rule against RFC 4122; the commits after it moved that
// text to RFC 9562, which is what an unpinned resolution compiled in.
func TestContractResolvesDependenciesFromTheCommittedLock(t *testing.T) {
	dir, lock := pinnedProtovalidateTree(t)
	first, err := buildDescriptorSet(t.Context(), dir)
	require.NoError(t, err)
	require.True(t, bytes.Contains(first, []byte("RFC 4122")), "the contract must carry protovalidate at the pinned commit")
	require.False(t, bytes.Contains(first, []byte("RFC 9562")), "the contract carries a protovalidate newer than buf.lock pins")
	second, err := buildDescriptorSet(t.Context(), dir)
	require.NoError(t, err)
	require.True(t, bytes.Equal(first, second), "an unchanged tree builds the same contract")
	after, err := os.ReadFile(filepath.Join(dir, "buf.lock"))
	require.NoError(t, err)
	require.Equal(t, lock, after)
}

// `generate proto` leaves a pinning lock as committed; --update-deps is the
// one way to move it.
func TestGenerateProtoKeepsTheCommittedLock(t *testing.T) {
	dir, lock := pinnedProtovalidateTree(t)
	writeTestFile(t, filepath.Join(dir, "buf.gen.yaml"), `version: v2
plugins:
  - local: protoc-gen-go
    out: gen
    opt: paths=source_relative
`)
	oldTemplate, oldLocal, oldPaths, oldUpdate := protoTemplate, protoLocal, protoPaths, protoUpdateDeps
	t.Cleanup(func() {
		protoTemplate, protoLocal, protoPaths, protoUpdateDeps = oldTemplate, oldLocal, oldPaths, oldUpdate
	})
	protoTemplate, protoLocal, protoPaths, protoUpdateDeps = "", false, nil, false
	require.NoError(t, generateProtoCode(t.Context(), dir, dir))
	_, err := os.Stat(filepath.Join(dir, "gen", "acme", "v1", "item.pb.go"))
	require.NoError(t, err)
	after, err := os.ReadFile(filepath.Join(dir, "buf.lock"))
	require.NoError(t, err)
	require.Equal(t, lock, after)
}

// A tree that declares dependencies and has never had a lock gets one written,
// to commit, rather than an error on its first generation.
func TestGenerateProtoCreatesAMissingLock(t *testing.T) {
	dir, _ := pinnedProtovalidateTree(t)
	require.NoError(t, os.Remove(filepath.Join(dir, "buf.lock")))
	writeTestFile(t, filepath.Join(dir, "buf.gen.yaml"), `version: v2
plugins:
  - local: protoc-gen-go
    out: gen
    opt: paths=source_relative
`)
	oldTemplate, oldLocal, oldPaths, oldUpdate := protoTemplate, protoLocal, protoPaths, protoUpdateDeps
	t.Cleanup(func() {
		protoTemplate, protoLocal, protoPaths, protoUpdateDeps = oldTemplate, oldLocal, oldPaths, oldUpdate
	})
	protoTemplate, protoLocal, protoPaths, protoUpdateDeps = "", false, nil, false
	require.NoError(t, generateProtoCode(t.Context(), dir, dir))
	require.NoError(t, verifyBufLock(dir))
}
