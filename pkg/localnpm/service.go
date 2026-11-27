package localnpm

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/codefly-dev/core/localsource"
)

// StageService copies working-tree source and adjacent service metadata into
// the agent's fresh, private runtime directory. The application may resolve
// service.codefly.yaml relative to its npm project just as it does in source.
func StageService(ctx context.Context, service, project, scratch string, selection *localsource.Selection) error {
	service, err := filepath.EvalSymlinks(service)
	if err != nil {
		return err
	}
	project, err = filepath.EvalSymlinks(project)
	if err != nil {
		return err
	}
	scratch, err = filepath.EvalSymlinks(scratch)
	if err != nil {
		return err
	}
	temp, err := filepath.EvalSymlinks(os.TempDir())
	if err != nil {
		return err
	}
	if filepath.Dir(scratch) != temp || !strings.HasPrefix(filepath.Base(scratch), "codefly-nextjs-") {
		return fmt.Errorf("local npm service requires a temporary Next.js runtime directory")
	}
	entries, err := os.ReadDir(scratch)
	if err != nil {
		return err
	}
	if len(entries) > 0 {
		return fmt.Errorf("temporary Next.js runtime staging directory must be empty")
	}
	relative, err := filepath.Rel(service, project)
	if err != nil || !filepath.IsLocal(relative) {
		return fmt.Errorf("npm project is outside its service")
	}
	tree, err := exec.CommandContext(ctx, "git", "-C", service, "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return fmt.Errorf("identify checkout of Next.js service %s: %w", service, err)
	}
	checkout, err := filepath.EvalSymlinks(strings.TrimSpace(string(tree)))
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(selection.Checkouts, func(repo localsource.Checkout) bool { return repo.Path == checkout }) {
		return fmt.Errorf("no source for Next.js service %s in the selected checkouts", service)
	}
	dir := filepath.Join(scratch, "service")
	if err = copyServiceSources(ctx, service, dir); err != nil {
		return err
	}
	project = filepath.Join(dir, relative)
	// Next's Pages Router uses a package's physical path to distinguish
	// dependency styles from application-global CSS. Keep source dependencies
	// in sibling workspaces and give those workspaces npm's hoisted modules.
	packages := filepath.Join(scratch, "packages")
	if err := os.Mkdir(packages, 0700); err != nil {
		return err
	}
	if err := os.Symlink(filepath.Join(project, "node_modules"), filepath.Join(packages, "node_modules")); err != nil {
		return err
	}
	return install(ctx, project, selection, packages)
}

func copyServiceSources(ctx context.Context, service, dir string) error {
	// ls-files includes uncommitted source changes and omits ignored developer
	// state. Only regular files are staged, and a symlink cannot escape a root.
	output, err := exec.CommandContext(ctx, "git", "-C", service, "ls-files", "-zc", "--others", "--exclude-standard", "--", ".").Output()
	if err != nil {
		return err
	}
	if err = os.Mkdir(dir, 0700); err != nil {
		return err
	}
	from, err := os.OpenRoot(service)
	if err != nil {
		return err
	}
	defer func() { _ = from.Close() }()
	to, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = to.Close() }()
	for file := range strings.SplitSeq(string(output), "\x00") {
		if file == "" || skipServiceInput(file) {
			continue
		}
		info, err := from.Lstat(file)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported Next.js source file %s", file)
		}
		data, err := from.ReadFile(file)
		if err != nil {
			return err
		}
		if err := to.MkdirAll(filepath.Dir(file), 0700); err != nil {
			return err
		}
		if err := to.WriteFile(file, data, info.Mode().Perm()); err != nil {
			return err
		}
	}
	return nil
}

func skipServiceInput(file string) bool {
	for part := range strings.SplitSeq(filepath.ToSlash(file), "/") {
		if part == "node_modules" || part == ".git" || part == ".codefly" || part == ".next" || part == ".env" || strings.HasPrefix(part, ".env.") {
			return true
		}
	}
	return false
}
