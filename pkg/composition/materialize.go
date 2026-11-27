package composition

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/codefly-dev/core/localsource"

	"github.com/codefly-dev/cli/pkg/modulecache"

	"github.com/Masterminds/semver"
	"github.com/codefly-dev/cli/pkg/cli"
	"github.com/codefly-dev/core/resources"
)

// overlayLockTimeout bounds how long one run waits for another to finish its
// overlay critical section. It is a var so a test can shorten it: the behavior
// worth exercising is what a run does once the wait is exhausted, not the wait.
var overlayLockTimeout = 5 * time.Minute

// overlayLockPath is the cross-process lock guarding the overlay under writeDir.
// Keyed by the directory written rather than the workspace, so two workspaces
// sharing an ancestor overlay serialize against each other.
func overlayLockPath(writeDir string) string {
	return filepath.Join(resources.CodeflyHomeDir(), "locks", fmt.Sprintf("%x.overlay.lock", sha256.Sum256([]byte(filepath.Clean(writeDir)))))
}

// WithOverlayLock runs fn holding the cross-process lock that guards the
// overlay under writeDir. Every read-decide-write cycle over codefly.local.yaml
// must run inside it: each writer saves the whole file, so two unsynchronized
// cycles lose whichever update landed first.
func WithOverlayLock(writeDir string, fn func() error) error {
	return WithFileLock(overlayLockPath(writeDir), overlayLockTimeout, fn)
}

// EnsureOverlayIgnored keeps codefly.local.yaml out of git. Every writer of the
// overlay calls it: the file records machine-local absolute paths, so a
// workspace that gains one without the ignore rule offers it to the next
// `git add -A`.
func EnsureOverlayIgnored(dir string) error {
	return ensureIgnored(dir, resources.LocalOverlayConfigurationName)
}

// MaterializePinnedModules pulls every composed module that resolves to a pinned
// artifact into the local module cache and points the overlay core loads at that
// cache directory. Core classifies a `source@version` reference as pinned but
// refuses to load it (there is no module-artifact store); this is the CLI-side
// resolve the classification defers to. Once the overlay names a local path, the
// subsequent `run service` reload loads the module as an ordinary local checkout,
// so composing a solution no longer requires a manual checkout + overlay entry
// per dependency.
//
// Only pinned identities are managed: a module the user is actively editing (a
// committed path, or an overlay `path`/`worktree` pointing outside the cache) is
// left untouched. Everything the CLI itself materializes is recorded as a
// receipt in the ResolutionRecordName sidecar, which is what keeps
// machine output distinguishable from a user checkout — including the `git:
// true` escape hatch, whose directive an overlay entry cannot hold beside the
// path it produced (core admits exactly one of path/worktree/pinned/git per
// entry), and which an explicit `pinned: true` later revokes.
//
// A module whose artifact cannot be pulled is handled by what the overlay would
// otherwise keep selecting. When the CLI has never materialized it, nothing
// stale exists: the entry is left unwritten with a warning, and core reports the
// precise pinned-load error if the run actually needs it — a single unpullable
// composed module never blocks an otherwise-bootable solution. When a previous
// run *did* materialize it, that path answers the old request, not this one:
// re-running the old checkout under a request it was never resolved for is how a
// failed upgrade silently keeps shipping the previous version. So the path is
// dropped from the overlay and materialization fails closed, naming the
// requested version and the one that path resolved to.
func MaterializePinnedModules(ctx context.Context, workspace *resources.Workspace) error {
	selection, err := localsource.FromEnv(ctx)
	if err != nil {
		return err
	}
	if selection != nil {
		ctx = localsource.WithSelection(ctx, selection)
		for _, ref := range workspace.Modules {
			if _, err := workspace.ResolveModule(ctx, ref); err != nil {
				return err
			}
		}
		return nil
	}
	writeDir := workspace.Dir()
	if dir := NearestOverlayDir(workspace.Dir()); dir != "" {
		writeDir = dir
	}
	// The whole read-decide-write cycle below (load the overlay, decide what
	// changed, save it back) must run as one critical section: two concurrent
	// `codefly run` processes targeting the same overlay file (e.g. `run
	// service` and `run job` in one workspace) would otherwise each load a
	// stale snapshot, compute their own full desired overlay.Resolve map, and
	// the second writer's full-map write would silently clobber whatever the
	// first writer had just added. A cross-process lock keyed on writeDir
	// serializes that cycle instead.
	return WithFileLock(overlayLockPath(writeDir), overlayLockTimeout, func() error {
		return materializePinnedModulesLocked(ctx, workspace, writeDir)
	})
}

// materializePinnedModulesLocked is MaterializePinnedModules' body, run while
// WithFileLock holds the overlay lock for writeDir.
// noteUnresolvedModule records a module whose materialization failed: with
// nothing materialized before, a warning and nothing else; with a stale path
// selected, the overlay is left naming a strategy rather than a location, so
// the module is unresolved instead of resolved-to-the-previous-answer. It
// returns the unresolved errors and the overlay's changed flag, extended.
func noteUnresolvedModule(overlay *resources.LocalOverlay, ref *resources.ModuleReference, receipt *ResolutionReceipt, directive *resources.ModuleResolveDirective, mode ResolutionMode, err error, unresolved []error, changed bool) ([]error, bool) {
	if directive == nil || directive.Path == "" {
		// Nothing was materialized for this module, so nothing stale can be
		// selected: leave it unresolved for core to report if the run needs it.
		cli.Warning("cannot pull pinned module <%s>: %v (it will be resolved when the run loads it, if needed)", ref.Name, err)
		return unresolved, changed
	}
	unresolved = append(unresolved, staleResolutionError(ref, receipt, directive.Path, err))
	// The overlay is left naming a strategy rather than a location, so the
	// module is unresolved instead of resolved-to-the-previous-answer. An
	// overlay git opt-out is restored rather than dropped: without it the
	// module would silently return to verified resolution on the next run.
	// A committed declaration needs no such restoration — it is not in
	// this file, and writing it here would forge a machine-local opt-out the
	// user never asked for and would have to delete by hand.
	// Service overrides survive either way: they are the user's own intent
	// about individual services, independent of where the module resolves,
	// and dropping them here would silently discard an edit that is still
	// valid. An entry left carrying only services is a valid overlay entry.
	replacement := &resources.ModuleResolveDirective{Git: mode == ResolutionModeGit}
	if directive != nil {
		replacement.Services = directive.Services
	}
	if replacement.Git || len(replacement.Services) > 0 {
		overlay.Resolve[ref.Name] = replacement
	} else {
		delete(overlay.Resolve, ref.Name)
	}
	// The receipt is deliberately kept. Outside a cache root — a clone
	// written before CODEFLY_HOME moved — it is the *only* thing that
	// identifies this path as machine output, so dropping it here would
	// strand the path as an apparent user checkout the moment the overlay
	// write below did not land (a failed .gitignore write, a failed save, a
	// kill), and pinnedManaged would then skip the module forever with the
	// stale checkout still selected. It answers no current request, so
	// keeping it makes nothing eligible; it only preserves ownership.
	return unresolved, true
}

