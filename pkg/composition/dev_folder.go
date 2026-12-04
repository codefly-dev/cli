package composition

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

	"github.com/codefly-dev/core/resources"
)

const devRecord = ".codefly-dev.json"

type devRepo struct{ Directory, Origin, Base, PushURL string }
type devFolder struct {
	Workspace    string
	Repositories []devRepo
	Imports      map[string]string
}

func devGit(ctx context.Context, dir string, args ...string) (string, error) {
	c := gitCommand(ctx, args...)
	c.Dir = dir
	out, err := c.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "", fmt.Errorf("git %s in %s: %w: %s", args[0], dir, err, exit.Stderr)
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func readDevFolder(from string) (string, *devFolder, error) {
	for dir := from; ; dir = filepath.Dir(dir) {
		b, e := os.ReadFile(filepath.Join(dir, devRecord))
		if e == nil {
			var f devFolder
			e = json.Unmarshal(b, &f)
			return dir, &f, e
		}
		if !os.IsNotExist(e) || filepath.Dir(dir) == dir {
			return "", nil, e
		}
	}
}

// GatherDevFolder creates editable repositories for the selected composition.
func GatherDevFolder(ctx context.Context, workspace, destination string) (string, error) {
	workspace, e := filepath.EvalSymlinks(workspace)
	if e != nil {
		return "", e
	}
	root, e := devGit(ctx, workspace, "rev-parse", "--show-toplevel")
	if e != nil {
		return "", e
	}
	base, e := devGit(ctx, root, "rev-parse", "HEAD")
	if e != nil {
		return "", e
	}
	origin, e := devGit(ctx, root, "remote", "get-url", "origin")
	if e != nil {
		return "", e
	}
	sub, e := filepath.Rel(root, workspace)
	if e != nil {
		return "", e
	}
	if rel, _ := filepath.Rel(root, destination); rel == "." || filepath.IsLocal(rel) {
		return "", fmt.Errorf("choose a destination outside %s", root)
	}
	if _, err := os.Lstat(destination); err == nil {
		if dir, f, recordErr := readDevFolder(destination); recordErr == nil && dir == destination && len(f.Repositories) > 0 {
			entry := f.Repositories[0]
			if entry.Origin == origin && f.Workspace == filepath.Join(entry.Directory, sub) {
				if entry.Base != base {
					return "", fmt.Errorf("%s was gathered at %s; source is now at %s: run codefly dev status or codefly dev push there, or choose a new destination", destination, entry.Base, base)
				}
				return filepath.Join(dir, f.Workspace), nil
			}
		}
		return "", fmt.Errorf("destination already exists: %s", destination)
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0755); err != nil {
		return "", fmt.Errorf("create gather destination parent: %w", err)
	}
	staging, e := os.MkdirTemp(filepath.Dir(destination), ".codefly-gather-")
	if e != nil {
		return "", e
	}
	defer os.RemoveAll(staging)
	f := devFolder{Imports: map[string]string{}}

	entry, e := f.checkout(ctx, staging, root, origin, base)
	if e != nil {
		return "", e
	}
	sourcePushURL, e := devGit(ctx, root, "remote", "get-url", "--push", "origin")
	if e != nil {
		return "", e
	}
	if sourcePushURL != f.Repositories[0].PushURL {
		if _, e = devGit(ctx, entry, "remote", "set-url", "--push", "origin", sourcePushURL); e != nil {
			return "", e
		}
		f.Repositories[0].PushURL = sourcePushURL
	}
	workspaceDir := filepath.Join(entry, sub)
	f.Workspace, e = filepath.Rel(staging, workspaceDir)
	if e != nil {
		return "", e
	}

	if e = f.bindModules(ctx, staging, entry, sub, workspaceDir); e != nil {
		return "", e
	}

	data, e := json.MarshalIndent(f, "", "  ")
	if e != nil {
		return "", e
	}
	if e = os.WriteFile(filepath.Join(staging, devRecord), data, 0600); e != nil {
		return "", e
	}
	if _, err := os.Lstat(destination); err == nil {
		return "", fmt.Errorf("destination already exists: %s", destination)
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if e = os.Rename(staging, destination); e != nil {
		return "", e
	}
	return filepath.Join(destination, f.Workspace), nil
}

func devImportKey(r *resources.WorkspaceReference) string {
	return r.Source + "@" + r.Version + "/" + r.Workspace
}

// InspectDevFolder reports every repository and optionally pushes committed changes.
func InspectDevFolder(ctx context.Context, from, branch string, out io.Writer) error {
	root, f, e := readDevFolder(from)
	if e != nil {
		return fmt.Errorf("locate gathered folder: %w", e)
	}
	if branch != "" {
		if _, e = devGit(ctx, root, "check-ref-format", "refs/heads/"+branch); e != nil {
			return e
		}
	}
	var failures []error
	for _, r := range f.Repositories {
		if !filepath.IsLocal(r.Directory) {
			return fmt.Errorf("invalid checkout %q", r.Directory)
		}
		dir := filepath.Join(root, r.Directory)
		head, err := devGit(ctx, dir, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		status, err := devGit(ctx, dir, "status", "--short", "--branch")
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "%s (%s) base %s HEAD %s\n%s\n", r.Directory, r.Origin, r.Base, head, status)
		if branch == "" || head == r.Base {
			continue
		}
		url, err := devGit(ctx, dir, "remote", "get-url", "--push", "origin")
		if err == nil && url != r.PushURL {
			err = fmt.Errorf("push destination changed for %s", dir)
		}
		if err == nil {
			_, err = devGit(ctx, dir, "merge-base", "--is-ancestor", r.Base, "HEAD")
		}
		if err == nil {
			_, err = devGit(ctx, dir, "push", "origin", "HEAD:refs/heads/"+branch)
		}
		if err != nil {
			failures = append(failures, err)
		} else {
			fmt.Fprintf(out, "Pushed %s to %s\n", r.Directory, branch)
		}
	}
	return errors.Join(failures...)
}

func (f *devFolder) checkout(ctx context.Context, staging, source, url, sha string) (string, error) {
	for _, r := range f.Repositories {
		if r.Origin == url && r.Base == sha {
			return filepath.Join(staging, r.Directory), nil
		}
	}
	name := strings.TrimSuffix(filepath.Base(source), ".git")
	dir := filepath.Join(staging, name)
	if _, err := os.Stat(dir); err == nil {
		name += "-" + sha
		dir = filepath.Join(staging, name)
	}
	if _, err := devGit(ctx, staging, "clone", "--no-local", "--no-checkout", "--", source, dir); err != nil {
		return "", err
	}
	// A full clone can omit a pinned commit outside the advertised refs.
	if _, err := devGit(ctx, dir, "cat-file", "-e", sha+"^{commit}"); err != nil {
		if _, err = devGit(ctx, dir, "fetch", "--no-tags", "origin", sha); err != nil {
			return "", err
		}
	}
	if _, err := devGit(ctx, dir, "checkout", "-B", "codefly-dev", sha); err != nil {
		return "", err
	}
	if _, err := devGit(ctx, dir, "remote", "set-url", "origin", url); err != nil {
		return "", err
	}
	pushURL, err := devGit(ctx, dir, "remote", "get-url", "--push", "origin")
	if err != nil {
		return "", err
	}
	f.Repositories = append(f.Repositories, devRepo{Directory: name, Origin: url, Base: sha, PushURL: pushURL})
	return dir, nil
}
func (f *devFolder) acquire(ctx context.Context, staging string, ref *resources.ModuleReference) (string, error) {
	cache, err := pinnedModuleCacheRoot()
	if err != nil {
		return "", err
	}
	cached, pin, err := ensurePinnedArtifact(ctx, ref, cache)
	if err != nil {
		return "", err
	}
	repo, err := devGit(ctx, cached, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", err
	}
	revision := pin
	if _, ok := CommitPin(pin); !ok {
		revision = "refs/tags/" + pin + "^{commit}"
	}
	sha, err := devGit(ctx, repo, "rev-parse", "--verify", revision)
	if err != nil {
		return "", err
	}
	url := PinnedSourceURL(ref.Source)
	// Clone the owning repository so developers have full branch history.
	dir, err := f.checkout(ctx, staging, url, url, sha)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, ref.Module), nil
}
func (f *devFolder) bindModules(ctx context.Context, staging, entry, sub, workspaceDir string) error {
	ctx = resources.WithWorkspaceResolver(ctx, func(ctx context.Context, r *resources.WorkspaceReference) (string, error) {
		dir, err := f.acquire(ctx, staging, &resources.ModuleReference{Source: r.Source, Version: r.Version, Module: r.Workspace})
		if err != nil {
			return "", err
		}
		f.Imports[devImportKey(r)], err = filepath.Rel(staging, dir)
		return dir, err
	})
	w, e := resources.LoadWorkspaceFromDir(ctx, workspaceDir)
	if e != nil {
		return e
	}
	overlay := &resources.LocalOverlay{Resolve: map[string]*resources.ModuleResolveDirective{}}
	for _, r := range w.Modules {
		if r.Source == "" || r.PathOverride != nil {
			continue
		}
		dir, err := f.acquire(ctx, staging, r)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(workspaceDir, dir)
		if err != nil {
			return err
		}
		overlay.Resolve[r.Name] = &resources.ModuleResolveDirective{Path: rel}
	}
	if len(overlay.Resolve) > 0 {
		if NearestOverlayDir(workspaceDir) != "" {
			return fmt.Errorf("gathered source already contains a local overlay")
		}
		if e = resources.SaveLocalOverlay(ctx, workspaceDir, overlay); e != nil {
			return e
		}
		_, e = devGit(ctx, entry, "check-ignore", "--", filepath.Join(sub, resources.LocalOverlayConfigurationName))
		if e != nil {
			exclude := filepath.Join(entry, ".git", "info", "exclude")
			file, err := os.OpenFile(exclude, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
			if err != nil {
				return err
			}
			_, err = fmt.Fprintln(file, "\n"+resources.LocalOverlayConfigurationName)
			if closeErr := file.Close(); err != nil || closeErr != nil {
				return errors.Join(err, closeErr)
			}
		}
	}
	return nil
}
