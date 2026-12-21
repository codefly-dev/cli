package solutionrun

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSourceStatisticsRejectIncompleteCheckout(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, exec.Command("git", "-C", dir, "init", "-q").Run())
	path := filepath.Join(dir, "service.go")
	require.NoError(t, os.WriteFile(path, []byte("package server\n"), 0o600))
	require.NoError(t, exec.Command("git", "-C", dir, "add", "service.go").Run())
	require.NoError(t, exec.Command("git", "-C", dir, "update-index", "--skip-worktree", "service.go").Run())
	require.NoError(t, os.Remove(path))
	_, err := SourceStatistics(t.Context(), dir)
	require.ErrorContains(t, err, "service.go")
}

func TestReleaseSourceStatistics(t *testing.T) {
	root := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"config", "core.excludesfile", os.DevNull}} {
		if err := exec.Command("git", append([]string{"-C", root}, args...)...).Run(); err != nil {
			t.Fatal(err)
		}
	}
	for path, body := range map[string]string{
		"unit/contracts/api/billing/grpc/proto/billing.proto": "message Bill {}",
		"unit/.gitignore": "dist/", "unit/main.go": "// skip\npackage main\nfunc main(){}", "unit/main_test.go": "package main",
		"unit/generated/code.go": "package gen", "unit/dist/out.js": "test()", "unit/.next/out.js": "test()", "sibling/main.go": "package main",
	} {
		f := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(f), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(body), 0644); err != nil {
			t.Fatal(err)
		}
	}
	stats, err := SourceStatistics(t.Context(), filepath.Join(root, "unit"))
	if err != nil {
		t.Fatal(err)
	}
	if len(stats.Languages) != 2 || stats.Languages[1].Generated != 1 || stats.Handwritten() != 2 || stats.Languages[0].Generated != 1 || stats.Languages[0].Tests != 1 {
		t.Fatalf("counts: %+v", stats)
	}
}

func TestReleasedStatisticsDistinguishMissingAndMalformed(t *testing.T) {
	dir := t.TempDir()
	stats, err := ReleasedStatistics(dir, "example/module", "1")
	if err != nil || stats != nil {
		t.Fatalf("old package: %v %v", stats, err)
	}
	file := filepath.Join(dir, StatisticsFile)
	if err = os.MkdirAll(filepath.Dir(file), 0755); err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		`{"package":"example/module","version":"1"}`,
		`{"package":"example/module","version":"1","source_stats":{"schema":"codefly/source-stats/v1","languages":null}}`,
		`{"package":"example/module","version":"1","source_stats":{"schema":"codefly/source-stats/v1","languages":[{"language":"go","handwritten":1,"generated":0}]}}`,
	} {
		if err = os.WriteFile(file, []byte(raw), 0644); err != nil {
			t.Fatal(err)
		}
		if _, err = ReleasedStatistics(dir, "example/module", "1"); err == nil {
			t.Fatalf("accepted %q", raw)
		}
	}
}
