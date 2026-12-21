package publish

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Masterminds/semver"

	"github.com/codefly-dev/cli/pkg/composition"
	"github.com/codefly-dev/cli/pkg/redact"
	"github.com/codefly-dev/core/resources"
)

// Engine runs the actual release flow. Holds the Manifest plus the
// caller's choices (bump type, dry-run, working dir). Created once
// per `codefly publish` invocation.
type Engine struct {
	// PrepareWith names a tracked executable which stages release artifacts in an isolated checkout.
	PrepareWith         string
	Manifest            *Manifest
	AdditionalManifests []*Manifest
	BumpType            string // "patch" | "minor" | "major" | "beta"
	DryRun              bool
	WorkDir             string // git operations run from here; defaults to manifest's dir parent
	SignTag             bool

	// CI runs the release on a machine nobody is sitting at: a CI runner with
	// no git identity and no signing key. See ciGitArgs.
	CI bool
	// ciArgs are the `-c` overrides CI mode prepends to every git call,
	// resolved once by prepareCI.
	ciArgs []string

	// Landing decides how the release commit and its tag reach origin. Nil
	// means a direct atomic push of main and the tag — right for a repo whose
	// main accepts one, and the only landing that needs no GitHub API access.
	Landing Landing

	// BeforeCommit, when set, runs after the bumped version is written to
	// the manifest (the working tree now carries the new version) but
	// before any git mutation. Returning an error restores the manifest
	// and aborts with nothing committed, tagged, or pushed. Agent mode
	// uses it to run release-grade CI and stage loader release assets
	// built from the exact version being tagged.
	BeforeCommit func(ctx context.Context, newTag string) error

	// generated are paths (files or directories) the release regenerates
	// after it writes the manifests, and regenerate writes them. A module
	// agent's release sets both (includeModuleRelease): its API catalogs and
	// derived runnables carry the package version. They are committed,
	// restored and cleaned with the manifests.
	generated  []string
	regenerate func(context.Context) error

	// AfterPush, when set, runs after the tag is pushed to origin. Agent
	// mode uses it to create the GitHub release, upload the loader
	// assets, and verify them. An error is returned with the tag already
	// live — the caller reports it rather than pretending it didn't ship.
	AfterPush func(ctx context.Context, newTag string) error
}

