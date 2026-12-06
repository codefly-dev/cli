package publish

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const preparedFromTrailer = "Codefly-Prepared-From"

func (e *Engine) validatePreparer(ctx context.Context) error {
	path := filepath.ToSlash(filepath.Clean(e.PrepareWith))
	if !filepath.IsLocal(e.PrepareWith) || path == "." {
		return fmt.Errorf("--prepare-with requires a repository-relative path to a tracked executable")
	}
	entry, err := e.git(ctx, "ls-tree", "-z", "HEAD", "--", ":(literal)"+path)
	if err != nil {
		return err
	}
	if !strings.HasPrefix(entry, "100755 blob ") {
		return fmt.Errorf("--prepare-with %q must be a regular executable tracked at HEAD", e.PrepareWith)
	}
	return nil
}

func (e *Engine) finishPreparedRelease(ctx context.Context, tag string) error {
	if e.PrepareWith == "" {
		return nil
	}
	if err := e.prepareArtifacts(ctx, tag); err != nil {
		return err
	}
	if e.BeforeCommit != nil {
		return e.BeforeCommit(ctx, tag)
	}
	return nil
}

// prepareArtifacts runs only the explicit version-controlled executable, at
// the bumped commit. Its staged changes declare the files it owns. Ignored
// build caches and unstaged developer files cannot enter the release commit.
func (e *Engine) prepareArtifacts(ctx context.Context, tag string) (err error) {
	dir, err := os.MkdirTemp("", "codefly-release-prepare-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if _, err = e.git(ctx, "worktree", "add", "--detach", dir, "HEAD"); err != nil {
		return err
	}
	defer func() {
		cleanup, cancel := cleanupContext(ctx)
		defer cancel()
		_, removeErr := e.git(cleanup, "worktree", "remove", "--force", dir)
		err = errors.Join(err, removeErr)
	}()
	tree := &Engine{WorkDir: dir, ciArgs: e.ciArgs}
	source, err := tree.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	source = strings.TrimSpace(source)
	cmd := exec.CommandContext(ctx, filepath.Join(dir, e.PrepareWith), tag) //nolint:gosec // Explicitly selected, tracked executable in an isolated checkout.
	cmd.Dir, cmd.Stdout, cmd.Stderr = dir, os.Stdout, os.Stderr
	if err = cmd.Run(); err != nil {
		return fmt.Errorf("prepare %s with %s: %w", tag, e.PrepareWith, err)
	}
	head, err := tree.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	if strings.TrimSpace(head) != source {
		return fmt.Errorf("%s changed HEAD; stage the release artifacts and leave committing to publish", e.PrepareWith)
	}
	unstaged, err := tree.git(ctx, "ls-files", "-z", "--modified", "--deleted", "--others", "--exclude-standard")
	if err != nil {
		return err
	}
	if unstaged != "" {
		return fmt.Errorf("%s left unstaged changes or untracked files; stage the release artifacts explicitly", e.PrepareWith)
	}
	// A no-op preparer still records which source it prepared; retries can
	// validate the same ancestry as releases that added archives.
	if _, err = tree.git(ctx, "commit", "--allow-empty", "-m", releaseCommitSubject(tag), "-m", preparedFromTrailer+": "+source); err != nil {
		return err
	}
	prepared, err := tree.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return err
	}
	_, err = e.git(ctx, "merge", "--ff-only", strings.TrimSpace(prepared))
	return err
}

func (e *Engine) verifyPreparedSource(ctx context.Context, tag string) error {
	for _, ref := range []string{"HEAD", "HEAD^2"} {
		record, err := e.git(ctx, "show", "-s", "--format=%s%n%P%n%(trailers:key="+preparedFromTrailer+",valueonly)", ref)
		if err != nil {
			continue
		}
		lines := strings.Split(strings.TrimSpace(record), "\n")
		if len(lines) == 3 && isReleaseCommitFor(lines[0], tag) && lines[1] == lines[2] {
			return nil
		}
	}
	return fmt.Errorf("%s does not retain its prepared release and versioned source as ancestors; the release pull request must preserve its commits", tag)
}
