package generate

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Generation resolves a proto tree's buf dependencies from its committed
// buf.lock, never from the registry's newest commit. `buf build` and
// `buf generate` already read the lock; `buf dep update` ignores it and
// rewrites it to the latest commit of every dependency, so running it before
// generation made the output a function of whatever the Buf Schema Registry
// served that minute (#1444). The lock moves only when a person asks for it:
// `codefly generate proto --update-deps`, or the one-time creation of a lock a
// proto tree with dependencies has never had.

// bufLockError reports a proto tree whose buf.lock does not pin every
// dependency its buf.yaml declares.
type bufLockError struct {
	Dir string
	// NoLock is set when there is no buf.lock at all.
	NoLock bool
	// Unpinned names the declared dependencies the lock does not pin.
	Unpinned []string
}

func (e *bufLockError) Error() string {
	if e.NoLock {
		return fmt.Sprintf("%s declares buf dependencies (%s) but has no buf.lock; generation resolves dependencies only from a committed lock. Write it with `codefly generate proto --update-deps` and commit it",
			filepath.Join(e.Dir, "buf.yaml"), strings.Join(e.Unpinned, ", "))
	}
	return fmt.Sprintf("%s does not pin %s, which %s declares; refresh it with `codefly generate proto --update-deps` and commit it",
		filepath.Join(e.Dir, "buf.lock"), strings.Join(e.Unpinned, ", "), filepath.Join(e.Dir, "buf.yaml"))
}

// verifyBufLock checks that protoDir's buf.lock pins every dependency its
// buf.yaml declares. A tree that declares none, or has no buf.yaml (buf then
// declares nothing either), needs no lock. Any other outcome is a *bufLockError.
func verifyBufLock(protoDir string) error {
	declared, err := bufDeclaredDeps(filepath.Join(protoDir, "buf.yaml"))
	if err != nil || len(declared) == 0 {
		return err
	}
	locked, err := bufLockedDeps(filepath.Join(protoDir, "buf.lock"))
	if errors.Is(err, os.ErrNotExist) {
		return &bufLockError{Dir: protoDir, NoLock: true, Unpinned: declared}
	}
	if err != nil {
		return err
	}
	var unpinned []string
	for _, dep := range declared {
		if !locked[dep] {
			unpinned = append(unpinned, dep)
		}
	}
	if len(unpinned) > 0 {
		return &bufLockError{Dir: protoDir, Unpinned: unpinned}
	}
	return nil
}

// bufDeclaredDeps names the module of every dependency buf.yaml declares,
// without the `:ref` a declaration may carry. buf.yaml v1 and v2 both list
// them under the top-level deps key.
func bufDeclaredDeps(bufYAML string) ([]string, error) {
	content, err := os.ReadFile(bufYAML) //nolint:gosec // a service's own committed buf.yaml
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var config struct {
		Deps []string `yaml:"deps"`
	}
	if err = yaml.Unmarshal(content, &config); err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", bufYAML, err)
	}
	seen := map[string]bool{}
	var deps []string
	for _, dep := range config.Deps {
		name, _, _ := strings.Cut(strings.TrimSpace(dep), ":")
		if name != "" && !seen[name] {
			seen[name] = true
			deps = append(deps, name)
		}
	}
	sort.Strings(deps)
	return deps, nil
}

// bufLockedDeps names every module buf.lock pins: `name` in a v2 lock,
// `remote/owner/repository` in a v1 lock.
func bufLockedDeps(bufLock string) (map[string]bool, error) {
	content, err := os.ReadFile(bufLock) //nolint:gosec // a service's own committed buf.lock
	if err != nil {
		return nil, err
	}
	var lock struct {
		Deps []struct {
			Name       string `yaml:"name"`
			Remote     string `yaml:"remote"`
			Owner      string `yaml:"owner"`
			Repository string `yaml:"repository"`
		} `yaml:"deps"`
	}
	if err = yaml.Unmarshal(content, &lock); err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", bufLock, err)
	}
	locked := map[string]bool{}
	for _, dep := range lock.Deps {
		if dep.Name != "" {
			locked[dep.Name] = true
		} else if dep.Remote != "" {
			locked[dep.Remote+"/"+dep.Owner+"/"+dep.Repository] = true
		}
	}
	return locked, nil
}

// protoDependencyUpdate decides whether `generate proto` runs
// `buf dep update`: when asked to (--update-deps), or to create the lock a
// tree with dependencies has never had, which it announces. A lock that exists
// but does not pin a declared dependency is an error, never a silent update.
func protoDependencyUpdate(protoDir string, update bool) (bool, error) {
	if update {
		return true, nil
	}
	err := verifyBufLock(protoDir)
	var lockErr *bufLockError
	if errors.As(err, &lockErr) && lockErr.NoLock {
		return true, nil
	}
	return false, err
}
