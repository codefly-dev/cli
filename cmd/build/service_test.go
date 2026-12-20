package build

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codefly-dev/cli/pkg/orchestration"
	"github.com/stretchr/testify/require"
)

func TestServiceCommandReturnsErrorsThroughCobra(t *testing.T) {
	if ServiceCmd.RunE == nil || ServiceCmd.Run != nil {
		t.Fatal("build service command is not exclusively RunE")
	}
	if err := ServiceCmd.Args(ServiceCmd, []string{"one", "two"}); err == nil {
		t.Fatal("build service accepted two service names")
	}
}

func TestModuleCommandReturnsErrorsThroughCobra(t *testing.T) {
	if ModuleCmd.RunE == nil || ModuleCmd.Run != nil {
		t.Fatal("build module command is not exclusively RunE")
	}
	if err := ModuleCmd.Args(ModuleCmd, []string{"one", "two"}); err == nil {
		t.Fatal("build module accepted two module names")
	}
}

func TestServiceMetadata(t *testing.T) {
	path := filepath.Join(t.TempDir(), "receipt.json")
	receipt := orchestration.PushedImage{Image: "registry.example/prefix/preview/web:0.0.0", Digest: "sha256:" + strings.Repeat("b", 64)}
	require.NoError(t, writeMetadata(t.Context(), path, receipt))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.JSONEq(t, `{"image":"registry.example/prefix/preview/web:0.0.0","digest":"`+receipt.Digest+`"}`, string(data))
	require.Error(t, writeMetadata(t.Context(), t.TempDir(), receipt))
}

func TestServiceMetadataRequiresPush(t *testing.T) {
	flag := ServiceCmd.Flags().Lookup("metadata-file")
	require.NotNil(t, flag)
	oldPath, oldPush, changed := metadataFile, push, flag.Changed
	t.Cleanup(func() { metadataFile, push, flag.Changed = oldPath, oldPush, changed })
	push = false
	path := filepath.Join(t.TempDir(), "receipt.json")
	require.NoError(t, ServiceCmd.Flags().Set("metadata-file", path))
	require.ErrorContains(t, ServiceCmd.RunE(ServiceCmd, nil), "requires --push")
	require.NoFileExists(t, path)
}