// Release executes the full publish flow — pre-flight gates, bump,
// commit, tag, push. Returns the new tag on success.
//
// Order matters: pre-flight FIRST, modifications SECOND. Every
// failure surface should be aborted with the working tree untouched
// where possible.
func (e *Engine) Release(ctx context.Context) (string, error) {
	if err := e.prepareCI(ctx); err != nil {
		return "", err
	}
	if err := e.preflight(ctx, true); err != nil {
		return "", err
	}

	if e.PrepareWith != "" {
		if err := e.validatePreparer(ctx); err != nil {
			return "", err
		}
	}

	if e.landing().stranding() {
		if tag, resumed, err := e.resumeStrandedRelease(ctx); resumed || err != nil {
			return tag, err
		}
	}

	if err := e.includeModuleRelease(ctx); err != nil {
		return "", err
	}

	// Reconcile the bump base against what's ACTUALLY been released. The
	// manifest's version drifts behind the git tags (tags get cut by CI /
	// older tooling without bumping info.codefly.yaml), so bumping the
	// manifest alone collides with an existing tag. Bump from
	// max(manifest, latest tag) instead — the version we've truly shipped.
	if latest := e.latestTaggedVersion(ctx); latest != nil && latest.GreaterThan(e.Manifest.Version) {
		fmt.Printf("==> manifest %s is behind latest tag v%s; bumping from v%s\n",
			e.Manifest.Version, latest, latest)
		e.Manifest.Version = latest
	}

	manifests := e.manifests()
	newVer, err := e.Manifest.Bump(e.BumpType)
	if err != nil {
		return "", fmt.Errorf("bump version: %w", err)
	}
	newTag := "v" + newVer.String()
	// Every manifest the release writes ends at the released version, and none
	// may move backwards to reach it: a version some other manifest already
	// carries past this release is a decision nobody made here.
	for _, manifest := range manifests[1:] {
		if manifest.Version != nil && manifest.Version.GreaterThan(newVer) {
			return "", fmt.Errorf("%s carries version %s, past the release %s; a release never moves a version backwards — release at %s or later (codefly publish minor|major)",
				manifest.Path, manifest.Version, newVer, manifest.Version)
		}
		manifest.Version = e.Manifest.Version
	}

	// Pre-flight tag-existence check uses the bumped version (not the
	// current). Done after bump so we can name the actual tag we'd
	// create in the error message.
	if err = e.assertTagDoesNotExist(ctx, newTag); err != nil {
		return "", err
	}

	if e.DryRun {
		fmt.Printf("[dry-run] would bump %s → %s and tag %s\n",
			e.Manifest.Version, newVer, newTag)
		for _, manifest := range manifests[1:] {
			fmt.Printf("[dry-run] would set %s to %s in the same release commit\n", manifest.Path, newVer)
		}
		for _, path := range e.generated {
			fmt.Printf("[dry-run] would regenerate %s at %s in the same release commit\n", path, newVer)
		}
		return newTag, nil
	}

	base, err := e.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	if err = e.prepareReleaseTree(ctx, manifests, newVer, newTag); err != nil {
		return "", err
	}

	if err = e.gitCommit(ctx, newTag); err != nil {
		commitErr := fmt.Errorf("commit: %w", err)
		if restoreErr := e.restoreManifest(ctx); restoreErr != nil {
			return "", errors.Join(commitErr, restoreErr)
		}
		return "", commitErr
	}
	if err = e.finishPreparedRelease(ctx, newTag); err != nil {
		return "", e.rollbackRelease(ctx, newTag, strings.TrimSpace(base), err)
	}
	landed, err := e.landing().land(ctx, e, newTag)
	if err != nil {
		if landed {
			return "", fmt.Errorf("%s is on main but its tag was not pushed; re-run `codefly publish` to finish the release: %w", newTag, err)
		}
		return "", e.rollbackRelease(ctx, newTag, strings.TrimSpace(base), err)
	}

	if e.AfterPush != nil {
		if err := e.AfterPush(ctx, newTag); err != nil {
			return newTag, err
		}
	}
	return newTag, nil
}

// prepareReleaseTree writes the release's working tree — every manifest at the
// new version, then whatever is regenerated from them — and runs BeforeCommit
// against it. Any failure restores the tree exactly as pre-flight found it:
// nothing is committed, tagged or pushed.
func (e *Engine) prepareReleaseTree(ctx context.Context, manifests []*Manifest, newVer *semver.Version, newTag string) error {
	abort := func(cause error) error {
		if restoreErr := e.restoreManifest(ctx); restoreErr != nil {
			return errors.Join(cause, restoreErr)
		}
		return cause
	}
	for _, manifest := range manifests {
		if err := manifest.WriteVersion(newVer); err != nil {
			return abort(fmt.Errorf("write version: %w", err))
		}
	}
	// Generated files that carry the version are regenerated from the
	// manifests just written, through the generators that own them.
	if e.regenerate != nil {
		if err := e.regenerate(ctx); err != nil {
			return abort(fmt.Errorf("regenerate what carries the version at %s: %w", newTag, err))
		}
	}
	// Gate on BeforeCommit while the tree carries nothing but the release. A
	// failure here (e.g. release CI failed, or a required platform is
	// missing) must leave the repo exactly as it was found.
	if e.BeforeCommit != nil && e.PrepareWith == "" {
		if err := e.BeforeCommit(ctx, newTag); err != nil {
			return abort(err)
		}
	}
	return nil
}

// cleanupContext detaches an unwind from the caller's deadline. The failure
// being unwound is very often the budget running out — waiting on a release
// pull request is minutes of it — and every unwind step is a git command that
// exec refuses to even start on a context that has already expired. Unwinding
// on the caller's context therefore does nothing precisely when it matters,
// leaving the release commit on local main with no way back.
func cleanupContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
}