func materializePinnedModulesLocked(ctx context.Context, workspace *resources.Workspace, writeDir string) error {
	// Resolve against the same overlay core will use: LoadLocalOverlay searches
	// upward, so a directive in an ancestor codefly.local.yaml (the shared-monorepo
	// layout) is honored here instead of being silently shadowed by a fresh
	// workspace-local file. Writes go back to that same file so its other entries
	// are preserved. Reading it fresh here (rather than reusing a snapshot read
	// before the lock was acquired) is what makes the lock actually prevent lost
	// updates instead of merely serializing writes of stale data.
	overlay, err := resources.LoadLocalOverlay(ctx, workspace.Dir())
	if err != nil {
		return fmt.Errorf("cannot load local overlay: %w", err)
	}
	if overlay == nil {
		overlay = &resources.LocalOverlay{}
	}
	if overlay.Resolve == nil {
		overlay.Resolve = map[string]*resources.ModuleResolveDirective{}
	}
	// What the CLI has already materialized, recorded beside the overlay because
	// an overlay entry cannot say so once the resolved path has replaced the
	// directive that selected it. A malformed record is fatal rather than read as
	// empty: treating it as empty would silently resolve a module the user opted
	// out of verification for through the verified package instead, and would
	// reclassify every machine path as a checkout the user manages.
	receipts, err := LoadResolutionReceipts(writeDir)
	if err != nil {
		return fmt.Errorf("cannot load %s: %w", ResolutionRecordName, err)
	}
	roots, err := moduleCacheRootsFor(workspace.Dir())
	if err != nil {
		return err
	}
	// How the workspace itself says each module resolves. Read once here rather
	// than per module: it is one side-parse of workspace.codefly.yaml, and a
	// malformed declaration must fail the whole materialization rather than
	// resolve some modules and not others.
	declared, err := LoadModuleResolutionsContext(ctx, workspace.Dir())
	if err != nil {
		return err
	}
	changed := false
	recorded := false
	unresolved := make([]error, 0, len(workspace.Modules))
	for _, ref := range workspace.Modules {
		directive := overlay.Resolve[ref.Name]
		receipt := receipts[ref.Name]
		if !pinnedManaged(ref, directive, receipt.ResolvedPath(), roots.owned...) {
			continue
		}
		mode := ResolutionModeFor(ref, directive, receipt, declared[ref.Name])
		if receipt != nil && receipt.Mode != mode {
			// The user changed how this module is materialized — an explicit
			// `pinned: true` revoking a git opt-out, or a `git: true` opting out
			// of verification. Drop the receipt now, not after a successful pull:
			// the point of saying so is that the new mode is attempted from here
			// on, even while it still fails.
			delete(receipts, ref.Name)
			recorded = true
		}
		resolved, err := materializeModule(ctx, workspace.Dir(), ref, roots.clone, mode)
		if err != nil {
			unresolved, changed = noteUnresolvedModule(overlay, ref, receipt, directive, mode, err, unresolved, changed)
			continue
		}
		if updateReceipt(receipts, ref.Name, &ResolutionReceipt{
			Source: ref.Source, Module: ref.Module, Requested: ref.Version,
			Mode: mode, Version: resolved.version, Path: resolved.dir,
			Digest: resolved.digest, Commit: resolved.commit,
		}) {
			recorded = true
		}
		// The resolved location *replaces* whatever selected the module: core
		// requires an overlay entry to select exactly one of
		// path/worktree/pinned/git, so leaving the original `git: true` next to
		// the path it produced would make the entry un-loadable on the next run.
		// Service overrides are carried across: they select services, not the
		// module, and the rewrite is only about how the module resolves.
		entry := &resources.ModuleResolveDirective{Path: resolved.dir}
		if directive != nil {
			entry.Services = directive.Services
		}
		if !selectsOnlyPath(directive, resolved.dir) {
			if directive != nil && directive.Git {
				// The user wrote this entry by hand; say that it is being consumed
				// rather than let them discover the rewrite as a surprise diff.
				cli.Info("module <%s> resolves to its git clone at %s; `git: true` is now recorded in %s", ref.Name, resolved.dir, ResolutionRecordName)
			}
			overlay.Resolve[ref.Name] = entry
			changed = true
		}
	}
	serviceChanged, serviceRecorded, serviceUnresolved := materializeServiceOverrides(ctx, workspace.Dir(), workspace.Modules, overlay, receipts, declared, roots)
	changed = changed || serviceChanged
	recorded = recorded || serviceRecorded
	unresolved = append(unresolved, serviceUnresolved...)
	if pruneStalePinnedEntries(overlay.Resolve, workspace.Modules, receipts, roots.owned...) {
		changed = true
	}
	if pruneStaleReceipts(receipts, workspace.Modules, requestedServiceOverrides(workspace.Modules, overlay)) {
		recorded = true
	}
	// The record is written before the overlay, and both under the same lock: a
	// crash between them leaves a receipt naming a materialization the overlay has
	// not adopted yet, which the next run simply redoes. The reverse order would
	// leave an overlay path with no receipt — machine output the CLI would then
	// mistake for a checkout the user manages, and never refresh again.
	if recorded {
		if err := SaveResolutionReceipts(ctx, writeDir, receipts); err != nil {
			return fmt.Errorf("cannot save %s: %w", ResolutionRecordName, err)
		}
		if err := ensureIgnored(writeDir, ResolutionRecordName); err != nil {
			return fmt.Errorf("cannot gitignore %s: %w", ResolutionRecordName, err)
		}
	}
	if changed {
		if err := resources.SaveLocalOverlay(ctx, writeDir, overlay); err != nil {
			return fmt.Errorf("cannot save local overlay: %w", err)
		}
		if err := ensureIgnored(writeDir, resources.LocalOverlayConfigurationName); err != nil {
			return fmt.Errorf("cannot gitignore %s: %w", resources.LocalOverlayConfigurationName, err)
		}
	}
	// Reported only once the invalidated overlay has been persisted: a run that
	// fails closed must leave the stale path gone on disk, not just in memory.
	return errors.Join(unresolved...)
}

// staleResolutionError reports that ref cannot be resolved as requested while a
// previous materialization is still named by the overlay. It names both sides —
// what is requested now and what the path it drops resolved to — because the
// whole failure is that those two disagree and the second was being run as if it
// answered the first.
func staleResolutionError(ref *resources.ModuleReference, receipt *ResolutionReceipt, path string, err error) error {
	return fmt.Errorf("module <%s>: cannot resolve requested version %s: %w; its previously %s no longer answers that request and has been dropped from %s",
		ref.Name, requestedVersionLabel(ref.Version), err, previousMaterializationLabel(receipt, path), resources.LocalOverlayConfigurationName)
}

// previousMaterializationLabel describes what the overlay is currently pointing
// at, naming the version it resolved to when a receipt records one.
func previousMaterializationLabel(receipt *ResolutionReceipt, path string) string {
	if receipt != nil && receipt.Version != "" {
		return fmt.Sprintf("resolved version %s at %s", receipt.Version, path)
	}
	return "materialization at " + path
}

// EnsurePinnedModules materializes every composed pinned module of workspace
// that is not already materialized for the request the workspace makes now.
// Every run-shaped entry point resolves through this — `run service`, `run job`,
// `run command`, `test service`, the dependency stacks the SDK spawns as `run
// service --exclude-root`, and the control plane's Run/Test/Build drivers —
// because a module composed by identity is classified as pinned by core and
// refused as a local checkout: without it the workspace fails to load anywhere
// except `run solution`, until someone has run that once on the machine.
//
// A module whose receipt already answers its request is left alone, so a
// workspace whose composition is fully materialized resolves with no network and
// without taking the overlay lock at all. That is also what keeps a bare `run
// service` from quietly changing what it boots: a `latest` reference keeps
// resolving to the version it was materialized at rather than upgrading under a
// run that only asked to start a service. `run solution` re-resolves
// unconditionally, and is how a floating reference is moved forward.
//
// A module that cannot be pulled is deliberately re-attempted on every later run
// rather than remembered as failed. The usual causes — absent credentials, an
// unreachable remote — are fixed outside codefly, so caching the failure would
// leave `run service` refusing work that would now succeed and reintroduce the
// "run `codefly run solution` first" step this exists to remove. The standing
// cost is one tag lookup per run per module that is not materialized; a
// composition that fully materializes pays nothing.
//
// Materialization is also what invalidates. When a request can no longer be
// resolved while a previous materialization is still selected, that path is
// dropped from the overlay and the run fails closed, rather than booting the
// version the *previous* request resolved to. So this writes to
// codefly.local.yaml on some failing runs, by design: leaving the stale pointer
// behind is what would let a failed upgrade keep silently shipping the old one.
func EnsurePinnedModules(ctx context.Context, workspace *resources.Workspace) error {
	selection, err := localsource.FromEnv(ctx)
	if err != nil {
		return err
	}
	if selection != nil {
		return MaterializePinnedModules(localsource.WithSelection(ctx, selection), workspace)
	}
	answered, err := pinnedRequestsAnswered(ctx, workspace)
	if err != nil {
		return err
	}
	if answered {
		return nil
	}
	err = MaterializePinnedModules(ctx, workspace)
	if !errors.Is(err, ErrLockTimeout) {
		return err
	}
	// Another run held the overlay lock for the whole wait. It was almost
	// certainly materializing this same workspace — concurrent `run service`
	// processes from one SDK dependency stack all arrive here together on a cold
	// machine — so ask again before failing. When the holder resolved what this
	// run needed, its precondition is satisfied and there is nothing to fail on.
	answered, answeredErr := pinnedRequestsAnswered(ctx, workspace)
	if answeredErr != nil {
		return errors.Join(err, answeredErr)
	}
	if answered {
		return nil
	}
	return err
}

