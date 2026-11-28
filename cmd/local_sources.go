package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/codefly-dev/cli/cmd/common"
	"github.com/codefly-dev/core/discovery"
	"github.com/codefly-dev/core/localsource"
	"github.com/spf13/cobra"
)

var sourceRoot, sourceBranch string

// Child agents and build tools inherit the physical root, independently of
// which service directory Codefly changes into.
func configureLocalSources(cmd *cobra.Command) error {
	root, branch := os.Getenv(localsource.RootEnv), os.Getenv(localsource.BranchEnv)
	if cmd.Flags().Changed("source-root") {
		root = sourceRoot
	}
	if cmd.Flags().Changed("source-branch") {
		branch = sourceBranch
	}
	common.UseLocalSources(nil)
	if root == "" && branch == "" {
		return nil
	}
	if root == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		root, err = defaultSourceRoot(cwd)
		if err != nil {
			return err
		}
	}
	selection, err := localsource.Discover(cmd.Context(), root, branch)
	if err != nil {
		return err
	}
	cmd.SetContext(localsource.WithSelection(cmd.Context(), selection))
	common.UseLocalSources(selection)
	if err = os.Setenv(localsource.RootEnv, selection.Root); err != nil {
		return err
	}
	if err = os.Setenv(localsource.BranchEnv, selection.Branch); err != nil {
		return err
	}
	if err = os.Setenv("CODEFLY_AGENT_SOURCE", "local"); err != nil {
		return err
	}
	binary, err := os.Executable()
	if err != nil {
		return err
	}
	return os.Setenv("CODEFLY_BINARY", binary)
}

// A collection may itself live inside a larger unrelated Git checkout
// (for example the Runner cache). Prefer its immediate member worktrees.
func defaultSourceRoot(cwd string) (string, error) {
	if _, err := os.Lstat(filepath.Join(cwd, ".git")); err == nil {
		return filepath.Dir(cwd), nil
	}
	entries, err := os.ReadDir(cwd)
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		if entry.IsDir() {
			if _, err := os.Lstat(filepath.Join(cwd, entry.Name(), ".git")); err == nil {
				return cwd, nil
			}
		}
	}
	if checkout, found := discovery.Find(cwd, ".git", discovery.Repository); found {
		return filepath.Dir(checkout), nil
	}
	return cwd, nil
}

func requireSources(ctx context.Context) (*localsource.Selection, error) {
	s, err := localsource.FromEnv(ctx)
	if err == nil && s == nil {
		return nil, errors.New("select local checkouts with --source-branch and, outside the collection, --source-root")
	}
	return s, err
}

func newLocalSourcesCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use: "local-sources", Short: "Inspect the sibling checkouts selected for local development",
		Long:    "List the local checkouts Codefly will use. Each entry shows its repository, path, branch, commit, and whether it has uncommitted changes.",
		Example: "codefly --source-branch feature/revenge local-sources --json",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, err := requireSources(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(s)
			}
			return printSources(cmd.OutOrStdout(), s)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the branch, checkout paths, base commits and dirty flags as JSON")
	var directory string
	run := &cobra.Command{
		Use: "exec -- go <arguments...>", Short: "Run a native Go command against selected local source modules",
		Long:    "Run Go in the selected project using its reachable local modules. Separate the Go command from Codefly flags with --.",
		Example: "codefly --source-branch feature/revenge local-sources exec --dir module-directory/tools/assistant -- go build .",
		Args:    cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := validateGoInvocation(args); err != nil {
				return err
			}
			s, err := requireSources(cmd.Context())
			if err != nil {
				return err
			}
			dir, err := filepath.Abs(directory)
			if err != nil {
				return err
			}
			work, err := s.GoWorkspace(cmd.Context(), dir)
			if err != nil {
				return err
			}
			child := exec.CommandContext(cmd.Context(), "go", args[1:]...) //nolint:gosec // This command forwards explicit Go arguments without a shell.
			child.Dir = dir
			child.Env = append(child.Environ(), "GOWORK="+work, "GO111MODULE=on")
			child.Stdin = cmd.InOrStdin()
			child.Stdout = cmd.OutOrStdout()
			child.Stderr = cmd.ErrOrStderr()
			return child.Run()
		},
	}
	run.Flags().StringVar(&directory, "dir", ".", "Go source directory to build or run")
	cmd.AddCommand(run)
	return cmd
}

func printSources(w io.Writer, s *localsource.Selection) error {
	for _, r := range s.Checkouts {
		state := "clean"
		if r.Dirty {
			state = "modified"
		}
		if _, err := fmt.Fprintf(w, "%s %s %s %s %s\n", r.Repository, r.Branch, r.Commit, state, r.Path); err != nil {
			return err
		}
	}
	return nil
}

const goRun = "run"

// Version-qualified install and run bypass go.work by design. Source selection
// applies to the project selected by --dir and its declared dependencies.
func validateGoInvocation(args []string) error {
	if len(args) < 2 || args[0] != "go" {
		return errors.New("local-sources exec requires a Go command")
	}
	const install = "install"
	switch args[1] {
	case "build", "generate", "test", "list", goRun, "vet", install:
	default:
		return fmt.Errorf("go %s is outside the local build workflow", args[1])
	}
	if err := validateSourceFlags(strings.Fields(os.Getenv("GOFLAGS")), ""); err != nil {
		return err
	}
	return validateSourceFlags(args[2:], args[1])
}

func validateSourceFlags(args []string, verb string) error {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			if (verb == goRun || verb == "install") && strings.Contains(arg, "@") {
				return fmt.Errorf("version-qualified target %q cannot select local sources", arg)
			}
			if verb == goRun {
				// Everything after the target belongs to the application.
				return nil
			}
			continue
		}
		flag, value, inline := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		switch flag {
		case "C", "modfile":
			return fmt.Errorf("option %q overrides local source selection", arg)
		case "mod":
			if !inline && i+1 < len(args) {
				i++
				value = args[i]
			}
			if value == "vendor" {
				return errors.New("vendoring overrides local source selection")
			}
		default:
			if verb == goRun && !inline && runFlagTakesValue(flag) {
				i++
			}
		}
	}
	return nil
}

// Unlike go install, go run treats everything after the first package as
// application arguments. Skip separate values of its non-boolean build flags.
func runFlagTakesValue(name string) bool {
	switch name {
	case "p", "asmflags", "compiler", "buildmode", "gcflags", "gccgoflags",
		"overlay", "installsuffix", "ldflags", "pgo", "pkgdir", "tags", "toolexec",
		"debug-actiongraph", "debug-runtime-trace", "debug-trace", "covermode", "coverpkg", "exec":
		return true
	}
	return false
}