// rollbackRelease removes the local commit and tag created by this invocation.
// It is safe because preflight required a clean tree and the release commit is
// necessarily HEAD. Remote publication is atomic, so a failed push has not
// published either ref.
func (e *Engine) rollbackRelease(ctx context.Context, tag, base string, cause error) error {
	ctx, cancel := cleanupContext(ctx)
	defer cancel()
	var rollbackErrs []error
	if e.tagExistsLocally(ctx, tag) {
		if _, err := e.git(ctx, "tag", "-d", tag); err != nil {
			rollbackErrs = append(rollbackErrs, fmt.Errorf("delete local tag: %w", err))
		}
	}
	if _, err := e.git(ctx, "reset", "--hard", base); err != nil {
		rollbackErrs = append(rollbackErrs, fmt.Errorf("reset local release commit: %w", err))
	}
	if len(rollbackErrs) == 0 {
		return cause
	}
	return errors.Join(append([]error{cause}, rollbackErrs...)...)
}

// restoreManifest reverts every publisher-owned manifest after an aborted
// release. Pre-flight guaranteed a clean tree, so restoring from HEAD is exact.
// Both the index and worktree are reset because gitCommit stages manifests
// before signing; a signing or commit-hook failure must not leave them staged.
func (e *Engine) restoreManifest(ctx context.Context) error {
	ctx, cancel := cleanupContext(ctx)
	defer cancel()
	manifests := e.manifests()
	args := make([]string, 0, 5+len(manifests)+len(e.generated))
	args = append(args, "restore", "--source=HEAD", "--staged", "--worktree", "--")
	for _, manifest := range manifests {
		args = append(args, manifest.Path)
	}
	// A first release may generate a new file before staging it. Passing
	// that path to restore aborts restoration of all the versioned files.
	if len(e.generated) > 0 {
		tracked, err := e.git(ctx, append([]string{"ls-files", "--cached", "--with-tree=HEAD", "-z", "--"}, e.generated...)...)
		if err != nil {
			return fmt.Errorf("list release paths to restore: %w", err)
		}
		for _, name := range strings.Split(tracked, "\x00") {
			if name != "" {
				args = append(args, name)
			}
		}
	}
	if _, err := e.git(ctx, args...); err != nil {
		return fmt.Errorf("restore manifest after aborted release: %w", err)
	}
	// A regeneration may have added files HEAD does not have; pre-flight
	// required a clean tree, so anything untracked under these paths is ours.
	if len(e.generated) > 0 {
		clean := append([]string{"clean", "-fdq", "--"}, e.generated...)
		if _, err := e.git(ctx, clean...); err != nil {
			return fmt.Errorf("remove regenerated files after aborted release: %w", err)
		}
	}
	return nil
}

func (e *Engine) manifests() []*Manifest {
	return append([]*Manifest{e.Manifest}, e.AdditionalManifests...)
}

// --- Pre-flight ----------------------------------------------------

func (e *Engine) preflight(ctx context.Context, allowDetachedPR bool) error {
	if err := e.assertCleanTree(ctx); err != nil {
		return err
	}
	if err := e.assertOnMain(ctx, allowDetachedPR); err != nil {
		return err
	}
	if err := e.assertSyncedWithOrigin(ctx); err != nil {
		return err
	}
	if err := e.assertNoCommitPins(ctx); err != nil {
		return err
	}
	return nil
}

// assertNoCommitPins refuses to release a repository whose workspace composes
// any module or workspace at a commit, before anything is bumped, signed or
// pushed. A commit pin is for validation — a cell built at commits, the tag cut
// once it is green — so a release composed over one would publish a version
// nothing immutable and reviewed names. The workspace is read where a module
// release reads it (beside the manifest) and at the repository root, from the
// committed manifest only: the machine-local overlay says nothing about what a
// release composes.
func (e *Engine) assertNoCommitPins(ctx context.Context) error {
	if e.Manifest == nil {
		return nil
	}
	seen := map[string]bool{}
	for _, dir := range []string{filepath.Dir(e.Manifest.Path), e.WorkDir} {
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		if _, err := os.Stat(filepath.Join(dir, resources.WorkspaceConfigurationName)); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return err
		}
		workspace, err := resources.LoadFromDir[resources.Workspace](ctx, dir)
		if err != nil {
			return fmt.Errorf("read %s to check what the release composes: %w", filepath.Join(dir, resources.WorkspaceConfigurationName), err)
		}
		for _, ref := range workspace.Modules {
			if commit, ok := composition.CommitPin(ref.Version); ok {
				return fmt.Errorf("module %s is pinned at commit %s: a commit pin is for validation; release from a tag", ref.Name, commit)
			}
		}
		for _, ref := range workspace.Workspaces {
			if commit, ok := composition.CommitPin(ref.Version); ok {
				return fmt.Errorf("workspace %s is pinned at commit %s: a commit pin is for validation; release from a tag", ref.Name, commit)
			}
		}
	}
	return nil
}