// materializationState is what every read of "is this workspace materialized?"
// starts from: the overlay core will resolve against, the receipts recorded
// beside it, the cache roots in force now, and the workspace's own committed
// resolution declarations. Loaded once per question rather than per module.
type materializationState struct {
	overlay   *resources.LocalOverlay
	receipts  map[string]*ResolutionReceipt
	roots     moduleCacheRoots
	declared  map[string]WorkspaceResolution
	recordDir string
}

func loadMaterializationState(ctx context.Context, workspace *resources.Workspace) (*materializationState, error) {
	overlay, err := resources.LoadLocalOverlay(ctx, workspace.Dir())
	if err != nil {
		return nil, fmt.Errorf("cannot load local overlay: %w", err)
	}
	recordDir := workspace.Dir()
	if dir := NearestOverlayDir(workspace.Dir()); dir != "" {
		recordDir = dir
	}
	receipts, err := LoadResolutionReceipts(recordDir)
	if err != nil {
		return nil, fmt.Errorf("cannot load %s: %w", ResolutionRecordName, err)
	}
	roots, err := moduleCacheRootsFor(workspace.Dir())
	if err != nil {
		return nil, err
	}
	declared, err := LoadModuleResolutionsContext(ctx, workspace.Dir())
	if err != nil {
		return nil, err
	}
	return &materializationState{overlay: overlay, receipts: receipts, roots: roots, declared: declared, recordDir: recordDir}, nil
}

// UnmaterializedModule is a composed pinned module core cannot load as a local
// checkout on this machine right now. MissingPath is set when the overlay does
// select a materialization for it but that directory is gone or empty; empty
// when nothing has ever been materialized for it (no overlay path at all, or an
// entry that names a strategy — `git: true`, `pinned: true`, service overrides
// only — rather than a location).
type UnmaterializedModule struct {
	Name        string
	MissingPath string
}

// UnmaterializedModules names every composed pinned module that the next
// module load would refuse: nothing about it is materialized, or what was is
// gone. It is the read-only half of EnsurePinnedModules — the same ownership
// rule (pinnedManaged) decides which modules are the CLI's to materialize, and
// nothing is pulled or written — so a command that must not write, `codefly
// doctor workspace`, can say precisely which modules a materializing command
// has yet to pull instead of relaying core's refusal to load them.
//
// It is deliberately narrower than pinnedRequestsAnswered: a materialization
// that answers a different request than the workspace makes now, or one that
// sits under a cache root no longer in force, still loads — it is stale, not
// absent — and is reported as such by the caller rather than here.
func UnmaterializedModules(ctx context.Context, workspace *resources.Workspace) ([]UnmaterializedModule, error) {
	state, err := loadMaterializationState(ctx, workspace)
	if err != nil {
		return nil, err
	}
	var missing []UnmaterializedModule
	for _, ref := range workspace.Modules {
		var directive *resources.ModuleResolveDirective
		if state.overlay != nil {
			directive = state.overlay.Resolve[ref.Name]
		}
		receipt := state.receipts[ref.Name]
		if !pinnedManaged(ref, directive, receipt.ResolvedPath(), state.roots.owned...) {
			continue
		}
		if directive == nil || directive.Path == "" {
			missing = append(missing, UnmaterializedModule{Name: ref.Name})
			continue
		}
		// A relative overlay path is relative to the file that holds it, which
		// is how core resolves it; checked the same way so a workspace-relative
		// materialization is not misread from whatever the working directory is.
		path := directive.Path
		if !filepath.IsAbs(path) {
			path = filepath.Join(state.recordDir, path)
		}
		if !dirPopulated(path) {
			missing = append(missing, UnmaterializedModule{Name: ref.Name, MissingPath: path})
		}
	}
	return missing, nil
}

// pinnedRequestsAnswered reports whether every composed pinned module is already
// materialized for the request the workspace makes now. It needs no network and
// pulls nothing: the receipt records which request its path answered, so this is
// a pure comparison — the fast path that decides whether materialization has any
// work to do at all.
//
// A module is answered when the overlay selects the very path that module's
// receipt records and that receipt was written for this exact request. Everything
// else is unanswered and must be materialized: an entry the CLI has never written
// (the clean-machine case), a path whose receipt answers an older version, and a
// `git: true` or `pinned: true` directive, which names a resolution strategy
// rather than a location. A module the user manages — a committed path, or an
// overlay `path`/`worktree` of their own — is governed by no committed version,
// so it is never what makes a workspace unanswered.
func pinnedRequestsAnswered(ctx context.Context, workspace *resources.Workspace) (bool, error) {
	state, err := loadMaterializationState(ctx, workspace)
	if err != nil {
		return false, err
	}
	overlay, receipts, roots, declared := state.overlay, state.receipts, state.roots, state.declared
	for _, ref := range workspace.Modules {
		var directive *resources.ModuleResolveDirective
		if overlay != nil {
			directive = overlay.Resolve[ref.Name]
		}
		receipt := receipts[ref.Name]
		if !pinnedManaged(ref, directive, receipt.ResolvedPath(), roots.owned...) {
			continue
		}
		if !moduleReceiptAnswers(ref, directive, receipt, ResolutionModeFor(ref, directive, receipt, declared[ref.Name])) {
			return false, nil
		}
		// The receipt answers the request, but only where the materialization it
		// names actually is. A path outside today's roots was written by a previous
		// ModuleCacheEnv (or CODEFLY_HOME), and a path that is gone was deleted
		// from under us. Both otherwise read as answered here, and this is the
		// only gate every run-shaped entry point passes through — `run service`,
		// `run job`, `test service`, the SDK's dependency stacks — while only `run
		// solution` re-resolves unconditionally. So a run would report the request
		// answered and hand core a directory that has moved or vanished. Answering
		// "no" is what re-materializes it under the root in force now.
		if !roots.holds(directive.Path) || !dirPopulated(directive.Path) {
			return false, nil
		}
	}
	if overlay == nil {
		return true, nil
	}
	for _, ref := range workspace.Modules {
		directive := overlay.Resolve[ref.Name]
		if directive == nil {
			continue
		}
		moduleMode := ResolutionModeFor(ref, directive, receipts[ref.Name], declared[ref.Name])
		for service, serviceDirective := range directive.Services {
			receipt := receipts[serviceReceiptKey(ref.Name, service)]
			if !serviceManaged(serviceDirective, receipt.ResolvedPath(), roots.owned...) {
				continue
			}
			if !serviceReceiptAnswers(ref, serviceDirective, receipt, moduleMode) {
				return false, nil
			}
			// Same gate as the module loop above: a path under a root that is no
			// longer in force, or one that has been deleted, is not an answered
			// request however well the receipt matches.
			if !roots.holds(serviceDirective.Path) || !dirPopulated(serviceDirective.Path) {
				return false, nil
			}
		}
	}
	return true, nil
}

// latestVersion is the floating reference: the constraint that asks for the
// highest published version rather than naming one. An absent version means the
// same thing.
const latestVersion = "latest"

