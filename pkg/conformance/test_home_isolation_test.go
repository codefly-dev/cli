package conformance

import (
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
)

const (
	testHomePackage     = "github.com/codefly-dev/cli/internal/testhome"
	processGroupPackage = "github.com/codefly-dev/cli/pkg/processgroup"
)

// A test binary that links the process-group sweep can run it: it is
// machine-wide, it finds its records through the user's home, and it
// terminates groups whose owner is gone. Such a binary must run with a home of
// its own (internal/testhome), or a test is one call away from the developer's
// processes. The rule is on what a binary links rather than on what its tests
// call today, so that a new call needs no one to remember.
//
// An exemption says why the linked sweep cannot run.
var testHomeExemptions = map[string]string{
	// Reads processgroup.LaunchWorkspaceEnv, a constant, and asserts the exact
	// environment its re-executed binary inherits, which the isolation marker
	// would be part of.
	"github.com/codefly-dev/cli/internal/testenv": "constant only",
	// The package under which the rule is defined: it starts no process group.
	testHomePackage: "defines the isolation",
}

func TestEveryTestBinaryThatCanSweepProcessesIsolatesItsHome(t *testing.T) {
	// One listing: a package's own line carries what its tests import, and the
	// line of its test binary carries everything that binary links.
	command := exec.Command("go", "list", "-test", "-f",
		`{{.ImportPath}}|{{.ForTest}}|{{join .TestImports ","}},{{join .XTestImports ","}}|{{join .Deps ","}}`, "./...")
	command.Dir = repositoryRoot(t)
	command.Stderr = os.Stderr
	output, err := command.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}

	imports := map[string]string{}
	links := map[string]bool{}
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		fields := strings.SplitN(line, "|", 4)
		if len(fields) != 4 {
			t.Fatalf("unexpected go list line: %q", line)
		}
		path, forTest, testImports, deps := fields[0], fields[1], fields[2], fields[3]
		if forTest == "" {
			if !strings.Contains(path, " ") && !strings.HasSuffix(path, ".test") {
				imports[path] = "," + testImports + ","
			}
			continue
		}
		// A dependency rebuilt for the test is listed as "path [pkg.test]".
		for _, dep := range strings.Split(deps, ",") {
			if dep == processGroupPackage || strings.HasPrefix(dep, processGroupPackage+" ") {
				links[forTest] = true
			}
		}
		// The package's own tests are part of its test binary.
		if forTest == processGroupPackage {
			links[forTest] = true
		}
	}
	if len(links) < 10 {
		t.Fatalf("only %d test binaries link %s; the listing no longer says what this test reads from it", len(links), processGroupPackage)
	}

	var missing, stale []string
	for path := range links {
		isolated := strings.Contains(imports[path], ","+testHomePackage+",")
		_, exempt := testHomeExemptions[path]
		switch {
		case !isolated && !exempt:
			missing = append(missing, path)
		case isolated && exempt:
			stale = append(stale, path)
		}
	}
	for path := range testHomeExemptions {
		if !links[path] && path != testHomePackage {
			stale = append(stale, path)
		}
	}
	sort.Strings(missing)
	sort.Strings(stale)
	for _, path := range missing {
		t.Errorf("%s: its test binary links the machine-wide process-group sweep and runs with the developer's home; add a test file importing _ %q", path, testHomePackage)
	}
	for _, path := range stale {
		t.Errorf("%s: exempted from home isolation, but it is isolated or no longer links the sweep; remove the exemption", path)
	}
}