func (e *Engine) assertCleanTree(ctx context.Context) error {
	out, err := e.git(ctx, "status", "--porcelain")
	if err != nil {
		return fmt.Errorf("git status: %w", err)
	}
	if strings.TrimSpace(out) != "" {
		return fmt.Errorf("working tree has uncommitted changes — commit or stash first:\n%s", out)
	}
	return nil
}

func (e *Engine) assertOnMain(ctx context.Context, allowDetachedPR bool) error {
	out, err := e.git(ctx, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return fmt.Errorf("git rev-parse: %w", err)
	}
	branch := strings.TrimSpace(out)
	// A linked worktree can release the exact accepted main commit without
	// taking the main branch away from another checkout. Only PR landing
	// pushes HEAD to a release branch; direct landing pushes the local main
	// ref. The following origin sync check still refuses any different commit.
	if allowDetachedPR && branch == "HEAD" {
		if _, usesPR := e.landing().(*pullRequestLanding); usesPR {
			return nil
		}
	}
	if branch != "main" {
		return fmt.Errorf("not on main (on %q); releases tag from main only", branch)
	}
	return nil
}

func (e *Engine) assertSyncedWithOrigin(ctx context.Context) error {
	if _, err := e.git(ctx, "fetch", "origin", "main", "--quiet"); err != nil {
		return fmt.Errorf("fetch origin/main: %w", err)
	}
	// A release must be built from the exact main commit already accepted by
	// origin. Permitting local commits ahead of origin can ship unreviewed,
	// untested source with an otherwise valid release tag.
	counts, err := e.git(ctx, "rev-list", "--left-right", "--count", "origin/main...HEAD")
	if err != nil {
		return fmt.Errorf("compare with origin/main: %w", err)
	}
	fields := strings.Fields(counts)
	if len(fields) != 2 {
		return fmt.Errorf("unexpected rev-list output %q", strings.TrimSpace(counts))
	}
	behind, ahead := fields[0], fields[1]
	if behind != "0" || ahead != "0" {
		return fmt.Errorf("local main is not in sync with origin/main (behind %s, ahead %s); pull or push and wait for CI before releasing", behind, ahead)
	}
	return nil
}

func (e *Engine) assertTagDoesNotExist(ctx context.Context, tag string) error {
	if _, err := e.git(ctx, "rev-parse", tag); err == nil {
		return fmt.Errorf("tag %s already exists locally — delete it or pick a different bump", tag)
	}
	out, err := e.git(ctx, "ls-remote", "--tags", "origin", "refs/tags/"+tag)
	if err != nil {
		return fmt.Errorf("ls-remote check: %w", err)
	}
	if strings.TrimSpace(out) != "" {
		return fmt.Errorf("tag %s already exists on origin — pick a different bump", tag)
	}
	return nil
}

// latestTaggedVersion returns the highest semver among this repo's
// `v*` tags, considering BOTH local tags and origin's (the manifest is
// not authoritative — tags are). Returns nil when there are no parseable
// version tags yet (first release).
func (e *Engine) latestTaggedVersion(ctx context.Context) *semver.Version {
	var best *semver.Version
	consider := func(ref string) {
		ref = strings.TrimSpace(ref)
		ref = strings.TrimPrefix(ref, "refs/tags/")
		if !strings.HasPrefix(ref, "v") {
			return
		}
		// Annotated-tag deref lines (refs/tags/vX^{}) fail to parse and
		// are skipped, which is what we want.
		v, err := semver.NewVersion(strings.TrimPrefix(ref, "v"))
		if err != nil {
			return
		}
		if best == nil || v.GreaterThan(best) {
			best = v
		}
	}
	if out, err := e.git(ctx, "tag", "-l", "v*"); err == nil {
		for l := range strings.SplitSeq(out, "\n") {
			consider(l)
		}
	}
	if out, err := e.git(ctx, "ls-remote", "--tags", "origin"); err == nil {
		for l := range strings.SplitSeq(out, "\n") {
			fields := strings.Fields(l)
			if len(fields) == 2 {
				consider(fields[1])
			}
		}
	}
	return best
}