// commitPin is the one spelling of a commit pin: the full 40-hex object name,
// lowercase, as `git rev-parse` prints it. An abbreviated SHA is refused
// because it is not immutable — it can become ambiguous as the repository
// grows — and a branch name is refused because it moves; both keep today's
// "no such tag" error.
var commitPin = regexp.MustCompile(`^[0-9a-f]{40}$`)

// abbreviatedCommitPin is the near miss: hex, but not the full object name. Git
// resolves one locally and a remote does not, so a pin spelled this way is read
// as a REF NAME by every clone — which is why the failure arrives as
// "Remote branch e55299311a8a not found in upstream origin", naming a branch
// nobody wrote. AbbreviatedCommitPin exists to say that instead.
var abbreviatedCommitPin = regexp.MustCompile(`^[0-9a-fA-F]{4,39}$`)

// CommitPin reports the commit a `version:` pins, when it pins one: exactly
// 40 lowercase hex characters. Such a pin is for validation — a cell composes
// modules at commits, and the tag is cut once the cell is green — so a release
// still needs a tag.
func CommitPin(version string) (string, bool) {
	version = strings.TrimSpace(version)
	if !commitPin.MatchString(version) {
		return "", false
	}
	return version, true
}

// IsCommitPin reports whether version is a commit pin (see CommitPin).
func IsCommitPin(version string) bool {
	_, ok := CommitPin(version)
	return ok
}

// AbbreviatedCommitPin reports whether version is hex but shorter than the full
// object name, the one spelling that LOOKS like a commit pin and resolves
// nowhere: `git clone --branch <ref>` and `git ls-remote <ref>` both read it as a
// ref name, so the clone fails naming a branch that was never written.
//
// It is deliberately only a shape test. A repository may publish a tag whose name
// happens to be hex, so a caller that holds the source's tags must check those
// first and treat a published tag as a tag; a caller with no tags in hand should
// report this as the likely cause rather than a certainty.
func AbbreviatedCommitPin(version string) bool {
	version = strings.TrimSpace(version)
	return !commitPin.MatchString(version) && abbreviatedCommitPin.MatchString(version)
}

// uppercaseCommitPin is the full object name in the wrong case. commitPin is
// lowercase-only — `git rev-parse` prints lowercase — so a SHA pasted from a web
// UI that renders it uppercase is a 40-character near miss that is neither a
// commit pin nor an abbreviation, and without this it got the vaguest message of
// the three.
var uppercaseCommitPin = regexp.MustCompile(`^[0-9a-fA-F]{40}$`)

// UppercaseCommitPin reports whether version is the full 40-character object name
// but not in the lowercase spelling a commit pin takes.
func UppercaseCommitPin(version string) bool {
	version = strings.TrimSpace(version)
	return !commitPin.MatchString(version) && uppercaseCommitPin.MatchString(version)
}

// UnresolvablePin is why version can never name anything, given the tags its
// source publishes — or ok false when it resolves, or may.
//
// A pin is handed to git as a REF NAME. Only the lowercase 40-character object
// name and a published tag resolve, so a hex string that is neither names
// nothing, and the clone fails reporting a branch nobody wrote. ONE predicate
// answers it for every spelling, because the first version of this check derived
// the question twice and the two answers disagreed: a hex-looking tag was
// protected in one place and refused in the other, and a pin hold could still
// carry the spelling the other guard had not learned.
//
// tags may be nil, which means "not known"; a pin is then judged on its shape
// alone, since a shape that cannot resolve cannot be rescued by a tag list we
// could not read.
func UnresolvablePin(version string, tags []string) (string, bool) {
	version = strings.TrimSpace(version)
	if slices.Contains(tags, version) {
		return "", false
	}
	switch {
	case AbbreviatedCommitPin(version):
		return "an abbreviated commit SHA, which resolves nowhere: a pin is read as a git ref, and only the full 40-character object name or a tag its source publishes resolves. Use the full SHA", true
	case UppercaseCommitPin(version):
		return "the 40-character object name, but not in the lowercase spelling a commit pin takes, as `git rev-parse` prints it. Lowercase it", true
	}
	return "", false
}

func requestedVersionLabel(version string) string {
	if strings.TrimSpace(version) == "" {
		return latestVersion
	}
	return version
}

// selectsOnlyPath reports whether the directive already names exactly the
// materialized path and nothing else, so a steady-state run rewrites nothing.
// Service overrides are ignored: they ride alongside the module selector rather
// than being one, so an entry that carries them is still "only path".
func selectsOnlyPath(directive *resources.ModuleResolveDirective, path string) bool {
	return directive != nil && directive.Path == path && directive.Worktree == "" && !directive.Pinned && !directive.Git
}

// updateReceipt stores the receipt for name, reporting whether it differs from
// the one already recorded — an unchanged receipt must not dirty the sidecar, so
// a steady-state run rewrites nothing.
func updateReceipt(receipts map[string]*ResolutionReceipt, name string, receipt *ResolutionReceipt) bool {
	if previous, ok := receipts[name]; ok && *previous == *receipt {
		return false
	}
	receipts[name] = receipt
	return true
}

// pruneStaleReceipts drops receipts for modules that are no longer composed, so
// a removed dependency does not silently re-enter unverified resolution if it is
// composed again later. Reports whether it changed the map.
func pruneStaleReceipts(receipts map[string]*ResolutionReceipt, modules []*resources.ModuleReference, serviceOverrides map[string]bool) bool {
	present := make(map[string]bool, len(modules)+len(serviceOverrides))
	for _, ref := range modules {
		present[ref.Name] = true
	}
	for key := range serviceOverrides {
		present[key] = true
	}
	changed := false
	for name := range receipts {
		if !present[name] {
			delete(receipts, name)
			changed = true
		}
	}
	return changed
}

// materialization is what one pinned reference resolved to, in the terms a
// receipt records: the module directory plus the exact version (and, when the
// module package was verified, the digest and commit) behind it.
type materialization struct {
	dir     string
	version string
	digest  string
	commit  string
}

// materializeModule resolves ref to a materialization: through the verified
// module package (ResolvePinnedModule) by default, or through the unverified
// git clone when mode says this module is opted out — by the machine-local
// `resolve.<name>.git: true`, or by the workspace's own committed
// `module-resolution` entry. The warning names which, because the two are undone in
// different files.
func materializeModule(ctx context.Context, workspaceDir string, ref *resources.ModuleReference, cacheRoot string, mode ResolutionMode) (*materialization, error) {
	if mode.Unverified() {
		switch mode {
		case ResolutionModeCommit:
			cli.Warning("commit pin for %s: cloned at %s, unverified — a commit pin is for validation; release from a tag", ref.Name, ref.Version)
		case ResolutionModeDeclaredGit:
			cli.Warning("unverified git clone for %s (declared in %s)", ref.Name, resources.WorkspaceConfigurationName)
		default:
			cli.Warning("unverified git clone for %s", ref.Name)
		}
		dir, tag, err := ensurePinnedArtifact(ctx, ref, cacheRoot)
		if err != nil {
			return nil, err
		}
		resolved := &materialization{dir: dir, version: tag}
		if commit, ok := CommitPin(tag); ok {
			// The commit is the one fact a commit pin establishes, so the receipt
			// records it where a verified package records its peeled commit.
			resolved.commit = commit
		}
		return resolved, nil
	}
	resolved, err := ResolvePinnedModule(ctx, workspaceDir, ref)
	if err != nil {
		return nil, err
	}
	return &materialization{dir: resolved.Dir, version: resolved.Version, digest: resolved.Digest, commit: resolved.Commit}, nil
}

// moduleCacheRoots are the roots this process materializes into, together with
// the subset that may be read as proof the CLI wrote a path.
type moduleCacheRoots struct {
	clone    string
	verified string
	// owned are the roots that hold nothing but CLI output, so an overlay path
	// under one is proof the CLI wrote it even when no receipt survives (the
	// pre-receipt records that migration still has to reclaim). A root the
	// developer configured through ModuleCacheEnv is deliberately absent: it is a
	// directory they chose, may already keep their own checkouts in, and the docs
	// suggest pointing at exactly such a tree. Reading containment there as
	// ownership is what let `run` overwrite a hand-written `resolve.<name>.path`
	// aimed at a module they were editing, and let pruneStalePinnedEntries delete
	// that entry outright. Under a configured root, ownership rests on the
	// receipt's exact path — which the CLI always writes for what it materializes,
	// and which no user checkout can collide with.
	owned []string
}

