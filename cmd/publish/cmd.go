package publish

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

// Cmd is the cobra surface for `codefly publish`. The parent command
// `codefly publish` accepts an optional bump-type positional argument
// (patch | minor | major | beta; default patch) and a few flags. Mode-
// detection is automatic from cwd.
//
// Subcommand `codefly publish re-tag` runs the re-tag flow.
var Cmd = &cobra.Command{
	Use:   "publish [patch|minor|major|beta]",
	Short: "Version, tag, and push a release for the current Codefly repository",
	Long: `publish bumps the manifest version and lands it on main through a
release pull request, then tags the commit main ends up carrying and
pushes that tag. One command for every codefly-dev repo — modules
(core, cli, sdk-go) and agents (every services/* and modules/*) all
use the same flow.

Routing the bump through a pull request is what lets main require its
checks of every account, admins included: a release commit pushed
straight to main carries no check results and a protected main would
have to exempt someone to accept it. Tags are outside branch
protection, so the tag push stays direct.

The mode is auto-detected from cwd:
  agent.codefly.yaml         → agent
  version/info.codefly.yaml  → core module
  pkg/cli/info.yaml          → cli
  info.codefly.yaml          → standalone module (sdk-go, etc.)

Pre-flight gates (any failure aborts cleanly with no side effects):
  - working tree clean
  - on main, or detached at origin/main when publishing through a pull request
  - in sync with origin/main
  - tag doesn't already exist (local or remote)

Push is NEVER --force for main or the tag. If pre-flight fails the
operator must resolve the divergence by hand — refusing to overwrite
in-flight work is the whole point.

If the release pull request merges but the tag push then fails, the
bump is on main without a release. Re-run publish: it recognizes the
untagged release commit and finishes it rather than bumping again.

For service-agent repos (agent.codefly.yaml) publish also, in order:
  - runs release-grade agent CI against the bumped version and aborts
    the publish untouched if it fails or a required loader platform
    (darwin/arm64, linux/amd64) is missing
  - creates the GitHub release for the new tag
  - uploads the loader-compatible archives + SBOMs
  - verifies every archive resolves through the install URL resolver
Requires the gh CLI to be authenticated.

Module-agent repos run source/build/audit CI and publish the immutable Git tag
their module package is built from; they do not publish service-loader assets.
A module agent's release carries its version everywhere the module states one:
the release commit also sets the top-level version: of every service.codefly.yaml
the repository's workspace composes (the value Codefly hands each service as
CODEFLY__SERVICE_VERSION) and of each module.package.codefly.yaml, and
regenerates each packageable module's API catalog and derived runnables at that
version through the generators. The workspace is read without the machine-local
codefly.local.yaml, and a pinned module reference is skipped. A manifest already
past the release version is refused: a release never moves a version backwards.

Running from CI (--ci, on by default when CI=true): the runner has no git
identity and no signing key, so the release commit and tag are made as the
GitHub Actions bot with signing off (main still receives GitHub's signed squash
commit), and a release whose CI never registers — the signature of a token
that cannot trigger workflows — fails after a grace period instead of waiting
out the whole budget. A workflow-owned agent release (release.owner: workflow)
no longer needs a darwin/arm64 host: its own workflow builds every platform.

--remote releases from GitHub instead of from here: it dispatches the
repository's release workflow (.github/workflows/publish.yml by default, the
caller of codefly-dev/cli's reusable publish-agent.yml) on main and returns;
the laptop can close. --wait follows the run to its conclusion.

Examples:
  codefly publish              # patch bump
  codefly publish minor
  codefly publish major
  codefly publish beta         # next beta, or advance beta.N
  codefly publish --dry-run    # show what would happen, change nothing
  codefly publish --remote     # run the release on GitHub, return at once
  codefly publish minor --remote --wait`,
	Args: cobra.MaximumNArgs(1),
	RunE: run,
}

// releaseWaitBudget bounds how long publish waits for the release pull request
// to go green and merge. Sized to main's required checks, which is the slowest
// thing between the bump and the tag.
const releaseWaitBudget = 45 * time.Minute