// --- Mutations -----------------------------------------------------

// releaseCommitSubject is the subject main carries for a release, whether the
// commit was pushed straight there or squashed in from a release pull request.
// Keeping the two identical is what lets a re-run recognize a bump that landed
// without its tag.
func releaseCommitSubject(tag string) string { return "release: " + tag }

// isReleaseCommitFor reports whether subject is the release commit for tag.
// A prefix match would confuse v0.1.1 with v0.1.11, so the tag has to end the
// subject — or be followed by the `(#N)` a squash merge may append.
func isReleaseCommitFor(subject, tag string) bool {
	subject = strings.TrimSpace(subject)
	expected := releaseCommitSubject(tag)
	return subject == expected || strings.HasPrefix(subject, expected+" (#")
}

// gitCommit stages the manifest and creates a release commit. The
// commit message is `release: <tag>` — short, indexable.
func (e *Engine) gitCommit(ctx context.Context, tag string) error {
	manifests := e.manifests()
	args := make([]string, 0, 1+len(manifests))
	args = append(args, "add")
	for _, manifest := range manifests {
		args = append(args, manifest.Path)
	}
	if _, err := e.git(ctx, args...); err != nil {
		return err
	}
	if len(e.generated) > 0 {
		// -A stages a regenerated tree whole, deletions included.
		if _, err := e.git(ctx, append([]string{"add", "-A", "--"}, e.generated...)...); err != nil {
			return err
		}
	}
	if _, err := e.git(ctx, "commit", "-m", releaseCommitSubject(tag)); err != nil {
		return err
	}
	return nil
}

// gitTag creates an ANNOTATED tag. `git tag -a` (annotated) over `git
// tag` (lightweight) is the codefly convention — annotated tags carry
// a tagger identity + message + are GPG-signable when the repo's
// signing config is on.
func (e *Engine) gitTag(ctx context.Context, tag string) error {
	mode := "-a"
	if e.SignTag {
		mode = "-s"
	}
	_, err := e.git(ctx, "tag", mode, tag, "-m", "Version "+strings.TrimPrefix(tag, "v"))
	return err
}

// pushTag publishes the tag on its own. Tags are not covered by branch
// protection, so this is direct however the commit under it got to main. NO
// --force.
func (e *Engine) pushTag(ctx context.Context, tag string) error {
	// Qualify the actual tag commit, including resumed or externally merged
	// releases. A green PR head alone does not prove the squash commit passed.
	if landing, ok := e.landing().(*pullRequestLanding); ok {
		head, err := e.git(ctx, "rev-parse", "--verify", tag+"^{commit}")
		if err != nil {
			return err
		}
		if err := landing.waitForChecks(ctx, strings.TrimSpace(head)); err != nil {
			return fmt.Errorf("refuse to push tag %s: %w", tag, err)
		}
	}
	if _, err := e.git(ctx, "push", "origin", "refs/tags/"+tag); err != nil {
		return fmt.Errorf("push tag %s: %w", tag, err)
	}
	return nil
}

// adoptMergedMain moves the local checkout onto the commit main now carries
// and confirms it really holds the version being released, so the tag names
// the commit that shipped rather than the local one it was squashed from.
func (e *Engine) adoptMergedMain(ctx context.Context, tag string) error {
	if _, err := e.git(ctx, "fetch", "origin", "main", "--quiet"); err != nil {
		return fmt.Errorf("fetch origin/main after merge: %w", err)
	}
	if _, err := e.git(ctx, "reset", "--hard", "origin/main"); err != nil {
		return fmt.Errorf("move local main onto the merged release commit: %w", err)
	}
	for _, manifest := range e.manifests() {
		version, err := readVersion(manifest.Path)
		if err != nil {
			return fmt.Errorf("read %s from merged main: %w", manifest.Path, err)
		}
		if "v"+version.String() != tag {
			return fmt.Errorf("merged main carries %s at %s, want %s", manifest.Path, version, strings.TrimPrefix(tag, "v"))
		}
	}
	return nil
}