// moduleCacheRootsFor resolves where this process materializes modules for
// workspaceDir, failing rather than defaulting when ModuleCacheEnv is unusable.
func moduleCacheRootsFor(workspaceDir string) (moduleCacheRoots, error) {
	configured, err := configuredModuleCacheRoot()
	if err != nil {
		return moduleCacheRoots{}, err
	}
	clone, err := pinnedModuleCacheRoot()
	if err != nil {
		return moduleCacheRoots{}, err
	}
	verified, err := verifiedPinnedModuleCacheRoot(workspaceDir)
	if err != nil {
		return moduleCacheRoots{}, err
	}
	roots := moduleCacheRoots{clone: clone, verified: verified}
	if configured == "" {
		roots.owned = []string{clone, verified}
	}
	return roots, nil
}

// holds reports whether path is inside a root this process materializes into.
// That is the question "is this materialization still where modules go today",
// which is not the question "did the CLI write it" — a configured root answers
// yes here and contributes nothing to ownership.
func (roots moduleCacheRoots) holds(path string) bool {
	return underAnyDir([]string{roots.clone, roots.verified}, path)
}

// verifiedPinnedModuleCacheRoot is the verified-package cache root
// (modulecache.VerifiedRoot).
func verifiedPinnedModuleCacheRoot(workspaceDir string) (string, error) {
	return modulecache.VerifiedRoot(workspaceDir)
}

// pruneStalePinnedEntries drops auto-managed cache entries whose module is no
// longer composed, so a removed dependency does not leave a dangling overlay
// pointer at a stale checkout. Only entries the CLI itself wrote are removed —
// a path under a cache root, or one matching the path on that module's receipt;
// user directives are never touched. Reports whether it changed the map.
func pruneStalePinnedEntries(resolve map[string]*resources.ModuleResolveDirective, modules []*resources.ModuleReference, receipts map[string]*ResolutionReceipt, cacheRoots ...string) bool {
	present := make(map[string]bool, len(modules))
	for _, ref := range modules {
		present[ref.Name] = true
	}
	changed := false
	for name, directive := range resolve {
		if present[name] || directive == nil {
			continue
		}
		// Per-service materializations the CLI wrote are collected with their
		// module. Overrides the USER wrote are left alone: they are machine-local
		// intent, and silently deleting them would mean removing and re-adding a
		// module quietly discards an override they set up. A surviving one is
		// reported by doctor's service_override_active the moment the module is
		// composed again, so it never comes back unseen.
		for _, service := range sortedKeys(directive.Services) {
			serviceDirective := directive.Services[service]
			if serviceDirective.Path == "" {
				continue
			}
			if !serviceManaged(serviceDirective, receipts[serviceReceiptKey(name, service)].ResolvedPath(), cacheRoots...) {
				continue
			}
			delete(directive.Services, service)
			changed = true
		}
		if directive.Path != "" && (directive.Path == receipts[name].ResolvedPath() || underAnyDir(cacheRoots, directive.Path)) {
			// The module's own materialization is machine output and goes. The entry
			// itself survives only if user directives are still on it.
			directive.Path = ""
			changed = true
		}
		if selectsNothing(directive) {
			delete(resolve, name)
			changed = true
		}
	}
	return changed
}

// selectsNothing reports whether an overlay entry has nothing left to say. Core
// rejects such an entry, so one must never be left behind in the file.
func selectsNothing(directive *resources.ModuleResolveDirective) bool {
	return directive.Path == "" && directive.Worktree == "" && !directive.Pinned && !directive.Git && len(directive.Services) == 0
}

// pinnedManaged reports whether the CLI should resolve ref by pulling its pinned
// artifact. A reference is managed when it carries a committed identity (source)
// and the user has not overridden its location: no committed path, and either no
// overlay directive, an explicit `pinned: true` or `git: true` (both name a
// resolution strategy, not a location), or a `path` the CLI itself wrote — either
// the path on that module's receipt, or one under a cache root. A user's own
// `path`/`worktree` directive — the "I am editing this module" case — is left
// alone. recordedPath is matched exactly rather than by cache-root prefix, so a
// moved CODEFLY_HOME does not turn a materialization the CLI wrote into a
// directory it refuses to touch.
//
// A module the workspace declares as git-resolved needs no case of its own:
// the declaration lives in workspace.codefly.yaml, so the overlay entry is
// either absent (managed) or the path the CLI wrote in answer to it (managed by
// receipt), and pruneStalePinnedEntries keeps reclaiming that path when the
// module stops being composed.
func pinnedManaged(ref *resources.ModuleReference, directive *resources.ModuleResolveDirective, recordedPath string, cacheRoots ...string) bool {
	if ref.Source == "" || ref.PathOverride != nil {
		return false
	}
	if directive == nil || directive.Pinned || directive.Git {
		return true
	}
	if directive.Worktree != "" {
		return false
	}
	if directive.Path == "" {
		// The entry selects no location for the module itself: it carries only
		// service overrides, which select services rather than the module. Core
		// classifies such a reference as pinned and defers to the CLI to resolve
		// it, so the module is still the CLI's to materialize — "exactly as if the
		// entry were absent". Reading it as a user override instead left the
		// module unmaterialized and the run unable to load it.
		return len(directive.Services) > 0
	}
	return directive.Path == recordedPath || underAnyDir(cacheRoots, directive.Path)
}

// ensurePinnedArtifact resolves ref's version to an immutable tag (or the
// commit a commit pin names), pulls the artifact into the version-keyed cache
// if it is not already there, and returns the module directory (the checkout,
// joined with the optional module subpath) along with the tag or commit it
// resolved to. A concrete version consults only the cache — no network — when
// the checkout is already present, so a cached solution boots offline. The
// cache key is `<source>@<version>` either way: a commit lands at
// `<source>/<sha>/` beside the `<source>/<tag>/` checkouts.
func ensurePinnedArtifact(ctx context.Context, ref *resources.ModuleReference, cacheRoot string) (string, string, error) {
	url := PinnedSourceURL(ref.Source)
	sourceCache := filepath.Join(cacheRoot, filepath.FromSlash(ref.Source))
	tag, err := resolvePinnedTag(ctx, url, ref.Version, sourceCache)
	if err != nil {
		return "", "", err
	}
	checkout := filepath.Join(sourceCache, tag)
	if !dirPopulated(checkout) {
		if err := clonePinnedArtifact(ctx, url, tag, cacheRoot, checkout, ref); err != nil {
			return "", "", err
		}
	}
	dir := checkout
	if ref.Module != "" {
		dir = filepath.Join(dir, filepath.FromSlash(ref.Module))
	}
	if !dirPopulated(dir) {
		return "", "", fmt.Errorf("pulled %s@%s but module subpath %q is missing", ref.Source, tag, ref.Module)
	}
	return dir, tag, nil
}