func init() {
	Cmd.Flags().Bool("dry-run", false, "show what would happen without modifying anything")
	Cmd.Flags().String("prepare-with", "", "Tracked executable to stage release artifacts from the committed versioned source (receives the new tag)")
	Cmd.Flags().String("dir", "", "manifest directory (default: cwd)")
	Cmd.Flags().Bool("ci", false, "run as a CI job: bot git identity, no signing, fail fast when CI never registers (default: on when CI=true)")
	Cmd.Flags().Bool("remote", false, "dispatch the repository's release workflow on GitHub instead of releasing from this machine")
	Cmd.Flags().Bool("wait", false, "with --remote, follow the dispatched release to its conclusion")
	Cmd.Flags().String("workflow", defaultRemoteWorkflow, "with --remote, the release workflow file in .github/workflows")
	Cmd.AddCommand(reTagCmd)
}

func run(c *cobra.Command, args []string) error {
	bumpType := "patch"
	if len(args) == 1 {
		bumpType = args[0]
	}
	dryRun, _ := c.Flags().GetBool("dry-run")
	dir, _ := c.Flags().GetString("dir")
	remote, _ := c.Flags().GetBool("remote")
	wait, _ := c.Flags().GetBool("wait")
	workflow, _ := c.Flags().GetString("workflow")
	if wait && !remote {
		return fmt.Errorf("--wait applies to --remote only")
	}
	prepareWith, _ := c.Flags().GetString("prepare-with")
	if c.Flags().Changed("prepare-with") && prepareWith == "" {
		return fmt.Errorf("--prepare-with requires a tracked executable path")
	}
	if remote && prepareWith != "" {
		return fmt.Errorf("--prepare-with must run in the publishing checkout; specify it on the publisher in the remote workflow")
	}
	if remote && dryRun {
		return fmt.Errorf("--remote dispatches a real release; run --dry-run without --remote to rehearse it")
	}

	manifest, workDir, err := loadManifest(dir)
	if err != nil {
		return err
	}
	if remote {
		return runRemote(workDir, bumpType, workflow, wait)
	}

	fmt.Printf("==> %s mode (%s); current version %s\n",
		manifest.Mode, manifest.Path, manifest.Version)

	engine := &Engine{
		PrepareWith: prepareWith,
		Manifest:    manifest,
		BumpType:    bumpType,
		DryRun:      dryRun,
		WorkDir:     workDir,
		CI:          ciModeFromFlags(c),
	}
	if engine.CI {
		fmt.Println("==> CI mode: bot identity where git has none, signing off, fail fast when CI never registers")
	}
	// Resolved for --dry-run too. A dry run is the rehearsal the runbook tells
	// operators to do first, so it has to fail on the credential the real run
	// needs; and the landing is what tells Release that a bump here can strand,
	// without which a dry run would plan a fresh bump over a release that is
	// sitting on main waiting to be tagged.
	landing, lerr := newPullRequestLanding(context.Background(), workDir)
	if lerr != nil {
		return lerr
	}
	engine.Landing = landing

	// The bump waits on main's required checks before it merges, and agent
	// releases additionally run release-grade CI and upload loader-compatible
	// GitHub release assets. All are far slower than a bare tag push, so they
	// get a generous timeout.
	timeout := releaseWaitBudget
	if manifest.Mode == ModeAgent {
		if preconditionErr := checkAgentReleasePreconditionsForManifest(manifest.Path); preconditionErr != nil {
			return preconditionErr
		}
	}
	if manifest.Mode == ModeAgent && !dryRun {
		var releaser releaseGate
		releaser, err = newAgentReleaseGate(filepath.Dir(manifest.Path))
		if err != nil {
			return err
		}
		defer releaser.cleanup()
		releaser.attach(engine)
		timeout = releaseWaitBudget + 30*time.Minute
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	tag, err := engine.Release(ctx)
	if err != nil {
		return fmt.Errorf("publish failed: %w", err)
	}
	if dryRun {
		fmt.Printf("==> dry-run complete; tag %s NOT created\n", tag)
		return nil
	}
	fmt.Printf("==> released %s\n", tag)
	return nil
}

// reTagCmd implements `codefly publish re-tag` — re-cut an existing
// tag at HEAD. Subcommand rather than a flag because the semantics
// are meaningfully different (the only valid force-push path).
var reTagCmd = &cobra.Command{
	Use:   "re-tag",
	Short: "Move the current manifest tag to HEAD without rewriting main",
	Long: `re-tag deletes the manifest's current tag locally + on origin and
recreates it at HEAD. Used when CI needs a fresh tag-push trigger
without bumping the version.

The TAG is force-pushed (that's the whole point); main is never
touched. CLI tags are immutable and cannot use this recovery path.
Pre-flight checks are the same as publish minus the "tag doesn't
exist" gate (which would invert the meaning here).

If the tag doesn't exist, re-tag refuses and points at plain
publish — first-time releases use the bump path.`,
	RunE: runReTag,
}

func init() {
	reTagCmd.Flags().Bool("dry-run", false, "show what would happen without modifying anything")
	reTagCmd.Flags().String("dir", "", "manifest directory (default: cwd)")
	reTagCmd.Flags().Bool("ci", false, "run as a CI job: bot git identity, no signing (default: on when CI=true)")
}

func runReTag(c *cobra.Command, _ []string) error {
	dryRun, _ := c.Flags().GetBool("dry-run")
	dir, _ := c.Flags().GetString("dir")

	manifest, workDir, err := loadManifest(dir)
	if err != nil {
		return err
	}

	fmt.Printf("==> re-tag %s @ HEAD (%s mode, manifest %s)\n",
		manifest.Tag(), manifest.Mode, manifest.Path)

	engine := &Engine{
		Manifest: manifest,
		DryRun:   dryRun,
		WorkDir:  workDir,
		CI:       ciModeFromFlags(c),
	}

	// For agents, re-tag re-runs release-grade CI and re-uploads the
	// loader assets — the recovery path when the original publish tagged
	// but failed to upload. Same generous timeout as publish.
	timeout := 60 * time.Second
	if manifest.Mode == ModeAgent && !dryRun {
		var releaser releaseGate
		releaser, err = newAgentReleaseGate(filepath.Dir(manifest.Path))
		if err != nil {
			return err
		}
		defer releaser.cleanup()
		releaser.attach(engine)
		timeout = 30 * time.Minute
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	tag, err := engine.ReTag(ctx)
	if err != nil {
		return fmt.Errorf("re-tag failed: %w", err)
	}
	if dryRun {
		fmt.Printf("==> dry-run complete; tag %s NOT moved\n", tag)
		return nil
	}
	fmt.Printf("==> re-tagged %s\n", tag)
	return nil
}

// loadManifest resolves the working dir, detects the manifest, and
// returns the workDir to run git from. Centralized so publish + re-tag
// share the same surface.
//
// workDir = the git repo root (manifest's containing repo), found by
// walking up from the manifest path looking for `.git`. We don't
// assume the manifest is at the repo root — core's manifest lives
// at `version/info.codefly.yaml`, several levels deep.
func loadManifest(dirFlag string) (*Manifest, string, error) {
	dir := dirFlag
	if dir == "" {
		var err error
		dir, err = os.Getwd()
		if err != nil {
			return nil, "", fmt.Errorf("read cwd: %w", err)
		}
	}

	manifest, err := Detect(dir)
	if err != nil {
		return nil, "", err
	}

	workDir, err := findGitRoot(filepath.Dir(manifest.Path))
	if err != nil {
		return nil, "", fmt.Errorf("find git root from manifest %s: %w", manifest.Path, err)
	}
	return manifest, workDir, nil
}

// CodeUnitRelease identifies one version manifest included in a semantic
// repository release.
type CodeUnitRelease struct {
	CodeUnitID  string
	VersionFile string
}

// CodeUnitReleaseResult is the remote-confirmed semantic release.
type CodeUnitReleaseResult struct {
	Tag      string
	Revision string
	Units    []CodeUnitRelease
	Version  string
}

// ReleaseCodeUnits bumps all selected manifests in one commit and publishes
// one signed tag.
func ReleaseCodeUnits(ctx context.Context, workDir, bump string, units []CodeUnitRelease) (CodeUnitReleaseResult, error) {
	root, err := filepath.Abs(workDir)
	if err != nil {
		return CodeUnitReleaseResult{}, fmt.Errorf("resolve release root: %w", err)
	}
	if len(units) == 0 {
		return CodeUnitReleaseResult{}, fmt.Errorf("release requires at least one code unit")
	}
	units = append([]CodeUnitRelease(nil), units...)
	// Normalize in place before sorting and deduping so the ordering keys, the
	// uniqueness checks, and the returned Units all reflect the exact values the
	// release acts on — not the caller's raw, possibly-padded input.
	for i := range units {
		units[i].CodeUnitID = strings.TrimSpace(units[i].CodeUnitID)
		units[i].VersionFile = filepath.Clean(strings.TrimSpace(units[i].VersionFile))
	}
	sort.Slice(units, func(i, j int) bool {
		if units[i].CodeUnitID != units[j].CodeUnitID {
			return units[i].CodeUnitID < units[j].CodeUnitID
		}
		return units[i].VersionFile < units[j].VersionFile
	})
	seenIDs := map[string]bool{}
	seenFiles := map[string]bool{}
	manifests := make([]*Manifest, 0, len(units))
	for _, unit := range units {
		if unit.CodeUnitID == "" || unit.VersionFile == "." || filepath.IsAbs(unit.VersionFile) {
			return CodeUnitReleaseResult{}, fmt.Errorf("release code unit id and relative version file are required")
		}
		if seenIDs[unit.CodeUnitID] || seenFiles[unit.VersionFile] {
			return CodeUnitReleaseResult{}, fmt.Errorf("release code unit ids and version files must be unique")
		}
		seenIDs[unit.CodeUnitID] = true
		seenFiles[unit.VersionFile] = true
		path, pathErr := releaseManifestPath(root, unit.VersionFile)
		if pathErr != nil {
			return CodeUnitReleaseResult{}, pathErr
		}
		version, versionErr := readVersion(path)
		if versionErr != nil {
			return CodeUnitReleaseResult{}, fmt.Errorf("release manifest %s: %w", unit.VersionFile, versionErr)
		}
		if len(manifests) > 0 && !version.Equal(manifests[0].Version) {
			return CodeUnitReleaseResult{}, fmt.Errorf(
				"release manifests must share one current version: %s has %s, want %s",
				unit.VersionFile, version, manifests[0].Version,
			)
		}
		manifests = append(manifests, &Manifest{Path: path, Version: version})
	}
	engine := &Engine{
		Manifest: manifests[0], AdditionalManifests: manifests[1:],
		BumpType: bump, WorkDir: root, SignTag: true,
	}
	tag, err := engine.Release(ctx)
	if err != nil {
		return CodeUnitReleaseResult{}, err
	}
	revision, err := engine.git(ctx, "rev-parse", "HEAD")
	if err != nil {
		return CodeUnitReleaseResult{}, fmt.Errorf("resolve release revision: %w", err)
	}
	return CodeUnitReleaseResult{
		Tag: tag, Revision: strings.TrimSpace(revision), Units: units,
		Version: strings.TrimPrefix(tag, "v"),
	}, nil
}

func releaseManifestPath(root, relative string) (string, error) {
	path := filepath.Join(root, relative)
	evaluatedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("resolve release root: %w", err)
	}
	evaluatedPath, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", fmt.Errorf("resolve release manifest %s: %w", relative, err)
	}
	rel, err := filepath.Rel(evaluatedRoot, evaluatedPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("release manifest %s escapes the repository", relative)
	}
	return evaluatedPath, nil
}

// findGitRoot walks upward from start looking for a `.git` directory.
// Returns the first parent that contains it. If no `.git` is found
// before hitting the filesystem root, returns an error — every
// codefly repo is a git repo and a missing `.git` is a real
// configuration problem.
func findGitRoot(start string) (string, error) {
	cur, err := filepath.Abs(start)
	if err != nil {
		return "", err
	}
	for {
		if info, err := os.Stat(filepath.Join(cur, ".git")); err == nil && (info.IsDir() || !info.IsDir()) {
			// `.git` can be a directory (regular repo) OR a file
			// (worktree / submodule); both count.
			return cur, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("no .git found walking up from %s", start)
		}
		cur = parent
	}
}