// headCarriesReleaseCommit reports whether HEAD is the release commit for tag,
// or a merge commit that brought it in. The squash landing leaves the release
// commit as HEAD; a merge queue that lands the same release pull request with
// a merge commit leaves it one hop behind, as HEAD's second parent, with the
// manifest at HEAD already carrying the version. Both are the same stranded
// release and a re-run must finish either rather than bump past it.
func (e *Engine) headCarriesReleaseCommit(ctx context.Context, tag string) (bool, error) {
	subject, err := e.git(ctx, "log", "-1", "--format=%s")
	if err != nil {
		return false, fmt.Errorf("read HEAD subject: %w", err)
	}
	if isReleaseCommitFor(subject, tag) {
		return true, nil
	}
	// A non-merge HEAD has no second parent; git then fails and the answer is no.
	merged, err := e.git(ctx, "log", "-1", "--format=%s", "HEAD^2")
	if err != nil {
		return false, nil
	}
	return isReleaseCommitFor(merged, tag), nil
}

// resumeStrandedRelease finishes a release whose version bump reached main but
// whose tag never did — the one window a pull-request landing leaves open,
// where a re-run would otherwise bump again and burn the version.
//
// The signal is exact: HEAD is the release commit for the manifest's current
// version, and that version is untagged on origin.
func (e *Engine) resumeStrandedRelease(ctx context.Context) (string, bool, error) {
	tag := e.Manifest.Tag()
	stranded, err := e.headCarriesReleaseCommit(ctx, tag)
	if err != nil || !stranded {
		return "", false, err
	}
	published, err := e.tagExistsRemotely(ctx, tag)
	if err != nil || published {
		return "", false, err
	}
	if e.PrepareWith != "" {
		if err := e.verifyPreparedSource(ctx, tag); err != nil {
			return "", true, err
		}
	}
	if e.DryRun {
		fmt.Printf("[dry-run] would finish %s, already on main but untagged\n", tag)
		return tag, true, nil
	}
	fmt.Printf("==> %s is already on main but untagged; finishing that release instead of bumping\n", tag)

	// Rebuild whatever the release publishes before finishing it. AfterPush
	// ships artifacts that BeforeCommit produces — for an agent, the loader
	// archives — and the first attempt died before AfterPush ran, so those
	// artifacts do not exist. Skipping this publishes an empty release that
	// verifies clean because there is nothing in it to verify. Nothing is
	// written to the manifest here, so a failure needs no revert; ReTag, the
	// other recovery path, rebuilds the same way.
	if e.BeforeCommit != nil {
		if err := e.BeforeCommit(ctx, tag); err != nil {
			return "", true, err
		}
	}
	if !e.tagExistsLocally(ctx, tag) {
		if err := e.gitTag(ctx, tag); err != nil {
			return "", true, fmt.Errorf("tag: %w", err)
		}
	}
	if err := e.pushTag(ctx, tag); err != nil {
		return "", true, err
	}
	if e.AfterPush != nil {
		if err := e.AfterPush(ctx, tag); err != nil {
			return tag, true, err
		}
	}
	return tag, true, nil
}

func (e *Engine) landing() Landing {
	if e.Landing == nil {
		return directPushLanding{}
	}
	return e.Landing
}

// --- Re-tag mode ---------------------------------------------------