// clonePinnedArtifact clones url at tag into a temp directory alongside the cache
// (same filesystem, so the promotion is an atomic rename), verifies the ref is an
// immutable tag rather than a moved branch, then promotes it to checkout. A
// concurrent run that populated checkout first wins; this one discards its clone.
//
// When tag is a commit pin the clone is of that commit (cloneAtCommit) and the
// immutability check holds by construction: a commit's name is the hash of its
// content, so there is nothing a remote can move it to. What is verified
// instead is that the checkout's HEAD is the pinned commit.
func clonePinnedArtifact(ctx context.Context, url, tag, cacheRoot, checkout string, ref *resources.ModuleReference) error {
	staging := filepath.Join(cacheRoot, stagingCacheDirName)
	if err := os.MkdirAll(staging, 0o755); err != nil {
		return fmt.Errorf("create module cache: %w", err)
	}
	warnIfCacheRootIsVersioned(cacheRoot)
	sweepStalePulls(cacheRoot)
	tmp, err := os.MkdirTemp(staging, "pull-*")
	if err != nil {
		return fmt.Errorf("create clone directory: %w", err)
	}
	defer os.RemoveAll(tmp)

	cli.Info("pulling pinned module <%s> from %s@%s", ref.Name, ref.Source, tag)
	if commit, ok := CommitPin(tag); ok {
		if err := cloneAtCommit(ctx, url, commit, tmp); err != nil {
			return fmt.Errorf("clone %s@%s: %w", url, commit, err)
		}
	} else {
		if out, err := gitCommand(ctx, "clone", "--quiet", "--depth", "1", "--branch", tag, url, tmp).CombinedOutput(); err != nil {
			// A pin is handed to git as a REF NAME, so an abbreviated SHA — which
			// git resolves locally and a remote does not — arrives here as
			// "Remote branch <pin> not found in upstream origin", naming a branch
			// nobody wrote. Said plainly once the clone has actually failed, so a
			// tag whose name happens to be hex is never pre-refused on a shape
			// test alone.
			if AbbreviatedCommitPin(tag) {
				return fmt.Errorf("clone %s@%s: %s does not publish a ref named %q, and a %d-character hex pin is an abbreviated commit SHA, which resolves nowhere: only the full 40-character object name or a published tag resolves. Use the full SHA",
					url, tag, ref.Source, tag, len(tag))
			}
			return fmt.Errorf("clone %s@%s: %w: %s", url, tag, err, strings.TrimSpace(string(out)))
		}
		if err := gitCommand(ctx, "-C", tmp, "show-ref", "--verify", "--quiet", "refs/tags/"+tag).Run(); err != nil {
			return fmt.Errorf("%s@%s is not an immutable tag", ref.Source, tag)
		}
	}
	if err := os.MkdirAll(filepath.Dir(checkout), 0o755); err != nil {
		return fmt.Errorf("create cache directory: %w", err)
	}
	if err := os.Rename(tmp, checkout); err != nil {
		if dirPopulated(checkout) {
			return nil
		}
		return fmt.Errorf("promote cached module: %w", err)
	}
	return nil
}

// cloneAtCommit populates dir with a checkout of url at exactly commit. It
// first asks for that one object shallowly — a `fetch --depth 1 origin <sha>`,
// which GitHub and any server with uploadpack.allowReachableSHA1InWant honour —
// and, when the server refuses a request for an unadvertised object, fetches
// every branch and tag and checks the commit out of that. Either way the
// result is judged by one fact: HEAD is the pinned commit.
func cloneAtCommit(ctx context.Context, url, commit, dir string) error {
	for _, args := range [][]string{
		{"init", "--quiet"},
		{"remote", "add", "origin", url},
	} {
		if out, err := gitCommand(ctx, append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			return fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(out)))
		}
	}
	if out, err := gitCommand(ctx, "-C", dir, "fetch", "--quiet", "--depth", "1", "origin", commit).CombinedOutput(); err != nil {
		// The refusal is the server's policy, not a missing commit; a commit the
		// remote does not hold fails the full fetch's checkout below by name.
		if full, fullErr := gitCommand(ctx, "-C", dir, "fetch", "--quiet", "--tags", "origin").CombinedOutput(); fullErr != nil {
			return fmt.Errorf("fetch commit %s: %w: %s; full fetch: %w: %s", commit, err, strings.TrimSpace(string(out)), fullErr, strings.TrimSpace(string(full)))
		}
	}
	if out, err := gitCommand(ctx, "-C", dir, "checkout", "--quiet", "--detach", commit).CombinedOutput(); err != nil {
		return fmt.Errorf("checkout commit %s: %w: %s", commit, err, strings.TrimSpace(string(out)))
	}
	head, err := gitCommand(ctx, "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		return fmt.Errorf("read HEAD: %w", err)
	}
	if got := strings.TrimSpace(string(head)); got != commit {
		return fmt.Errorf("checked out %s, want commit %s", got, commit)
	}
	return nil
}

// resolvePinnedTag maps a committed version constraint to a concrete tag. A
// commit pin is its own answer — no "v" prefix, no lookup. An
// explicit version is used as its tag (gaining the conventional "v" prefix when it
// is a bare semver) and never touches the network. A "latest" (or empty)
// constraint asks the remote for the highest published tag; a semver range (e.g.
// ">=0.0.49") asks for the highest published tag that satisfies it. When the
// remote is unreachable either degrades to the highest satisfying tag already in
// the local cache, so a warmed-up solution still boots offline.
//
// A range follows semver constraint semantics: a pre-release tag satisfies a
// range only when the range itself names a pre-release (e.g. ">=0.0.49-0"). This
// differs from `latest`, which selects a pre-release when no stable tag exists.
func resolvePinnedTag(ctx context.Context, url, version, sourceCache string) (string, error) {
	version = strings.TrimSpace(version)
	if commit, ok := CommitPin(version); ok {
		return commit, nil
	}
	if version == "" || version == latestVersion {
		return highestTag(ctx, url, sourceCache, nil, version)
	}
	if _, err := semver.NewVersion(strings.TrimPrefix(version, "v")); err == nil {
		if strings.HasPrefix(version, "v") {
			return version, nil
		}
		return "v" + version, nil
	}
	constraint, err := semver.NewConstraint(version)
	if err != nil {
		return version, nil
	}
	return highestTag(ctx, url, sourceCache, constraint, version)
}

// highestTag returns the highest published tag on url satisfying constraint (any
// tag when constraint is nil, the `latest` case). It degrades to the highest
// satisfying tag in the local cache only when the remote is *unreachable*, so a
// warmed-up solution still boots offline. When the remote answers but publishes
// no satisfying tag, that is a hard error the cache must not mask — otherwise a
// yanked or since-removed tag left in the cache would silently boot in place of an
// unsatisfiable range. label names the requested constraint for that error.
func highestTag(ctx context.Context, url, sourceCache string, constraint *semver.Constraints, label string) (string, error) {
	tags, err := remoteTags(ctx, url)
	if err != nil {
		if cached := highestSemverTag(cachedTags(sourceCache), constraint); cached != "" {
			return cached, nil
		}
		return "", err
	}
	if tag := highestSemverTag(tags, constraint); tag != "" {
		return tag, nil
	}
	if constraint != nil {
		return "", fmt.Errorf("no published tag on %s satisfies %q", url, label)
	}
	return "", fmt.Errorf("no semver tags published on %s", url)
}

// remoteTags lists the published tag names on url. Its error means the remote
// could not be reached (or refused): an empty-but-reachable remote returns an
// empty slice and no error, so callers can tell "unreachable" from "no such tag".
func remoteTags(ctx context.Context, url string) ([]string, error) {
	out, err := gitCommand(ctx, "ls-remote", "--tags", "--refs", url).Output()
	if err != nil {
		return nil, fmt.Errorf("list tags of %s: %w", url, err)
	}
	var tags []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			continue
		}
		tags = append(tags, strings.TrimPrefix(fields[1], "refs/tags/"))
	}
	return tags, nil
}

// cachedTags lists the version-keyed subdirectories already present under a
// source's cache (each is a pulled tag). Transient .pull-* clone directories and
// non-tag entries are excluded by highestSemverTag's parse.
func cachedTags(sourceCache string) []string {
	entries, err := os.ReadDir(sourceCache)
	if err != nil {
		return nil
	}
	var tags []string
	for _, entry := range entries {
		if entry.IsDir() {
			tags = append(tags, entry.Name())
		}
	}
	return tags
}

