package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/codefly-dev/core/composition"
	"github.com/stretchr/testify/require"
)

func TestLocalNpmOnlyAcceptsTheComposersGeneratedCandidate(t *testing.T) {
	root := t.TempDir()
	t.Setenv("CODEFLY_COMPOSITION_PROJECTION", root)
	_, err := stagedFrontendProject()
	require.ErrorContains(t, err, "requires a Core composition candidate")
	projection := filepath.Join(root, ".candidate-test")
	code := filepath.Join(projection, "services", "frontend", "code")
	require.NoError(t, os.MkdirAll(code, 0700))
	input := filepath.Join(projection, composition.CompositionInputName)
	require.NoError(t, os.MkdirAll(filepath.Dir(input), 0700))
	t.Setenv("CODEFLY_COMPOSITION_INPUT", input)
	t.Setenv("CODEFLY_COMPOSITION_PROJECTION", projection)
	data, err := json.Marshal(composition.CompositionInput{Schema: "codefly/composition-input/v1", Projection: projection, Namespace: &composition.Namespace{ProjectionDir: filepath.Join(root, "final")}})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(input, data, 0600))
	got, err := stagedFrontendProject()
	require.NoError(t, err)
	want, err := filepath.EvalSymlinks(code)
	require.NoError(t, err)
	require.Equal(t, want, got)
	require.NoError(t, os.Remove(code))
	require.NoError(t, os.Symlink(root, code))
	_, err = stagedFrontendProject()
	require.ErrorContains(t, err, "inside the candidate")
}