// ReTag re-cuts an existing tag at the current HEAD. Used when CI
// needs a fresh tag-push trigger (e.g. release artifacts didn't
// build on the original push) without bumping the version.
//
// This is the ONE place we accept a force-push — but only on the
// TAG, never on main. Main is left alone; only the tag's destination
// changes.
//
// Pre-flight subset: clean tree, on main, in sync with origin. We
// don't assert "tag doesn't exist" because the whole point is the
// tag DOES exist and needs replacing.
func (e *Engine) ReTag(ctx context.Context) (string, error) {
	if e.Manifest != nil && e.Manifest.Mode == ModeCLI {
		return "", errors.New("CLI release tags are immutable; publish a new version instead")
	}
	if err := e.prepareCI(ctx); err != nil {
		return "", err
	}
	if err := e.preflight(ctx, false); err != nil {
		return "", err
	}
	tag := e.Manifest.Tag()

	// Confirm the tag DOES exist, somewhere — local or remote. If it
	// doesn't, the operator probably meant to use the regular
	// publish path; surface the misuse.
	localExists := e.tagExistsLocally(ctx, tag)
	remoteExists, err := e.tagExistsRemotely(ctx, tag)
	if err != nil {
		return "", err
	}
	if !localExists && !remoteExists {
		return "", fmt.Errorf("re-tag: %s does not exist locally OR on origin; use `codefly publish` (without --re-tag) to create it for the first time", tag)
	}

	if e.DryRun {
		fmt.Printf("[dry-run] would re-tag %s at HEAD (delete + recreate + force-push the tag only)\n", tag)
		return tag, nil
	}

	// Re-tag is the recovery path for an agent whose release assets never
	// uploaded (that is its documented purpose). Rebuild them from the
	// current version before moving the tag; no manifest is written, so a
	// failure here needs no revert.
	if e.BeforeCommit != nil {
		if err := e.BeforeCommit(ctx, tag); err != nil {
			return "", err
		}
	}

	// Delete locally first (idempotent).
	if localExists {
		if _, err := e.git(ctx, "tag", "-d", tag); err != nil {
			return "", fmt.Errorf("delete local tag: %w", err)
		}
	}
	// Recreate at HEAD.
	if err := e.gitTag(ctx, tag); err != nil {
		return "", fmt.Errorf("recreate tag: %w", err)
	}
	// Force-push the tag specifically. NOT main.
	if _, err := e.git(ctx, "push", "origin", tag, "--force"); err != nil {
		return "", fmt.Errorf("force-push tag: %w", err)
	}

	if e.AfterPush != nil {
		if err := e.AfterPush(ctx, tag); err != nil {
			return tag, err
		}
	}
	return tag, nil
}

func (e *Engine) tagExistsLocally(ctx context.Context, tag string) bool {
	_, err := e.git(ctx, "rev-parse", tag)
	return err == nil
}

func (e *Engine) tagExistsRemotely(ctx context.Context, tag string) (bool, error) {
	out, err := e.git(ctx, "ls-remote", "--tags", "origin", "refs/tags/"+tag)
	if err != nil {
		return false, fmt.Errorf("ls-remote: %w", err)
	}
	return strings.TrimSpace(out) != "", nil
}

// --- Git invocation helper -----------------------------------------

// git runs a git subcommand in e.WorkDir and returns its stdout. We
// use the git CLI rather than go-git because the CLI honors the
// repo's signing config (commit.gpgsign etc.) automatically — go-git
// would require us to wire signing manually, and the codefly
// convention is signed commits everywhere.
func (e *Engine) git(ctx context.Context, args ...string) (string, error) {
	// ciArgs are fixed `-c` overrides built by prepareCI, never caller input.
	cmd := exec.CommandContext(ctx, "git", append(append([]string(nil), e.ciArgs...), args...)...) //nolint:gosec // G204: git with internally constructed arguments
	if e.WorkDir != "" {
		cmd.Dir = e.WorkDir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		// Redacted because origin can resolve, through url.insteadOf, to a URL
		// carrying an access token, and this error reaches the terminal. Current
		// git anonymizes the URLs it prints itself; older git does not.
		command := redact.URLCredentials(strings.Join(args, " "))
		stderrTail := redact.URLCredentials(strings.TrimSpace(stderr.String()))
		if stderrTail != "" {
			return "", fmt.Errorf("git %s: %w (%s)", command, err, stderrTail)
		}
		return "", fmt.Errorf("git %s: %w", command, err)
	}
	return stdout.String(), nil
}