// highestSemverTag returns the highest semver tag from tags that satisfies
// constraint (any tag when constraint is nil), preferring a stable release; a
// pre-release wins only when no stable tag is present. Non-semver tags are
// ignored. Returns "" when none parse or none satisfy.
func highestSemverTag(tags []string, constraint *semver.Constraints) string {
	type tagged struct {
		tag string
		ver *semver.Version
	}
	var stable, pre []tagged
	for _, tag := range tags {
		ver, err := semver.NewVersion(strings.TrimPrefix(tag, "v"))
		if err != nil {
			continue
		}
		if constraint != nil && !constraint.Check(ver) {
			continue
		}
		if ver.Prerelease() == "" {
			stable = append(stable, tagged{tag: tag, ver: ver})
		} else {
			pre = append(pre, tagged{tag: tag, ver: ver})
		}
	}
	pick := stable
	if len(pick) == 0 {
		pick = pre
	}
	if len(pick) == 0 {
		return ""
	}
	sort.Slice(pick, func(i, j int) bool { return pick[i].ver.LessThan(pick[j].ver) })
	return pick[len(pick)-1].tag
}

// sweepStalePulls removes clone directories orphaned by a hard kill (the deferred
// cleanup in clonePinnedArtifact never ran). The one-hour floor keeps the sweep
// from ever touching a concurrent run's in-progress clone.
func sweepStalePulls(cacheRoot string) {
	// The reserved staging directory, and the top level for `.pull-*` trees left
	// by a version that staged there — otherwise those would never be reclaimed
	// by anything, having stopped being written but not stopped existing.
	sweepStaleDir(filepath.Join(cacheRoot, stagingCacheDirName), "pull-")
	sweepStaleDir(cacheRoot, ".pull-")
}

func sweepStaleDir(dir, prefix string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), prefix) {
			continue
		}
		info, err := entry.Info()
		if err != nil {
			continue
		}
		if time.Since(info.ModTime()) > time.Hour {
			_ = os.RemoveAll(filepath.Join(dir, entry.Name()))
		}
	}
}

// versionedRootWarned keeps the advisory below to once per root per process: a
// run that pulls ten modules has one thing to say, not ten.
var versionedRootWarned sync.Map

// warnIfCacheRootIsVersioned says so when a *configured* cache root sits inside a
// git work tree, because everything written there is regenerable machine output
// that will show up as untracked files in someone's repository — and a cache
// large enough to matter is easy to commit by accident.
//
// It warns rather than writing a .gitignore. The CLI cannot write one correctly:
// a configured root may legitimately hold the developer's own module checkouts
// (that is what keeps their `resolve.<name>.path` intact, see moduleCacheRoots),
// so the blanket `*` that would cover the cache would also hide their work. Only
// the developer knows their repository's layout, so the advisory names the two
// directories the CLI owns and leaves the decision with them.
func warnIfCacheRootIsVersioned(cacheRoot string) {
	configured, err := configuredModuleCacheRoot()
	if err != nil || configured == "" || configured != cacheRoot {
		return
	}
	repository := gitWorkTreeContaining(cacheRoot)
	if repository == "" {
		return
	}
	if _, seen := versionedRootWarned.LoadOrStore(cacheRoot, true); seen {
		return
	}
	cli.Warning("%s points at %s, inside the git repository at %s: cached modules will show up as untracked files; ignore %s/ and %s/ there, or point %s outside the repository",
		ModuleCacheEnv, cacheRoot, repository, stagingCacheDirName, verifiedPackageCacheDirName, ModuleCacheEnv)
}

// gitWorkTreeContaining returns the root of the git work tree dir lies in, or ""
// when it lies in none. It walks up looking for a `.git` entry instead of forking
// git, so it costs a few stats, needs no git on PATH, and answers for a directory
// that does not exist yet.
func gitWorkTreeContaining(dir string) string {
	current := filepath.Clean(dir)
	for {
		if _, err := os.Stat(filepath.Join(current, ".git")); err == nil {
			return current
		}
		parent := filepath.Dir(current)
		if parent == current {
			return ""
		}
		current = parent
	}
}

// gitCommand builds a git invocation with interactive credential prompting
// disabled, so a private repo the machine has no credentials for fails fast with
// a clear error instead of blocking the pre-TUI terminal on a username prompt.
// SSH-preferring setups are unaffected: git's own url.*.insteadOf rewrites still
// apply to the HTTPS URL.
func gitCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	return cmd
}

// ModuleCacheEnv relocates the module cache (modulecache.Env).
const ModuleCacheEnv = modulecache.Env

// verifiedPackageCacheDirName is the verified packages' subdirectory of a
// configured cache root (modulecache.VerifiedDirName).
const verifiedPackageCacheDirName = modulecache.VerifiedDirName

// stagingCacheDirName is the subdirectory of a cache root that holds in-flight
// clones. They live under one reserved name rather than as `.pull-*` siblings of
// the `<owner>/<repo>/<tag>` trees so that the browsable layout stays browsable,
// and so a developer who points the cache into a repository has two names to
// ignore rather than an unbounded set. It must stay on the same filesystem as
// the checkouts it is promoted into, which being under the same root guarantees.
const stagingCacheDirName = ".staging"

// configuredModuleCacheRoot is modulecache.Configured.
func configuredModuleCacheRoot() (string, error) { return modulecache.Configured() }

// pinnedModuleCacheRoot is the git-clone cache root (modulecache.CloneRoot).
func pinnedModuleCacheRoot() (string, error) { return modulecache.CloneRoot() }

// underDir reports whether path is dir itself or nested inside it.
func underDir(dir, path string) bool { return modulecache.Under(dir, path) }

// underAnyDir reports whether path is under any of dirs (empty entries are
// skipped). Used to recognize both the git-clone fallback's cache root and the
// verified-package materializer's workspace-scoped cache root as CLI-managed.
func underAnyDir(dirs []string, path string) bool {
	for _, dir := range dirs {
		if dir != "" && underDir(dir, path) {
			return true
		}
	}
	return false
}

func dirPopulated(dir string) bool {
	entries, err := os.ReadDir(dir)
	return err == nil && len(entries) > 0
}

