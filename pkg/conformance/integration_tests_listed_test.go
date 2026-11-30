package conformance

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// integrationTestsNoWorkflowNames are the tests of integration-tagged files
// that no workflow selects, each with the reason. A test belongs here only
// when running it by name would prove nothing.
var integrationTestsNoWorkflowNames = map[string]string{
	"TestInterruptedGenerateHelper": "the child process TestAnInterruptedGenerateLeavesARecoverableContainer re-executes; it skips unless that test starts it",
}

var (
	integrationConstraint = regexp.MustCompile(`(?m)^//go:build .*\bintegration\b`)
	topLevelTest          = regexp.MustCompile(`(?m)^func (Test[A-Za-z0-9_]+)\(`)
)

// TestEveryIntegrationTestIsSelectedByAWorkflow holds that an
// integration-tagged test is run by name somewhere. The default lanes do not
// compile these files, and the tagged lanes select tests with -run, so a test
// nobody listed is neither run nor reported as skipped: it simply stops
// existing for CI. Three such tests guarded a persistent run's data and a
// run's network before this check.
func TestEveryIntegrationTestIsSelectedByAWorkflow(t *testing.T) {
	root := repositoryRoot(t)

	var selections strings.Builder
	for _, dir := range []string{".github/workflows", "scripts"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			payload, readErr := os.ReadFile(path)
			if readErr != nil {
				return readErr
			}
			selections.Write(payload)
			selections.WriteByte('\n')
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	selected := map[string]bool{}
	for _, name := range regexp.MustCompile(`\bTest[A-Za-z0-9_]+\b`).FindAllString(selections.String(), -1) {
		selected[name] = true
	}

	declared := map[string]string{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			switch entry.Name() {
			case ".git", "node_modules", "testdata":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		payload, readErr := os.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		if !integrationConstraint.Match(payload) {
			return nil
		}
		relative, relErr := filepath.Rel(root, path)
		if relErr != nil {
			return relErr
		}
		for _, match := range topLevelTest.FindAllSubmatch(payload, -1) {
			declared[string(match[1])] = filepath.ToSlash(relative)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(declared) == 0 {
		t.Fatal("found no integration-tagged test; the scan is broken")
	}

	var missing []string
	for name, file := range declared {
		if selected[name] {
			if reason, exempt := integrationTestsNoWorkflowNames[name]; exempt {
				t.Errorf("%s is exempt (%s) yet a workflow names it; drop the exemption", name, reason)
			}
			continue
		}
		if _, exempt := integrationTestsNoWorkflowNames[name]; exempt {
			continue
		}
		missing = append(missing, name+" ("+file+")")
	}
	for name := range integrationTestsNoWorkflowNames {
		if _, ok := declared[name]; !ok {
			t.Errorf("exemption %s names no integration-tagged test", name)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Fatalf("no workflow or script runs these integration-tagged tests by name, so CI never compiles them:\n  %s\nadd each to a required lane's -run, or to integrationTestsNoWorkflowNames with the reason", strings.Join(missing, "\n  "))
	}
}