// ensureIgnored keeps a machine-local file out of git so the auto-managed cache
// pointers never show up in `git status`.
func ensureIgnored(dir, name string) error {
	gitignore := filepath.Join(dir, ".gitignore")
	content, err := os.ReadFile(gitignore)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, line := range strings.Split(string(content), "\n") {
		if strings.TrimSpace(line) == name {
			return nil
		}
	}
	var prefix string
	if len(content) > 0 && !strings.HasSuffix(string(content), "\n") {
		prefix = "\n"
	}
	f, err := os.OpenFile(gitignore, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	_, err = f.WriteString(prefix + name + "\n")
	return err
}

// serviceReceiptKey is how a per-service materialization is recorded: the module
// it belongs to and the service inside it, so two modules overriding the same
// service name never collide in the sidecar.
func serviceReceiptKey(module, service string) string {
	return module + "/" + service
}

// serviceManaged reports whether the CLI should materialize this service
// override. It mirrors pinnedManaged: a `version:` directive names a strategy
// rather than a location and is always managed; a `path:` is managed only when
// the CLI itself wrote it (the path on that service's receipt, or one under a
// cache root). A `worktree:` or a path the user wrote is left alone.
func serviceManaged(directive *resources.ServiceResolveDirective, recordedPath string, cacheRoots ...string) bool {
	if directive.Version != "" {
		return true
	}
	if directive.Worktree != "" || directive.Path == "" {
		return false
	}
	return directive.Path == recordedPath || underAnyDir(cacheRoots, directive.Path)
}

// serviceRequest is the version this override is asking for. A `version:`
// directive states it; once materialization has replaced that directive with the
// path it produced, the receipt is the only record of it, so the request is read
// back from there.
func serviceRequest(directive *resources.ServiceResolveDirective, receipt *ResolutionReceipt) string {
	if directive.Version != "" {
		return directive.Version
	}
	if receipt != nil {
		return receipt.Requested
	}
	return ""
}

// serviceModuleRequest is the module reference the service's package is pulled
// at: the module's own identity, at the version the override asks for. The
// service is a slice of the module package, so pulling it is pulling that
// package — same source, same module subpath, same trust policy.
func serviceModuleRequest(ref *resources.ModuleReference, version string) *resources.ModuleReference {
	request := *ref
	request.Version = version
	return &request
}

// materializeServiceOverrides pulls the module package behind every
// `services.<svc>.version` directive and rewrites the directive to the service
// directory inside it, exactly as a pinned module entry is rewritten to a path.
// A service version is the same trust decision a module version is — same
// package, same `module-trust` requirement, same `git: true` escape — so it goes
// through materializeModule rather than a route of its own.
func materializeServiceOverrides(ctx context.Context, workspaceDir string, modules []*resources.ModuleReference, overlay *resources.LocalOverlay, receipts map[string]*ResolutionReceipt, declared map[string]WorkspaceResolution, roots moduleCacheRoots) (bool, bool, []error) {
	var changed, recorded bool
	var unresolved []error
	for _, ref := range modules {
		directive := overlay.Resolve[ref.Name]
		if directive == nil {
			continue
		}
		moduleMode := ResolutionModeFor(ref, directive, receipts[ref.Name], declared[ref.Name])
		for _, service := range sortedKeys(directive.Services) {
			serviceDirective := directive.Services[service]
			key := serviceReceiptKey(ref.Name, service)
			receipt := receipts[key]
			if !serviceManaged(serviceDirective, receipt.ResolvedPath(), roots.owned...) {
				continue
			}
			request := serviceModuleRequest(ref, serviceRequest(serviceDirective, receipt))
			if request.Source == "" {
				unresolved = append(unresolved, fmt.Errorf("service override <%s> of module <%s> asks for version %s, but the module is composed without a source to pull it from",
					service, ref.Name, requestedVersionLabel(request.Version)))
				continue
			}
			resolved, err := materializeModule(ctx, workspaceDir, request, roots.clone, moduleMode)
			if err != nil {
				// A service's request lives only on its receipt — the directive that
				// carried it was replaced by the path it produced — so a previous
				// materialization is looked for there as well as in the overlay.
				previous := serviceDirective.Path
				if previous == "" {
					previous = receipt.ResolvedPath()
				}
				if previous == "" {
					// Nothing was ever materialized for this override, so nothing stale
					// is selected: leave it for core to report if the run loads it.
					cli.Warning("cannot pull version %s of service <%s> for module <%s>: %v", requestedVersionLabel(request.Version), service, ref.Name, err)
					continue
				}
				// That materialization answered the old request, not this one, and
				// running it is how a failed bump keeps silently shipping the version
				// before it. Only a path the overlay actually selects is dropped: a
				// `version:` the user just wrote is their request, not stale output,
				// and it selects no directory to begin with. Dropping the override
				// also retires its receipt below, which is safe here in a way it is
				// not for a module: the override is gone from the overlay entirely,
				// so no path is left selected for that receipt to prove ownership of.
				dropped := serviceDirective.Path != ""
				if dropped {
					ClearServiceOverride(overlay, ref.Name, service)
					changed = true
				}
				unresolved = append(unresolved, staleServiceResolutionError(ref.Name, service, request.Version, receipt, previous, dropped, err))
				continue
			}
			serviceDir := filepath.Join(resolved.dir, "services", service)
			if updateReceipt(receipts, key, &ResolutionReceipt{
				Source: ref.Source, Module: ref.Module, Service: service, Requested: request.Version,
				Mode: moduleMode, Version: resolved.version, Path: serviceDir,
				Digest: resolved.digest, Commit: resolved.commit,
			}) {
				recorded = true
			}
			// Core admits exactly one of path/worktree/version per service entry, so
			// the resolved location replaces the version that selected it.
			if serviceDirective.Path != serviceDir || serviceDirective.Version != "" {
				directive.Services[service] = &resources.ServiceResolveDirective{Path: serviceDir}
				changed = true
			}
		}
	}
	return changed, recorded, unresolved
}

// ClearServiceOverride removes one service override, and the module entry with
// it when nothing is left for that entry to select. Core rejects an entry that
// selects nothing, so leaving an emptied one behind would make the whole overlay
// un-loadable.
func ClearServiceOverride(overlay *resources.LocalOverlay, module, service string) {
	directive := overlay.Resolve[module]
	if directive == nil {
		return
	}
	delete(directive.Services, service)
	if selectsNothing(directive) {
		delete(overlay.Resolve, module)
	}
}

// staleServiceResolutionError reports that a service override cannot be resolved
// as requested while a previous materialization is still selected. Like its
// module counterpart it names both sides, because the whole failure is that the
// path being dropped answers a different request than the one made now.
func staleServiceResolutionError(module, service, requested string, receipt *ResolutionReceipt, path string, dropped bool, err error) error {
	outcome := "is not what this request resolves to"
	if dropped {
		outcome = "has been dropped from " + resources.LocalOverlayConfigurationName
	}
	return fmt.Errorf("service <%s> of module <%s>: cannot resolve requested version %s: %w; its previously %s no longer answers that request and %s",
		service, module, requestedVersionLabel(requested), err, previousMaterializationLabel(receipt, path), outcome)
}

// sortedKeys orders a map's keys so materialization, and the overlay it writes,
// are the same on every run.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// requestedServiceOverrides lists the receipt keys the overlay currently asks
// for, so receipts for overrides the user has removed are pruned with the same
// rule that prunes receipts for modules no longer composed.
func requestedServiceOverrides(modules []*resources.ModuleReference, overlay *resources.LocalOverlay) map[string]bool {
	requested := make(map[string]bool)
	for _, ref := range modules {
		directive := overlay.Resolve[ref.Name]
		if directive == nil {
			continue
		}
		for service := range directive.Services {
			requested[serviceReceiptKey(ref.Name, service)] = true
		}
	}
	return requested
}

// ReportServiceOverrides announces, once per overridden service, where that
// service actually comes from on this run. A service silently running from
// somewhere other than the module that composed it is the failure mode this
// exists to prevent, so it is said out loud at the moment the run starts.
//
// It never fails a run: core's load-time guard is what refuses an override that
// does not hold up, and a module this cannot report on is one that run is about
// to load and report on properly anyway.
func ReportServiceOverrides(ctx context.Context, workspace *resources.Workspace) {
	for _, ref := range workspace.Modules {
		resolution, err := workspace.ResolveModule(ctx, ref)
		if err != nil || len(resolution.Services) == 0 {
			continue
		}
		mod, err := workspace.LoadModuleFromReference(ctx, ref)
		if err != nil {
			continue
		}
		// The module loaded straight from its directory carries no overrides, so
		// it is the only way back to the copy the module itself composed.
		declared, declaredErr := resources.LoadModuleFromDir(ctx, resolution.Dir)
		for _, service := range sortedKeys(resolution.Services) {
			overridden, err := mod.LoadServiceFromName(ctx, service)
			if err != nil {
				continue
			}
			agents := overrideAgentLabel(ctx, declared, declaredErr, service, overridden)
			cli.Info("service %s/%s resolves to %s (overlay services.%s.%s%s)",
				ref.Name, service, overridden.Dir(), service, overrideSpelling(resolution.Services[service].Kind), agents)
		}
	}
}

// overrideSpelling names the overlay key that selected this resolution, so the
// line points at the directive to edit rather than only at its outcome.
func overrideSpelling(kind resources.ResolutionKind) string {
	if kind == resources.ResolutionPinned {
		return "version"
	}
	return string(kind)
}

// overrideAgentLabel reports the agent the service now runs against the one the
// module declares, when they differ. Running a service at a different agent
// version is a legitimate reason to override it, so this is reported rather
// than refused — but never silently.
func overrideAgentLabel(ctx context.Context, declaredModule *resources.Module, declaredErr error, service string, overridden *resources.Service) string {
	if declaredErr != nil || overridden.Agent == nil {
		return ""
	}
	declared, err := declaredModule.LoadServiceFromName(ctx, service)
	if err != nil || declared.Agent == nil || declared.Agent.Version == overridden.Agent.Version {
		return ""
	}
	return fmt.Sprintf(", agent %s %s vs module %s", overridden.Agent.Name, overridden.Agent.Version, declared.Agent.Version)
}
